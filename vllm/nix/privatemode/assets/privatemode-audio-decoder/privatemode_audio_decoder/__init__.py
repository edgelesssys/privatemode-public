"""Decodes untrusted audio uploads with FFmpeg in a WebAssembly sandbox."""

from ._decoder import Decoder
from ._policy import (
    AUDITED_AUDIO_CODECS,
    AUDITED_AUDIO_FORMATS,
    AudioRejected,
    Limits,
    Policy,
    SandboxError,
)

__all__ = [
    "AUDITED_AUDIO_CODECS",
    "AUDITED_AUDIO_FORMATS",
    "AudioRejected",
    "Decoder",
    "Limits",
    "Policy",
    "SandboxError",
]
