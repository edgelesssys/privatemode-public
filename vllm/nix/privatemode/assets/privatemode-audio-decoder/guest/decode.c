// Guest: decodes one in-memory upload to mono float32 with the behaviour
// stated in abi.h.
#include <libavcodec/avcodec.h>
#include <libavformat/avformat.h>
#include <libavutil/avstring.h>
#include <libavutil/channel_layout.h>
#include <libavutil/log.h>
#include <libswresample/swresample.h>
#include <math.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>

#include "abi.h"

#define EXPORT(name) __attribute__((export_name(name)))

_Static_assert(sizeof(dec_policy) == 424, "dec_policy layout");
_Static_assert(offsetof(dec_policy, max_duration_s) == 24, "dec_policy layout");
_Static_assert(offsetof(dec_policy, formats) == 40, "dec_policy layout");
_Static_assert(offsetof(dec_policy, codecs) == 168, "dec_policy layout");
_Static_assert(sizeof(dec_segment) == 8, "dec_segment layout");
_Static_assert(sizeof(dec_result) == 136, "dec_result layout");
_Static_assert(offsetof(dec_result, value) == 24, "dec_result layout");
_Static_assert(offsetof(dec_result, aac_object_types) == 32, "dec_result layout");
_Static_assert(offsetof(dec_result, demuxer) == 40, "dec_result layout");
_Static_assert(offsetof(dec_result, decoder) == 104, "dec_result layout");

// PyAV's I/O buffer size for file objects.
#define IO_BUFFER_SIZE 32768
// PyAV's buffer for AudioLayout.name.
#define LAYOUT_NAME_SIZE 129
// aresample's output size when flushing.
#define FLUSH_SAMPLES 4096
// Input samples per swr_convert call, so a long frame needs no large buffer.
#define SLICE_SAMPLES 4096
// Output blocks grow from FIRST_BLOCK to MAX_BLOCK samples, are filled before
// the next starts, and never move.
#define FIRST_BLOCK DEC_MIN_SEGMENT_SAMPLES
#define MAX_BLOCK (1 << 20)
// swresample's channel limit (SWR_CH_MAX).
#define MAX_SWR_CHANNELS 64

typedef struct {
  const uint8_t *data;
  int64_t len, pos;
} Input;

typedef struct {
  const dec_policy *pol;
  int sr;               // output rate, 0 until the first frame in native mode
  int64_t skip;         // samples before t=0 still to trim
  uint64_t total;       // output samples so far, including trimmed ones
  dec_segment *segs;    // one per output block
  size_t nsegs, segs_cap;
  float *block;         // current output block
  size_t block_n, block_cap;
  float *tmp;           // interleaved resampler output
  size_t tmp_cap;       // in floats
  SwrContext *swr;
  int have_setup, passthrough, channels, setup_rate;
  enum AVSampleFormat setup_fmt;
  char setup_layout[LAYOUT_NAME_SIZE];
  uint32_t setup_changes;
  int over_bytes;       // past max_decode_bytes; samples are only counted
} State;

static void log_nothing(void *avcl, int level, const char *fmt, va_list vl) {}

static void quiet_logs(void) {
  av_log_set_level(AV_LOG_QUIET);
  av_log_set_callback(log_nothing);
}

static int av_status(int err) {
  return err == AVERROR(ENOMEM) ? DEC_OUT_OF_MEMORY : DEC_INVALID;
}

static int policy_ok(const dec_policy *pol, uint32_t len) {
  return len == sizeof *pol && memchr(pol->formats, 0, sizeof pol->formats) &&
         memchr(pol->codecs, 0, sizeof pol->codecs) &&
         pol->target_sample_rate <= INT32_MAX && !isnan(pol->max_duration_s);
}

// Copies the comma-separated name at p into name (size 256) and returns the
// position after its comma, or NULL after the last name.
static const char *next_name(const char *p, char *name) {
  size_t len = strcspn(p, ",");
  memcpy(name, p, len);
  name[len] = 0;
  return p[len] ? p + len + 1 : NULL;
}

// Whether `name` equals one of the names in `list`, like Python's `in` on the
// parsed allowlist.
static int in_list(const char *list, const char *name) {
  char item[256];
  for (const char *p = list; p;) {
    p = next_name(p, item);
    if (!strcmp(item, name)) return 1;
  }
  return 0;
}

static void copy_name(char *dst, size_t size, const char *src) {
  strncpy(dst, src, size - 1);
  dst[size - 1] = 0;
}

