//! Image decoder guest. The ABI and behaviour are documented in `abi.rs`.

mod abi;
#[cfg(feature = "deprecated")]
mod deprecated;

use std::alloc::Layout as AllocLayout;
use std::io::Cursor;

use abi::{DecodeResult, Format, Layout, Params, Reason, Status};
use image::metadata::Orientation;
use image::{ColorType, DynamicImage, ImageDecoder, ImageError, ImageFormat, ImageReader, Limits};

#[no_mangle]
pub extern "C" fn alloc(len: u32) -> u32 {
    match AllocLayout::from_size_align(len.max(1) as usize, 8) {
        // SAFETY: the layout has a non-zero size.
        Ok(layout) => unsafe { std::alloc::alloc(layout) as usize as u32 },
        Err(_) => 0,
    }
}

#[no_mangle]
pub extern "C" fn decode(in_off: u32, in_len: u32, params_off: u32, result_off: u32) -> u32 {
    if in_len > i32::MAX as u32
        || !in_memory(in_off, in_len)
        || !in_memory(params_off, size_of::<Params>() as u32)
        || !in_memory(result_off, size_of::<DecodeResult>() as u32)
    {
        return 1;
    }
    // SAFETY: the ranges lie in linear memory, which is all addressable, and
    // in_len is at most isize::MAX; the host placed them in separate
    // allocations from `alloc`.
    let (input, params) = unsafe {
        (
            std::slice::from_raw_parts(in_off as usize as *const u8, in_len as usize),
            std::ptr::read_unaligned(params_off as usize as *const Params),
        )
    };
    // Shadows `detect`: the match below stays the code it is without the
    // feature, which keeps that build byte-identical.
    #[cfg(feature = "deprecated")]
    let detect = |data| detect(data).or_else(|| deprecated::detect(data, params.allowed_formats));
    let result = match detect(input) {
        None => rejected(Reason::Unsupported, 0),
        Some(format) => match decode_image(input, format, &params) {
            Ok(image) => decoded(format, image),
            Err(reason) => rejected(reason, format as u32),
        },
    };
    // SAFETY: as above.
    unsafe { std::ptr::write_unaligned(result_off as usize as *mut DecodeResult, result) };
    0
}

fn in_memory(off: u32, len: u32) -> bool {
    let memory_len = core::arch::wasm32::memory_size::<0>() as u64 * 65536;
    off != 0 && u64::from(off) + u64::from(len) <= memory_len
}

fn detect(data: &[u8]) -> Option<Format> {
    Some(match image::guess_format(data).ok()? {
        ImageFormat::Png => Format::Png,
        ImageFormat::Jpeg => Format::Jpeg,
        ImageFormat::WebP => Format::Webp,
        ImageFormat::Gif => Format::Gif,
        ImageFormat::Tiff => Format::Tiff,
        ImageFormat::Bmp => Format::Bmp,
        ImageFormat::Avif => Format::Avif,
        ImageFormat::Pnm => Format::Ppm,
        _ => return None,
    })
}

/// Opens the format decoder, which parses the header.
fn open(data: &[u8], format: Format, limits: Limits) -> Result<Box<dyn ImageDecoder + '_>, Reason> {
    let image_format = match format {
        Format::Png => ImageFormat::Png,
        Format::Jpeg => ImageFormat::Jpeg,
        Format::Webp => ImageFormat::WebP,
        Format::Gif => ImageFormat::Gif,
        #[cfg(feature = "deprecated")]
        _ => return deprecated::open(data, format, &limits),
        #[cfg(not(feature = "deprecated"))]
        _ => return Err(Reason::Unsupported),
    };
    let mut reader = ImageReader::with_format(Cursor::new(data), image_format);
    reader.limits(limits);
    Ok(Box::new(reader.into_decoder()?))
}

struct Decoded {
    width: u32,
    height: u32,
    layout: Layout,
    pixels: Vec<u8>,
}

