/* C decoders behind src/deprecated/cdec.rs. Per format: open parses the
 * header and fills the info; read decodes into a caller buffer of
 * width * height * bytes per pixel, rows top to bottom in stored order; close
 * frees the decoder. open sets *dec only on success. The input must outlive
 * the decoder. */
#pragma once
#include <stddef.h>
#include <stdint.h>

enum {
  SHIM_OK = 0,
  SHIM_INVALID = 1,
  SHIM_UNSUPPORTED = 2,
  SHIM_NO_MEMORY = 3
};
enum { SHIM_L8 = 1, SHIM_RGB8 = 2, SHIM_RGBA8 = 3 };

typedef struct {
  uint32_t width, height;
  /* SHIM_L8, SHIM_RGB8 or SHIM_RGBA8; RGBA not premultiplied */
  uint32_t layout;
  uint32_t orientation; /* EXIF value 1 to 8, to apply after read */
} shim_info;

/* budget: bytes for libtiff's own allocation limits. */
int shim_tiff_open(const uint8_t* data, size_t len, uint64_t budget, void** dec,
                   shim_info* info);
int shim_tiff_read(void* dec, uint8_t* buf, size_t len);
void shim_tiff_close(void* dec);

int shim_avif_open(const uint8_t* data, size_t len, void** dec,
                   shim_info* info);
int shim_avif_read(void* dec, uint8_t* buf, size_t len);
void shim_avif_close(void* dec);
