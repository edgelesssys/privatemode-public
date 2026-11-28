# Copyright Edgeless Systems GmbH.
# Copyright contributors to the vLLM project.
#
# Based on Apache-2.0 licensed code from vLLM.
# Modifications by Edgeless Systems GmbH are proprietary.
# See LICENSE and vllm/LICENSE.upstream
"""Speech-to-text upload decoding with PyAV behind FFmpeg allowlists."""

import math
from collections.abc import Collection, Iterator
from functools import lru_cache
from io import BytesIO

import numpy as np
import numpy.typing as npt

import vllm.envs as envs
from vllm.utils.import_utils import PlaceholderModule
from vllm.utils.mem_constants import MiB_bytes

try:
    import av
except ImportError:
    av = PlaceholderModule("av")  # type: ignore[assignment]

# Ceilings for VLLM_ALLOWED_AUDIO_FORMATS and VLLM_ALLOWED_AUDIO_CODECS, which
# can narrow them further. The names are from FFmpeg.
# Demuxers: Chrome's set plus `mpeg` (MPEG-PS). Each maps to the file types it
# covers, which are used in error messages.
AUDITED_AUDIO_FORMATS: dict[str, tuple[str, ...]] = {
    "wav": ("wav",),
    "flac": ("flac",),
    "ogg": ("ogg",),
    "mp3": ("mp3", "mpga"),
    "aac": ("aac",),
    "mov": ("m4a", "mp4"),
    "matroska": ("webm",),
    "mpeg": ("mpeg",),
}
# Decoders: Chrome's audio decoders, except big-endian PCM, plus `mp2` for the
# MPEG-PS files Privatemode allows. Opus uses FFmpeg's own decoder rather than
# libopus.
AUDITED_AUDIO_CODECS: tuple[str, ...] = (
    "pcm_u8",
    "pcm_s16le",
    "pcm_s24le",
    "pcm_s32le",
    "pcm_f32le",
    "pcm_mulaw",
    "pcm_alaw",
    "flac",
    "vorbis",
    "opus",
    "mp3float",
    "mp2",
    "aac",
)
# Allowed AAC object types (cannot be narrowed), alone or wrapped by HE (5) or
# HEv2 (29): Main (1), LC (2), SSR (3) and LTP (4), as in Chrome. ADTS headers
# can signal only these. Excludes USAC (42), the newest and least hardened AAC
# decoder code, and the ER types.
_AAC_OBJECT_TYPES = (1, 2, 3, 4)
# Lower bound on sample rate and upper bound on frame length. Each frame is
# resampled before the size limits are checked, so a very low rate or a very
# long frame would make that one frame huge. 8 kHz is telephone quality and
# real frames are far shorter than 10 s.
_MIN_SAMPLE_RATE = 8000
_MAX_FRAME_S = 10
# Upper bound on sample rate. 384 kHz is the highest rate in common use.
_MAX_SAMPLE_RATE = 384_000
# Upper bound on mid-stream changes of sample rate, channel layout or sample
# format. Each change sets up a new resampler, which is expensive. Real files
# (chained Ogg, joined raw AAC) change only a few times.
_MAX_SETUP_CHANGES = 8


def _parse_allowlist(
    name: str, value: str | None, audited: Collection[str]
) -> tuple[str, ...]:
    if value is None:
        return tuple(audited)
    items = tuple(
        dict.fromkeys(item.strip().lower() for item in value.split(",") if item.strip())
    )
    if not items:
        raise ValueError(f"{name} must name at least one entry.")
    if denied := [item for item in items if item not in audited]:
        raise ValueError(
            f"{name} names unsupported entries {denied}. Allowed: {', '.join(audited)}."
        )
    return items


@lru_cache
def parse_allowed_audio_formats(value: str | None) -> tuple[str, ...]:
    """Parse VLLM_ALLOWED_AUDIO_FORMATS; None means all audited demuxers.

    Raises:
        ValueError: If the value names no demuxer, or one outside
            `AUDITED_AUDIO_FORMATS`.

    """
    return _parse_allowlist("VLLM_ALLOWED_AUDIO_FORMATS", value, AUDITED_AUDIO_FORMATS)


