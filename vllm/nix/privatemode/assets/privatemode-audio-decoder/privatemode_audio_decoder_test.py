"""Tests for the Wasm audio decoder host.

The real guest comes from PRIVATEMODE_AUDIO_DECODER_WASM (a built
`decode.wasm`), else the imported package's directory, else the installed
wheel; a precompiled module beside it is used too. Hostile behaviour is tested
with small WAT guests.
"""

import gc
import importlib.metadata
import io
import logging
import os
import shutil
import struct
import subprocess
import sys
import threading
import time
import wave
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import numpy as np
import pytest

wasmtime = pytest.importorskip(
    "wasmtime", reason="wasmtime is not installed; the audio decoder needs it"
)

import privatemode_audio_decoder  # noqa: E402
from privatemode_audio_decoder import (  # noqa: E402
    AUDITED_AUDIO_CODECS,
    AUDITED_AUDIO_FORMATS,
    AudioRejected,
    Decoder,
    Limits,
    Policy,
    SandboxError,
    _decoder,
)

_WASM_ENV = "PRIVATEMODE_AUDIO_DECODER_WASM"
# Latest a time limit may fire: one tick late by design, plus scheduling slack.
_TIME_SLACK_S = _decoder._TICK_S + 0.4


def _built_wasm() -> Path | None:
    """The env var, else the imported package, else the installed wheel.

    The source package beside this file shadows an installed wheel on
    `sys.path`, so the wheel's module files are looked up by distribution.
    """
    if os.environ.get(_WASM_ENV):
        return Path(os.environ[_WASM_ENV])
    wasm = Path(privatemode_audio_decoder.__file__).parent / _decoder.WASM_FILE
    if wasm.exists():
        return wasm
    try:
        dist = importlib.metadata.distribution("privatemode-audio-decoder")
    except importlib.metadata.PackageNotFoundError:
        return None
    wasm = Path(dist.locate_file(f"privatemode_audio_decoder/{_decoder.WASM_FILE}"))
    return wasm if wasm.exists() else None


@pytest.fixture(scope="session")
def module_dir(tmp_path_factory) -> Path:
    """A directory with the real guest and its precompiled module."""
    wasm = _built_wasm()
    if wasm is None:
        pytest.skip(
            "No built decode.wasm: install the privatemode-audio-decoder wheel "
            f"(nix build .#vllm.audioDecoderWheel) or set {_WASM_ENV} to a built "
            "decode.wasm."
        )
    out = tmp_path_factory.mktemp("module")
    shutil.copyfile(wasm, out / _decoder.WASM_FILE)
    if (wasm.parent / _decoder.AOT_FILE).exists():
        shutil.copyfile(wasm.parent / _decoder.AOT_FILE, out / _decoder.AOT_FILE)
    else:
        _compile(out / _decoder.WASM_FILE, out / _decoder.AOT_FILE)
    return out


def _compile(wasm: Path, cwasm: Path) -> None:
    subprocess.run(
        [sys.executable, "-m", "privatemode_audio_decoder.compile", wasm, cwasm],
        check=True,
        env={**os.environ, "PYTHONPATH": os.pathsep.join(sys.path)},
    )


@pytest.fixture
def use_dir(monkeypatch):
    def use(path: Path) -> None:
        monkeypatch.setattr(_decoder, "_MODULE_DIR", path)

    return use


@pytest.fixture(scope="session")
def decoder(module_dir) -> Decoder:
    """The real guest with the ceiling policy, loaded from the `.cwasm`."""
    with pytest.MonkeyPatch.context() as mp:
        mp.setattr(_decoder, "_MODULE_DIR", module_dir)
        return Decoder(aot="require")


def _wav(samples: np.ndarray, rate: int) -> bytes:
    """A 16-bit PCM WAV of `samples`, shaped (frames, channels)."""
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(samples.shape[1])
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(samples.astype("<i2").tobytes())
    return buf.getvalue()


def _wav_f32(samples: np.ndarray, rate: int) -> bytes:
    """A mono 32-bit float WAV of `samples`."""
    data = samples.astype("<f4").tobytes()
    fmt = struct.pack("<HHIIHH", 3, 1, rate, 4 * rate, 4, 32)
    return (
        b"RIFF"
        + struct.pack("<I", 4 + 8 + len(fmt) + 8 + len(data))
        + b"WAVEfmt "
        + struct.pack("<I", len(fmt))
        + fmt
        + b"data"
        + struct.pack("<I", len(data))
        + data
    )


def _noise(frames: int, channels: int = 1, seed: int = 0) -> np.ndarray:
    rng = np.random.default_rng(seed)
    return rng.integers(-(1 << 15), 1 << 15, (frames, channels), dtype=np.int16)


def _crc(data: bytes, poly: int, bits: int) -> int:
    crc, top, mask = 0, 1 << (bits - 1), (1 << bits) - 1
    for byte in data:
        crc ^= byte << (bits - 8)
        for _ in range(8):
            crc = ((crc << 1) ^ poly if crc & top else crc << 1) & mask
    return crc


