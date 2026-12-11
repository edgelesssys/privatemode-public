"""Tests for the Wasm image decoder host.

The real guest comes from PRIVATEMODE_IMAGE_DECODER_WASM (a built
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
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import numpy as np
import pytest
from PIL import Image, ImageOps

wasmtime = pytest.importorskip(
    "wasmtime", reason="wasmtime is not installed; the image decoder needs it"
)

import privatemode_image_decoder  # noqa: E402
from privatemode_image_decoder import (  # noqa: E402
    CEILING_FORMATS,
    SUPPORTED_FORMATS,
    Decoder,
    ImageRejected,
    Limits,
    SandboxError,
    _decoder,
    _policy,
)

_WASM_ENV = "PRIVATEMODE_IMAGE_DECODER_WASM"
# Latest a time limit may fire: one tick late by design, plus scheduling slack.
_TIME_SLACK_S = _decoder._TICK_S + 0.4
_ABI = Path(__file__).parent / "guest" / "src" / "abi.rs"


def _built_wasm() -> Path | None:
    """The env var, else the imported package, else the installed wheel.

    The source package beside this file shadows an installed wheel on
    `sys.path`, so the wheel's module files are looked up by distribution.
    """
    if os.environ.get(_WASM_ENV):
        return Path(os.environ[_WASM_ENV])
    wasm = Path(privatemode_image_decoder.__file__).parent / _decoder.WASM_FILE
    if wasm.exists():
        return wasm
    try:
        dist = importlib.metadata.distribution("privatemode-image-decoder")
    except importlib.metadata.PackageNotFoundError:
        return None
    wasm = Path(dist.locate_file(f"privatemode_image_decoder/{_decoder.WASM_FILE}"))
    return wasm if wasm.exists() else None


@pytest.fixture(scope="session")
def module_dir(tmp_path_factory) -> Path:
    """A directory with the real guest and its precompiled module."""
    wasm = _built_wasm()
    if wasm is None:
        pytest.skip(
            "No built decode.wasm: install the privatemode-image-decoder wheel "
            f"(nix build .#vllm.imageDecoderWheel) or set {_WASM_ENV} to a built "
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
        [sys.executable, "-m", "privatemode_image_decoder.compile", wasm, cwasm],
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
    """The real guest with every ceiling format allowed, loaded from the `.cwasm`."""
    with pytest.MonkeyPatch.context() as mp:
        mp.setattr(_decoder, "_MODULE_DIR", module_dir)
        return Decoder(CEILING_FORMATS, aot="require")


@pytest.fixture
def make_decoder(module_dir, use_dir):
    """Real-guest decoders with other formats or limits."""
    use_dir(module_dir)
    return lambda **kwargs: Decoder(aot="require", **kwargs)


def _noise(width: int, height: int, mode: str, seed: int = 0) -> Image.Image:
    rng = np.random.default_rng(seed)
    bands = len(Image.new(mode, (1, 1)).getbands())
    pixels = rng.integers(0, 256, (height, width, bands), np.uint8)
    return Image.fromarray(pixels.squeeze(2) if bands == 1 else pixels, mode)


def _gradient(width: int, height: int) -> Image.Image:
    x, y = np.meshgrid(np.arange(width), np.arange(height))
    pixels = np.stack([x * 255 // width, y * 255 // height, (x + y) % 256], 2)
    return Image.fromarray(pixels.astype(np.uint8), "RGB")


def _encode(image: Image.Image, fmt: str, **kwargs) -> bytes:
    buf = io.BytesIO()
    image.save(buf, fmt, **kwargs)
    return buf.getvalue()


def _pixels(image: Image.Image) -> np.ndarray:
    return np.asarray(image).astype(np.int16)


def _sample(fmt: str) -> bytes:
    """A 37x23 colour image without transparency in `fmt`, written by Pillow."""
    if fmt == "JPEG":
        return _encode(_gradient(37, 23), fmt, quality=95)
    if fmt == "GIF":
        return _encode(_noise(37, 23, "L").convert("P"), fmt)
    if fmt == "WEBP":
        return _encode(_noise(37, 23, "RGB"), fmt, lossless=True)
    return _encode(_noise(37, 23, "RGB"), fmt)


# Largest difference per channel from Pillow's decode; 0 if not listed.
_TOLERANCE = {"JPEG": 6}


@pytest.mark.parametrize("fmt", CEILING_FORMATS)
def test_each_ceiling_format_decodes_like_pillow(decoder, fmt):
    """The guest has every ceiling format compiled in."""
    data = _sample(fmt)
    image = decoder.decode(data)
    expected = Image.open(io.BytesIO(data)).convert("RGB")
    assert (image.mode, image.size, image.info) == ("RGB", (37, 23), {})
    diff = np.abs(_pixels(image) - _pixels(expected))
    tolerance = _TOLERANCE.get(fmt, 0)
    assert diff.max() <= tolerance
    assert diff.mean() <= tolerance / 10


@pytest.mark.parametrize(
    "fmt", [f for f in _policy.FORMAT_IDS if f not in CEILING_FORMATS]
)
def test_no_format_outside_the_ceiling_is_compiled_in(make_decoder, fmt):
    """With its bit set anyway, the guest does not decode the format.

    image-rs detects TIFF, BMP, AVIF and PPM by itself, so with the bit
    cleared they are not allowed; the other formats are never detected.
    """
    decoder = make_decoder()
    decoder._allowed = (1 << len(_policy.FORMAT_IDS)) - 1
    with pytest.raises(ImageRejected) as e:
        decoder.decode(_sample(fmt))
    assert e.value.reason == "unsupported"
    decoder._allowed &= ~(1 << (_policy.FORMAT_IDS[fmt] - 1))
    detected = fmt in ("TIFF", "BMP", "AVIF", "PPM")
    with pytest.raises(ImageRejected) as e:
        decoder.decode(_sample(fmt))
    assert e.value.reason == ("format_not_allowed" if detected else "unsupported")
    if detected:
        assert str(e.value).startswith(f"Image format {fmt} is not allowed.")


def test_default_formats_are_the_supported_ones(make_decoder):
    with pytest.raises(ImageRejected) as e:
        make_decoder().decode(_sample("BMP"))
    assert e.value.reason == "format_not_allowed"
    assert str(e.value) == (
        "Image format BMP is not allowed. "
        f"Allowed formats: {', '.join(SUPPORTED_FORMATS)}."
    )


@pytest.mark.parametrize(
    ("source", "mode"),
    [("L", "L"), ("RGB", "RGB"), ("RGBA", "RGBA"), ("LA", "RGBA"), ("P", "RGB")],
)
def test_layout_follows_the_file(decoder, source, mode):
    original = _noise(5, 3, "RGB" if source == "P" else source)
    if source == "P":
        original = original.convert("P")
    image = decoder.decode(_encode(original, "PNG"))
    assert image.mode == mode
    np.testing.assert_array_equal(np.asarray(image), np.asarray(original.convert(mode)))


def test_grey_jpeg_decodes_to_l(decoder):
    data = _encode(_gradient(37, 23).convert("L"), "JPEG", quality=95)
    image = decoder.decode(data)
    assert (image.mode, image.size) == ("L", (37, 23))
    expected = Image.open(io.BytesIO(data))
    assert np.abs(_pixels(image) - _pixels(expected)).max() <= _TOLERANCE["JPEG"]


def test_exif_orientation_is_applied(decoder):
    exif = Image.Exif()
    exif[0x0112] = 6
    data = _encode(_noise(5, 3, "RGB"), "PNG", exif=exif)
    image = decoder.decode(data)
    expected = ImageOps.exif_transpose(Image.open(io.BytesIO(data)))
    assert image.size == (3, 5)
    np.testing.assert_array_equal(np.asarray(image), np.asarray(expected))


# zune-jpeg does not implement lossless JPEG (SOF3): SOF3, DHT and SOS headers.
_LOSSLESS_JPEG = bytes.fromhex(
    "ffd8ffc3000b080180020001011100ffc4001c000002030101010100000000000000000001"
    "0200030405060708ffda000801010007000068ffd9"
)


@pytest.mark.parametrize(
    ("data", "kwargs", "reason", "message"),
    [
        (
            _encode(_noise(4, 4, "RGB"), "PNG"),
            {"formats": ("JPEG", "GIF")},
            "format_not_allowed",
            "Image format PNG is not allowed. Allowed formats: JPEG, GIF.",
        ),
        (
            b"not an image" * 10,
            {"formats": ("PNG",)},
            "unsupported",
            "Image format or variant is not supported. Allowed formats: PNG.",
        ),
        (b"", {}, "unsupported", None),
        (_LOSSLESS_JPEG, {}, "unsupported", None),
        (
            _LOSSLESS_JPEG,
            {"formats": ("PNG",)},
            "format_not_allowed",
            "Image format JPEG is not allowed. Allowed formats: PNG.",
        ),
        (
            _encode(_noise(30, 20, "RGB"), "PNG")[:200],
            {},
            "invalid_data",
            "Image data is invalid or truncated.",
        ),
        (
            _encode(_noise(30, 20, "RGB"), "PNG"),
            {"limits": Limits(max_pixels=599)},
            "pixel_limit",
            (
                "Image exceeds the limit of 599 pixels or of 1048576 pixels in "
                "width or height."
            ),
        ),
        (
            # 16 MB of pixels, more than the allocation budget.
            _encode(Image.new("RGBA", (2000, 2000), (1, 2, 3, 4)), "PNG"),
            {"limits": Limits(max_memory_bytes=8 << 20)},
            "out_of_memory",
            "Image decoding exceeded the memory limit.",
        ),
    ],
)
def test_decode_rejects(make_decoder, data, kwargs, reason, message):
    decoder = make_decoder(**kwargs)
    with pytest.raises(ImageRejected) as e:
        decoder.decode(data)
    assert e.value.reason == reason
    if message is not None:
        assert str(e.value) == message


@pytest.mark.parametrize(
    ("max_memory_bytes", "size"),
    [
        # Input plus the module's margin exhaust guest memory.
        (5 << 20, 3 << 19),
        # The guest's `decode` takes at most 2^31 - 1 bytes.
        (3 << 30, 1 << 31),
    ],
)
def test_input_too_large_for_the_guest_is_rejected_unseen(
    make_decoder, max_memory_bytes, size
):
    decoder = make_decoder(limits=Limits(max_memory_bytes=max_memory_bytes))
    with pytest.raises(ImageRejected) as e:
        decoder.decode(bytes(size))
    assert e.value.reason == "out_of_memory"


def test_limits_override_applies_to_one_call_only(decoder):
    data = _encode(_noise(30, 20, "RGB"), "PNG")
    with pytest.raises(ImageRejected, match="limit of 599 pixels") as e:
        decoder.decode(data, limits=Limits(max_pixels=599))
    assert e.value.reason == "pixel_limit"
    with pytest.raises(ImageRejected, match="memory limit"):
        decoder.decode(bytes(3 << 19), limits=Limits(max_memory_bytes=5 << 20))
    assert decoder.decode(data).size == (30, 20)
    assert decoder.limits == Limits()


def _truncated_jpeg(width: int, height: int) -> bytes:
    """A JPEG declaring `width`x`height`; the guest decodes the rest as grey."""
    data = bytearray(_encode(Image.new("RGB", (16, 16)), "JPEG"))
    sof = data.index(b"\xff\xc0")
    data[sof + 5 : sof + 9] = struct.pack(">HH", height, width)
    return bytes(data)


def test_time_limit_stops_real_decode(make_decoder):
    """The epoch checks compiled into the packaged guest stop a long decode."""
    # 169 MP: about 3 s of decoding, 15 times the latest the limit fires. Timing
    # bounds are left to the stub tests, so a loaded builder does not fail this.
    decoder = make_decoder(limits=Limits(max_time_s=0.05))
    with pytest.raises(ImageRejected) as e:
        decoder.decode(_truncated_jpeg(13000, 13000))
    assert e.value.reason == "time_limit"
    assert str(e.value) == "Image decoding exceeded the time limit of 0.05s."


def test_concurrent_decodes_match_sequential(decoder):
    inputs = [_encode(_noise(300, 200, "RGB", seed), "PNG") for seed in range(8)]
    expected = [decoder.decode(data).tobytes() for data in inputs]
    with ThreadPoolExecutor(4) as pool:
        results = list(pool.map(lambda d: decoder.decode(d).tobytes(), inputs * 4))
    for i, pixels in enumerate(results):
        assert pixels == expected[i % len(inputs)]


def test_ticker_sleeps_while_idle(make_decoder, monkeypatch):
    ticks = []
    increment = wasmtime.Engine.increment_epoch
    monkeypatch.setattr(
        wasmtime.Engine,
        "increment_epoch",
        lambda self: (ticks.append(time.monotonic()), increment(self)),
    )
    decoder = make_decoder()
    decoder.decode(_encode(_noise(4, 4, "RGB"), "PNG"))
    time.sleep(3 * _decoder._TICK_S)
    idle = len(ticks)
    time.sleep(5 * _decoder._TICK_S)
    assert len(ticks) == idle


@pytest.mark.parametrize(
    ("height", "reason"),
    [(_policy._MAX_SIDE, "invalid_data"), (_policy._MAX_SIDE + 1, "pixel_limit")],
)
def test_guest_bounds_each_side_before_decoding(decoder, height, reason):
    """A PNG cut after its header is rejected for its size, not its data."""
    data = _encode(Image.new("L", (1, height)), "PNG")[:64]
    with pytest.raises(ImageRejected) as e:
        decoder.decode(data)
    assert e.value.reason == reason


# Deprecated formats, best effort; removed with them.
_DEPRECATED = _policy.DEPRECATED_FORMATS
_needs_deprecated = pytest.mark.skipif(
    not _DEPRECATED, reason="The guest is built without the deprecated formats."
)


@_needs_deprecated
@pytest.mark.parametrize(
    ("fmt", "mode"),
    [
        ("TIFF", "L"),
        ("TIFF", "RGBA"),
        ("JPEG2000", "L"),
        ("JPEG2000", "RGBA"),
        ("AVIF", "L"),
        ("AVIF", "RGBA"),
        ("PPM", "L"),
        ("TGA", "RGBA"),
    ],
)
def test_deprecated_layout_follows_the_file(decoder, fmt, mode):
    data = _encode(_noise(37, 23, mode), fmt)
    image = decoder.decode(data)
    assert (image.mode, image.size) == (mode, (37, 23))
    expected = Image.open(io.BytesIO(data)).convert(mode)
    np.testing.assert_array_equal(np.asarray(image), np.asarray(expected))


@_needs_deprecated
def test_tiff_is_read_in_bands(decoder):
    """More than one raster band of the TIFF shim."""
    data = _encode(_noise(1200, 1000, "RGB"), "TIFF")
    image = decoder.decode(data)
    np.testing.assert_array_equal(
        np.asarray(image), np.asarray(Image.open(io.BytesIO(data)))
    )


def _tiff(entries: list, strip: bytes, pad: int = 0) -> bytes:
    """A little-endian TIFF of (tag, type, values) entries and one strip.

    `pad` repeats the Orientation entry, which grows the directory libtiff
    reads and frees before decoding.
    """
    entries = sorted(entries) + [(274, 3, [1])] * pad
    raws = [
        struct.pack(f"<{len(v)}{'H' if t == 3 else 'I'}", *v) for _, t, v in entries
    ]
    ext_off = 8 + 2 + 12 * len(entries) + 4
    strip_off = ext_off + sum(len(r) for r in raws if len(r) > 4)
    ifd, ext = b"", b""
    for (tag, typ, values), raw in zip(entries, raws):
        if tag == 273:
            raw = struct.pack("<I", strip_off)
        if len(raw) > 4:
            raw, ext = struct.pack("<I", ext_off + len(ext)), ext + raw
        ifd += struct.pack("<HHI", tag, typ, len(values)) + raw.ljust(4, b"\0")
    header = b"II*\x00" + struct.pack("<IH", 8, len(entries))
    return header + ifd + bytes(4) + ext + strip


def _strip_tags(width: int, spp: int, photometric: int, strip: bytes) -> list:
    """Uncompressed, 8 bits per sample, one row in one strip."""
    return [
        (256, 4, [width]),
        (257, 4, [1]),
        (258, 3, [8] * spp),
        (259, 3, [1]),
        (262, 3, [photometric]),
        (273, 4, [0]),
        (277, 3, [spp]),
        (278, 4, [1]),
        (279, 4, [len(strip)]),
        (284, 3, [1]),
    ]


def _tiff_rgb_with_alphas(n: int) -> bytes:
    """1x1 RGB with `n` unassociated alpha samples."""
    strip = bytes([200, 100, 50, 128]) + bytes(n - 1)
    tags = _strip_tags(1, 3 + n, 2, strip) + [(338, 3, [2] * n)]
    return _tiff(tags, strip)


def _tiff_palette(pad: int) -> bytes:
    """2x1 8-bit palette, (200, 100, 50) and (16, 32, 240)."""
    red, green, blue = [0] * 256, [0] * 256, [0] * 256
    red[:2], green[:2], blue[:2] = [0xC800, 0x1000], [0x6400, 0x2000], [0x3200, 0xF000]
    strip = bytes([0, 1])
    tags = _strip_tags(2, 1, 3, strip) + [(320, 3, red + green + blue)]
    return _tiff(tags, strip, pad)


@_needs_deprecated
@pytest.mark.parametrize(
    ("data", "budgets"),
    [
        # A NULL ExtraSamples array reads as associated alpha.
        (_tiff_rgb_with_alphas(1000), range(1000, 8000, 100)),
        # NULL ColorMap channels read as 0, or the palette as grey levels.
        (_tiff_palette(50), range(3000, 7200, 100)),
    ],
    ids=["extra_samples", "color_map"],
)
def test_tiff_allocation_refused_by_memory_limit_is_guest_abort(
    make_decoder, data, budgets
):
    """Every allocation libtiff's memory limit refuses traps, so a tag array
    libtiff keeps NULL is never read: a NULL read does not trap in the guest.
    The input length steers libtiff's budget across the refusals."""
    max_memory = 5 << 20
    decoder = make_decoder(
        formats=("TIFF",), limits=Limits(max_memory_bytes=max_memory)
    )
    expected = decoder.decode(data).tobytes()
    outcomes = set()
    for budget in budgets:
        size = max_memory - _policy._MODULE_MARGIN - budget
        try:
            image = decoder.decode(data + bytes(size - len(data)))
        except ImageRejected as e:
            outcomes.add(e.reason)
        else:
            assert image.tobytes() == expected, budget
            outcomes.add("decoded")
    assert outcomes == {"guest_abort", "decoded"}


