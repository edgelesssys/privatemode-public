/* AVIF through libavif with dav1d; libavif (with libyuv) converts the first
 * image to 8-bit RGB. Decoder settings as Pillow's _avif.c: one thread, the
 * clap and pixi strictness checks off. */
#include <stdlib.h>

#include <avif/avif.h>

#include "shim.h"

static int status(avifResult r) {
    switch (r) {
    case AVIF_RESULT_OK:
        return SHIM_OK;
    case AVIF_RESULT_OUT_OF_MEMORY:
        return SHIM_NO_MEMORY;
    case AVIF_RESULT_NOT_IMPLEMENTED:
    case AVIF_RESULT_UNSUPPORTED_DEPTH:
        return SHIM_UNSUPPORTED;
    default:
        return SHIM_INVALID;
    }
}

/* irot/imir as the EXIF orientation that undoes them. */
static uint32_t orientation(const avifImage *image) {
    uint8_t axis = image->imir.axis;
    int imir = image->transformFlags & AVIF_TRANSFORM_IMIR;
    if (image->transformFlags & AVIF_TRANSFORM_IROT) {
        switch (image->irot.angle) {
        case 1: return imir ? (axis ? 7 : 5) : 8;
        case 2: return imir ? (axis ? 4 : 2) : 3;
        case 3: return imir ? (axis ? 5 : 7) : 6;
        }
    }
    return imir ? (axis ? 2 : 4) : 1;
}

int shim_avif_open(const uint8_t *data, size_t len, void **dec, shim_info *info) {
    avifDecoder *d = avifDecoderCreate();
    avifResult r;
    if (!d)
        return SHIM_NO_MEMORY;
    d->maxThreads = 1;
    d->strictFlags &= ~(AVIF_STRICT_CLAP_VALID | AVIF_STRICT_PIXI_REQUIRED);
    r = avifDecoderSetIOMemory(d, data, len);
    if (r == AVIF_RESULT_OK)
        r = avifDecoderParse(d);
    if (r != AVIF_RESULT_OK) {
        avifDecoderDestroy(d);
        return status(r);
    }
    info->width = d->image->width;
    info->height = d->image->height;
    info->layout = d->alphaPresent                           ? SHIM_RGBA8
                   : d->image->yuvFormat == AVIF_PIXEL_FORMAT_YUV400 ? SHIM_L8
                                                                     : SHIM_RGB8;
    info->orientation = orientation(d->image);
    *dec = d;
    return SHIM_OK;
}

int shim_avif_read(void *dec, uint8_t *buf, size_t len) {
    avifDecoder *d = dec;
    uint32_t width = d->image->width, height = d->image->height;
    avifRGBImage rgb;
    avifResult r = avifDecoderNthImage(d, 0);
    if (r != AVIF_RESULT_OK)
        return status(r);
    if (d->image->width != width || d->image->height != height)
        return SHIM_INVALID;
    avifRGBImageSetDefaults(&rgb, d->image);
    rgb.depth = 8;
    rgb.format = d->alphaPresent                                  ? AVIF_RGB_FORMAT_RGBA
                 : d->image->yuvFormat == AVIF_PIXEL_FORMAT_YUV400 ? AVIF_RGB_FORMAT_GRAY
                                                                   : AVIF_RGB_FORMAT_RGB;
    rgb.rowBytes = width * avifRGBImagePixelSize(&rgb);
    if ((uint64_t)rgb.rowBytes * height != len)
        return SHIM_INVALID;
    rgb.pixels = buf;
    return status(avifImageYUVToRGB(d->image, &rgb));
}

void shim_avif_close(void *dec) { avifDecoderDestroy(dec); }
