//! The C decoders of `csrc/shim.h` behind `image::ImageDecoder`.

use std::ffi::c_void;

use image::error::{
    DecodingError, ImageFormatHint, LimitError, LimitErrorKind, UnsupportedError,
    UnsupportedErrorKind,
};
use image::metadata::Orientation;
use image::{ColorType, ImageDecoder, ImageError, ImageResult, Limits};

// shim.h's status and layout codes.
const SHIM_OK: i32 = 0;
const SHIM_INVALID: i32 = 1;
const SHIM_UNSUPPORTED: i32 = 2;
const SHIM_NO_MEMORY: i32 = 3;
const SHIM_L8: u32 = 1;
const SHIM_RGB8: u32 = 2;
const SHIM_RGBA8: u32 = 3;

/// shim.h's `shim_info`.
#[repr(C)]
#[derive(Default)]
struct Info {
    width: u32,
    height: u32,
    layout: u32,
    orientation: u32,
}

type Read = unsafe extern "C" fn(*mut c_void, *mut u8, usize) -> i32;
type Close = unsafe extern "C" fn(*mut c_void);

extern "C" {
    fn shim_tiff_open(
        data: *const u8,
        len: usize,
        budget: u64,
        dec: *mut *mut c_void,
        info: *mut Info,
    ) -> i32;
    fn shim_tiff_read(dec: *mut c_void, buf: *mut u8, len: usize) -> i32;
    fn shim_tiff_close(dec: *mut c_void);
    fn shim_avif_open(data: *const u8, len: usize, dec: *mut *mut c_void, info: *mut Info) -> i32;
    fn shim_avif_read(dec: *mut c_void, buf: *mut u8, len: usize) -> i32;
    fn shim_avif_close(dec: *mut c_void);
}

/// An opened C decoder: the header is parsed, the pixels are decoded by
/// `read_image`. Borrows the input for its lifetime.
pub struct CDecoder<'a> {
    name: &'static str,
    dec: *mut c_void,
    read: Read,
    close: Close,
    info: Info,
    color: ColorType,
    _data: std::marker::PhantomData<&'a [u8]>,
}

impl<'a> CDecoder<'a> {
    pub fn tiff(data: &'a [u8], limits: &Limits) -> ImageResult<Self> {
        let budget = limits.max_alloc.unwrap_or(u64::MAX);
        let mut dec = std::ptr::null_mut();
        let mut info = Info::default();
        // SAFETY: the shim reads `data` until shim_tiff_close.
        let code =
            unsafe { shim_tiff_open(data.as_ptr(), data.len(), budget, &mut dec, &mut info) };
        Self::new("TIFF", code, dec, info, shim_tiff_read, shim_tiff_close)
    }

    pub fn avif(data: &'a [u8]) -> ImageResult<Self> {
        let mut dec = std::ptr::null_mut();
        let mut info = Info::default();
        // SAFETY: as for TIFF.
        let code = unsafe { shim_avif_open(data.as_ptr(), data.len(), &mut dec, &mut info) };
        Self::new("AVIF", code, dec, info, shim_avif_read, shim_avif_close)
    }

    fn new(
        name: &'static str,
        code: i32,
        dec: *mut c_void,
        info: Info,
        read: Read,
        close: Close,
    ) -> ImageResult<Self> {
        if code != SHIM_OK {
            return Err(error(name, code));
        }
        let color = match info.layout {
            SHIM_L8 => ColorType::L8,
            SHIM_RGB8 => ColorType::Rgb8,
            SHIM_RGBA8 => ColorType::Rgba8,
            _ => {
                // SAFETY: opened, closed once.
                unsafe { close(dec) };
                return Err(error(name, SHIM_INVALID));
            }
        };
        Ok(Self {
            name,
            dec,
            read,
            close,
            info,
            color,
            _data: std::marker::PhantomData,
        })
    }
}

/// Maps a shim.h status to the image-rs error kind the guest's reasons use.
fn error(name: &'static str, code: i32) -> ImageError {
    let hint = ImageFormatHint::Name(name.into());
    match code {
        SHIM_UNSUPPORTED => ImageError::Unsupported(UnsupportedError::from_format_and_kind(
            hint.clone(),
            UnsupportedErrorKind::Format(hint),
        )),
        SHIM_NO_MEMORY => {
            ImageError::Limits(LimitError::from_kind(LimitErrorKind::InsufficientMemory))
        }
        _ => ImageError::Decoding(DecodingError::from_format_hint(hint)),
    }
}

impl Drop for CDecoder<'_> {
    fn drop(&mut self) {
        // SAFETY: opened, closed once.
        unsafe { (self.close)(self.dec) };
    }
}

impl ImageDecoder for CDecoder<'_> {
    fn dimensions(&self) -> (u32, u32) {
        (self.info.width, self.info.height)
    }

    fn color_type(&self) -> ColorType {
        self.color
    }

    fn orientation(&mut self) -> ImageResult<Orientation> {
        Ok(
            Orientation::from_exif(self.info.orientation as u8)
                .unwrap_or(Orientation::NoTransforms),
        )
    }

    fn read_image(self, buf: &mut [u8]) -> ImageResult<()> {
        assert_eq!(buf.len() as u64, self.total_bytes());
        // SAFETY: the shim writes exactly total_bytes into buf.
        match unsafe { (self.read)(self.dec, buf.as_mut_ptr(), buf.len()) } {
            SHIM_OK => Ok(()),
            code => Err(error(self.name, code)),
        }
    }

    fn read_image_boxed(self: Box<Self>, buf: &mut [u8]) -> ImageResult<()> {
        (*self).read_image(buf)
    }
}