@_needs_deprecated
@pytest.mark.parametrize("fmt", ["TIFF", "AVIF"])
def test_deprecated_orientation_is_applied(decoder, fmt):
    exif = Image.Exif()
    exif[0x0112] = 6
    data = _encode(_noise(5, 3, "RGB"), fmt, exif=exif)
    image = decoder.decode(data)
    expected = ImageOps.exif_transpose(Image.open(io.BytesIO(data)))
    assert image.size == (3, 5)
    np.testing.assert_array_equal(np.asarray(image), np.asarray(expected))


@_needs_deprecated
@pytest.mark.parametrize("fmt", [f for f in _DEPRECATED if f != "TGA"])
def test_deprecated_format_outside_formats_is_not_allowed(make_decoder, fmt):
    with pytest.raises(ImageRejected, match=f"^Image format {fmt} is not") as e:
        make_decoder(formats=("PNG",)).decode(_sample(fmt))
    assert e.value.reason == "format_not_allowed"


@_needs_deprecated
def test_tga_is_tried_only_when_allowed(make_decoder):
    """TGA has no signature: tried last, only when allowed, and not on input
    image-rs recognises as a format outside the guest's."""
    without_tga = make_decoder(formats=[f for f in CEILING_FORMATS if f != "TGA"])
    with_tga = make_decoder(formats=("PNG", "TGA"))
    for decoder, data in [
        (without_tga, _sample("TGA")),
        (without_tga, b"not an image" * 10),
        (with_tga, _encode(_noise(16, 16, "RGB"), "ICO")),
    ]:
        with pytest.raises(ImageRejected) as e:
            decoder.decode(data)
        assert e.value.reason == "unsupported"
    image = with_tga.decode(_sample("TGA"))
    assert (image.mode, image.size) == ("RGB", (37, 23))


