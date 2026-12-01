// Host-guest ABI of decode.wasm. Single source of truth for both sides.
//
// The guest is a wasm32 reactor module. Offsets and lengths are i32 offsets
// into the exported `memory`. Structs are little-endian with the fixed offsets
// below and no padding. There is no version field: host and guest ship in one
// wheel and are built together.
//
// Exports:
//   _initialize() -> ()
//       Reactor setup. Call once per instance, before anything else.
//   alloc(n: i32) -> i32
//       Allocates n bytes of guest memory; 0 if out of memory.
//   check_policy(policy_off: i32, policy_len: i32) -> i32
//       0 if every demuxer and decoder named in the policy exists in this
//       build. k > 0: the k-th name (1-based, `formats` names first, then
//       `codecs` names, split at every comma) does not, or is empty; an empty
//       list is one empty name. -1: malformed policy (see dec_policy).
//   decode(policy_off: i32, policy_len: i32, in_off: i32, in_len: i32,
//          result_off: i32) -> ()
//       Decodes in_len bytes at in_off and fills the dec_result at result_off.
//
// Per request: _initialize; alloc the policy, the input and the result; write
// policy and input; decode; read the result, its segment table and the
// samples. One decode per instance; the instance is then dropped.
//
// Behaviour: probe the upload with the demuxers built into this module and
// accept only one in `formats`, decode its one audio stream, convert every
// frame to float at the output rate with swresample, average the channels to
// mono and drop samples before t=0 (from the first frame's pts). Rejected
// instead, in this order: among the streams found while probing (streams a
// demuxer adds later are ignored), anything but exactly one audio stream, or a
// video stream other than cover art; a decoder not in `codecs`; for AAC outside
// ADTS, a core object type not allowed; a metadata duration over the limit;
// then per packet and frame: new AAC extradata, a rate outside the bounds, a
// frame longer than max_frame_s, more than max_setup_changes changes of rate,
// layout or sample format, and the limits (duration before bytes, once per
// resampler output frame); finally no samples left. Any FFmpeg error is
// DEC_INVALID, except running out of memory.
//
// Imports: only the wasi_snapshot_preview1 functions that wasi-libc pulls in.
// _initialize calls clock_time_get once (the start time of wasi-libc's clock()
// emulation); nothing else calls an import. No behaviour depends on them.
#ifndef PRIVATEMODE_AUDIO_DECODER_ABI_H
#define PRIVATEMODE_AUDIO_DECODER_ABI_H

#include <stdint.h>

// Policy, written by the host. Strings are comma-separated FFmpeg names,
// NUL-terminated within their field. Both limits count output samples at the
// output rate, including those trimmed before t=0.
// Malformed: wrong length, an unterminated string, target_sample_rate above
// INT32_MAX, or max_duration_s NaN.
typedef struct {
  uint32_t min_sample_rate;    // 0: decoded frames below this rate are rejected
  uint32_t max_sample_rate;    // 4: decoded frames above this rate are rejected
  uint32_t max_frame_s;        // 8: frames longer than this are rejected
  uint32_t max_setup_changes;  // 12: mid-stream rate/layout/format changes
  uint32_t target_sample_rate;  // 16: output rate; 0 = rate of the first frame
  uint32_t allowed_aac_object_types;  // 20: bit n set = object type n allowed.
                                      // Checked for AAC outside ADTS, on the
                                      // core type if HE/HEv2 (5/29) wraps one
  double max_duration_s;      // 24: also checked on metadata; +inf = no limit
  uint64_t max_decode_bytes;  // 32: samples * 4; UINT64_MAX = no limit
  char formats[128];          // 40: allowed demuxers, e.g. "wav,mov"
  char codecs[256];           // 168: allowed decoders, e.g. "pcm_s16le,aac"
} dec_policy;                 // 424 bytes

// One run of mono float32 samples. Segments are in output order; every
// segment except the last holds at least DEC_MIN_SEGMENT_SAMPLES samples.
#define DEC_MIN_SEGMENT_SAMPLES 65536
typedef struct {
  uint32_t samples_off;    // 0: 4-byte aligned
  uint32_t samples_count;  // 4
} dec_segment;             // 8 bytes

// Result, written by the guest. All fields are untrusted for the host.
typedef struct {
  int32_t status;                  // 0: dec_status
  uint32_t sample_rate;            // 4: output rate (DEC_OK)
  uint32_t samples_count;          // 8: sum of the segments' counts (DEC_OK)
  uint32_t segments_off;           // 12: dec_segment array (DEC_OK)
  uint32_t segments_count;         // 16
  uint32_t aac_object_type_count;  // 20: entries of aac_object_types read
  int64_t value;                   // 24: offending value, see dec_status
  uint32_t aac_object_types[2];    // 32: the first type, then the wrapped core
  char demuxer[64];                // 40: selected demuxer, NUL-terminated
  char decoder[32];                // 104: selected decoder, NUL-terminated
} dec_result;                      // 136 bytes

// Statuses. DEC_INVALID to DEC_NO_AUDIO are rejections of the input.
enum dec_status {
  DEC_OK = 0,
  DEC_INVALID = 1,  // FFmpeg failed: not allowed, invalid or truncated
  DEC_AUDIO_STREAM_COUNT = 2,  // value = number of audio streams
  DEC_VIDEO_STREAM = 3,        // a video stream that is not cover art
  DEC_CODEC = 4,               // decoder not allowed; decoder = its name, or
                               // FFmpeg's codec name if this build has no
                               // decoder for it (a fuller build may name its
                               // decoder differently), or "" for an unknown
                               // codec
  DEC_AAC_OBJECT_TYPE = 5,     // aac_object_type_count 0 = config unreadable
  DEC_AAC_CONFIG_CHANGE = 6,   // packet with new AAC extradata
  DEC_SAMPLE_RATE_LOW = 7,     // value = frame sample rate
  DEC_SAMPLE_RATE_HIGH = 8,    // value = frame sample rate
  DEC_FRAME_TOO_LONG = 9,
  DEC_SETUP_CHANGES = 10,  // more than max_setup_changes
  DEC_TOO_LONG = 11,       // metadata or output duration > max_duration_s
  DEC_TOO_LARGE = 12,      // output samples * 4 > max_decode_bytes
  DEC_NO_AUDIO = 13,       // no samples left after trimming
  DEC_OUT_OF_MEMORY = 14,  // an allocation failed (FFmpeg reports some
                           // oversized requests the same way)
  DEC_BAD_POLICY = 15,     // malformed policy
};

#endif