def _flac_silence(rate: int, channels: int, blocks: int) -> bytes:
    """A 16-bit FLAC of `blocks` (< 128) constant blocks of 65535 samples."""
    size = 65535
    info = rate << 44 | (channels - 1) << 41 | 15 << 36 | blocks * size
    out = [b"fLaC\x80\x00\x00\x22", struct.pack(">HH6xQ16x", size, size, info)]
    for n in range(blocks):
        header = bytes([0xFF, 0xF8, 0x70, (channels - 1) << 4 | 0x8, n])
        header += struct.pack(">H", size - 1)
        frame = header + bytes([_crc(header, 0x07, 8)]) + bytes(3 * channels)
        out.append(frame + struct.pack(">H", _crc(frame, 0x8005, 16)))
    return b"".join(out)


def test_decode_native_rate_downmixes_exactly(decoder):
    pcm = _noise(8000, channels=2)
    samples, rate = decoder.decode(_wav(pcm, 8000), None)
    assert rate == 8000
    assert samples.dtype == np.float32 and samples.ndim == 1
    expected = (pcm / np.float32(1 << 15)).astype(np.float32).mean(1, np.float32)
    np.testing.assert_array_equal(samples, expected)
    assert samples.base is None


def test_decode_joins_output_segments(decoder):
    pcm = _noise(5 * 48000)
    samples, _ = decoder.decode(_wav(pcm, 48000), None)
    np.testing.assert_array_equal(samples, pcm[:, 0] / np.float32(1 << 15))


def test_decode_resamples_to_requested_rate(decoder):
    samples, rate = decoder.decode(_wav(_noise(8000), 8000), 16000)
    assert rate == 16000
    assert abs(samples.size - 16000) <= 32


def test_time_limit_stops_real_decode(decoder):
    """The epoch checks compiled into the packaged guest stop a long decode."""
    # 20 s of 8-channel 384 kHz silence in 4 KB; resampling it takes about 2 s.
    data = _flac_silence(384_000, 8, 120)
    start = time.monotonic()
    with pytest.raises(AudioRejected) as e:
        decoder.decode(data, 16000, limits=Limits(max_time_s=0.1))
    assert e.value.reason == "time_limit"
    assert str(e.value) == "Audio decoding exceeded the time limit of 0.1s."
    assert time.monotonic() - start <= 0.1 + _TIME_SLACK_S


@pytest.mark.parametrize(
    ("data", "sr", "kwargs", "reason", "message"),
    [
        (
            b"not audio" * 10,
            16000,
            {},
            "invalid",
            (
                "Audio is invalid or not one of the supported formats: aac, flac, m4a, "
                "mp3, mp4, mpeg, mpga, ogg, wav, webm."
            ),
        ),
        (b"", 16000, {}, "invalid", None),
        (
            _wav(_noise(0), 8000),
            16000,
            {},
            "no_audio",
            "No audio found in the input.",
        ),
        (
            _wav(_noise(100), 4000),
            16000,
            {},
            "sample_rate_low",
            "Audio sample rate 4000 Hz is below 8000 Hz.",
        ),
        (
            _wav(_noise(100), 400_000),
            None,
            {},
            "sample_rate_high",
            "Audio sample rate 400000 Hz is above 384000 Hz.",
        ),
        (
            _wav(_noise(8000), 8000),
            16000,
            {"limits": Limits(max_duration_s=0.5)},
            "too_long",
            "Audio exceeds maximum allowed duration of 0.5s.",
        ),
        (
            _wav(_noise(30 * 8000), 8000),
            16000,
            {"limits": Limits(max_decode_bytes=3 << 19)},
            "too_large",
            "Audio decode exceeded 2 MiB.",
        ),
        (
            _wav(_noise(1 << 21), 48000),
            16000,
            {"limits": Limits(max_memory_bytes=8 << 20)},
            "out_of_memory",
            "Audio decoding exceeded the memory limit.",
        ),
        (
            _wav_f32(np.array([0.0, np.nan, 0.5] * 100), 8000),
            None,
            {},
            "non_finite",
            "Audio contains non-finite samples.",
        ),
        (
            _wav_f32(np.array([0.0, np.inf, 0.5] * 100), 8000),
            16000,
            {},
            "non_finite",
            "Audio contains non-finite samples.",
        ),
        (
            # WAV tag 0x0135: FFmpeg's only codec name outside [a-z0-9_].
            b"RIFF"
            + struct.pack(
                "<I4s4sIHHIIHH4sI",
                36,
                b"WAVE",
                b"fmt ",
                16,
                0x0135,
                1,
                8000,
                16000,
                2,
                16,
                b"data",
                0,
            ),
            16000,
            {},
            "codec",
            "Audio codec 'acelp.kelvin' is not supported.",
        ),
    ],
)
def test_decode_rejects(decoder, data, sr, kwargs, reason, message):
    with pytest.raises(AudioRejected) as e:
        decoder.decode(data, sr, **kwargs)
    assert e.value.reason == reason
    if message is not None:
        assert str(e.value) == message


def test_limits_override_applies_to_one_call_only(decoder):
    data = _wav(_noise(8000), 8000)
    with pytest.raises(AudioRejected):
        decoder.decode(data, 16000, limits=Limits(max_duration_s=0.5))
    assert decoder.decode(data, 16000)[1] == 16000