@pytest.mark.parametrize(
    ("formats", "match"),
    [
        ((), "At least one"),
        (("PNG", "XCF"), r"Image formats \['XCF'\] are not in the decoder's ceiling"),
        (("png",), "not in the decoder's ceiling"),
    ],
)
def test_formats_outside_ceiling_are_rejected(formats, match):
    with pytest.raises(ValueError, match=match):
        Decoder(formats)


def test_repeated_formats_are_dropped(make_decoder):
    decoder = make_decoder(formats=("JPEG", "PNG", "JPEG"))
    with pytest.raises(ImageRejected, match="Allowed formats: JPEG, PNG.$"):
        decoder.decode(_encode(_noise(4, 4, "RGB"), "GIF"))


@pytest.mark.parametrize(
    "kwargs",
    [
        {"max_pixels": 0},
        {"max_pixels": 1 << 64},
        {"max_pixels": 1e6},
        {"max_pixels": True},
        {"max_memory_bytes": (3 << 30) + 1},
        {"max_memory_bytes": 4 << 20},
        {"max_memory_bytes": float(1 << 30)},
        {"max_time_s": 0},
        {"max_time_s": float("inf")},
        {"max_time_s": 86_401},
        {"max_time_s": float("nan")},
        {"max_time_s": True},
    ],
)
def test_invalid_limits_are_rejected(kwargs):
    with pytest.raises(ValueError):
        Limits(**kwargs)


