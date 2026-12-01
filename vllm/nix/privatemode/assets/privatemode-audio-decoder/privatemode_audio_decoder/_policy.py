"""Policy ceiling, per-decode limits and errors."""

import math
from dataclasses import dataclass

# Ceilings of `Policy`. The names are from FFmpeg.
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
AAC_OBJECT_TYPES = (1, 2, 3, 4)
# Lower bound on sample rate and upper bound on frame length. Each frame is
# resampled before the size limits are checked, so a very low rate or a very
# long frame would make that one frame huge. 8 kHz is telephone quality and
# real frames are far shorter than 10 s.
MIN_SAMPLE_RATE = 8000
MAX_FRAME_S = 10
# Upper bound on sample rate. 384 kHz is the highest rate in common use.
MAX_SAMPLE_RATE = 384_000
# Upper bound on mid-stream changes of sample rate, channel layout or sample
# format. Each change sets up a new resampler, which is expensive. Real files
# (chained Ogg, joined raw AAC) change only a few times.
MAX_SETUP_CHANGES = 8
# The guest's C stack sits first in linear memory; an overflow wraps to just below
# 4 GiB and traps only while memory cannot grow that far.
_MAX_MEMORY_BYTES = 3 << 30


def _check_subset(kind: str, names: tuple[str, ...], ceiling) -> None:
    if not names:
        raise ValueError(f"Policy must allow at least one {kind}.")
    if denied := [name for name in names if name not in ceiling]:
        raise ValueError(
            f"Policy names unsupported {kind}s {denied}. Allowed: {', '.join(ceiling)}."
        )


@dataclass(frozen=True)
class Policy:
    """Demuxers and decoders a `Decoder` may use; the default is the ceiling.

    Repeated names are dropped.

    Raises:
        ValueError: If `formats` or `codecs` is empty or not a subset of
            `AUDITED_AUDIO_FORMATS` or `AUDITED_AUDIO_CODECS`.

    """

    formats: tuple[str, ...] = tuple(AUDITED_AUDIO_FORMATS)
    codecs: tuple[str, ...] = AUDITED_AUDIO_CODECS

    def __post_init__(self) -> None:
        object.__setattr__(self, "formats", tuple(dict.fromkeys(self.formats)))
        object.__setattr__(self, "codecs", tuple(dict.fromkeys(self.codecs)))
        _check_subset("format", self.formats, AUDITED_AUDIO_FORMATS)
        _check_subset("codec", self.codecs, AUDITED_AUDIO_CODECS)


@dataclass(frozen=True)
class Limits:
    """Limits of one decode.

    `max_duration_s` and `max_decode_bytes` bound the returned samples (None: no
    limit), `max_memory_bytes` the guest's linear memory, and `max_time_s` the
    wall-clock time of the guest.

    Raises:
        ValueError: If a limit is negative or NaN, the memory limit is not in
            (0, 3 GiB], or the time limit is not positive.

    """

    max_duration_s: float | None = 600
    max_decode_bytes: int | None = 256 << 20
    max_memory_bytes: int = 512 << 20
    max_time_s: float = 180

    def __post_init__(self) -> None:
        if not (self.max_duration_s is None or self.max_duration_s >= 0):
            raise ValueError(f"Invalid max_duration_s: {self.max_duration_s}.")
        if not (self.max_decode_bytes is None or self.max_decode_bytes >= 0):
            raise ValueError(f"Invalid max_decode_bytes: {self.max_decode_bytes}.")
        if not 0 < self.max_memory_bytes <= _MAX_MEMORY_BYTES:
            raise ValueError(f"Invalid max_memory_bytes: {self.max_memory_bytes}.")
        if not (self.max_time_s > 0 and math.isfinite(self.max_time_s)):
            raise ValueError(f"Invalid max_time_s: {self.max_time_s}.")


class AudioRejected(ValueError):
    """The input is invalid or not allowed.

    Attributes:
        reason: Stable code of the rejection, e.g. "codec" or "too_long".

    """

    def __init__(self, reason: str, message: str) -> None:
        super().__init__(message)
        self.reason = reason


class SandboxError(RuntimeError):
    """The guest trapped (not by the time limit), or returned a bad result."""
