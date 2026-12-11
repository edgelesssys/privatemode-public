"""vLLM media connector that accepts only images from base64 `data:` URLs.

`register` runs as a `vllm.general_plugins` entry point and registers
`LockedConnector` as `CONNECTOR_NAME`. Select it with
`VLLM_MEDIA_CONNECTOR=locked`; vLLM refuses to start a multimodal model if
that name is not registered.

The connector decodes `data:` URLs itself and never runs `MediaConnector`'s
constructor or loaders, so its HTTP client, `file://` loader and download
cache are not on the call path. Images are decoded by
`privatemode_image_decoder` in a WebAssembly sandbox, not by Pillow.
"""

from __future__ import annotations

import asyncio
import logging
import os
import threading
import time
from typing import Any, NoReturn, cast

import pybase64
from PIL import Image

import vllm.envs as envs
from vllm.exceptions import VLLMServerError, VLLMValidationError
from vllm.logger import init_logger
from vllm.multimodal.image import convert_image_mode, parse_allowed_image_formats
from vllm.multimodal.media import (
    MEDIA_CONNECTOR_REGISTRY,
    MediaConnector,
    MediaDecodedBudget,
    MediaIO,
    MediaWithBytes,
)
from vllm.multimodal.media.connector import global_thread_pool
from vllm.multimodal.media.image import ImageMediaIO
from vllm.utils.import_utils import PlaceholderModule

try:
    import privatemode_image_decoder as pid
except ImportError:
    pid = PlaceholderModule("privatemode_image_decoder")  # type: ignore[assignment]

CONNECTOR_NAME = "locked"
# Formats allowed while VLLM_ALLOWED_IMAGE_FORMATS is unset.
DEFAULT_FORMATS = ("PNG", "JPEG", "WEBP", "GIF")

_DATA_URL_ERROR = "Only base64 data: URLs are supported for images."

# Prefix "vllm." so the logger inherits vLLM's INFO handler (see
# language_penalty.py).
logger = init_logger("vllm." + __name__)


def _parse_data_url(url: str, media_io: MediaIO[Any]) -> str:
    """Return the base64 payload of an image `data:` URL.

    Format per RFC 2397: data:[<mediatype>][;<param>=<value>]*;base64,<data>
    The declared media type is ignored; the decoder detects the format.
    """
    # Exact type: a subclass may decode differently.
    if type(media_io) is not ImageMediaIO:
        raise VLLMValidationError("Only image inputs are supported.")
    if not isinstance(url, str) or url[:5].lower() != "data:":
        raise VLLMValidationError(_DATA_URL_ERROR, parameter="image_url")
    header, sep, data = url[5:].partition(",")
    if not sep or not header.endswith(";base64"):
        raise VLLMValidationError(_DATA_URL_ERROR, parameter="image_url")
    return data


def allowed_image_formats() -> tuple[str, ...]:
    """The formats the decoder allows: VLLM_ALLOWED_IMAGE_FORMATS, or
    `DEFAULT_FORMATS` if unset, within the decoder's ceiling.

    Raises:
        ValueError: If the setting is invalid or names no format in the
            ceiling.

    """
    value = envs.VLLM_ALLOWED_IMAGE_FORMATS
    requested = DEFAULT_FORMATS if value is None else parse_allowed_image_formats(value)
    formats = tuple(f for f in requested if f in pid.CEILING_FORMATS)
    if not formats:
        raise ValueError(
            f"VLLM_ALLOWED_IMAGE_FORMATS={value!r} names no format the image "
            f"decoder supports: {', '.join(pid.CEILING_FORMATS)}."
        )
    return formats


_decoder: pid.Decoder | None = None
_decoder_lock = threading.Lock()
_inherited_decoders: list[pid.Decoder] = []


def _drop_decoder_in_child() -> None:
    # An ancestor's decoder has no ticker thread here, so its time limit would
    # never fire. It stays referenced in every descendant: its finalizer takes
    # the ticker's lock, which a fork may have copied in a held state.
    global _decoder, _decoder_lock
    if _decoder is not None:
        _inherited_decoders.append(_decoder)
    _decoder = None
    _decoder_lock = threading.Lock()


os.register_at_fork(after_in_child=_drop_decoder_in_child)