def test_memory_cap_below_module_minimum_is_sandbox_error(decoder):
    with pytest.raises(SandboxError, match="memory"):
        decoder.decode(_wav(_noise(100), 8000), None, limits=Limits(1, 1, 1 << 20))


def test_policy_narrows_formats_and_codecs(module_dir, use_dir):
    use_dir(module_dir)
    data = _wav(_noise(100), 8000)
    with pytest.raises(AudioRejected, match="supported formats: flac.$"):
        Decoder(Policy(formats=("flac",)), aot="require").decode(data, None)
    with pytest.raises(AudioRejected) as e:
        Decoder(Policy(codecs=("flac",)), aot="require").decode(data, None)
    assert (e.value.reason, str(e.value)) == (
        "codec",
        "Audio codec 'pcm_s16le' is not supported.",
    )


def test_guest_build_contains_every_ceiling_name(module_dir, use_dir):
    """Startup accepts the ceiling, and rejects a name the build lacks.

    The other direction, that the build has nothing beyond the ceiling, is
    checked where the wheel is built.
    """
    use_dir(module_dir)
    Decoder(Policy(), aot="require")
    policy = Policy()
    object.__setattr__(policy, "codecs", (*policy.codecs, "pcm_s16be"))
    with pytest.raises(RuntimeError, match="lacks the demuxer or decoder 'pcm_s16be'"):
        Decoder(policy, aot="require")


@pytest.mark.parametrize(
    ("kwargs", "match"),
    [
        ({"formats": ("avi",)}, "unsupported formats"),
        ({"codecs": ("pcm_s16be",)}, "unsupported codecs"),
        ({"codecs": ()}, "at least one codec"),
    ],
)
def test_policy_outside_ceiling_is_rejected(kwargs, match):
    with pytest.raises(ValueError, match=match):
        Policy(**kwargs)


def test_policy_drops_repeated_names():
    assert Policy(codecs=("aac", "flac", "aac")).codecs == ("aac", "flac")


def test_min_segment_samples_matches_abi():
    abi = Path(__file__).parent / "guest" / "abi.h"
    if not abi.exists():
        pytest.skip(f"{abi} not found; run from the package source tree.")
    defines = [
        line.split()
        for line in abi.read_text().splitlines()
        if line.startswith("#define DEC_MIN_SEGMENT_SAMPLES ")
    ]
    assert [d[2] for d in defines] == [str(_decoder._MIN_SEGMENT_SAMPLES)]


_C_TYPES = {
    "int32_t": "i",
    "uint32_t": "I",
    "int64_t": "q",
    "uint64_t": "Q",
    "double": "d",
}


def _abi_structs(text: str) -> dict[str, tuple[list, int]]:
    """Fields (name, struct code, offset) and size of each struct in abi.h."""
    structs, fields = {}, None
    for line in text.splitlines():
        line = line.strip()
        if line == "typedef struct {":
            fields = []
        elif fields is not None and line.startswith("}"):
            decl, comment = line.split("//")
            structs[decl.strip("} ;")] = (fields, int(comment.split()[0]))
            fields = None
        elif fields is not None and not line.startswith("//"):
            decl, comment = line.split("//")
            ctype, name = decl.strip(" ;").split()
            off = int(comment.split()[0].rstrip(":"))
            name, _, n = name.partition("[")
            n = int(n.rstrip("]") or 1)
            if ctype == "char":
                fields.append((name, f"{n}s", off))
            else:
                size = struct.calcsize(_C_TYPES[ctype])
                fields += [(name, _C_TYPES[ctype], off + i * size) for i in range(n)]
    return structs


def _host_items(layout: struct.Struct) -> list[tuple[str, int]]:
    """(struct code, offset) of each item of a little-endian host struct."""
    items, count, off = [], "", 0
    for c in layout.format.lstrip("<"):
        if c.isdigit():
            count += c
            continue
        codes = [f"{count}s"] if c == "s" else [c] * int(count or 1)
        for code in codes:
            items.append((code, off))
            off += struct.calcsize("<" + code)
        count = ""
    return items