// BytesIO.read.
static int read_input(void *opaque, uint8_t *dst, int size) {
  Input *in = opaque;
  int64_t left = in->len - in->pos;
  if (left <= 0) return AVERROR_EOF;
  if (size > left) size = (int)left;
  memcpy(dst, in->data + in->pos, size);
  in->pos += size;
  return size;
}

// BytesIO.seek behind PyAV's callback: no size, a negative absolute position
// fails, a negative relative one clamps to 0, past the end is allowed.
static int64_t seek_input(void *opaque, int64_t off, int whence) {
  Input *in = opaque;
  int64_t pos;
  switch (whence) {
  case SEEK_SET:
    if (off < 0) return AVERROR(EINVAL);
    pos = off;
    break;
  case SEEK_CUR:
    if (__builtin_add_overflow(in->pos, off, &pos)) return AVERROR(EINVAL);
    break;
  case SEEK_END:
    if (__builtin_add_overflow(in->len, off, &pos)) return AVERROR(EINVAL);
    break;
  default:
    return -1;
  }
  in->pos = pos < 0 ? 0 : pos;
  return in->pos;
}

// The AudioSpecificConfig's first object type, plus the
// core type that explicit HE/HEv2 signalling wraps. Returns the count, 0 if
// truncated.
static int read_aac_object_types(const uint8_t *cfg, int size,
                                 uint32_t types[2]) {
  int64_t bits = (int64_t)size * 8, pos = 0;
#define READ(n, v)                                                        \
  do {                                                                    \
    if (pos + (n) > bits) return 0;                                       \
    (v) = 0;                                                              \
    for (int i_ = 0; i_ < (n); i_++, pos++)                               \
      (v) = (v) << 1 | ((cfg[pos >> 3] >> (7 - (pos & 7))) & 1);          \
  } while (0)
#define OBJECT_TYPE(v)                                                    \
  do {                                                                    \
    READ(5, v);                                                           \
    if ((v) == 31) {                                                      \
      uint32_t ext_;                                                      \
      READ(6, ext_);                                                      \
      (v) = 32 + ext_;                                                    \
    }                                                                     \
  } while (0)
#define SAMPLE_RATE()                                                     \
  do {                                                                    \
    uint32_t idx_, rate_;                                                 \
    READ(4, idx_);                                                        \
    if (idx_ == 15) READ(24, rate_);                                      \
  } while (0)
  uint32_t first, core, channels;
  OBJECT_TYPE(first);
  SAMPLE_RATE();
  READ(4, channels);
  if (first != 5 && first != 29) {
    types[0] = first;
    return 1;
  }
  SAMPLE_RATE();
  OBJECT_TYPE(core);
  types[0] = first;
  types[1] = core;
  return 2;
#undef READ
#undef OBJECT_TYPE
#undef SAMPLE_RATE
}

// numpy's pairwise float32 sum (pairwise_sum in loops_utils.h).
static float pairwise_sum(const float *a, size_t n) {
  if (n < 8) {
    float res = -0.0f;
    for (size_t i = 0; i < n; i++) res += a[i];
    return res;
  }
  if (n <= 128) {
    float r[8];
    size_t i;
    for (int j = 0; j < 8; j++) r[j] = a[j];
    for (i = 8; i < n - (n % 8); i += 8)
      for (int j = 0; j < 8; j++) r[j] += a[i + j];
    float res = ((r[0] + r[1]) + (r[2] + r[3])) + ((r[4] + r[5]) + (r[6] + r[7]));
    for (; i < n; i++) res += a[i];
    return res;
  }
  size_t n2 = n / 2;
  n2 -= n2 % 8;
  return pairwise_sum(a, n2) + pairwise_sum(a + n2, n - n2);
}

// ndarray.mean(axis=1, dtype=float32) of one row: the reduction starts from
// +0.0, so a row of -0.0 averages to +0.0.
static float row_mean(const float *row, int n) {
  return (0.0f + pairwise_sum(row, n)) / (float)n;
}

static int new_block(State *s) {
  if (s->nsegs == s->segs_cap) {
    size_t cap = s->segs_cap ? 2 * s->segs_cap : 16;
    dec_segment *p = realloc(s->segs, cap * sizeof *p);
    if (!p) return DEC_OUT_OF_MEMORY;
    s->segs = p;
    s->segs_cap = cap;
  }
  size_t cap = s->block_cap ? 2 * s->block_cap : FIRST_BLOCK;
  if (cap > MAX_BLOCK) cap = MAX_BLOCK;
  if (!(s->block = malloc(cap * sizeof(float)))) return DEC_OUT_OF_MEMORY;
  s->block_n = 0;
  s->block_cap = cap;
  s->segs[s->nsegs++] = (dec_segment){(uint32_t)(uintptr_t)s->block, 0};
  return DEC_OK;
}

