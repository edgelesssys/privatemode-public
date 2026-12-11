# Unit tests for privatemode_media_connector.py, run against the installed vLLM.

from __future__ import annotations

import importlib.metadata
import io
import logging
import os
import sys
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import numpy as np
import privatemode_media_connector as pmc
import pybase64 as base64
import pytest
from PIL import Image

from vllm.exceptions import VLLMServerError, VLLMValidationError
from vllm.multimodal.media import (
    MEDIA_CONNECTOR_REGISTRY,
    AudioMediaIO,
    ImageMediaIO,
    MediaDecodedBudget,
    VideoMediaIO,
)
from vllm.utils.import_utils import PlaceholderModule

try:
    import privatemode_image_decoder as pid
except ImportError:
    pid = None


def _wheel_installed() -> bool:
    # Not the package's source tree, which pytest puts on sys.path when it
    # also collects the package's tests and which has no guest module.
    if pid is None:
        return False
    try:
        dist = importlib.metadata.distribution("privatemode-image-decoder")
    except importlib.metadata.PackageNotFoundError:
        return False
    package = Path(str(dist.locate_file("privatemode_image_decoder")))
    return Path(pid.__file__).parent.resolve() == package.resolve()


_NO_WHEEL = (
    "privatemode_image_decoder is not installed; build it with "
    "`nix build .#vllm.imageDecoderWheel`"
)
needs_wheel = pytest.mark.skipif(not _wheel_installed(), reason=_NO_WHEEL)


class _Rejected(ValueError):
    def __init__(self, reason, message):
        super().__init__(message)
        self.reason = reason


@pytest.fixture
def fake_wheel(monkeypatch):
    """Put a fake in place of the wheel. The next decode creates its decoder
    from the current env; the decoder returns or raises `result`."""

    class Decoder:
        def __init__(self, formats, limits, aot):
            self.limits = limits

        def decode(self, data):
            if isinstance(fake.result, Exception):
                raise fake.result
            return fake.result

    fake = SimpleNamespace(
        CEILING_FORMATS=("PNG", "JPEG", "WEBP", "GIF"),
        Decoder=Decoder,
        ImageRejected=_Rejected,
        Limits=SimpleNamespace,
        result=Image.new("RGB", (4, 4)),
    )
    monkeypatch.setattr(pmc, "pid", fake)
    monkeypatch.setattr(pmc, "_decoder", None)
    return fake


def _encode(image: Image.Image, fmt: str) -> bytes:
    buffer = io.BytesIO()
    image.save(buffer, format=fmt)
    return buffer.getvalue()


def _data_url(data: bytes) -> str:
    return "data:image/png;base64," + base64.b64encode(data).decode()


_PNG = _encode(Image.new("RGB", (4, 4), (1, 2, 3)), "PNG")


def _png_data_url() -> str:
    return _data_url(_PNG)


def _rgba_png() -> bytes:
    pixels = np.random.default_rng(0).integers(0, 256, (6, 5, 4), np.uint8)
    return _encode(Image.fromarray(pixels, "RGBA"), "PNG")


@pytest.fixture(autouse=True)
def _restore_registry(monkeypatch):
    monkeypatch.setattr(
        MEDIA_CONNECTOR_REGISTRY,
        "name2class",
        dict(MEDIA_CONNECTOR_REGISTRY.name2class),
    )


@pytest.fixture
def connector() -> pmc.LockedConnector:
    return pmc.LockedConnector()


REJECTED_URLS = [
    "http://example.com/a.png",
    "https://example.com/a.png",
    "HTTPS://example.com/a.png",
    "file:///etc/passwd",
    "ftp://example.com/a.png",
    "/etc/passwd",
    "",
]


@pytest.mark.parametrize("url", REJECTED_URLS)
def test_rejects_non_data_url(connector, url):
    with pytest.raises(VLLMValidationError, match="data: URLs"):
        connector.fetch_image(url)


@pytest.mark.asyncio
@pytest.mark.parametrize("url", REJECTED_URLS)
async def test_rejects_non_data_url_async(connector, url):
    with pytest.raises(VLLMValidationError, match="data: URLs"):
        await connector.fetch_image_async(url)


@pytest.mark.parametrize("url", [123, None, b"data:image/png;base64,AA"])
def test_rejects_non_string_url(connector, url):
    with pytest.raises(VLLMValidationError, match="data: URLs"):
        connector.fetch_image(url)


def _non_image_ios():
    return [AudioMediaIO(), VideoMediaIO(ImageMediaIO())]


@pytest.mark.parametrize("media_io", _non_image_ios(), ids=["audio", "video"])
def test_rejects_non_image_media_io(connector, media_io):
    with pytest.raises(VLLMValidationError, match="Only image"):
        connector.load_from_url(_png_data_url(), media_io)