fn decode_image(data: &[u8], format: Format, params: &Params) -> Result<Decoded, Reason> {
    if params.allowed_formats & format.bit() == 0 {
        return Err(Reason::FormatNotAllowed);
    }
    let mut limits = Limits::no_limits();
    limits.max_alloc = Some(params.alloc_budget);
    let mut decoder = open(data, format, limits.clone())?;

    let (width, height) = decoder.dimensions();
    check_pixels(width, height, params)?;
    if width == 0 || height == 0 {
        return Err(Reason::InvalidData);
    }
    let color = decoder.color_type();
    let mut has_alpha = color.has_alpha();
    if format == Format::Gif {
        let (frame_width, frame_height, transparent) = gif_first_frame(data)?;
        check_pixels(frame_width, frame_height, params)?;
        has_alpha = transparent;
    }
    let layout = match (color.has_color(), has_alpha) {
        (_, true) => Layout::Rgba8,
        (true, false) => Layout::Rgb8,
        (false, false) => Layout::L8,
    };
    let orientation = decoder.orientation()?;

    reserve_buffers(
        &mut limits,
        decoder.total_bytes(),
        (u64::from(width) * u64::from(height)).saturating_mul(bytes_per_pixel(layout)),
        color != color_type(layout),
        matches!(
            orientation,
            Orientation::Rotate90
                | Orientation::Rotate270
                | Orientation::Rotate90FlipH
                | Orientation::Rotate270FlipH
        ),
    )?;
    decoder.set_limits(limits)?;

    let image = DynamicImage::from_decoder(decoder)?;
    let mut image = match layout {
        Layout::L8 => DynamicImage::from(image.into_luma8()),
        Layout::Rgb8 => DynamicImage::from(image.into_rgb8()),
        Layout::Rgba8 => DynamicImage::from(image.into_rgba8()),
    };
    image.apply_orientation(orientation);
    Ok(Decoded {
        width: image.width(),
        height: image.height(),
        layout,
        pixels: image.into_bytes(),
    })
}

fn check_pixels(width: u32, height: u32, params: &Params) -> Result<(), Reason> {
    if u64::from(width) * u64::from(height) > params.max_pixels || width.max(height) > abi::MAX_SIDE
    {
        return Err(Reason::PixelLimit);
    }
    Ok(())
}

/// Width, height and transparency of the first frame, read with the gif crate
/// image-rs uses. image-rs reports only the screen, which the frame can exceed.
fn gif_first_frame(data: &[u8]) -> Result<(u32, u32, bool), Reason> {
    let mut gif = gif::DecodeOptions::new()
        .read_info(data)
        .map_err(|_| Reason::InvalidData)?;
    let frame = gif
        .next_frame_info()
        .map_err(|_| Reason::InvalidData)?
        .ok_or(Reason::InvalidData)?;
    Ok((
        frame.width.into(),
        frame.height.into(),
        frame.transparent.is_some(),
    ))
}

/// Checks that the buffers live at the same time after decoding fit the
/// budget: the decoded image and its conversion to the layout, then the
/// converted image and its rotated copy. Reserves the decoded image and leaves
/// the decoder the rest, as ImageReader::decode does; from_decoder counts none
/// of them.
fn reserve_buffers(
    limits: &mut Limits,
    decoded: u64,
    out: u64,
    converts: bool,
    rotates: bool,
) -> Result<(), ImageError> {
    let mut peak = decoded;
    if converts {
        peak = decoded.saturating_add(out);
    }
    if rotates {
        peak = peak.max(out.saturating_mul(2));
    }
    limits.clone().reserve(peak)?;
    limits.reserve(decoded)
}

fn bytes_per_pixel(layout: Layout) -> u64 {
    match layout {
        Layout::L8 => 1,
        Layout::Rgb8 => 3,
        Layout::Rgba8 => 4,
    }
}

fn color_type(layout: Layout) -> ColorType {
    match layout {
        Layout::L8 => ColorType::L8,
        Layout::Rgb8 => ColorType::Rgb8,
        Layout::Rgba8 => ColorType::Rgba8,
    }
}

impl From<ImageError> for Reason {
    fn from(err: ImageError) -> Self {
        match err {
            ImageError::Limits(_) => Reason::OutOfMemory,
            ImageError::Unsupported(_) => Reason::Unsupported,
            _ => Reason::InvalidData,
        }
    }
}

fn rejected(reason: Reason, format: u32) -> DecodeResult {
    DecodeResult {
        status: Status::Rejected as u32,
        reason: reason as u32,
        format,
        width: 0,
        height: 0,
        layout: 0,
        pixel_off: 0,
        pixel_len: 0,
    }
}

/// Leaks the pixels: they stay in guest memory until the instance is dropped.
fn decoded(format: Format, image: Decoded) -> DecodeResult {
    let pixels = image.pixels.leak();
    DecodeResult {
        status: Status::Decoded as u32,
        reason: 0,
        format: format as u32,
        width: image.width,
        height: image.height,
        layout: image.layout as u32,
        pixel_off: pixels.as_ptr() as usize as u32,
        pixel_len: pixels.len() as u32,
    }
}