// n interleaved output frames: duration limit, trim, downmix. Past the byte
// limit it only counts; chunk_done reports that.
static int emit(State *s, const float *x, int n) {
  uint64_t total = s->total + n;
  if ((double)total > s->sr * s->pol->max_duration_s) return DEC_TOO_LONG;
  s->total = total;
  if (total > s->pol->max_decode_bytes / 4) s->over_bytes = 1;
  if (s->over_bytes) return DEC_OK;
  int i = s->skip < n ? (int)s->skip : n, ch = s->channels, r;
  s->skip -= i;
  while (i < n) {
    if (s->block_n == s->block_cap && (r = new_block(s))) return r;
    size_t k = s->block_cap - s->block_n;
    if (k > (size_t)(n - i)) k = n - i;
    for (size_t j = 0; j < k; j++, i++)
      s->block[s->block_n++] = row_mean(x + (size_t)i * ch, ch);
    s->segs[s->nsegs - 1].samples_count += k;
  }
  return DEC_OK;
}

// The byte limit is checked after the duration limit, once per resampler
// output frame, so a frame that crosses both is TOO_LONG.
static int chunk_done(const State *s) {
  return s->over_bytes ? DEC_TOO_LARGE : DEC_OK;
}

static int ensure_tmp(State *s, int samples) {
  uint64_t need = (uint64_t)samples * s->channels;
  if (need <= s->tmp_cap) return DEC_OK;
  if (need > SIZE_MAX / sizeof(float)) return DEC_OUT_OF_MEMORY;
  free(s->tmp);
  s->tmp = malloc(need * sizeof(float));
  s->tmp_cap = s->tmp ? need : 0;
  return s->tmp ? DEC_OK : DEC_OUT_OF_MEMORY;
}

// Converts one frame, or flushes the resampler if f is NULL: passthrough for
// packed float at the output rate, else swresample with aresample's defaults,
// as av.AudioResampler sets it up.
// The resampler is a stream, so slicing the input leaves the output unchanged;
// slices are sized to about SLICE_SAMPLES output samples.
static int convert(State *s, const AVFrame *f) {
  int r;
  if (s->passthrough) {
    if (!f) return DEC_OK;
    r = emit(s, (const float *)f->data[0], f->nb_samples);
    return r ? r : chunk_done(s);
  }
  if (f) {
    int planar = av_sample_fmt_is_planar(f->format);
    int planes = planar ? s->channels : 1;
    int step = av_get_bytes_per_sample(f->format) * (planar ? 1 : s->channels);
    int slice = (int)FFMIN(
        SLICE_SAMPLES, FFMAX(1, (int64_t)SLICE_SAMPLES * f->sample_rate / s->sr));
    const uint8_t *in[MAX_SWR_CHANNELS];
    for (int done = 0, k; done < f->nb_samples; done += k) {
      k = FFMIN(f->nb_samples - done, slice);
      for (int p = 0; p < planes; p++)
        in[p] = f->extended_data[p] + (size_t)done * step;
      int n = swr_get_out_samples(s->swr, k);
      if (n < 0) return av_status(n);
      if ((r = ensure_tmp(s, n))) return r;
      uint8_t *o = (uint8_t *)s->tmp;
      int got = swr_convert(s->swr, &o, n, in, k);
      // aresample drops output whose conversion fails.
      if (got == AVERROR(ENOMEM)) return DEC_OUT_OF_MEMORY;
      if (got > 0 && (r = emit(s, s->tmp, got))) return r;
    }
    return chunk_done(s);
  }
  if ((r = ensure_tmp(s, FLUSH_SAMPLES))) return r;
  for (;;) {
    uint8_t *o = (uint8_t *)s->tmp;
    int got = swr_convert(s->swr, &o, FLUSH_SAMPLES, NULL, 0);
    if (got < 0) return av_status(got);
    if (!got) return DEC_OK;
    if ((r = emit(s, s->tmp, got)) || (r = chunk_done(s))) return r;
  }
}