@lru_cache
def parse_allowed_audio_codecs(value: str | None) -> tuple[str, ...]:
    """Parse VLLM_ALLOWED_AUDIO_CODECS; None means all audited decoders.

    Raises:
        ValueError: If the value names no decoder, or one outside
            `AUDITED_AUDIO_CODECS`.

    """
    return _parse_allowlist("VLLM_ALLOWED_AUDIO_CODECS", value, AUDITED_AUDIO_CODECS)


def allowed_audio_formats_and_codecs() -> tuple[tuple[str, ...], tuple[str, ...]]:
    return (
        parse_allowed_audio_formats(envs.VLLM_ALLOWED_AUDIO_FORMATS),
        parse_allowed_audio_codecs(envs.VLLM_ALLOWED_AUDIO_CODECS),
    )


def _aac_object_types(config: bytes | None) -> tuple[int, ...]:
    """Object types in an AAC AudioSpecificConfig: the first one, plus the core
    object type that explicit HE/HEv2 signalling wraps."""
    if not config:
        return ()
    value = int.from_bytes(config, "big")
    remaining = len(config) * 8

    def read(n: int) -> int:
        nonlocal remaining
        if n > remaining:
            raise ValueError("truncated AudioSpecificConfig")
        remaining -= n
        return (value >> remaining) & ((1 << n) - 1)

    def object_type() -> int:
        t = read(5)
        return 32 + read(6) if t == 31 else t

    def sample_rate() -> None:
        if read(4) == 15:  # explicit rate
            read(24)

    try:
        first = object_type()
        sample_rate()
        read(4)  # channel configuration
        if first in (5, 29):
            sample_rate()  # extension rate
            return (first, object_type())
        return (first,)
    except ValueError:
        return ()


def _check_aac_packet(packet) -> None:
    # A new codec config mid-stream (e.g. a second MP4 sample description)
    # would switch the decoder's object type without the check above.
    if packet.has_sidedata("new_extradata"):
        raise ValueError("AAC codec configuration changes are not supported.")


def _check_stream(container, codecs: tuple[str, ...]):
    streams = container.streams.audio
    if len(streams) != 1:
        raise ValueError(f"Expected exactly one audio stream, found {len(streams)}.")
    # Reject video streams, but allow cover art (still pictures). Video parsers
    # (not decoders) would still run during demuxing.
    if any(
        not v.disposition & av.stream.Disposition.attached_pic
        for v in container.streams.video
    ):
        raise ValueError("Video streams are not supported.")
    stream = streams[0]
    ctx = stream.codec_context
    codec = ctx.codec.name if ctx is not None and ctx.codec is not None else None
    if codec not in codecs:
        raise ValueError(f"Audio codec '{codec}' is not supported.")
    # MP4 and Matroska store the AAC object types in the codec config. Raw AAC
    # (ADTS) has none; its headers can only signal allowed types.
    if codec == "aac" and container.format.name != "aac":
        object_types = _aac_object_types(ctx.extradata)
        if not object_types or object_types[-1] not in _AAC_OBJECT_TYPES:
            name = "/".join(map(str, object_types)) or "unknown"
            raise ValueError(f"AAC object type {name} is not supported.")
    return stream


