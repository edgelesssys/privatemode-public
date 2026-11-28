# Copyright Edgeless Systems GmbH.
# Copyright contributors to the vLLM project.
#
# Based on Apache-2.0 licensed code from vLLM.
# Modifications by Edgeless Systems GmbH are proprietary.
# See LICENSE and vllm/LICENSE.upstream

import contextlib
from functools import lru_cache
from typing import Any

from PIL import Image, ImageOps

import vllm.envs as envs

# Ceiling for VLLM_ALLOWED_IMAGE_FORMATS, which can narrow it but never widen it.
#
# Audited against Pillow's registered open plugins (python -m PIL / Image.OPEN):
# Allowed: native still-image / raster readers that decode in-process.
# Denied:
#   EPS — may invoke Ghostscript on untrusted PostScript
#   WMF — Windows GDI / stub-handler path
#   BUFR / GRIB / HDF5 — stub drivers requiring external handlers
#   MPEG — identify-only; not a decodable still image
AUDITED_IMAGE_FORMATS: tuple[str, ...] = (
    "AVIF",
    "BLP",
    "BMP",
    "CUR",
    "DCX",
    "DDS",
    "DIB",
    "FITS",
    "FLI",
    "FTEX",
    "GBR",
    "GIF",
    "ICNS",
    "ICO",
    "IM",
    "IMT",
    "IPTC",
    "JPEG",
    "JPEG2000",
    "MCIDAS",
    "MSP",
    "PCD",
    "PCX",
    "PIXAR",
    "PNG",
    "PPM",
    "PSD",
    "QOI",
    "SGI",
    "SPIDER",
    "SUN",
    "TGA",
    "TIFF",
    "WEBP",
    "XBM",
    "XPM",
    "XVTHUMB",
)


@lru_cache
def parse_allowed_image_formats(value: str | None) -> tuple[str, ...]:
    """Parse a comma-separated VLLM_ALLOWED_IMAGE_FORMATS value; None means
    all of `AUDITED_IMAGE_FORMATS`.

    Raises:
        ValueError: If the value names no format, or a format outside
            `AUDITED_IMAGE_FORMATS`.

    """
    if value is None:
        return AUDITED_IMAGE_FORMATS
    formats = tuple(
        dict.fromkeys(name.strip().upper() for name in value.split(",") if name.strip())
    )
    if not formats:
        raise ValueError("VLLM_ALLOWED_IMAGE_FORMATS must name at least one format.")
    if denied := [name for name in formats if name not in AUDITED_IMAGE_FORMATS]:
        raise ValueError(
            f"VLLM_ALLOWED_IMAGE_FORMATS names unsupported formats {denied}. "
            f"Allowed: {', '.join(AUDITED_IMAGE_FORMATS)}."
        )
    return formats


def open_image(fp: Any) -> Image.Image:
    """Open image bytes/files with the serving format allowlist.

    Raises:
        Image.UnidentifiedImageError: If the data is not a valid image in one
            of the allowed formats.

    """
    formats = parse_allowed_image_formats(envs.VLLM_ALLOWED_IMAGE_FORMATS)
    try:
        return Image.open(fp, formats=formats)
    except Image.UnidentifiedImageError as e:
        raise Image.UnidentifiedImageError(
            "Image is invalid or not one of the supported formats: "
            f"{', '.join(formats)}."
        ) from e


def rescale_image_size(
    image: Image.Image, size_factor: float, transpose: int = -1
) -> Image.Image:
    """Rescale the dimensions of an image by a constant factor."""
    new_width = int(image.width * size_factor)
    new_height = int(image.height * size_factor)
    image = image.resize((new_width, new_height))
    if transpose >= 0:
        image = image.transpose(Image.Transpose(transpose))
    return image


def normalize_image(image: Image.Image) -> Image.Image:
    """Normalize EXIF orientation so the pixel data matches visual display."""
    with contextlib.suppress(Exception):
        image = ImageOps.exif_transpose(image)
    return image


def rgba_to_rgb(
    image: Image.Image,
    background_color: tuple[int, int, int] | list[int] = (255, 255, 255),
) -> Image.Image:
    """Convert an RGBA image to RGB with filled background color."""
    assert image.mode == "RGBA"
    converted = Image.new("RGB", image.size, background_color)
    converted.paste(image, mask=image.split()[3])  # 3 is the alpha channel
    return converted


def _has_transparency(image: Image.Image) -> bool:
    """Detect whether an image carries transparency data (RGBA, LA, PA,
    or tRNS chunk in P/L/RGB PNGs)."""
    if image.mode in ("RGBA", "LA", "PA"):
        return True
    return "transparency" in getattr(image, "info", {})


def convert_image_mode(
    image: Image.Image,
    to_mode: str,
    background_color: tuple[int, int, int] | list[int] = (255, 255, 255),
) -> Image.Image:
    if image.mode == to_mode:
        return image

    if to_mode == "RGB" and _has_transparency(image):
        if image.mode != "RGBA":
            image = image.convert("RGBA")
        return rgba_to_rgb(image, background_color)

    return image.convert(to_mode)
