/* TIFF through libtiff's RGBA reader (tif_getimage.c), first directory only.
 * libtiff decides every pixel conversion but alpha, which is kept straight;
 * this file opens the input from memory under libtiff's own allocation
 * limits and repacks the raster into the layout. */
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <tiffio.h>

#include "shim.h"

/* Raster rows per TIFFRGBAImageGet call: whole strips or tiles, at least
 * this many pixels. */
#define BAND_PIXELS (1u << 20)

typedef struct {
    const uint8_t *data;
    uint64_t len, pos;
    TIFF *tif;
    TIFFRGBAImage img;
    uint64_t budget;
    uint32_t layout;
    int straight;
} tiff_dec;

static tmsize_t s_read(thandle_t h, void *buf, tmsize_t n) {
    tiff_dec *d = h;
    uint64_t avail = d->pos < d->len ? d->len - d->pos : 0;
    if (n < 0)
        return -1;
    if ((uint64_t)n > avail)
        n = (tmsize_t)avail;
    memcpy(buf, d->data + d->pos, (size_t)n);
    d->pos += (uint64_t)n;
    return n;
}
static tmsize_t s_write(thandle_t h, void *buf, tmsize_t n) {
    (void)h; (void)buf; (void)n;
    return -1;
}
static toff_t s_seek(thandle_t h, toff_t off, int whence) {
    tiff_dec *d = h;
    uint64_t base = whence == SEEK_SET ? 0 : whence == SEEK_CUR ? d->pos : d->len;
    if (off > UINT64_MAX - base)
        return (toff_t)-1;
    d->pos = base + off;
    return d->pos;
}
static int s_close(thandle_t h) { (void)h; return 0; }
static toff_t s_size(thandle_t h) { return ((tiff_dec *)h)->len; }
/* Safe while no linked codec writes its raw buffer in place: JBIG does, so
 * image-decoder.nix keeps it off. */
static int s_map(thandle_t h, void **base, toff_t *size) {
    tiff_dec *d = h;
    *base = (void *)d->data;
    *size = d->len;
    return 1;
}
static void s_unmap(thandle_t h, void *base, toff_t size) { (void)h; (void)base; (void)size; }

static int quiet(TIFF *t, void *ud, const char *mod, const char *fmt, va_list ap) {
    (void)t; (void)ud; (void)mod; (void)fmt; (void)ap;
    return 1;
}

/* libtiff's allocators, linked with --wrap (image-decoder.nix). libtiff leaves
 * some tag arrays NULL after a refused allocation and carries on, and a read
 * through NULL does not trap in this guest. */
void *__real__TIFFmallocExt(TIFF *t, tmsize_t s);
void *__real__TIFFcallocExt(TIFF *t, tmsize_t n, tmsize_t s);
void *__real__TIFFreallocExt(TIFF *t, void *p, tmsize_t s);
void *__wrap__TIFFmallocExt(TIFF *t, tmsize_t s) {
    void *p = __real__TIFFmallocExt(t, s);
    if (!p && s > 0)
        __builtin_trap();
    return p;
}
void *__wrap__TIFFcallocExt(TIFF *t, tmsize_t n, tmsize_t s) {
    void *p = __real__TIFFcallocExt(t, n, s);
    if (!p && n > 0 && s > 0)
        __builtin_trap();
    return p;
}
void *__wrap__TIFFreallocExt(TIFF *t, void *p, tmsize_t s) {
    void *q = __real__TIFFreallocExt(t, p, s);
    if (!q && s > 0)
        __builtin_trap();
    return q;
}

static TIFF *open_mem(tiff_dec *d, uint64_t budget) {
    tmsize_t limit = budget > SIZE_MAX / 2 ? (tmsize_t)(SIZE_MAX / 2) : (tmsize_t)budget;
    TIFFOpenOptions *o = TIFFOpenOptionsAlloc();
    TIFF *t;
    if (!o)
        return NULL;
    TIFFOpenOptionsSetMaxSingleMemAlloc(o, limit);
    TIFFOpenOptionsSetMaxCumulatedMemAlloc(o, limit);
    TIFFOpenOptionsSetErrorHandlerExtR(o, quiet, NULL);
    TIFFOpenOptionsSetWarningHandlerExtR(o, quiet, NULL);
    t = TIFFClientOpenExt("mem", "r", d, s_read, s_write, s_seek, s_close, s_size, s_map, s_unmap,
                          o);
    TIFFOpenOptionsFree(o);
    return t;
}