def _rust_items(kind: str, name: str) -> list[tuple[str, str]]:
    """(name, value or type) of each field or variant of an abi.rs item."""
    text = _ABI.read_text()
    start = text.index(f"pub {kind} {name} {{\n")
    body = text[start : text.index("\n}", start)].splitlines()[1:]
    sep, prefix = (": ", "pub ") if kind == "struct" else (" = ", "")
    return [
        tuple(line.strip()[len(prefix) : -1].split(sep))
        for line in body
        if line.strip().startswith(prefix)
        and sep in line
        and line.endswith(",")
        and not line.strip().startswith("//")
    ]


def test_abi_matches_guest_source():
    if not _ABI.exists():
        pytest.skip(f"{_ABI} not found; run from the package source tree.")
    codes = {"u32": "I", "u64": "Q"}
    for name, layout in [
        ("Params", _decoder._PARAMS),
        ("DecodeResult", _decoder._RESULT),
    ]:
        fields = "<" + "".join(codes[ty] for _, ty in _rust_items("struct", name))
        assert struct.calcsize(fields) == layout.size, name
        sample = bytes(range(layout.size))
        assert struct.unpack(fields, sample) == layout.unpack(sample), name
    formats = {n.upper(): int(v) for n, v in _rust_items("enum", "Format")}
    assert formats == _policy.FORMAT_IDS
    reasons = [
        (
            "".join(
                f"_{c}" if c.isupper() and i else c for i, c in enumerate(n)
            ).lower(),
            int(v),
        )
        for n, v in _rust_items("enum", "Reason")
    ]
    assert reasons == [(r, i) for i, r in enumerate(_decoder._REASONS) if r]
    statuses = [int(v) for _, v in _rust_items("enum", "Status")]
    assert statuses == [_decoder._DECODED, _decoder._REJECTED]
    layouts = [int(v) for _, v in _rust_items("enum", "Layout")]
    assert layouts == [i for i, layout in enumerate(_decoder._LAYOUTS) if layout]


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
from privatemode_image_decoder import Decoder, _decoder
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
    assert decoder.decode(_encode(_noise(4, 4, "RGB"), "PNG")).size == (4, 4)


