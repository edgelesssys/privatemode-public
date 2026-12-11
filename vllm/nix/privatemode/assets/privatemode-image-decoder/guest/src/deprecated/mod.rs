//! The deprecated formats, best effort. Removing them deletes this module,
//! `csrc` and the `deprecated` feature; see `deprecatedFormats` in
//! image-decoder.nix for the full list.
//!
//! Detection, only for input image-rs recognises as no format at all: JPEG
//! 2000 and PCX by the signatures their decoder crates register with image-rs;
//! then TGA, which has no signature, if allowed. image-rs detects TIFF, BMP,
//! AVIF and PNM itself.

mod cdec;

use std::io::Cursor;

use image::{ImageDecoder, ImageError, ImageFormat, ImageReader, Limits};

use crate::abi::{Format, Reason};

/// hayro-jpeg2000's `JP2_MAGIC` and `CODESTREAM_MAGIC`.
const JPEG2000_SIGNATURES: [&[u8]; 2] = [b"\x00\x00\x00\x0C\x6A\x50\x20\x20", b"\xFF\x4F\xFF\x51"];

pub fn detect(data: &[u8], allowed_formats: u32) -> Option<Format> {
    if image::guess_format(data).is_ok() {
        return None;
    }
    if JPEG2000_SIGNATURES.iter().any(|s| data.starts_with(s)) {
        return Some(Format::Jpeg2000);
    }
    // image-extras' detection hook: 0x0A, then a version of 0 to 7.
    if let [0x0A, version, ..] = data {
        if version & 0xF8 == 0 {
            return Some(Format::Pcx);
        }
    }
    (allowed_formats & Format::Tga.bit() != 0).then_some(Format::Tga)
}

/// Opens the decoder of a deprecated format.
pub fn open<'a>(
    data: &'a [u8],
    format: Format,
    limits: &Limits,
) -> Result<Box<dyn ImageDecoder + 'a>, Reason> {
    let image_format = match format {
        Format::Bmp => ImageFormat::Bmp,
        Format::Ppm => ImageFormat::Pnm,
        Format::Tga => ImageFormat::Tga,
        Format::Tiff => return Ok(Box::new(cdec::CDecoder::tiff(data, limits)?)),
        Format::Avif => return Ok(Box::new(cdec::CDecoder::avif(data)?)),
        Format::Jpeg2000 => {
            return Ok(Box::new(
                hayro_jpeg2000::Image::new(data, &hayro_jpeg2000::DecodeSettings::default())
                    .map_err(ImageError::from)?,
            ))
        }
        Format::Pcx => {
            return Ok(Box::new(image_extras::pcx::PCXDecoder::new(Cursor::new(
                data,
            ))?))
        }
        _ => return Err(Reason::Unsupported),
    };
    let mut reader = ImageReader::with_format(Cursor::new(data), image_format);
    reader.limits(limits.clone());
    Ok(Box::new(reader.into_decoder()?))
}