int shim_tiff_open(const uint8_t *data, size_t len, uint64_t budget, void **dec, shim_info *info) {
    char emsg[1024];
    tiff_dec *d = calloc(1, sizeof *d);
    TIFFRGBAImage *img;
    uint16_t n_extra, *extra;
    int rc = SHIM_UNSUPPORTED;
    if (!d)
        return SHIM_NO_MEMORY;
    d->data = data;
    d->len = len;
    d->budget = budget;
    d->tif = open_mem(d, budget);
    if (!d->tif) {
        free(d);
        return SHIM_INVALID;
    }
    img = &d->img;
    /* The RGBA reader premultiplies unassociated alpha and passes associated
     * alpha through; declared associated, straight values come out as stored. */
    if (!TIFFGetField(d->tif, TIFFTAG_EXTRASAMPLES, &n_extra, &extra))
        n_extra = 0;
    /* NULL if libtiff's copy failed to allocate. */
    if (n_extra && !extra) {
        rc = SHIM_NO_MEMORY;
        goto fail;
    }
    if (n_extra && extra[0] == EXTRASAMPLE_UNASSALPHA) {
        uint16_t *assoc = malloc(n_extra * sizeof *assoc);
        if (!assoc) {
            rc = SHIM_NO_MEMORY;
            goto fail;
        }
        memcpy(assoc, extra, n_extra * sizeof *assoc);
        assoc[0] = EXTRASAMPLE_ASSOCALPHA;
        d->straight = TIFFSetField(d->tif, TIFFTAG_EXTRASAMPLES, n_extra, assoc);
        free(assoc);
        if (!d->straight)
            goto fail;
    }
    if (!TIFFRGBAImageOK(d->tif, emsg) || !TIFFRGBAImageBegin(img, d->tif, 1, emsg))
        goto fail;
    info->width = img->width;
    info->height = img->height;
    info->orientation = img->orientation;
    /* Stored row order; the guest applies the orientation. libtiff's own
     * handling only flips. */
    img->orientation = img->req_orientation = ORIENTATION_TOPLEFT;
    if (img->alpha)
        d->layout = SHIM_RGBA8;
    else if (img->photometric == PHOTOMETRIC_MINISBLACK || img->photometric == PHOTOMETRIC_MINISWHITE)
        d->layout = SHIM_L8;
    else
        d->layout = SHIM_RGB8;
    info->layout = d->layout;
    *dec = d;
    return SHIM_OK;
fail:
    TIFFClose(d->tif);
    free(d);
    return rc;
}

static uint8_t unpremultiply(uint32_t p, uint32_t a) {
    uint32_t v = a ? (p * 255 + a / 2) / a : 0;
    return v > 255 ? 255 : (uint8_t)v;
}

int shim_tiff_read(void *dec, uint8_t *buf, size_t len) {
    tiff_dec *d = dec;
    TIFFRGBAImage *img = &d->img;
    uint32_t w = img->width, h = img->height, unit = 0, band, row;
    unsigned bpp = d->layout == SHIM_L8 ? 1 : d->layout == SHIM_RGB8 ? 3 : 4;
    uint64_t raster_bytes;
    uint32_t *raster;

    if ((uint64_t)w * h * bpp != len)
        return SHIM_INVALID;
    /* libtiff refuses a strip or tile above its single-allocation limit only
     * after the raster exists. */
    if ((TIFFIsTiled(d->tif) ? TIFFTileSize64(d->tif) : TIFFStripSize64(d->tif)) > d->budget)
        return SHIM_NO_MEMORY;
    if (TIFFIsTiled(d->tif))
        TIFFGetField(d->tif, TIFFTAG_TILELENGTH, &unit);
    else
        TIFFGetFieldDefaulted(d->tif, TIFFTAG_ROWSPERSTRIP, &unit);
    if (!unit || unit > h)
        unit = h;
    band = unit;
    if ((uint64_t)w * unit < BAND_PIXELS)
        band = unit * (uint32_t)(BAND_PIXELS / ((uint64_t)w * unit));
    if (band > h)
        band = h;
    raster_bytes = (uint64_t)w * band * 4;
    raster = raster_bytes > SIZE_MAX ? NULL : malloc((size_t)raster_bytes);
    if (!raster)
        return SHIM_NO_MEMORY;
    for (row = 0; row < h; row += band) {
        uint32_t n = h - row < band ? h - row : band;
        const uint32_t *p = raster;
        uint8_t *o = buf + (size_t)row * w * bpp;
        img->row_offset = (int)row;
        if (!TIFFRGBAImageGet(img, raster, w, n)) {
            free(raster);
            return SHIM_INVALID;
        }
        for (size_t i = 0; i < (size_t)w * n; i++, p++, o += bpp) {
            uint32_t v = *p, a = TIFFGetA(v);
            if (bpp == 1) {
                o[0] = TIFFGetR(v);
            } else if (bpp == 3 || a == 255 || d->straight) {
                o[0] = TIFFGetR(v);
                o[1] = TIFFGetG(v);
                o[2] = TIFFGetB(v);
            } else {
                o[0] = unpremultiply(TIFFGetR(v), a);
                o[1] = unpremultiply(TIFFGetG(v), a);
                o[2] = unpremultiply(TIFFGetB(v), a);
            }
            if (bpp == 4)
                o[3] = a;
        }
    }
    free(raster);
    return SHIM_OK;
}

void shim_tiff_close(void *dec) {
    tiff_dec *d = dec;
    TIFFRGBAImageEnd(&d->img);
    TIFFClose(d->tif);
    free(d);
}