def test_aot_off_ignores_compiled_module(module_dir, use_dir, tmp_path):
    shutil.copyfile(module_dir / _decoder.WASM_FILE, tmp_path / _decoder.WASM_FILE)
    (tmp_path / _decoder.AOT_FILE).write_bytes(b"not a module")
    use_dir(tmp_path)
    assert Decoder(aot="off").decode(_encode(_noise(4, 4, "RGB"), "PNG")).size == (4, 4)


def test_missing_module_fails_startup(tmp_path, use_dir):
    use_dir(tmp_path)
    for aot in ("auto", "off"):
        with pytest.raises(RuntimeError, match="Cannot compile"):
            Decoder(aot=aot)


# A minimal guest: bump allocator, except that the `bad_alloc_call`-th call returns
# `bad_alloc`; from data segments the result template at 0 and pixels at 256.
# `decode` copies the template, runs `body` and returns `ret`.
_STUB = """
(module
  {imports}
  (memory (export "memory") {pages})
  (global $next (mut i32) (i32.const 4096))
  (global $calls (mut i32) (i32.const 0))
  (func (export "alloc") (param $n i32) (result i32)
    (global.set $calls (i32.add (global.get $calls) (i32.const 1)))
    (if (i32.eq (global.get $calls) (i32.const {bad_alloc_call}))
      (then (return (i32.const {bad_alloc}))))
    (global.get $next)
    (global.set $next (i32.add (global.get $next)
                               (i32.and (i32.add (local.get $n) (i32.const 7))
                                        (i32.const -8)))))
  (func $recurse (call $recurse))
  (func (export "decode") (param i32 i32 i32 i32) (result i32)
    (memory.copy (local.get 3) (i32.const 0) (i32.const 32))
    {body}
    (i32.const {ret}))
  {extra}
  (data (i32.const 0) "{result}")
  (data (i32.const 256) "\\01\\02\\03\\04\\05\\06"))
"""
# Grows memory by 64 MiB and writes all of it.
_FILL_64_MIB = """
    (drop (memory.grow (i32.const 1024)))
    (memory.fill (i32.const 131072) (i32.const 1) (i32.const 67108864))
"""
_RANDOM_GET = (
    '(import "wasi_snapshot_preview1" "random_get" '
    "(func $random_get (param i32 i32) (result i32)))"
)
_LOOP = "(loop $l (br $l))"
# The stubs allow only PNG; JPEG is a known format that is not allowed.
_PNG, _JPEG = _policy.FORMAT_IDS["PNG"], _policy.FORMAT_IDS["JPEG"]