@pytest.mark.parametrize("media_io", _non_image_ios(), ids=["audio", "video"])
@pytest.mark.asyncio
async def test_rejects_non_image_media_io_async(connector, media_io):
    with pytest.raises(VLLMValidationError, match="Only image"):
        await connector.load_from_url_async(_png_data_url(), media_io)


def test_rejects_audio_and_video_fetchers(connector):
    with pytest.raises(VLLMValidationError, match="Only image"):
        connector.fetch_audio(_png_data_url())
    with pytest.raises(VLLMValidationError, match="Only image"):
        connector.fetch_video(_png_data_url())


@pytest.mark.parametrize("modality", ["image", "audio", "video"])
@pytest.mark.asyncio
async def test_rejects_embeddings(connector, modality):
    with pytest.raises(VLLMValidationError, match="Embedding"):
        getattr(connector, f"fetch_{modality}_embedding")("AAAA")
    with pytest.raises(VLLMValidationError, match="Embedding"):
        await getattr(connector, f"fetch_{modality}_embedding_async")("AAAA")


@pytest.mark.parametrize(
    "url", ["data:image/png,AAAA", "data:image/png;base64", "data:;base64AAAA"]
)
def test_rejects_non_base64_data_url(connector, url):
    with pytest.raises(VLLMValidationError, match="data: URLs"):
        connector.fetch_image(url)


def test_ignores_fetch_configuration():
    """The base class's HTTP connection, local media path and media cache
    are never set up."""
    connection = MagicMock()
    connector = pmc.LockedConnector(
        connection=connection,
        allowed_local_media_path="/",
        allowed_media_domains=["example.com"],
    )
    with pytest.raises(VLLMValidationError):
        connector.fetch_image("https://example.com/a.png")
    with pytest.raises(VLLMValidationError):
        connector.fetch_image("file:///etc/passwd")
    assert not hasattr(connector, "connection")
    assert connection.mock_calls == []


@needs_wheel
@pytest.mark.parametrize("fmt", ["PNG", "JPEG", "WEBP", "GIF"])
def test_loads_supported_formats(connector, monkeypatch, fmt):
    monkeypatch.setattr(pmc, "_decoder", None)
    data = _encode(Image.new("RGB", (5, 3), (10, 200, 30)), fmt)
    image = connector.fetch_image(_data_url(data))
    assert (image.mode, image.size) == ("RGB", (5, 3))
    assert image.original_bytes == data
    assert image.io_config is None


@needs_wheel
def test_rgba_is_flattened_like_baseline(connector, monkeypatch):
    monkeypatch.setattr(pmc, "_decoder", None)
    media_io = ImageMediaIO(rgba_background_color=(10, 20, 30))
    data = _rgba_png()
    image = connector.load_from_url(_data_url(data), media_io)
    baseline = media_io.load_bytes(data)
    assert image.mode == baseline.mode == "RGB"
    assert np.array_equal(np.asarray(image.media), np.asarray(baseline.media))
    assert image.io_config == baseline.io_config is not None


@pytest.mark.parametrize(
    "source", [Image.fromarray(np.zeros((3, 5, 4), np.uint8)), Image.new("L", (5, 3))]
)
def test_image_mode_none_keeps_decoded_image(connector, fake_wheel, source):
    fake_wheel.result = source
    image = connector.load_from_url(_png_data_url(), ImageMediaIO(image_mode=None))
    assert image.media is source
    assert image.original_bytes == _PNG
    assert image.io_config is None


def test_grey_image_is_converted_to_rgb(connector, fake_wheel):
    fake_wheel.result = Image.new("L", (5, 3))
    image = connector.fetch_image(_png_data_url())
    assert image.mode == "RGB"
    assert image.io_config == {
        "image_mode": "RGB",
        "rgba_background_color": (255, 255, 255),
    }


@pytest.mark.asyncio
async def test_async_load_equals_sync_load(connector, fake_wheel):
    data = _rgba_png()
    url = _data_url(data)
    fake_wheel.result = Image.open(io.BytesIO(data))
    image = await connector.fetch_image_async(url)
    expected = connector.fetch_image(url)
    assert np.array_equal(np.asarray(image.media), np.asarray(expected.media))
    assert image.io_config == expected.io_config


@needs_wheel
def test_format_outside_allowed_set_is_rejected(connector, monkeypatch):
    monkeypatch.setattr(pmc, "_decoder", None)
    monkeypatch.setenv("VLLM_ALLOWED_IMAGE_FORMATS", "PNG")
    jpeg = _data_url(_encode(Image.new("RGB", (5, 3)), "JPEG"))
    with pytest.raises(VLLMValidationError, match="Image format JPEG is not allowed"):
        connector.fetch_image(jpeg)