def test_struct_layouts_match_abi():
    """abi.h matches the host's struct layouts, policy fields and statuses."""
    abi = Path(__file__).parent / "guest" / "abi.h"
    if not abi.exists():
        pytest.skip(f"{abi} not found; run from the package source tree.")
    text = abi.read_text()
    start = text.index("enum dec_status {")
    statuses = [
        line.split("//")[0].strip(" ,").split(" = ")
        for line in text[start : text.index("};", start)].splitlines()
        if line.strip().startswith("DEC_")
    ]
    # The host never sends a malformed policy; DEC_BAD_POLICY is a SandboxError.
    assert statuses == [
        [f"DEC_{reason.upper()}", str(i)]
        for i, reason in enumerate((*_decoder._REASONS, "bad_policy"))
    ]
    structs = _abi_structs(text)
    for name, layout in [
        ("dec_policy", _decoder._POLICY),
        ("dec_result", _decoder._RESULT),
        ("dec_segment", _decoder._SEGMENT),
    ]:
        fields, size = structs[name]
        assert [(code, off) for _, code, off in fields] == _host_items(layout), name
        assert layout.size == size, name

    host = type("Host", (), {"_policy": Policy()})()
    limits = Limits(max_duration_s=12.5, max_decode_bytes=1 << 20)
    packed = Decoder._pack_policy(host, limits, 12345)
    expected = {
        "min_sample_rate": 8000,
        "max_sample_rate": 384000,
        "max_frame_s": 10,
        "max_setup_changes": 8,
        "target_sample_rate": 12345,
        "allowed_aac_object_types": 0b11110,
        "max_duration_s": 12.5,
        "max_decode_bytes": 1 << 20,
        "formats": ",".join(AUDITED_AUDIO_FORMATS).encode(),
        "codecs": ",".join(AUDITED_AUDIO_CODECS).encode(),
    }
    for name, code, off in structs["dec_policy"][0]:
        (value,) = struct.unpack_from("<" + code, packed, off)
        if code.endswith("s"):
            value = value.rstrip(b"\0")
        assert value == expected[name], name


@pytest.mark.parametrize(
    "kwargs",
    [
        {"max_memory_bytes": (3 << 30) + 1},
        {"max_memory_bytes": 0},
        {"max_memory_bytes": float(1 << 30)},
        {"max_memory_bytes": True},
        {"max_time_s": 0},
        {"max_time_s": float("inf")},
        {"max_time_s": 86_401},
        {"max_time_s": float("nan")},
        {"max_time_s": True},
        {"max_duration_s": float("nan")},
        {"max_duration_s": -1},
        {"max_duration_s": "600"},
        {"max_decode_bytes": 1.5},
        {"max_decode_bytes": False},
    ],
)
def test_invalid_limits_are_rejected(kwargs):
    with pytest.raises(ValueError):
        Limits(**kwargs)


def test_limits_accept_their_upper_bounds():
    Limits(max_time_s=86_400, max_memory_bytes=3 << 30)


def test_concurrent_decodes_match_sequential(decoder):
    inputs = [(_wav(_noise(48000, 2, seed), 48000), 16000) for seed in range(8)]
    expected = [decoder.decode(data, sr)[0] for data, sr in inputs]
    with ThreadPoolExecutor(4) as pool:
        results = list(pool.map(lambda args: decoder.decode(*args)[0], inputs * 4))
    for i, samples in enumerate(results):
        np.testing.assert_array_equal(samples, expected[i % len(inputs)])


def test_ticker_sleeps_while_idle(module_dir, use_dir, monkeypatch):
    ticks = []
    increment = wasmtime.Engine.increment_epoch
    monkeypatch.setattr(
        wasmtime.Engine,
        "increment_epoch",
        lambda self: (ticks.append(time.monotonic()), increment(self)),
    )
    use_dir(module_dir)
    decoder = Decoder(aot="require")
    decoder.decode(_wav(_noise(8000), 8000), None)
    time.sleep(3 * _decoder._TICK_S)
    idle = len(ticks)
    time.sleep(5 * _decoder._TICK_S)
    assert len(ticks) == idle


# A minimal guest: bump allocator, except that the `bad_alloc_call`-th call returns
# `bad_alloc`; from data segments the result template at 0, the segment table at
# 192 and samples at 256. `decode` copies the template and runs `body`.
_STUB = """
(module
  {imports}
  (memory (export "memory") {pages})
  (global $next (mut i32) (i32.const 4096))
  (global $calls (mut i32) (i32.const 0))
  (func (export "_initialize"))
  (func (export "alloc") (param $n i32) (result i32)
    (global.set $calls (i32.add (global.get $calls) (i32.const 1)))
    (if (i32.eq (global.get $calls) (i32.const {bad_alloc_call}))
      (then (return (i32.const {bad_alloc}))))
    (global.get $next)
    (global.set $next (i32.add (global.get $next)
                               (i32.and (i32.add (local.get $n) (i32.const 7))
                                        (i32.const -8)))))
  (func (export "check_policy") (param i32 i32) (result i32)
    {check_body}
    (i32.const {check}))
  (func $recurse (call $recurse))
  (func (export "decode") (param i32 i32 i32 i32 i32)
    (memory.copy (local.get 4) (i32.const 0) (i32.const {result_size}))
    {body})
  (data (i32.const 0) "{result}")
  (data (i32.const 192) "{segments}")
  (data (i32.const 256) "{samples}"))
"""
# Grows memory by 64 MiB and writes all of it.
_FILL_64_MIB = """
    (drop (memory.grow (i32.const 1024)))
    (memory.fill (i32.const 131072) (i32.const 1) (i32.const 67108864))
"""


def _bytes_wat(data: bytes) -> str:
    return "".join(f"\\{b:02x}" for b in data)


