//! Host-guest ABI of decode.wasm. Single source of truth for both sides.
//!
//! The guest is a wasm32 module without imports (but see "Deprecated
//! formats"). Offsets and lengths are u32 offsets into the exported `memory`.
//! Blocks are little-endian with the fixed offsets below, no padding between
//! fields and no alignment requirement. There is no version field: host and
//! guest ship in one wheel and are built together.
//!
//! Exports:
//!   alloc(len: u32) -> u32
//!       Allocates max(len, 1) bytes, 8-byte aligned; 0 if out of memory.
//!   decode(in_off: u32, in_len: u32, params_off: u32, result_off: u32) -> u32
//!       Decodes in_len bytes at in_off under the Params at params_off and
//!       fills the DecodeResult at result_off. 0: the result is valid. 1: an
//!       offset is 0, in_len is over 2^31 - 1 or a range does not lie in
//!       memory; nothing was written. Each range must be a separate
//!       allocation from `alloc`; the guest checks nothing more.
//!
//! Per image: alloc the input, the Params and the DecodeResult; write input
//! and Params; decode; read the result and the pixels. One decode per
//! instance; the instance is then dropped.
//!
//! Behaviour, in this order:
//! 1. Detect the format from the leading bytes with image-rs's signatures.
//!    The first match is final, also when its decoder then fails. No match,
//!    or a format outside the Format list: Unsupported, format 0. No match at
//!    all, with the deprecated formats: their rules below.
//! 2. Its bit not in allowed_formats: FormatNotAllowed. Not compiled into
//!    this module: Unsupported.
//! 3. Parse the header. width × height over max_pixels, or a width or height
//!    over MAX_SIDE: PixelLimit; then a width or height of 0: InvalidData.
//!    GIF: the first frame's size against both too.
//! 4. Check the output buffers (decoded image, layout conversion, rotated
//!    copy) against alloc_budget, give the decoder what the decoded image
//!    leaves of it, and decode the first frame.
//! 5. Convert to the layout and apply the EXIF orientation.
//!
//! The layout follows the file: grey without transparency L8; colour (also
//! palette, CMYK, YCbCr) without transparency RGB8; anything with an alpha
//! channel or transparent colour RGBA8. GIF: RGBA8 if the first frame has a
//! transparent index, else RGB8, where pixels outside the first frame are
//! black. 16-bit samples are scaled to 8 bit by image-rs.
//!
//! Deprecated formats (feature `deprecated`, src/deprecated; removed with
//! them): the module is wasm32-wasip1, imports wasi_snapshot_preview1.random_get
//! and exports `_initialize`, to be called once before anything else. Input
//! image-rs matches no signature for is JPEG 2000 or PCX by their signatures,
//! else TGA if its bit is allowed. TIFF and AVIF samples are converted to
//! 8 bit by libtiff and libavif.

/// Written by the host. Read once at the start of `decode`.
#[repr(C)]
pub struct Params {
    /// 0: width × height above this are rejected; 0 rejects every image.
    pub max_pixels: u64,
    /// 8: bytes; image-rs's `Limits::max_alloc`. It bounds the output
    /// buffers and only some decoder allocations: GIF's frame buffer; PNG's
    /// metadata, counted against the whole budget, not the remainder. JPEG
    /// and WebP do not count against it. Guest memory is the real bound.
    pub alloc_budget: u64,
    /// 16: bit `id - 1` set = Format `id` allowed.
    pub allowed_formats: u32,
    /// 20: ignored.
    pub padding: u32,
} // 24 bytes

/// Written by the guest. All fields are untrusted for the host.
#[repr(C)]
pub struct DecodeResult {
    /// 0: Status.
    pub status: u32,
    /// 4: Reason; 0 if decoded.
    pub reason: u32,
    /// 8: detected Format id; 0 if none.
    pub format: u32,
    /// 12: after orientation; 0 if rejected.
    pub width: u32,
    /// 16: after orientation; 0 if rejected.
    pub height: u32,
    /// 20: Layout; 0 if rejected.
    pub layout: u32,
    /// 24: pixels, rows top to bottom without padding; 0 if rejected.
    pub pixel_off: u32,
    /// 28: width × height × bytes per pixel; 0 if rejected.
    pub pixel_len: u32,
} // 32 bytes

const _: () = assert!(size_of::<Params>() == 24 && size_of::<DecodeResult>() == 32);

/// Fixed bound on width and on height, before decoding: the host holds about
/// 8 bytes per row of the result outside the guest's limits.
pub const MAX_SIDE: u32 = 1 << 20;

#[repr(u32)]
pub enum Status {
    Decoded = 0,
    Rejected = 1,
}

/// Rejections of the input.
#[repr(u32)]
pub enum Reason {
    /// The detected format's bit is not in allowed_formats.
    FormatNotAllowed = 1,
    /// No format detected; a format not compiled in; or a variant the format
    /// decoder does not implement (image-rs `Unsupported`).
    Unsupported = 2,
    /// The format decoder failed (malformed, truncated, no frame), or a width
    /// or height of 0.
    InvalidData = 3,
    /// Over max_pixels or MAX_SIDE. Not caught: lossy WebP in a VP8X container whose VP8
    /// frame is larger than the canvas; image-webp decodes the frame at its
    /// own size before it compares the two (InvalidData, or a trap).
    PixelLimit = 4,
    /// Over alloc_budget, or any other image-rs `Limits` error: a PNG whose
    /// output exceeds 2^31 - 1 bytes ends here while its header is parsed,
    /// before the PixelLimit check. Running out of guest memory is a trap
    /// instead.
    OutOfMemory = 5,
}

/// Pillow's names, as `VLLM_ALLOWED_IMAGE_FORMATS` uses them. The ids of all
/// 11 documented formats are fixed, also of those not compiled in.
#[repr(u32)]
#[derive(Clone, Copy, PartialEq)]
#[allow(dead_code)]
pub enum Format {
    Png = 1,
    Jpeg = 2,
    Webp = 3,
    Gif = 4,
    Tiff = 5,
    Bmp = 6,
    Jpeg2000 = 7,
    Avif = 8,
    Ppm = 9,
    Tga = 10,
    Pcx = 11,
}

impl Format {
    pub fn bit(self) -> u32 {
        1 << (self as u32 - 1)
    }
}

#[repr(u32)]
#[derive(Clone, Copy)]
pub enum Layout {
    /// 1 byte per pixel: grey.
    L8 = 1,
    /// 3 bytes per pixel: R, G, B.
    Rgb8 = 2,
    /// 4 bytes per pixel: R, G, B, A (not premultiplied).
    Rgba8 = 3,
}