@needs_wheel
def test_limits_come_from_env(connector, monkeypatch):
    monkeypatch.setattr(pmc, "_decoder", None)
    monkeypatch.setenv("VLLM_MAX_IMAGE_PIXELS", "100")
    with pytest.raises(VLLMValidationError, match="limit of 100 pixels"):
        connector.fetch_image(_data_url(_encode(Image.new("RGB", (11, 10)), "PNG")))


@pytest.fixture
def decode_time(monkeypatch):
    """Makes each decode take 0.25 s by the connector's clock."""
    clock = SimpleNamespace(monotonic=MagicMock(side_effect=[1.0, 1.25]))
    monkeypatch.setattr(pmc, "time", clock)


@pytest.mark.usefixtures("decode_time")
@pytest.mark.parametrize(
    "reason, level",
    [
        ("pixel_limit", logging.INFO),
        ("time_limit", logging.WARNING),
        ("out_of_memory", logging.WARNING),
        ("guest_abort", logging.WARNING),
    ],
)
def test_rejection_is_a_client_error_logged_once(
    connector, fake_wheel, monkeypatch, reason, level
):
    monkeypatch.setenv("VLLM_MAX_IMAGE_PIXELS", "100")
    monkeypatch.setenv("VLLM_MAX_IMAGE_DECODE_MEMORY_BYTES", str(64 << 20))
    monkeypatch.setenv("VLLM_MAX_IMAGE_DECODE_TIME_S", "7")
    fake_wheel.result = _Rejected(reason, "Fixed message.")
    with (
        patch.object(pmc.logger, "log") as log,
        pytest.raises(VLLMValidationError) as exc_info,
    ):
        connector.fetch_image(_png_data_url())
    assert str(exc_info.value) == "Fixed message. (parameter=image_url)"
    log.assert_called_once()
    logged_level, message, *args = log.call_args.args
    assert logged_level == level
    assert message % tuple(args) == (
        f"Image rejected: reason={reason} upload_bytes={len(_PNG)} "
        "decode_time_s=0.250 max_pixels=100 max_memory_bytes=67108864 max_time_s=7"
    )
    assert pmc._decoder.limits == SimpleNamespace(
        max_pixels=100, max_memory_bytes=64 << 20, max_time_s=7
    )


@pytest.mark.usefixtures("decode_time")
def test_decoder_fault_is_a_server_error(connector, fake_wheel):
    fake_wheel.result = RuntimeError("Guest range 1+2 is out of bounds.")
    with (
        patch.object(pmc.logger, "error") as log,
        pytest.raises(VLLMServerError) as exc_info,
    ):
        connector.fetch_image(_png_data_url())
    assert str(exc_info.value) == "Image decoding failed."
    message, *args = log.call_args.args
    assert message % tuple(args) == (
        "Image decoding failed: RuntimeError('Guest range 1+2 is out of bounds.') "
        f"upload_bytes={len(_PNG)} decode_time_s=0.250"
    )


def test_fault_while_handling_a_rejection_is_a_server_error(
    connector, fake_wheel, monkeypatch
):
    fake_wheel.result = _Rejected("pixel_limit", "Fixed message.")
    monkeypatch.setattr(pmc, "_log_rejection", MagicMock(side_effect=RuntimeError))
    with pytest.raises(VLLMServerError, match="Image decoding failed."):
        connector.fetch_image(_png_data_url())


# Against the fake's ceiling: the supported formats only, as in a wheel built
# without the deprecated formats.
@pytest.mark.usefixtures("fake_wheel")
def test_allowed_formats_are_capped_by_ceiling(monkeypatch):
    monkeypatch.setenv("VLLM_ALLOWED_IMAGE_FORMATS", "gif,BMP,PNG,TIFF")
    assert pmc.allowed_image_formats() == ("GIF", "PNG")


@pytest.mark.usefixtures("fake_wheel")
@pytest.mark.parametrize(
    "name, value, match",
    [
        # BMP and TIFF are outside the fake's ceiling.
        ("VLLM_ALLOWED_IMAGE_FORMATS", "BMP,TIFF", "names no format"),
        ("VLLM_MAX_IMAGE_PIXELS", "0", "VLLM_MAX_IMAGE_PIXELS must be positive"),
    ],
)
def test_startup_check_rejects_invalid_settings(monkeypatch, name, value, match):
    monkeypatch.setenv(name, value)
    with pytest.raises(ValueError, match=match):
        pmc.LockedConnector.validate_config()