def _stub_decoder(
    tmp_path: Path,
    use_dir,
    *,
    formats=("PNG",),
    limits=Limits(),  # noqa: B008
    status=0,
    reason=0,
    format=_PNG,
    width=2,
    height=1,
    layout=2,
    pixel_off=256,
    pixel_len=6,
    body="",
    ret=0,
    imports="",
    extra="",
    bad_alloc_call=0,
    bad_alloc=0,
    pages=2,
) -> Decoder:
    result = _decoder._RESULT.pack(
        status, reason, format, width, height, layout, pixel_off, pixel_len
    )
    wasm = wasmtime.wat2wasm(
        _STUB.format(
            imports=imports,
            pages=pages,
            bad_alloc_call=bad_alloc_call,
            bad_alloc=bad_alloc,
            body=body,
            ret=ret,
            extra=extra,
            result="".join(f"\\{b:02x}" for b in result),
        )
    )
    (tmp_path / _decoder.WASM_FILE).write_bytes(wasm)
    use_dir(tmp_path)
    return Decoder(formats, limits, aot="off")


@pytest.mark.parametrize(
    ("fields", "mode", "size", "pixels"),
    [
        ({}, "RGB", (2, 1), [[[1, 2, 3], [4, 5, 6]]]),
        ({"layout": 1, "width": 3, "height": 2}, "L", (3, 2), [[1, 2, 3], [4, 5, 6]]),
        (
            {"layout": 3, "width": 1, "height": 1, "pixel_len": 4},
            "RGBA",
            (1, 1),
            [[[1, 2, 3, 4]]],
        ),
    ],
)
def test_stub_result_is_copied_out(tmp_path, use_dir, fields, mode, size, pixels):
    image = _stub_decoder(tmp_path, use_dir, **fields).decode(b"x")
    assert (image.mode, image.size, image.info) == (mode, size, {})
    np.testing.assert_array_equal(np.asarray(image), pixels)


_MAX_SIDE = _policy._MAX_SIDE


@pytest.mark.parametrize(
    ("width", "height", "decoded"),
    [
        (1, _MAX_SIDE, True),
        (_MAX_SIDE, 1, True),
        (1, _MAX_SIDE + 1, False),
        (_MAX_SIDE + 1, 1, False),
    ],
)
def test_side_bound(tmp_path, use_dir, width, height, decoded):
    """Pillow's per-row cost stays bounded for one-pixel-wide images."""
    decoder = _stub_decoder(
        tmp_path,
        use_dir,
        layout=1,
        width=width,
        height=height,
        pixel_len=width * height,
        pages=20,
    )
    if decoded:
        assert decoder.decode(b"x").size == (width, height)
        return
    with pytest.raises(ImageRejected) as e:
        decoder.decode(b"x")
    assert e.value.reason == "pixel_limit"
    assert str(e.value) == f"Image exceeds {_MAX_SIDE} pixels in width or height."


@pytest.mark.parametrize(
    ("fields", "match"),
    [
        pytest.param({"ret": 1}, "refused the call", id="decode-returns-1"),
        pytest.param({"status": 2}, "status 2, reason 0", id="unknown-status"),
        pytest.param(
            {"status": 1, "reason": 0}, "status 1, reason 0", id="rejected-no-reason"
        ),
        pytest.param(
            {"status": 1, "reason": 6}, "status 1, reason 6", id="unknown-reason"
        ),
        pytest.param(
            {"status": 0, "reason": 3}, "status 0, reason 3", id="decoded-with-reason"
        ),
        pytest.param(
            {"status": 1, "reason": 1, "format": _PNG},
            "refused allowed format",
            id="not-allowed-but-allowed",
        ),
        pytest.param(
            {"status": 1, "reason": 1, "format": 0},
            "refused allowed format id 0",
            id="not-allowed-without-format",
        ),
        pytest.param(
            {"status": 1, "reason": 2, "format": 12},
            "format id 12",
            id="rejected-unknown-format",
        ),
        pytest.param({"format": 0}, "decoded format id 0", id="decoded-no-format"),
        pytest.param({"format": 12}, "format id 12", id="decoded-unknown-format"),
        pytest.param(
            {"format": _JPEG},
            f"decoded format id {_JPEG}",
            id="decoded-not-allowed-format",
        ),
        pytest.param({"layout": 0}, "layout 0", id="layout-0"),
        pytest.param({"layout": 4}, "layout 4", id="unknown-layout"),
        pytest.param({"width": 0, "pixel_len": 0}, "0x1 RGB", id="width-0"),
        pytest.param({"height": 0, "pixel_len": 0}, "2x0 RGB", id="height-0"),
        pytest.param({"pixel_len": 5}, "in 5 bytes", id="short-pixels"),
        pytest.param({"pixel_len": 8}, "in 8 bytes", id="long-pixels"),
        pytest.param(
            {"width": 1 << 16, "height": 1 << 16, "pixel_len": 0},
            "65536x65536",
            id="over-u32",
        ),
        pytest.param({"limits": Limits(max_pixels=1)}, "2x1 RGB", id="over-pixel-cap"),
        pytest.param({"pixel_off": 0}, "range 0", id="pixels-at-0"),
        pytest.param(
            {"pixel_off": 2 * 65536 - 5}, "out of bounds", id="pixels-past-end"
        ),
        pytest.param(
            {"pixel_off": 0xFFFFFFFE}, "out of bounds", id="pixels-past-4-gib"
        ),
    ],
)
def test_bad_guest_result_is_sandbox_error(tmp_path, use_dir, fields, match):
    with pytest.raises(SandboxError, match=match):
        _stub_decoder(tmp_path, use_dir, **fields).decode(b"x")


