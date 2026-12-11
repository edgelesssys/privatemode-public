"""Format ceiling, per-decode limits and errors."""

from collections.abc import Iterable
from dataclasses import dataclass

# Format ids of the ABI (`Format` in guest/src/abi.rs), by Pillow's names. Fixed
# for every format the guest may ever carry, also those not compiled in.
FORMAT_IDS: dict[str, int] = {
    "PNG": 1,
    "JPEG": 2,
    "WEBP": 3,
    "GIF": 4,
    "TIFF": 5,
    "BMP": 6,
    "JPEG2000": 7,
    "AVIF": 8,
    "PPM": 9,
    "TGA": 10,
    "PCX": 11,
}
# The long-term formats; the formats a `Decoder` allows by default.
SUPPORTED_FORMATS: tuple[str, ...] = ("PNG", "JPEG", "WEBP", "GIF")
# Best effort until their removal; see `deprecatedFormats` in image-decoder.nix.
# The wheel build empties this line when the guest is built without them.
DEPRECATED_FORMATS = ("TIFF", "BMP", "JPEG2000", "AVIF", "PPM", "TGA", "PCX")
# The formats compiled into the guest; the upper bound of the formats a
# `Decoder` allows. The wheel's tests check it against the guest.
CEILING_FORMATS: tuple[str, ...] = SUPPORTED_FORMATS + DEPRECATED_FORMATS
# The guest's stack sits first in linear memory; an overflow wraps to just below
# 4 GiB and traps only while memory cannot grow that far.
_MAX_MEMORY_BYTES = 3 << 30
# Guest memory outside image-rs's allocation budget besides the input: the
# guest's 1 MiB stack, static data and allocator overhead, measured at 1-2 MiB.
# The module's initial memory: 18 pages, 27 with the deprecated formats.
_MODULE_MARGIN = 4 << 20
# Upper bound on width and on height. Pillow holds 8 bytes per row outside any
# limit, filled with the GIL held: about 1.3 GiB and 0.4 s for a 1-pixel-wide
# image at the default pixel cap. At this bound, at most 8 MiB and a few ms.
# No supported format but PNG can exceed 65535 per side.
_MAX_SIDE = 1 << 20
# Far above any decode; keeps the epoch deadline exact in a u64 tick count.
_MAX_TIME_S = 86_400


def check_formats(formats: Iterable[str]) -> tuple[str, ...]:
    """Validates allowed formats against the ceiling.

    Returns:
        The formats in their given order, repeated names dropped.

    Raises:
        ValueError: If `formats` is empty or names a format outside
            `CEILING_FORMATS`.

    """
    allowed = tuple(dict.fromkeys(formats))
    if not allowed:
        raise ValueError("At least one image format must be allowed.")
    if outside := [f for f in allowed if f not in CEILING_FORMATS]:
        raise ValueError(
            f"Image formats {outside} are not in the decoder's ceiling: "
            f"{', '.join(CEILING_FORMATS)}."
        )
    return allowed


def _is_number(value: object, types: type | tuple[type, ...]) -> bool:
    return isinstance(value, types) and not isinstance(value, bool)


@dataclass(frozen=True)
class Limits:
    """Limits of one decode.

    `max_pixels` bounds width × height of the image, `max_memory_bytes` the
    guest's linear memory, and `max_time_s` the wall-clock time of the guest.

    Raises:
        ValueError: If `max_pixels` is not an integer in [1, 2^64), the memory
            limit not an integer in (4 MiB, 3 GiB], or the time limit not a
            number in (0, 86400] seconds.

    """

    max_pixels: int = 178_956_970
    max_memory_bytes: int = 2 << 30
    max_time_s: float = 60

    def __post_init__(self) -> None:
        if not (_is_number(self.max_pixels, int) and 0 < self.max_pixels < 1 << 64):
            raise ValueError(f"Invalid max_pixels: {self.max_pixels!r}.")
        if not (
            _is_number(self.max_memory_bytes, int)
            and _MODULE_MARGIN < self.max_memory_bytes <= _MAX_MEMORY_BYTES
        ):
            raise ValueError(f"Invalid max_memory_bytes: {self.max_memory_bytes!r}.")
        if not (
            _is_number(self.max_time_s, (int, float))
            and 0 < self.max_time_s <= _MAX_TIME_S
        ):
            raise ValueError(f"Invalid max_time_s: {self.max_time_s!r}.")


class ImageRejected(ValueError):
    """The input is invalid, not allowed, or exceeds a limit.

    Nothing in its message comes from the input's bytes except the detected
    format's name.

    Attributes:
        reason: Stable code of the rejection, e.g. "pixel_limit".

    """

    def __init__(self, reason: str, message: str) -> None:
        super().__init__(message)
        self.reason = reason


class SandboxError(RuntimeError):
    """A decode's guest returned an invalid result or could not be run.

    `Decoder` construction raises plain `RuntimeError` instead.
    """