def _decode_mono(
    container, stream, sr: int
) -> Iterator[tuple[npt.NDArray[np.float32], int]]:
    """Yield the stream as mono float32 chunks at `sr`, each with the number of
    samples decoded for it, including trimmed priming."""
    skip = 0  # encoder priming before t=0, trimmed as the torchcodec loader does
    resampler = None
    setup = None
    setup_changes = 0
    is_aac = stream.codec_context.codec.name == "aac"

    def mono(frames) -> Iterator[tuple[npt.NDArray[np.float32], int]]:
        nonlocal skip
        for frame in frames:
            # Packed float: one row with the channels interleaved.
            samples = frame.to_ndarray().reshape(-1, frame.layout.nb_channels)
            chunk = samples.mean(axis=1, dtype=np.float32)[skip:]
            skip = max(0, skip - samples.shape[0])
            yield chunk, samples.shape[0]

    for packet in container.demux(stream):
        if is_aac:
            _check_aac_packet(packet)
        for frame in packet.decode():
            if frame.sample_rate < _MIN_SAMPLE_RATE:
                raise ValueError(
                    f"Audio sample rate {frame.sample_rate} Hz is below "
                    f"{_MIN_SAMPLE_RATE} Hz."
                )
            if frame.sample_rate > _MAX_SAMPLE_RATE:
                raise ValueError(
                    f"Audio sample rate {frame.sample_rate} Hz is above "
                    f"{_MAX_SAMPLE_RATE} Hz."
                )
            if frame.samples > _MAX_FRAME_S * frame.sample_rate:
                raise ValueError(f"Audio frame is longer than {_MAX_FRAME_S}s.")
            if resampler is None and frame.pts is not None and frame.time_base:
                start_s = float(frame.pts * frame.time_base)
                skip = max(0, math.floor(-start_s * sr + 0.5))
            # A resampler is set up for one input rate, channel layout and
            # sample format. These can change mid-stream (chained Ogg,
            # concatenated raw AAC), so flush it and start a new one when they do.
            frame_setup = (frame.sample_rate, frame.layout.name, frame.format.name)
            if resampler is None or frame_setup != setup:
                if resampler is not None:
                    setup_changes += 1
                    if setup_changes > _MAX_SETUP_CHANGES:
                        raise ValueError(
                            "Audio changes its sample rate or channel layout too often."
                        )
                    yield from mono(resampler.resample(None))
                resampler = av.AudioResampler(
                    format="flt", layout=frame.layout, rate=sr
                )
                setup = frame_setup
            yield from mono(resampler.resample(frame))
    if resampler is not None:
        yield from mono(resampler.resample(None))


def _metadata_duration_s(container, stream) -> float:
    if stream.duration and stream.time_base:
        return float(stream.duration * stream.time_base)
    return (container.duration or 0) / 1_000_000


def load_audio_lockdown(
    data: bytes,
    *,
    sr: int,
    max_duration_s: float | None = None,
    max_decode_bytes: int | None = None,
) -> tuple[npt.NDArray[np.float32], int]:
    """Decode an uploaded audio file to mono float32 at `sr`.

    Only allowed container formats and codecs are used.

    Raises:
        ValueError: If the input is invalid or not allowed, or exceeds
            `max_duration_s` or `max_decode_bytes` (None: no limit).

    """
    formats, codecs = allowed_audio_formats_and_codecs()
    invalid = (
        "Audio is invalid or not one of the supported formats: "
        f"{', '.join(sorted(n for f in formats for n in AUDITED_AUDIO_FORMATS[f]))}."
    )
    too_long = f"Audio exceeds maximum allowed duration of {max_duration_s}s."
    chunks: list[npt.NDArray[np.float32]] = []
    samples = 0
    try:
        with av.open(
            BytesIO(data),
            options={
                "format_whitelist": ",".join(formats),
                "codec_whitelist": "none",
                "protocol_whitelist": "none",
            },
        ) as container:
            stream = _check_stream(container, codecs)
            if (
                max_duration_s is not None
                and _metadata_duration_s(container, stream) > max_duration_s
            ):
                raise ValueError(too_long)
            stream.codec_context.options = {"codec_whitelist": ",".join(codecs)}
            for chunk, decoded in _decode_mono(container, stream, sr):
                if chunk.size:  # an empty view would keep the frame alive
                    chunks.append(chunk)
                samples += decoded
                if max_duration_s is not None and samples > sr * max_duration_s:
                    raise ValueError(too_long)
                if max_decode_bytes is not None and samples * 4 > max_decode_bytes:
                    raise ValueError(
                        f"Audio decode exceeded {max_decode_bytes / MiB_bytes:.0f} MiB."
                    )
    except av.error.FFmpegError as e:
        raise ValueError(invalid) from e

    if not chunks:
        raise ValueError("No audio found in the input.")
    return np.concatenate(chunks), sr