@pytest.mark.parametrize(
    ("fields", "reason"),
    [
        ({"status": 1, "reason": 1, "format": _JPEG}, "format_not_allowed"),
        ({"status": 1, "reason": 2}, "unsupported"),
        ({"status": 1, "reason": 3}, "invalid_data"),
        ({"status": 1, "reason": 4}, "pixel_limit"),
        ({"status": 1, "reason": 5}, "out_of_memory"),
        ({"body": "(unreachable)"}, "guest_abort"),
        ({"body": "(call $recurse)"}, "guest_abort"),
        # memory.grow fails at the Store's limit; the fill beyond memory traps.
        (
            {"body": _FILL_64_MIB, "limits": Limits(max_memory_bytes=32 << 20)},
            "guest_abort",
        ),
        ({"bad_alloc_call": 1}, "out_of_memory"),
        ({"bad_alloc_call": 3}, "out_of_memory"),
    ],
    ids=[
        "format_not_allowed",
        "unsupported",
        "invalid_data",
        "pixel_limit",
        "out_of_memory",
        "trap",
        "stack-overflow",
        "memory-limit",
        "input-alloc-fails",
        "result-alloc-fails",
    ],
)
def test_guest_outcome_maps_to_rejection(tmp_path, use_dir, fields, reason):
    with pytest.raises(ImageRejected) as e:
        _stub_decoder(tmp_path, use_dir, **fields).decode(b"x")
    assert e.value.reason == reason


def test_foreign_host_exception_is_a_guest_abort(tmp_path, use_dir, monkeypatch):
    """wasmtime-py raises another decoder's pending host-function exception in
    place of this guest's trap."""

    class Foreign(Exception):
        pass

    decoder = _stub_decoder(tmp_path, use_dir, body="(unreachable)")
    monkeypatch.setattr(wasmtime._func, "LAST_EXCEPTION", Foreign())
    with pytest.raises(ImageRejected) as e:
        decoder.decode(b"x")
    assert e.value.reason == "guest_abort"
    assert e.value.__cause__ is None


def test_host_fault_in_guest_call_is_not_a_rejection(tmp_path, use_dir, monkeypatch):
    class Fault(Exception):
        pass

    def fault(*args):
        raise Fault

    decoder = _stub_decoder(tmp_path, use_dir)
    monkeypatch.setattr(wasmtime.Func, "__call__", fault)
    with pytest.raises(Fault):
        decoder.decode(b"x")


@pytest.mark.parametrize(
    ("call", "offset"),
    [(1, 0xFFFFFFF0), (1, 2 * 65536), (2, 2 * 65536 - 8), (3, 2 * 65536 - 16)],
)
def test_bad_alloc_offset_is_sandbox_error(tmp_path, use_dir, call, offset):
    """The host must not copy the input or a block outside guest memory."""
    decoder = _stub_decoder(tmp_path, use_dir, bad_alloc_call=call, bad_alloc=offset)
    with pytest.raises(SandboxError, match="out of bounds"):
        decoder.decode(b"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")


def test_offsets_above_2_gib_are_usable(tmp_path, use_dir):
    """wasmtime-py returns i32 values signed; the host reads them unsigned."""
    decoder = _stub_decoder(
        tmp_path,
        use_dir,
        limits=Limits(max_memory_bytes=3 << 30),
        pages=(2 << 30) // 65536 + 1,
        bad_alloc_call=1,
        bad_alloc=1 << 31,
        body="(memory.copy (i32.const 0x80000100) (i32.const 256) (i32.const 6))",
        pixel_off=0x80000100,
    )
    np.testing.assert_array_equal(
        np.asarray(decoder.decode(b"x")), [[[1, 2, 3], [4, 5, 6]]]
    )


@pytest.mark.parametrize("max_time_s", [0.25, 0.5])
def test_time_limit_stops_guest(tmp_path, use_dir, max_time_s):
    decoder = _stub_decoder(
        tmp_path, use_dir, body=_LOOP, limits=Limits(max_time_s=max_time_s)
    )
    start = time.monotonic()
    with pytest.raises(ImageRejected) as e:
        decoder.decode(b"x")
    elapsed = time.monotonic() - start
    assert e.value.reason == "time_limit"
    assert max_time_s <= elapsed <= max_time_s + _TIME_SLACK_S


