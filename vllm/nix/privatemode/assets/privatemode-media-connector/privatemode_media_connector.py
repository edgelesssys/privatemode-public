"""vLLM media connector that accepts only images from base64 `data:` URLs.

`register` runs as a `vllm.general_plugins` entry point and registers
`LockedConnector` as `CONNECTOR_NAME`. Select it with
`VLLM_MEDIA_CONNECTOR=locked`; vLLM refuses to start a multimodal model if
that name is not registered.

The connector decodes `data:` URLs itself and never runs `MediaConnector`'s
constructor or loaders, so its HTTP client, `file://` loader and download
cache are not on the call path.
"""

from __future__ import annotations

import asyncio
from typing import Any, NoReturn

from PIL import Image

from vllm.exceptions import VLLMValidationError
from vllm.multimodal.media import (
    MEDIA_CONNECTOR_REGISTRY,
    MediaConnector,
    MediaIO,
    MediaWithBytes,
)
from vllm.multimodal.media.connector import global_thread_pool
from vllm.multimodal.media.image import ImageMediaIO

CONNECTOR_NAME = "locked"

_DATA_URL_ERROR = "Only base64 data: URLs are supported for images."


def _parse_data_url(url: str, media_io: MediaIO[Any]) -> tuple[str, str]:
    """Return the media type and base64 payload of an image `data:` URL.

    Format per RFC 2397: data:[<mediatype>][;<param>=<value>]*;base64,<data>
    """
    # Exact type: a subclass may decode differently.
    if type(media_io) is not ImageMediaIO:
        raise VLLMValidationError("Only image inputs are supported.")
    if not isinstance(url, str) or url[:5].lower() != "data:":
        raise VLLMValidationError(_DATA_URL_ERROR, parameter="image_url")
    header, sep, data = url[5:].partition(",")
    if not sep or not header.endswith(";base64"):
        raise VLLMValidationError(_DATA_URL_ERROR, parameter="image_url")
    return header.partition(";")[0], data


def _reject_embeddings(*args: Any, **kwargs: Any) -> NoReturn:
    raise VLLMValidationError("Embedding inputs are not supported.")


class LockedConnector(MediaConnector):
    def __init__(
        self,
        media_io_kwargs: dict[str, dict[str, Any]] | None = None,
        **_unsupported: Any,
    ) -> None:
        # MediaConnector.__init__ only sets up the HTTP connection, local media
        # path and media cache, none of which this connector uses.
        self.media_io_kwargs = media_io_kwargs or {}

    def load_from_url(
        self,
        url: str,
        media_io: MediaIO[MediaWithBytes[Image.Image]],
        *,
        fetch_timeout: int | None = None,
    ) -> MediaWithBytes[Image.Image]:
        media_type, data = _parse_data_url(url, media_io)
        return media_io.load_base64(media_type, data)

    async def load_from_url_async(
        self,
        url: str,
        media_io: MediaIO[MediaWithBytes[Image.Image]],
        *,
        fetch_timeout: int | None = None,
    ) -> MediaWithBytes[Image.Image]:
        media_type, data = _parse_data_url(url, media_io)
        loop = asyncio.get_running_loop()
        return await loop.run_in_executor(
            global_thread_pool, media_io.load_base64, media_type, data
        )

    # The embedding fetchers decode their payload without load_from_url.
    fetch_image_embedding = _reject_embeddings
    fetch_audio_embedding = _reject_embeddings
    fetch_video_embedding = _reject_embeddings

    async def fetch_image_embedding_async(self, data: str) -> NoReturn:
        _reject_embeddings()

    async def fetch_audio_embedding_async(self, data: str) -> NoReturn:
        _reject_embeddings()

    async def fetch_video_embedding_async(self, data: str) -> NoReturn:
        _reject_embeddings()


def register() -> None:
    MEDIA_CONNECTOR_REGISTRY.register(CONNECTOR_NAME)(LockedConnector)
