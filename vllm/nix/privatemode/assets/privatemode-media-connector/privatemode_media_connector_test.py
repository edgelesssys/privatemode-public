# Unit tests for privatemode_media_connector.py, run against the installed vLLM.

from __future__ import annotations

import io
from unittest.mock import MagicMock

import privatemode_media_connector as pmc
import pybase64 as base64
import pytest
from PIL import Image

from vllm.exceptions import VLLMValidationError
from vllm.multimodal.media import (
    MEDIA_CONNECTOR_REGISTRY,
    AudioMediaIO,
    ImageMediaIO,
    VideoMediaIO,
)


def _png_data_url() -> str:
    buffer = io.BytesIO()
    Image.new("RGB", (4, 4), (1, 2, 3)).save(buffer, format="PNG")
    return "data:image/png;base64," + base64.b64encode(buffer.getvalue()).decode()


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


def test_loads_data_url_image(connector):
    assert connector.fetch_image(_png_data_url()).size == (4, 4)


@pytest.mark.asyncio
async def test_loads_data_url_image_async(connector):
    image = await connector.fetch_image_async(_png_data_url())
    assert image.size == (4, 4)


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


def _eps_data_url() -> str:
    buffer = io.BytesIO()
    Image.new("RGB", (4, 4)).save(buffer, format="EPS")
    return "data:image/png;base64," + base64.b64encode(buffer.getvalue()).decode()


@pytest.fixture
def locked(monkeypatch):
    pmc.register()
    monkeypatch.setenv("VLLM_MEDIA_CONNECTOR", pmc.CONNECTOR_NAME)


@pytest.mark.asyncio
async def test_chat_parser_uses_locked_connector(locked, vision_model_config):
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
    with pytest.raises(
        ValueError, match="Failed to load image: Image is invalid or not one of"
    ):
        await parse_chat_messages_async(
            _chat(_eps_data_url()), vision_model_config, content_format="string"
        )