@pytest.mark.parametrize(
    ("body", "limits", "error", "match"),
    [
        ("", Limits(max_pixels=1), SandboxError, "Guest returned 2x1"),
        (
            _FILL_64_MIB,
            Limits(max_memory_bytes=32 << 20),
            ImageRejected,
            "^Image decoding failed.$",
        ),
    ],
)
def test_limits_override_applies_to_stub_guest(
    tmp_path, use_dir, body, limits, error, match
):
    """The result check and the Store's memory limit."""
    decoder = _stub_decoder(tmp_path, use_dir, body=body)
    with pytest.raises(error, match=match):
        decoder.decode(b"x", limits=limits)
    assert decoder.decode(b"x").size == (2, 1)


def test_limits_override_applies_to_time_limit(tmp_path, use_dir):
    decoder = _stub_decoder(
        tmp_path, use_dir, body=_LOOP, limits=Limits(max_time_s=0.1)
    )
    start = time.monotonic()
    with pytest.raises(ImageRejected, match="time limit of 0.5s"):
        decoder.decode(b"x", limits=Limits(max_time_s=0.5))
    assert time.monotonic() - start >= 0.5
    start = time.monotonic()
    with pytest.raises(ImageRejected, match="time limit of 0.1s"):
        decoder.decode(b"x")
    assert time.monotonic() - start <= 0.1 + _TIME_SLACK_S


def test_time_limit_with_concurrent_guests(tmp_path, use_dir):
    """Guests started at different times share one Engine's epoch and ticker."""
    decoder = _stub_decoder(
        tmp_path, use_dir, body=_LOOP, limits=Limits(max_time_s=0.3)
    )

    def run(delay: float) -> float:
        time.sleep(delay)
        start = time.monotonic()
        with pytest.raises(ImageRejected, match="time limit"):
            decoder.decode(b"x")
        return time.monotonic() - start

    with ThreadPoolExecutor(4) as pool:
        elapsed = list(pool.map(run, [0, 0.05, 0.15, 0.25]))
    for took in elapsed:
        assert 0.3 <= took <= 0.3 + _TIME_SLACK_S


def test_memory_is_freed_while_errors_are_kept(tmp_path, use_dir):
    """A rejection's traceback keeps the decode frames alive; closing the Store
    frees the guest's memory anyway."""
    decoder = _stub_decoder(tmp_path, use_dir, body=_FILL_64_MIB + "(unreachable)")
    page = os.sysconf("SC_PAGE_SIZE")

    def rss() -> int:
        return int(Path("/proc/self/statm").read_text().split()[1]) * page

    errors = []
    gc.disable()
    try:
        start = rss()
        for _ in range(6):
            try:
                decoder.decode(b"x")
            except ImageRejected as e:
                errors.append(e)
        grown = rss() - start
    finally:
        gc.enable()
    assert len(errors) == 6
    assert grown < 64 << 20


@pytest.mark.parametrize(
    ("buf", "errno", "filled"),
    [(512, 0, 0), (2 * 65536 - 8, 21, -1), (0, 21, -1)],
    ids=["in-bounds", "past-end", "at-0"],
)
def test_random_get_fills_zeros_in_bounds_only(tmp_path, use_dir, buf, errno, filled):
    """The guest traps unless `random_get` returns `errno` and leaves `filled`."""
    body = f"""
        (memory.fill (i32.const 512) (i32.const 255) (i32.const 16))
        (if (i32.ne (call $random_get (i32.const {buf}) (i32.const 16))
                    (i32.const {errno}))
          (then unreachable))
        (if (i64.ne (i64.load (i32.const 512)) (i64.const {filled}))
          (then unreachable))
    """
    decoder = _stub_decoder(tmp_path, use_dir, imports=_RANDOM_GET, body=body)
    assert decoder.decode(b"x").size == (2, 1)


def test_initialize_runs_before_decode(tmp_path, use_dir):
    decoder = _stub_decoder(
        tmp_path,
        use_dir,
        extra='(func (export "_initialize") '
        "(i32.store (i32.const 1024) (i32.const 1)))",
        body="(if (i32.eqz (i32.load (i32.const 1024))) (then unreachable))",
    )
    assert decoder.decode(b"x").size == (2, 1)


@pytest.mark.parametrize(
    "fields",
    [
        {"imports": '(import "env" "f" (func))'},
        {
            "imports": '(import "wasi_snapshot_preview1" "random_get" '
            "(func (param i32) (result i32)))"
        },
        {"imports": '(import "wasi_snapshot_preview1" "proc_exit" (func (param i32)))'},
        {"extra": '(func (export "_initialize") (param i32))'},
        {"extra": '(func (export "_initialize") unreachable)'},
        # Module minimum memory above the Store limit.
        {"pages": 100, "limits": Limits(max_memory_bytes=5 << 20)},
    ],
    ids=[
        "other-import",
        "mistyped-random_get",
        "other-wasi-import",
        "mistyped-initialize",
        "initialize-traps",
        "memory-minimum",
    ],
)
def test_guest_that_cannot_start_fails_startup(tmp_path, use_dir, fields):
    with pytest.raises(RuntimeError, match="Cannot run the image decoder"):
        _stub_decoder(tmp_path, use_dir, **fields)


def test_missing_export_fails_startup(tmp_path, use_dir):
    wasm = wasmtime.wat2wasm('(module (memory (export "memory") 1))')
    (tmp_path / _decoder.WASM_FILE).write_bytes(wasm)
    use_dir(tmp_path)
    with pytest.raises(RuntimeError, match="alloc is missing"):
        Decoder(aot="off")