// PyAV builds its resampling graph from the layout's name. buffersrc fails
// unless the name parses and matches the frame's layout. An unspecified-order
// layout needs only the same channel count.
static int check_graph(const AVFrame *f, const char *layout) {
  AVChannelLayout parsed = {0};
  int r = av_channel_layout_from_string(&parsed, layout);
  if (r >= 0 && (f->ch_layout.order == AV_CHANNEL_ORDER_UNSPEC
                     ? parsed.nb_channels != f->ch_layout.nb_channels
                     : av_channel_layout_compare(&parsed, &f->ch_layout)))
    r = AVERROR(EINVAL);
  av_channel_layout_uninit(&parsed);
  return r < 0 ? av_status(r) : DEC_OK;
}

static int setup(State *s, const AVFrame *f, const char *layout) {
  swr_free(&s->swr);
  s->channels = f->ch_layout.nb_channels;
  s->passthrough = f->format == AV_SAMPLE_FMT_FLT && f->sample_rate == s->sr;
  if (s->passthrough) return DEC_OK;
  int r = check_graph(f, layout);
  if (r) return r;
  r = swr_alloc_set_opts2(&s->swr, &f->ch_layout, AV_SAMPLE_FMT_FLT, s->sr,
                          &f->ch_layout, f->format, f->sample_rate, 0, NULL);
  if (r >= 0) r = swr_init(s->swr);  // fails above MAX_SWR_CHANNELS
  return r < 0 ? av_status(r) : DEC_OK;
}

// Checks, trims and converts one decoded frame. tb is the stream time base.
static int process_frame(State *s, const AVFrame *f, AVRational tb,
                         dec_result *res) {
  const dec_policy *pol = s->pol;
  int rate = f->sample_rate, r;
  if (rate < (int64_t)pol->min_sample_rate) {
    res->value = rate;
    return DEC_SAMPLE_RATE_LOW;
  }
  if (rate > (int64_t)pol->max_sample_rate) {
    res->value = rate;
    return DEC_SAMPLE_RATE_HIGH;
  }
  if (f->nb_samples > (int64_t)pol->max_frame_s * rate) return DEC_FRAME_TOO_LONG;
  if (!s->have_setup) {
    if (!s->sr) s->sr = rate;
    if (f->pts != AV_NOPTS_VALUE && tb.num && tb.den) {
      // float(pts * Fraction(tb)): the product is exact in long double.
      double start_s = (double)((long double)f->pts * tb.num / tb.den);
      double skip = floor(-start_s * s->sr + 0.5);
      s->skip = skip <= 0 ? 0 : skip >= 0x1p62 ? INT64_MAX : (int64_t)skip;
    }
  }
  char layout[LAYOUT_NAME_SIZE];
  int layout_len = av_channel_layout_describe(&f->ch_layout, layout, sizeof layout);
  if (layout_len < 0 || layout_len > LAYOUT_NAME_SIZE) return DEC_INVALID;
  if (!s->have_setup || rate != s->setup_rate || f->format != s->setup_fmt ||
      strcmp(layout, s->setup_layout)) {
    if (s->have_setup) {
      if (++s->setup_changes > pol->max_setup_changes) return DEC_SETUP_CHANGES;
      if ((r = convert(s, NULL))) return r;
    }
    if ((r = setup(s, f, layout))) return r;
    s->have_setup = 1;
    s->setup_rate = rate;
    s->setup_fmt = f->format;
    memcpy(s->setup_layout, layout, sizeof layout);
  }
  return convert(s, f);
}

// The stream's duration, else the container's, 0 if unknown. tb is the
// stream time base.
static double metadata_duration_s(const AVFormatContext *fmt,
                                  const AVStream *st, AVRational tb) {
  if (st->duration != AV_NOPTS_VALUE && st->duration && tb.num && tb.den)
    return (double)((long double)st->duration * tb.num / tb.den);
  return fmt->duration == AV_NOPTS_VALUE ? 0 : fmt->duration / 1e6;
}