def _stub_wasm(
    *,
    status=0,
    rate=8000,
    count=None,
    segments=((256, 2), (264, 2)),
    segments_off=192,
    segments_count=None,
    aac_count=0,
    aac=(0, 0),
    value=0,
    decoder=b"",
    samples=(0.0, 0.25, -0.5, 1.0),
    body="",
    imports="",
    check=0,
    check_body="",
    bad_alloc_call=0,
    bad_alloc=0,
    pages=2,
) -> bytes:
    result = _decoder._RESULT.pack(
        status,
        rate,
        sum(n for _, n in segments) if count is None else count,
        segments_off,
        len(segments) if segments_count is None else segments_count,
        aac_count,
        value,
        *aac,
        b"wav",
        decoder,
    )
    return wasmtime.wat2wasm(
        _STUB.format(
            imports=imports,
            check=check,
            check_body=check_body,
            bad_alloc_call=bad_alloc_call,
            bad_alloc=bad_alloc,
            pages=pages,
            body=body,
            result_size=_decoder._RESULT.size,
            result=_bytes_wat(result),
            segments=_bytes_wat(b"".join(_decoder._SEGMENT.pack(*s) for s in segments)),
            samples=_bytes_wat(struct.pack(f"<{len(samples)}f", *samples)),
        )
    )


def _stub_decoder(
    tmp_path: Path,
    use_dir,
    *,
    policy=Policy(),  # noqa: B008
    limits=Limits(),  # noqa: B008
    **fields,
) -> Decoder:
    (tmp_path / _decoder.WASM_FILE).write_bytes(_stub_wasm(**fields))
    use_dir(tmp_path)
    return Decoder(policy, limits, aot="off")


def test_stub_result_is_copied_out(tmp_path, use_dir):
    samples, rate = _stub_decoder(tmp_path, use_dir).decode(b"x", None)
    assert rate == 8000
    np.testing.assert_array_equal(samples, [0.0, 0.25, -0.5, 1.0])


@pytest.mark.parametrize(
    ("fields", "reason", "message"),
    [
        (
            {"status": 2, "value": 2},
            "audio_stream_count",
            "Expected exactly one audio stream, found 2.",
        ),
        ({"status": 3}, "video_stream", "Video streams are not supported."),
        (
            {"status": 4, "decoder": b"pcm_s16be"},
            "codec",
            "Audio codec 'pcm_s16be' is not supported.",
        ),
        ({"status": 4}, "codec", "Audio codec 'None' is not supported."),
        (
            {"status": 5, "aac": (5, 42), "aac_count": 2},
            "aac_object_type",
            "AAC object type 5/42 is not supported.",
        ),
        (
            {"status": 5, "aac": (5, 0), "aac_count": 2},
            "aac_object_type",
            "AAC object type 5/0 is not supported.",
        ),
        (
            {"status": 5, "aac_count": 1},
            "aac_object_type",
            "AAC object type 0 is not supported.",
        ),
        (
            {"status": 5, "aac": (7, 7)},
            "aac_object_type",
            "AAC object type unknown is not supported.",
        ),
        (
            {"status": 6},
            "aac_config_change",
            "AAC codec configuration changes are not supported.",
        ),
        ({"status": 9}, "frame_too_long", "Audio frame is longer than 10s."),
        (
            {"status": 10},
            "setup_changes",
            "Audio changes its sample rate or channel layout too often.",
        ),
        (
            {"status": 11},
            "too_long",
            "Audio exceeds maximum allowed duration of 600s.",
        ),
        ({"status": 12}, "too_large", "Audio decode exceeded 256 MiB."),
    ],
)
def test_guest_status_maps_to_rejection_message(
    tmp_path, use_dir, fields, reason, message
):
    with pytest.raises(AudioRejected) as e:
        _stub_decoder(tmp_path, use_dir, **fields).decode(b"x", None)
    assert (e.value.reason, str(e.value)) == (reason, message)


def test_unprintable_codec_name_is_rejected_without_it(tmp_path, use_dir, caplog):
    """The name is guest-controlled: never a server error, never echoed or logged."""
    decoder = _stub_decoder(tmp_path, use_dir, status=4, decoder=b"upload'\xff")
    with caplog.at_level(logging.DEBUG), pytest.raises(AudioRejected) as e:
        decoder.decode(b"x", None)
    assert (e.value.reason, str(e.value)) == ("codec", "Audio codec is not supported.")
    assert "upload" not in caplog.text


@pytest.mark.parametrize(
    ("fields", "sr", "limits"),
    [
        ({"segments": [(0xFFFF0000, 4)]}, None, None),
        ({"segments": [(0, 4)]}, None, None),
        ({"segments": [(258, 4)]}, None, None),
        ({"segments": [(256, 0), (256, 4)]}, None, None),
        ({"count": 5}, None, None),
        ({"count": 0}, None, None),
        ({"count": 0x7FFFFFFF}, None, Limits(None, None)),
        ({"segments_count": 0}, None, None),
        ({"segments_count": 0x7FFFFFFF, "count": 0x7FFFFFFF}, None, Limits(None, None)),
        ({"segments_off": 0xFFFFFF00}, None, None),
        ({"rate": 0}, None, None),
        ({"rate": 8000}, 16000, None),
        ({"status": 15}, None, None),
        ({"status": -1}, None, None),
        ({"status": 5, "aac_count": 3}, None, None),
        ({"status": 11}, None, Limits(max_duration_s=None)),
        ({"status": 12}, None, Limits(max_decode_bytes=None)),
        ({"status": 2, "value": 1}, None, None),
        ({"status": 7, "value": 9000}, None, None),
        ({"status": 7, "value": -1}, None, None),
        ({"status": 8, "value": 384000}, None, None),
        ({"status": 5, "aac": (5, 2), "aac_count": 2}, None, None),
        ({"status": 5, "aac": (2, 0), "aac_count": 1}, None, None),
    ],
)
def test_bad_guest_result_is_sandbox_error(tmp_path, use_dir, fields, sr, limits):
    with pytest.raises(SandboxError):
        _stub_decoder(tmp_path, use_dir, **fields).decode(b"x", sr, limits=limits)