@needs_wheel
@pytest.mark.parametrize(
    "name, value",
    [
        ("VLLM_MAX_IMAGE_DECODE_MEMORY_BYTES", str(4 << 30)),
        ("VLLM_MAX_IMAGE_DECODE_TIME_S", "0"),
    ],
)
def test_startup_check_rejects_invalid_limits(monkeypatch, name, value):
    monkeypatch.setattr(pmc, "_decoder", None)
    monkeypatch.setenv(name, value)
    with pytest.raises(ValueError, match="Invalid max_"):
        pmc.LockedConnector.validate_config()


@pytest.fixture
def no_wheel(monkeypatch):
    """The wheel as missing as on the CPU image, also where it is installed."""
    monkeypatch.setitem(sys.modules, "privatemode_image_decoder", None)
    monkeypatch.setattr(pmc, "pid", PlaceholderModule("privatemode_image_decoder"))
    monkeypatch.setattr(pmc, "_decoder", None)


@pytest.mark.usefixtures("no_wheel")
def test_startup_check_fails_without_decoder_wheel():
    """register() still works, so text-only models start."""
    pmc.register()
    with pytest.raises(ImportError, match="privatemode_image_decoder, which is not"):
        pmc.LockedConnector.validate_config()


@pytest.mark.usefixtures("no_wheel")
def test_images_fail_closed_without_decoder_wheel(connector):
    """No fallback to Pillow."""
    with pytest.raises(VLLMServerError, match="Image decoding failed"):
        connector.fetch_image(_png_data_url())


def test_forked_descendants_do_not_use_ancestor_decoder(monkeypatch):
    """An ancestor's decoder has no ticker in a forked process, so no time
    limit; it stays referenced, so its finalizer never runs there."""
    parent_decoder = object()
    monkeypatch.setattr(pmc, "_decoder", parent_decoder)
    child = os.fork()
    if child == 0:
        ok = pmc._decoder is None
        pmc._decoder = object()
        grandchild = os.fork()
        if grandchild == 0:
            os._exit(
                0
                if pmc._decoder is None and parent_decoder in pmc._inherited_decoders
                else 1
            )
        _, status = os.waitpid(grandchild, 0)
        os._exit(0 if ok and os.waitstatus_to_exitcode(status) == 0 else 1)
    _, status = os.waitpid(child, 0)
    assert os.waitstatus_to_exitcode(status) == 0
    assert pmc._decoder is parent_decoder


@pytest.mark.usefixtures("fake_wheel")
def test_image_decoding_charges_the_request_budget(monkeypatch):
    budget = MediaDecodedBudget()
    connector = pmc.LockedConnector(decoded_budget=budget)
    assert connector._image_io().decoded_budget is budget
    connector.fetch_image(_png_data_url())
    assert budget.used == 4 * 4 * 4
    monkeypatch.setenv("VLLM_MAX_MEDIA_REQUEST_DECODE_BYTES", "100")
    with pytest.raises(ValueError, match="VLLM_MAX_MEDIA_REQUEST_DECODE_BYTES"):
        connector.fetch_image(_png_data_url())


def test_register_makes_connector_loadable():
    pmc.register()
    pmc.register()
    connector = MEDIA_CONNECTOR_REGISTRY.load(pmc.CONNECTOR_NAME)
    assert type(connector) is pmc.LockedConnector


@pytest.fixture(scope="module")
def vision_model_config():
    from vllm.config import ModelConfig

    # Pinned so that CI's Hugging Face cache stays valid.
    return ModelConfig(
        model="Qwen/Qwen2-VL-2B-Instruct",
        revision="895c3a49bc3fa70a340399125c650a463535e71c",
    )


def _chat(url: str) -> list[dict]:
    return [
        {
            "role": "user",
            "content": [{"type": "image_url", "image_url": {"url": url}}],
        }
    ]


@pytest.fixture
def locked(monkeypatch):
    pmc.register()
    monkeypatch.setenv("VLLM_MEDIA_CONNECTOR", pmc.CONNECTOR_NAME)


@pytest.mark.asyncio
async def test_chat_parser_uses_locked_connector(
    locked, fake_wheel, vision_model_config
):
    from vllm.renderers.chat_utils import parse_chat_messages_async

    _, mm_data, _ = await parse_chat_messages_async(
        _chat(_png_data_url()), vision_model_config, content_format="string"
    )
    assert mm_data["image"][0].size == (4, 4)

    with pytest.raises(VLLMValidationError, match="data: URLs"):
        await parse_chat_messages_async(
            _chat("https://example.com/a.png"),
            vision_model_config,
            content_format="string",
        )
    fake_wheel.result = _Rejected("unsupported", "Image format")
    with pytest.raises(VLLMValidationError, match="Image format"):
        await parse_chat_messages_async(
            _chat(_png_data_url()), vision_model_config, content_format="string"
        )