// The stream and decoder rules of abi.h. Sets *idx to the audio stream.
static int check_stream(const AVFormatContext *fmt, const dec_policy *pol,
                        int *idx, const AVCodec **codec, dec_result *res) {
  int audio = 0;
  for (unsigned i = 0; i < fmt->nb_streams; i++)
    if (fmt->streams[i]->codecpar->codec_type == AVMEDIA_TYPE_AUDIO) {
      *idx = i;
      audio++;
    }
  if (audio != 1) {
    res->value = audio;
    return DEC_AUDIO_STREAM_COUNT;
  }
  for (unsigned i = 0; i < fmt->nb_streams; i++) {
    const AVStream *st = fmt->streams[i];
    if (st->codecpar->codec_type == AVMEDIA_TYPE_VIDEO &&
        !(st->disposition & AV_DISPOSITION_ATTACHED_PIC))
      return DEC_VIDEO_STREAM;
  }
  const AVCodecParameters *par = fmt->streams[*idx]->codecpar;
  *codec = avcodec_find_decoder(par->codec_id);
  if (*codec)
    copy_name(res->decoder, sizeof res->decoder, (*codec)->name);
  else if (par->codec_id != AV_CODEC_ID_NONE)
    copy_name(res->decoder, sizeof res->decoder, avcodec_get_name(par->codec_id));
  if (!*codec || !in_list(pol->codecs, (*codec)->name)) return DEC_CODEC;
  // MP4 and Matroska store the object types in the codec config; ADTS headers
  // can signal only allowed ones.
  if (!strcmp((*codec)->name, "aac") && strcmp(fmt->iformat->name, "aac")) {
    int n = par->extradata_size > 0
                ? read_aac_object_types(par->extradata, par->extradata_size,
                                        res->aac_object_types)
                : 0;
    res->aac_object_type_count = n;
    uint32_t core = n ? res->aac_object_types[n - 1] : 32;
    if (!n || core >= 32 || !(pol->allowed_aac_object_types >> core & 1))
      return DEC_AAC_OBJECT_TYPE;
  }
  return DEC_OK;
}

// av.open: demuxer restricted to the policy's formats, no decoders during
// probing, no nested I/O.
static int open_input(AVFormatContext **fmt, AVIOContext *io,
                      const dec_policy *pol) {
  AVDictionary *opts = NULL;
  if (!(*fmt = avformat_alloc_context())) return DEC_OUT_OF_MEMORY;
  (*fmt)->pb = io;
  // PyAV sets GENPTS on every container.
  (*fmt)->flags |= AVFMT_FLAG_CUSTOM_IO | AVFMT_FLAG_GENPTS;
  int r = av_dict_set(&opts, "format_whitelist", pol->formats, 0);
  if (r >= 0) r = av_dict_set(&opts, "codec_whitelist", "none", 0);
  if (r >= 0) r = av_dict_set(&opts, "protocol_whitelist", "none", 0);
  if (r >= 0) r = avformat_open_input(fmt, "", NULL, &opts);
  if (r >= 0) r = avformat_find_stream_info(*fmt, NULL);
  av_dict_free(&opts);
  return r < 0 ? av_status(r) : DEC_OK;
}

// PyAV's packet.decode(): sends the packet (NULL flushes) and receives all of
// its frames before returning any. A receive error therefore wins over a
// rejection by an earlier frame of the same packet, and invalid data after the
// first frame ends the packet instead of failing. Frames are processed as they
// arrive; a rejection is reported once the packet is done.
static int decode_packet(State *s, AVCodecContext *dec, const AVPacket *pkt,
                         AVFrame *f, AVRational tb, dec_result *res) {
  int r = avcodec_send_packet(dec, pkt);
  if (r < 0) return av_status(r);
  int rejected = DEC_OK;
  for (int n = 0;; n++) {
    r = avcodec_receive_frame(dec, f);
    if (r == AVERROR(EAGAIN) || r == AVERROR_EOF) break;
    if (r == AVERROR_INVALIDDATA && n) break;
    if (r < 0) return av_status(r);
    if (!rejected) rejected = process_frame(s, f, tb, res);
    av_frame_unref(f);
  }
  return rejected;
}