@pytest.mark.parametrize(
    ("call", "offset"),
    [
        (2, 0xFFFFFFF0),
        (2, 2 * 65536),
        (2, 2 * 65536 - 2),
        (3, 2 * 65536 - 8),
    ],
)
def test_bad_alloc_offset_is_sandbox_error(tmp_path, use_dir, call, offset):
    """The host must not copy the input or result buffer outside guest memory."""
    decoder = _stub_decoder(tmp_path, use_dir, bad_alloc_call=call, bad_alloc=offset)
    with pytest.raises(SandboxError, match="out of bounds"):
        decoder.decode(b"xxxx", None)


def test_bad_alloc_offset_at_startup_fails_startup(tmp_path, use_dir):
    with pytest.raises(RuntimeError, match="out of bounds"):
        _stub_decoder(tmp_path, use_dir, bad_alloc_call=1, bad_alloc=0xFFFFFFF0)


def test_offsets_above_2_gib_are_usable(tmp_path, use_dir):
    """wasmtime-py returns i32 values signed; the host reads them unsigned."""
    decoder = _stub_decoder(
        tmp_path,
        use_dir,
        limits=Limits(max_memory_bytes=3 << 30),
        pages=(2 << 30) // 65536 + 1,
        bad_alloc_call=2,
        bad_alloc=1 << 31,
        imports='(import "wasi_snapshot_preview1" "clock_time_get" '
        "(func $clock (param i32 i64 i32) (result i32)))",
        body="(drop (call $clock (i32.const 0) (i64.const 0) (i32.const 0x80000008)))",
    )
    assert decoder.decode(b"xxxx", None)[1] == 8000


def test_segment_count_above_sample_count_is_rejected_before_reading(tmp_path, use_dir):
    decoder = _stub_decoder(tmp_path, use_dir, count=4, segments_count=5)
    with pytest.raises(SandboxError, match="5 segments for 4 samples"):
        decoder.decode(b"x", None)


