# Copyright Edgeless Systems GmbH.
# Copyright contributors to the vLLM project.
#
# Based on Apache-2.0 licensed code from vLLM.
# Modifications by Edgeless Systems GmbH are proprietary.
# See LICENSE and vllm/LICENSE.upstream
"""Speech-to-text upload decoding in the privatemode_audio_decoder sandbox."""

import dataclasses
import threading
import time
from collections.abc import Collection

import numpy as np
import numpy.typing as npt

import vllm.envs as envs
from vllm.exceptions import VLLMServerError
from vllm.logger import init_logger
from vllm.utils.import_utils import PlaceholderModule

try:
    import privatemode_audio_decoder as pad
except ImportError:
    pad = PlaceholderModule("privatemode_audio_decoder")  # type: ignore[assignment]

logger = init_logger(__name__)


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


def parse_allowed_audio_formats(value: str | None) -> tuple[str, ...]:
    """Parse VLLM_ALLOWED_AUDIO_FORMATS; None means all audited demuxers.

    Raises:
        ValueError: If the value names no demuxer, or one outside
            `AUDITED_AUDIO_FORMATS`.

    """
    return _parse_allowlist(
        "VLLM_ALLOWED_AUDIO_FORMATS", value, pad.AUDITED_AUDIO_FORMATS
    )


def parse_allowed_audio_codecs(value: str | None) -> tuple[str, ...]:
    """Parse VLLM_ALLOWED_AUDIO_CODECS; None means all audited decoders.

    Raises:
        ValueError: If the value names no decoder, or one outside
            `AUDITED_AUDIO_CODECS`.

    """
    return _parse_allowlist(
        "VLLM_ALLOWED_AUDIO_CODECS", value, pad.AUDITED_AUDIO_CODECS
    )


# No fork hook as for the image decoder: STT serving creates this in the API
# server after the engine core processes are started, and API server processes
# are spawned, so no forked child inherits it.
_decoder: "pad.Decoder | None" = None
_decoder_lock = threading.Lock()


def audio_decoder() -> "pad.Decoder":
    """The process's decoder, created from the env settings on first call.

    Not fork-safe: a forked child has no ticker, so time limits never fire.

    Raises:
        ImportError: If privatemode_audio_decoder is not installed.
        ValueError: If an allowlist or limit setting is invalid.
        RuntimeError: If the decoder cannot start.

    """
    global _decoder
    with _decoder_lock:
        if _decoder is None:
            _decoder = pad.Decoder(
                pad.Policy(
                    parse_allowed_audio_formats(envs.VLLM_ALLOWED_AUDIO_FORMATS),
                    parse_allowed_audio_codecs(envs.VLLM_ALLOWED_AUDIO_CODECS),
                ),
                pad.Limits(
                    max_duration_s=envs.VLLM_MAX_AUDIO_DECODE_DURATION_S,
                    max_decode_bytes=envs.VLLM_MAX_AUDIO_DECODE_BYTES,
                    max_memory_bytes=envs.VLLM_MAX_AUDIO_DECODE_MEMORY_BYTES,
                    max_time_s=envs.VLLM_MAX_AUDIO_DECODE_TIME_S,
                ),
                aot=envs.VLLM_AUDIO_DECODER_AOT,
            )
        return _decoder


def load_audio_lockdown(
    data: bytes,
    *,
    sr: int | None,
    max_duration_s: float | None = None,
    max_decode_bytes: int | None = None,
) -> tuple[npt.NDArray[np.float32], int]:
    """Decode an uploaded audio file to mono float32 at `sr`.

    Only allowed container formats and codecs are used. `sr=None` keeps the
    stream's native rate.

    Raises:
        ValueError: If the input is invalid or not allowed, or exceeds
            `max_duration_s` or `max_decode_bytes` (None: no limit).
        VLLMServerError: If decoding fails for any other reason, e.g. in the
            sandbox; the cause is only logged.

    """
    try:
        decoder = audio_decoder()
        limits = dataclasses.replace(
            decoder.limits,
            max_duration_s=max_duration_s,
            max_decode_bytes=max_decode_bytes,
        )
        start = time.monotonic()
        try:
            return decoder.decode(data, sr, limits=limits)
        except pad.AudioRejected as e:
            elapsed = time.monotonic() - start
            if e.reason == "time_limit":
                logger.warning(
                    "Audio rejected: reason=%s upload_bytes=%d decode_time_s=%.3f "
                    "max_time_s=%s",
                    e.reason,
                    len(data),
                    elapsed,
                    limits.max_time_s,
                )
            elif e.reason == "out_of_memory":
                logger.warning(
                    "Audio rejected: reason=%s upload_bytes=%d decode_time_s=%.3f "
                    "max_memory_bytes=%d",
                    e.reason,
                    len(data),
                    elapsed,
                    limits.max_memory_bytes,
                )
            else:
                logger.info(
                    "Audio rejected: reason=%s upload_bytes=%d decode_time_s=%.3f",
                    e.reason,
                    len(data),
                    elapsed,
                )
            raise
    except ValueError:
        raise
    except Exception as e:
        logger.error("Audio decoding failed: %r", e)
        raise VLLMServerError("Audio decoding failed.") from e