def image_decoder() -> pid.Decoder:
    """The process's decoder, created from the env settings on first call.

    A forked child creates its own.

    Raises:
        ImportError: If privatemode_image_decoder is not installed.
        ValueError: If a format or limit setting is invalid.
        RuntimeError: If the decoder cannot start.

    """
    global _decoder
    with _decoder_lock:
        if _decoder is None:
            if envs.VLLM_MAX_IMAGE_PIXELS <= 0:
                raise ValueError(
                    "VLLM_MAX_IMAGE_PIXELS must be positive with the locked "
                    "media connector."
                )
            formats = allowed_image_formats()
            _decoder = pid.Decoder(
                formats=formats,
                limits=pid.Limits(
                    max_pixels=envs.VLLM_MAX_IMAGE_PIXELS,
                    max_memory_bytes=envs.VLLM_MAX_IMAGE_DECODE_MEMORY_BYTES,
                    max_time_s=envs.VLLM_MAX_IMAGE_DECODE_TIME_S,
                ),
                aot=envs.VLLM_IMAGE_DECODER_AOT,
            )
            logger.info("Image decoder allows formats: %s.", ", ".join(formats))
        return _decoder


def _log_rejection(
    e: pid.ImageRejected, limits: pid.Limits, upload_bytes: int, decode_time_s: float
) -> None:
    level = (
        logging.WARNING
        if e.reason in ("time_limit", "out_of_memory", "guest_abort")
        else logging.INFO
    )
    logger.log(
        level,
        "Image rejected: reason=%s upload_bytes=%d decode_time_s=%.3f "
        "max_pixels=%d max_memory_bytes=%d max_time_s=%s",
        e.reason,
        upload_bytes,
        decode_time_s,
        limits.max_pixels,
        limits.max_memory_bytes,
        limits.max_time_s,
    )


def _decode(data: bytes) -> Image.Image:
    try:
        decoder = image_decoder()
    except Exception as e:
        logger.error("Image decoding failed: %r", e)
        raise VLLMServerError("Image decoding failed.") from e
    start = time.monotonic()
    try:
        try:
            return decoder.decode(data)
        except pid.ImageRejected as e:
            _log_rejection(e, decoder.limits, len(data), time.monotonic() - start)
            raise VLLMValidationError(str(e), parameter="image_url") from e
    except VLLMValidationError:
        raise
    except Exception as e:
        logger.error(
            "Image decoding failed: %r upload_bytes=%d decode_time_s=%.3f",
            e,
            len(data),
            time.monotonic() - start,
        )
        raise VLLMServerError("Image decoding failed.") from e


def _load_base64(media_io: ImageMediaIO, data: str) -> MediaWithBytes[Image.Image]:
    """Decode an image like `ImageMediaIO.load_base64`, in the sandbox."""
    original = pybase64.b64decode(data, validate=True)
    image = _decode(original)
    if media_io.decoded_budget is not None:
        media_io.decoded_budget.charge(image.width * image.height * 4)
    converted = image
    if media_io.image_mode is not None:
        converted = convert_image_mode(
            image, media_io.image_mode, media_io.rgba_background_color
        )
    io_config = None
    if converted is not image:
        io_config = {
            "image_mode": media_io.image_mode,
            "rgba_background_color": media_io.rgba_background_color,
        }
    return MediaWithBytes(converted, original, io_config)


def _reject_embeddings(*args: Any, **kwargs: Any) -> NoReturn:
    raise VLLMValidationError("Embedding inputs are not supported.")


class LockedConnector(MediaConnector):
    def __init__(
        self,
        media_io_kwargs: dict[str, dict[str, Any]] | None = None,
        *,
        decoded_budget: MediaDecodedBudget | None = None,
        **_unsupported: Any,
    ) -> None:
        # MediaConnector.__init__ also sets up the HTTP connection, local media
        # path, download budget and media cache, none of which this connector
        # uses.
        self.media_io_kwargs = media_io_kwargs or {}
        self.decoded_budget = decoded_budget

    @classmethod
    def validate_config(cls) -> None:
        """Create the image decoder, so that settings and module are checked."""
        try:
            image_decoder()
        except ModuleNotFoundError as e:
            if e.name != "privatemode_image_decoder":
                raise
            raise ImportError(
                "The locked media connector decodes images with "
                "privatemode_image_decoder, which is not installed."
            ) from e

    def load_from_url(
        self,
        url: str,
        media_io: MediaIO[MediaWithBytes[Image.Image]],
        *,
        fetch_timeout: int | None = None,
    ) -> MediaWithBytes[Image.Image]:
        data = _parse_data_url(url, media_io)
        return _load_base64(cast(ImageMediaIO, media_io), data)

    async def load_from_url_async(
        self,
        url: str,
        media_io: MediaIO[MediaWithBytes[Image.Image]],
        *,
        fetch_timeout: int | None = None,
    ) -> MediaWithBytes[Image.Image]:
        data = _parse_data_url(url, media_io)
        loop = asyncio.get_running_loop()
        return await loop.run_in_executor(
            global_thread_pool, _load_base64, cast(ImageMediaIO, media_io), data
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