def test_overlapping_segments_beyond_memory_size_are_rejected(tmp_path, use_dir):
    """The host copy must stay bounded by guest memory without a byte limit."""
    whole = (256, (2 * 65536 - 256) // 4)
    decoder = _stub_decoder(tmp_path, use_dir, segments=[whole, whole])
    with pytest.raises(SandboxError):
        decoder.decode(b"x", None, limits=Limits(None, None))


@pytest.mark.parametrize(
    ("fields", "error"),
    [
        ({"body": _FILL_64_MIB + "(unreachable)"}, SandboxError),
        ({"body": _FILL_64_MIB + "(loop $l (br $l))"}, AudioRejected),
        (
            {"body": _FILL_64_MIB + "(i32.store (local.get 4) (i32.const 14))"},
            AudioRejected,
        ),
        (
            {
                "body": _FILL_64_MIB.replace("(i32.const 1)", "(i32.const 255)"),
                "rate": 48000,
                "segments": [(131072, 1 << 24)],
            },
            AudioRejected,
        ),
    ],
    ids=["trap", "timeout", "rejection", "non_finite"],
)
def test_memory_is_freed_while_errors_are_kept(tmp_path, use_dir, fields, error):
    """Errors keep the decode frames alive through their tracebacks.

    Guest memory is freed by closing the Store, the host copy of rejected
    samples by not keeping it in the raising frame.
    """
    decoder = _stub_decoder(tmp_path, use_dir, **fields)
    # Only the looping guest should hit the time limit, also on a loaded machine.
    limits = Limits(max_time_s=0.1 if "loop" in fields["body"] else 60)
    page = os.sysconf("SC_PAGE_SIZE")

    def rss() -> int:
        return int(Path("/proc/self/statm").read_text().split()[1]) * page

    errors = []
    gc.disable()
    try:
        start = rss()
        for _ in range(6):
            try:
                decoder.decode(b"x", None, limits=limits)
            except error as e:
                errors.append(e)
        grown = rss() - start
    finally:
        gc.enable()
    assert len(errors) == 6
    assert grown < 64 << 20


@pytest.mark.parametrize("max_time_s", [0.25, 0.5])
def test_time_limit_stops_guest(tmp_path, use_dir, max_time_s):
    decoder = _stub_decoder(tmp_path, use_dir, body="(loop $l (br $l))")
    start = time.monotonic()
    with pytest.raises(AudioRejected, match="time limit"):
        decoder.decode(b"x", None, limits=Limits(max_time_s=max_time_s))
    elapsed = time.monotonic() - start
    assert max_time_s <= elapsed <= max_time_s + _TIME_SLACK_S


def test_time_limit_with_concurrent_guests(tmp_path, use_dir):
    decoder = _stub_decoder(tmp_path, use_dir, body="(loop $l (br $l))")

    def run(max_time_s: float) -> float:
        start = time.monotonic()
        with pytest.raises(AudioRejected, match="time limit"):
            decoder.decode(b"x", None, limits=Limits(max_time_s=max_time_s))
        return time.monotonic() - start

    limits = [0.2, 0.4, 0.6, 0.8]
    with ThreadPoolExecutor(4) as pool:
        elapsed = list(pool.map(run, limits))
    for limit, took in zip(limits, elapsed):
        assert limit <= took <= limit + _TIME_SLACK_S


def test_wasm_stack_overflow_is_sandbox_error(tmp_path, use_dir):
    decoder = _stub_decoder(tmp_path, use_dir, body="(call $recurse)")
    with pytest.raises(SandboxError, match="trapped"):
        decoder.decode(b"x", None)


def test_foreign_host_exception_is_a_sandbox_error(tmp_path, use_dir, monkeypatch):
    """wasmtime-py may raise another guest's host exception in place of a trap."""

    class Foreign(ValueError):
        pass

    decoder = _stub_decoder(tmp_path, use_dir, body="(unreachable)")
    monkeypatch.setattr(wasmtime._func, "LAST_EXCEPTION", Foreign("secret"))
    with pytest.raises(SandboxError, match="cause was lost") as e:
        decoder.decode(b"x", None)
    assert e.value.__cause__ is None


def test_host_fault_in_guest_call_is_not_a_sandbox_error(
    tmp_path, use_dir, monkeypatch
):
    class Fault(Exception):
        pass

    def fault(*args):
        raise Fault

    decoder = _stub_decoder(tmp_path, use_dir)
    monkeypatch.setattr(wasmtime.Func, "__call__", fault)
    with pytest.raises(Fault):
        decoder.decode(b"x", None)


_PROC_EXIT = '(import "wasi_snapshot_preview1" "proc_exit" (func $exit (param i32)))'


def test_unexpected_wasi_call_is_sandbox_error(tmp_path, use_dir):
    decoder = _stub_decoder(
        tmp_path, use_dir, imports=_PROC_EXIT, body="(call $exit (i32.const 0))"
    )
    with pytest.raises(SandboxError, match="proc_exit"):
        decoder.decode(b"x", None)


def test_wasi_violation_is_reported_for_its_own_guest(tmp_path, use_dir):
    """wasmtime-py may deliver one guest's host exception to another thread."""
    (tmp_path / "exit").mkdir()
    (tmp_path / "trap").mkdir()
    exits = _stub_decoder(
        tmp_path / "exit",
        use_dir,
        imports=_PROC_EXIT,
        body="(call $exit (i32.const 0))",
    )
    traps = _stub_decoder(tmp_path / "trap", use_dir, body="(unreachable)")

    def run(decoder: Decoder) -> list[str]:
        messages = []
        for _ in range(500):
            with pytest.raises(SandboxError) as e:
                decoder.decode(b"x", None)
            messages.append(str(e.value))
        return messages

    with ThreadPoolExecutor(2) as pool:
        exit_messages, trap_messages = pool.map(run, [exits, traps])
    assert all("proc_exit" in m for m in exit_messages)
    assert not any("proc_exit" in m for m in trap_messages)


@pytest.mark.parametrize("pointer", [-8, 0, 2 * 65536 - 4])
def test_wasi_out_pointer_out_of_bounds_is_sandbox_error(tmp_path, use_dir, pointer):
    decoder = _stub_decoder(
        tmp_path,
        use_dir,
        imports='(import "wasi_snapshot_preview1" "clock_time_get" '
        "(func $clock (param i32 i64 i32) (result i32)))",
        body=f"(drop (call $clock (i32.const 0) (i64.const 0) (i32.const {pointer})))",
    )
    with pytest.raises(SandboxError, match="out-of-bounds"):
        decoder.decode(b"x", None)


@pytest.mark.parametrize(
    "imports",
    [
        (
            '(import "wasi_snapshot_preview1" "sock_accept" '
            "(func (param i32 i32 i32) (result i32)))"
        ),
        '(import "wasi_snapshot_preview1" "fd_close" (func (param i64) (result i32)))',
        '(import "env" "f" (func))',
    ],
)
def test_import_outside_fixed_list_fails_startup(tmp_path, use_dir, imports):
    with pytest.raises(RuntimeError, match="Cannot run the audio decoder"):
        _stub_decoder(tmp_path, use_dir, imports=imports)


_INIT_EXPORTS = '(memory (export "memory") 1) (func (export "_initialize"))'
_ALLOC_CHECK_EXPORTS = (
    '(func (export "alloc") (param i32) (result i32) (i32.const 0)) '
    '(func (export "check_policy") (param i32 i32) (result i32) (i32.const 0))'
)


@pytest.mark.parametrize(
    ("exports", "match"),
    [
        ('(func (export "_initialize"))', "exports no memory"),
        (_INIT_EXPORTS, "alloc is missing"),
        (
            (
                f"{_INIT_EXPORTS} {_ALLOC_CHECK_EXPORTS} "
                '(func (export "decode") (param i32 i32 i32 i32 i32) (result i32) '
                "(i32.const 0))"
            ),
            "decode is missing or mistyped",
        ),
    ],
    ids=["memory", "missing", "mistyped"],
)
def test_missing_or_mistyped_export_fails_startup(tmp_path, use_dir, exports, match):
    wasm = wasmtime.wat2wasm(f"(module {exports})")
    (tmp_path / _decoder.WASM_FILE).write_bytes(wasm)
    use_dir(tmp_path)
    with pytest.raises(RuntimeError, match=f"Cannot run the audio decoder.*{match}"):
        Decoder(aot="off")


def test_missing_module_fails_startup(tmp_path, use_dir):
    use_dir(tmp_path)
    for aot in ("auto", "off"):
        with pytest.raises(RuntimeError, match="Cannot compile"):
            Decoder(aot=aot)


def test_time_limit_at_startup_fails_startup(tmp_path, use_dir):
    with pytest.raises(RuntimeError, match="Cannot run the audio decoder.*time limit"):
        _stub_decoder(
            tmp_path,
            use_dir,
            check_body="(loop $l (br $l))",
            limits=Limits(max_time_s=0.1),
        )


def test_policy_name_missing_from_build_fails_startup(tmp_path, use_dir):
    with pytest.raises(RuntimeError, match="lacks the demuxer or decoder 'aac'"):
        _stub_decoder(
            tmp_path,
            use_dir,
            check=3,
            policy=Policy(formats=("wav", "flac"), codecs=("aac",)),
        )


def test_aot_require_fails_without_compiled_module(module_dir, use_dir, tmp_path):
    shutil.copyfile(module_dir / _decoder.WASM_FILE, tmp_path / _decoder.WASM_FILE)
    use_dir(tmp_path)
    with pytest.raises(RuntimeError, match="Cannot load"):
        Decoder(aot="require")


def test_aot_require_rejects_module_compiled_without_epochs(
    module_dir, use_dir, tmp_path
):
    engine = wasmtime.Engine(wasmtime.Config())
    module = wasmtime.Module.from_file(engine, str(module_dir / _decoder.WASM_FILE))
    (tmp_path / _decoder.AOT_FILE).write_bytes(module.serialize())
    use_dir(tmp_path)
    with pytest.raises(RuntimeError, match="Cannot load"):
        Decoder(aot="require")


def test_aot_auto_falls_back_to_compiling(module_dir, use_dir, tmp_path, caplog):
    shutil.copyfile(module_dir / _decoder.WASM_FILE, tmp_path / _decoder.WASM_FILE)
    (tmp_path / _decoder.AOT_FILE).write_bytes(b"not a module")
    use_dir(tmp_path)
    with caplog.at_level(logging.WARNING):
        decoder = Decoder(aot="auto")
    assert "compiling" in caplog.text
    assert decoder.decode(_wav(_noise(100), 8000), None)[1] == 8000


def test_aot_off_ignores_compiled_module(module_dir, use_dir, tmp_path):
    shutil.copyfile(module_dir / _decoder.WASM_FILE, tmp_path / _decoder.WASM_FILE)
    (tmp_path / _decoder.AOT_FILE).write_bytes(b"not a module")
    use_dir(tmp_path)
    assert Decoder(aot="off").decode(_wav(_noise(100), 8000), None)[1] == 8000


def test_ticker_thread_exits_with_decoder(module_dir, use_dir):
    use_dir(module_dir)
    before = set(threading.enumerate())
    decoder = Decoder(aot="require")
    (ticker,) = set(threading.enumerate()) - before
    del decoder
    ticker.join(timeout=1)
    assert not ticker.is_alive()


_FORK_WITH_TICKER_LOCK_HELD = """
import os, signal, sys, threading
from pathlib import Path
from privatemode_audio_decoder import Decoder, _decoder
_decoder._MODULE_DIR = Path(sys.argv[1])
decoder = Decoder(aot="require")
held, release = threading.Event(), threading.Event()
def hold():
    with decoder._ticker._cond:
        held.set()
        release.wait()
threading.Thread(target=hold).start()
held.wait()
if os.fork() == 0:
    signal.alarm(10)
    sys.exit(0)
release.set()
sys.exit(os.waitstatus_to_exitcode(os.wait()[1]))
"""


def test_forked_child_exits_while_ticker_lock_is_held(module_dir):
    """A fork may copy the ticker's lock held by another thread; the child
    still exits normally, which runs atexit."""
    subprocess.run(
        [
            sys.executable,
            "-W",
            "ignore::DeprecationWarning",
            "-c",
            _FORK_WITH_TICKER_LOCK_HELD,
            module_dir,
        ],
        check=True,
        timeout=60,
        env={**os.environ, "PYTHONPATH": os.pathsep.join(sys.path)},
    )