static int run(State *s, const uint8_t *data, uint32_t len, dec_result *res) {
  const dec_policy *pol = s->pol;
  Input in = {data, len, 0};
  AVFormatContext *fmt = NULL;
  AVCodecContext *dec = NULL;
  AVDictionary *opts = NULL;
  AVPacket *pkt = NULL;
  AVFrame *frame = NULL;
  const AVCodec *codec = NULL;
  int idx = -1, r;

  uint8_t *iobuf = av_malloc(IO_BUFFER_SIZE);
  AVIOContext *io = iobuf ? avio_alloc_context(iobuf, IO_BUFFER_SIZE, 0, &in,
                                               read_input, NULL, seek_input)
                          : NULL;
  if (!io) {
    av_free(iobuf);
    return DEC_OUT_OF_MEMORY;
  }
  io->max_packet_size = IO_BUFFER_SIZE;  // as PyAV
  if ((r = open_input(&fmt, io, pol))) goto done;
  copy_name(res->demuxer, sizeof res->demuxer, fmt->iformat->name);
  if ((r = check_stream(fmt, pol, &idx, &codec, res))) goto done;

  const AVStream *st = fmt->streams[idx];
  // PyAV's time_base is reduced, like a Fraction.
  AVRational tb;
  av_reduce(&tb.num, &tb.den, st->time_base.num, st->time_base.den, INT32_MAX);
  if (metadata_duration_s(fmt, st, tb) > pol->max_duration_s) {
    r = DEC_TOO_LONG;
    goto done;
  }
  if (!(dec = avcodec_alloc_context3(codec)) || !(pkt = av_packet_alloc()) ||
      !(frame = av_frame_alloc())) {
    r = DEC_OUT_OF_MEMORY;
    goto done;
  }
  if ((r = avcodec_parameters_to_context(dec, st->codecpar)) < 0) {
    r = av_status(r);
    goto done;
  }
  dec->pkt_timebase = st->time_base;  // as PyAV
  int is_aac = !strcmp(codec->name, "aac");

  // container.demux(stream): the stream's packets, then one flush packet.
  for (int eof = 0; !eof;) {
    r = av_read_frame(fmt, pkt);
    if (r == AVERROR_EOF) {
      eof = 1;
    } else if (r < 0) {
      r = av_status(r);
      goto done;
    } else if (pkt->stream_index != idx) {
      av_packet_unref(pkt);
      continue;
    }
    // A new codec config mid-stream would switch the AAC object type.
    if (is_aac && av_packet_side_data_get(pkt->side_data, pkt->side_data_elems,
                                          AV_PKT_DATA_NEW_EXTRADATA)) {
      r = DEC_AAC_CONFIG_CHANGE;
      goto done;
    }
    // PyAV opens the decoder at the first decode, with the codec allowlist.
    if (!avcodec_is_open(dec)) {
      if (av_dict_set(&opts, "codec_whitelist", pol->codecs, 0) < 0) {
        r = DEC_OUT_OF_MEMORY;
        goto done;
      }
      if ((r = avcodec_open2(dec, codec, &opts)) < 0) {
        r = av_status(r);
        goto done;
      }
    }
    r = decode_packet(s, dec, eof ? NULL : pkt, frame, tb, res);
    av_packet_unref(pkt);
    if (r) goto done;
  }
  if (s->have_setup && (r = convert(s, NULL))) goto done;
  r = s->nsegs ? DEC_OK : DEC_NO_AUDIO;

done:
  av_frame_free(&frame);
  av_packet_free(&pkt);
  av_dict_free(&opts);
  avcodec_free_context(&dec);
  avformat_close_input(&fmt);
  av_freep(&io->buffer);
  avio_context_free(&io);
  return r;
}

EXPORT("alloc") void *guest_alloc(uint32_t n) { return malloc(n); }

EXPORT("check_policy")
int32_t check_policy(const dec_policy *pol, uint32_t policy_len) {
  quiet_logs();
  if (!policy_ok(pol, policy_len)) return -1;
  int32_t k = 0;
  char name[256];
  // Demuxer names match like format_whitelist: any alias of a demuxer counts.
  for (const char *p = pol->formats; p;) {
    p = next_name(p, name);
    k++;
    const AVInputFormat *f;
    void *it = NULL;
    while ((f = av_demuxer_iterate(&it)) && !av_match_list(name, f->name, ','))
      ;
    if (!*name || !f) return k;
  }
  for (const char *p = pol->codecs; p;) {
    p = next_name(p, name);
    k++;
    if (!*name || !avcodec_find_decoder_by_name(name)) return k;
  }
  return 0;
}

EXPORT("decode")
void decode(const dec_policy *pol, uint32_t policy_len, const uint8_t *data,
            uint32_t len, dec_result *res) {
  quiet_logs();
  memset(res, 0, sizeof *res);
  if (!policy_ok(pol, policy_len)) {
    res->status = DEC_BAD_POLICY;
    return;
  }
  State s = {.pol = pol, .sr = (int)pol->target_sample_rate};
  res->status = run(&s, data, len, res);
  swr_free(&s.swr);
  free(s.tmp);
  if (res->status != DEC_OK) return;
  uint32_t count = 0;
  for (size_t i = 0; i < s.nsegs; i++) count += s.segs[i].samples_count;
  res->sample_rate = s.sr;
  res->samples_count = count;
  res->segments_off = (uint32_t)(uintptr_t)s.segs;
  res->segments_count = (uint32_t)s.nsegs;
}
