# Wasm audio decoding wheel

Status: implemented (PM-703). Open items: see
"Deferred" and "Limitations". "PyAV loader" below means the `audio_lockdown.py`
that this work replaces (PyAV in the vLLM process).

## Problem / goal

- Speech-to-text uploads are decoded by FFmpeg inside the vLLM process.
- A memory bug in a demuxer or decoder = code execution next to other users'
  requests. Allowlists shrink the code, but do not contain a bug.
- Goal: decode in a WebAssembly sandbox, shipped as a wheel. A bug stays inside
  one request's sandbox.
- Why now: the restricted native PyAV build (PM-696) is deprioritized.

## Scope

- In: decoding of `/v1/audio/transcriptions` uploads; the wheel (guest, host,
  packaging); the call from vLLM's speech-to-text path.
- Out: other media paths; changes to the image's PyAV. `av` stays in the image
  (vLLM 0.34 needs it for host resampling); the wheel does not use it.
  torchcodec is not added back.
- Delivery: the GPU image only. The patch workflow (`patches.txt`,
  `privatemode/*.patch`, the Dockerfile image) is legacy and gets no update.

## Approach

- FFmpeg compiled to Wasm, run in Wasmtime, fresh instance per request, no host
  capabilities.
- Behaviour target: the PyAV loader. Accepted differences: format detection
  (see "Format detection"), rejection of truncated channel layout descriptions,
  and three new rejection reasons (see "Errors").
- Resampling to the requested rate happens in the guest.
- Guest is a core Wasm module, not a WIT component.
- Time limit by epoch interruption, not fuel.
- Feasibility: PoC in `media-lockdown/wasm-poc/`, not in the repo (no FFmpeg patches, output
  matches PyAV, at most 1.7x slower).
- Acceptance: the decoder-compare suite (see "Evaluation").

## Terms

| Term | Meaning |
| --- | --- |
| Guest | Our Wasm code: FFmpeg + a small C shim |
| Host | Python code in the wheel that runs the guest |
| Linear memory | The guest's only memory: one byte array. Guest "pointers" are offsets into it |
| Engine | Wasmtime's compiler/runtime settings. One per process |
| Module | The compiled guest code. Loaded once, read-only |
| Linker | Table of host functions the guest may import. Built once |
| Store | All state of one run (memory, limits, deadline). One per request |
| Instance | A Module running inside a Store. One per request |

### Is one shared Engine safe?

Yes; it is the intended use. The Store is Wasmtime's isolation unit.

- Wasmtime docs: "typically one Engine per process"; all Wasm objects live
  entirely inside one Store and nothing can cross between Stores. Their
  suggested server model is ours: one Engine, cached Module, new Store +
  Instance per request.
- What Stores share through the Engine and Module: compiled code (read-only),
  type information, settings, the epoch counter. No guest-writable state.
- Probe: two Stores from one Module. A write to memory and a global in one is
  not visible in the other; each starts from the module's initial data.
- What the shared Engine does not protect against: a bug in Wasmtime itself.
  That risk is the same with one Engine per request; only a process per
  request would reduce it.
- Side effect of sharing: the epoch counter is per Engine (see "Limits").

## Existing patterns (facts)

- Local wheels: `nix/privatemode/assets/<name>/` with `pyproject.toml`
  (setuptools, no deps), built by `pluginWheel` in `runtime.nix`, installed
  with `uv pip install --no-deps --offline`.
- Third-party wheels: hash-pinned in `runtime-wheels.json`, written by
  `update-runtime-lock.py`.
- Builds must be reproducible (`--rebuild`, sandbox path `/build`).
- vLLM-side behaviour lives in the fork's commits, limits in `VLLM_*` env
  vars.
- Fast tests: `patch-tests.sh` in a plain `uv` venv, no Nix.
- Pinned nixpkgs has: `pkgsCross.wasi32` (clang 21, `wasm32-unknown-wasip1`),
  `wasmtime` 50.0.1 (CLI), `python312Packages.wasmtime` 50.0.1. No `wasi-sdk`.
- PyPI `wasmtime` 50.0.1: Linux wheel `py3-none-manylinux1_x86_64`, no
  dependencies, bundles `libwasmtime`.

## Build in Nix

Chain of small derivations, each inspectable like the existing stages:

1. `guestLibs`: FFmpeg static libs for `wasm32-wasip1` (source from nixpkgs'
   FFmpeg, audio components only, zlib as in PM-696).
2. `guestModule`: shim + libs → `decode.wasm`.
3. `guestAot`: `decode.wasm` → `decode.cwasm` (see "AOT").
4. `audioDecoderWheel`: Python host + module files, via the `pluginWheel`
   pattern. Source in `nix/privatemode/assets/privatemode-audio-decoder/`.

Toolchain: `pkgsCross.wasi32` from nixpkgs, no wasi-sdk. FFmpeg 9.0.2,
`decode.wasm` 1.9 MB.

- 3 and 4 live in `runtime.nix`, since they need the wheel lock.
- FFmpeg needs `--disable-iamf` (else the MP4 demuxer pulls in the IAMF
  parser) and `--enable-hardcoded-tables`.
- A `.cwasm` is an ELF file. The image's strip step would break it, so both
  fixup loops skip `*.cwasm`.
- The runtime environment's install check constructs `Decoder(aot="require")`
  after fixup; a broken `.cwasm` or library fails the image build.
- The wheel build runs the wheel's own tests against the packaged module
  files, so a wheel whose host and guest do not fit cannot be built.

## Wheel usable outside Nix

- Wheel content: Python host package + `decode.wasm` (+ `decode.cwasm`).
  No native code of ours. Runs in any venv that has `wasmtime` and `numpy`.
- Built only by Nix (`nix build .#vllm.audioDecoderWheel`). No binary is checked in.
- Dependencies declared: `numpy`, `wasmtime==<pin>`. In the image, `wasmtime`
  comes from `runtime-wheels.json`, pinned by URL to the manylinux wheel in
  `update-runtime-lock.py`: PyPI also has a `py3-none-any` wheel that holds
  only the Windows library, and the lock script would pick that one.
- The lockdown tests skip themselves when the package is not installed. This
  covers venv-only test runs while the tooling is sorted out.
- The wheel also ships the small module that compiles the `.cwasm`
  (`python -m privatemode_audio_decoder.compile`), so build and runtime share
  one Engine configuration.

## Python interface

The wheel is a plain library, not a vLLM plugin. vLLM imports it from
`audio_lockdown.py`.

### `Decoder(policy, limits, aot)`

Created once at startup. Thread-safe.

Why an object: something must hold the Engine, the loaded Module (3 ms to
load, 170 ms if compiled), the Linker and the ticker thread across requests.
The alternative is a hidden module-level global behind a plain `decode()`
function. An object makes the startup failure explicit and lets tests and the
suite run several configurations in one process. vLLM keeps one instance.

Startup check, a hard error: the `Decoder` instantiates the guest once and
calls its export `check_policy`. This covers two things:

- Every format and codec name in the policy exists in the guest build. A
  wrong name (`mpegps` vs `mpeg`) fails at startup, not as silent rejections
  of every upload.
- The guest imports only what the host provides. The Linker defines a fixed
  list of WASI functions, written in the host code and not derived from the
  module. Wasmtime refuses to instantiate a module that imports anything
  else. So no separate import check is needed; a toolchain or FFmpeg update
  that adds an import fails here.

Exports are not checked: host and guest are built and tested together in one
wheel build.

### `Decoder.decode(data, sr, *, limits=None)`

Returns `(samples, sample_rate)`: mono float32 array and its rate.

- `sr=<int>`: guest resamples to `sr`.
- `sr=None`: native rate (rate of the first frame; later rate changes are
  resampled to it). Needed for vLLM 0.34, which passes `sr=None` when the
  model sets `audio_resample_method` and then resamples on the host.
- `limits`: optional override of the `Decoder`'s limits for this call.
- No other metadata returned. vLLM only uses samples and rate.

### `Limits`

All four limits of one decode in one place:

| Field | Bounds | At the limit |
| --- | --- | --- |
| `max_duration_s` | Output length | `AudioRejected` |
| `max_decode_bytes` | Output size | `AudioRejected` |
| `max_memory_bytes` | Guest memory (at most 3 GiB) | `AudioRejected` if the guest reports it cleanly, else `SandboxError` |
| `max_time_s` | Wall-clock time of the guest | `AudioRejected` (reason `time_limit`) |

- Set on the `Decoder`; `decode(limits=…)` overrides per call.
- `load_audio_lockdown` keeps its signature (`max_duration_s`,
  `max_decode_bytes` per call, as `serving.py` passes them from server
  config) and builds the override from them.
- `serving.py` creates the `Decoder` at startup, and lets the
  `VLLMServerError` that `load_audio_lockdown` raises for a `SandboxError`
  through its catch-all, which would otherwise turn it into a 400.
- Limits count the decoded samples after resampling, before the priming trim
  (the samples a codec emits before t=0, which are dropped). The duration
  limit is the same for any rate. The byte limit binds earlier with
  `sr=None`, since native-rate output is larger: 256 MiB holds about 70 min
  at 16 kHz, 23 min at 48 kHz. A model using host resampling needs a higher
  byte limit to reach the 1 h duration limit.

### `Policy` and its ceiling

The ceiling is what no configuration can exceed: the audited formats and
codecs, the fixed AAC object types, rate and frame bounds.
`VLLM_ALLOWED_AUDIO_FORMATS` / `_CODECS` can only narrow the first two.

It exists at two levels:

1. Hard ceiling: the guest build. A demuxer or decoder that is not compiled
   in cannot be enabled by any policy.
2. Declared ceiling: constants in the wheel (the audited lists, AAC types,
   bounds). `Policy()` with no arguments = the ceiling.
   `Policy(formats=…, codecs=…)` must be a subset, else `ValueError`. AAC
   types and bounds are not configurable.

Two checks keep level 1 and level 2 equal. Startup: every ceiling name must
exist in the guest (`check_policy`). Wheel build in Nix: the FFmpeg component
lists must equal the ceiling constants, else the build fails. vLLM keeps only
env parsing.

### Format detection

The guest probes only with the demuxers compiled in. The PyAV loader probed
with all of FFmpeg's, including raw ones (h264, mpegts, ac3, ...) that the
guest lacks. Two inputs are therefore classified differently:

- MPEG-TS with MP2 audio can be taken for MPEG-PS and then decodes; the PyAV
  loader rejected all of it as a format outside the allowlist. It depends on
  how the file was muxed: with one audio frame per PES packet (PyAV's
  default) the guest's MPEG-PS probe accepts it; with several frames per PES
  packet (the FFmpeg CLI's default) it does not, and the file is rejected as
  before.
- MPEG-PS with H.264 is rejected as "expected one audio stream, found 2"
  instead of "video not supported".

Both are accepted. Matching the PyAV loader would compile those demuxers and
their video parsers into the guest only for detection: more code in the guest
and no security gain, since whatever is decoded runs in the sandbox.

The stream rules (exactly one audio stream, no video) apply to the streams
found while probing. MPEG-PS creates streams while packets are read, so a
second audio or a video stream that first appears later in the file is
ignored and the first audio stream decodes. Same as the PyAV loader.
Accepted: only the chosen stream is decoded, and no video parser is compiled
in.

### Errors

- `AudioRejected(ValueError)` with a reason code and detail (format, codec,
  too long, ...). The input's fault → 4xx.
- `AudioRejected` also covers both resource limits, guest memory and guest
  time. Both give a 400 with their own message.
- `SandboxError(RuntimeError)`: any other trap, a memory exhaustion the guest
  does not report cleanly, bad result. Not a normal rejection → HTTP 500,
  logged with the cause; the client gets no detail.
- Any other non-`ValueError` failure from the wheel (e.g. a host
  `MemoryError`) takes the same logged 500 path.
- Three rejection reasons are new compared with the PyAV loader: out of guest
  memory, time limit, and non-finite samples.
- Channel layout descriptions longer than 128 characters are rejected as invalid,
  even when no resampling is needed. PyAV can accept these on its passthrough path.
- A trap caused by a WASI violation stays a `SandboxError`, even when the
  deadline passes at the same time.
- Trade-off of the time limit as a 400: under load a legal file can also time
  out (see "Limits"), and the client then sees a 400 for a valid file.
  Accepted, for consistency with the memory limit.
- Unsupported codec: the name from the guest is only display text. Names
  within `[a-z0-9_.]` are echoed as the PyAV loader did ("Audio codec
  'acelp.kelvin' is not supported."). Any other name gives the same rejection
  with a generic message.
- Every `AudioRejected` is logged, so that abuse can be tracked through counts
  per reason:
  - Resource limits (time limit, out of guest memory) are logged at warning
    level. They are the signal for uploads that tie up decode workers (see
    "Limitations").
  - All other rejections are logged at info level.
  - Each log line holds the reason code, the upload size in bytes and the
    decode time. For a resource limit it also holds the limit that was hit.
    Nothing else: no format or codec name, no detail text, no audio or prompt
    content.
  - No request ID: the decode call does not receive one, and passing it through
    is a larger change than this work. Rejections can be counted per reason and
    over time, but not traced back to a user.
- Logs never contain strings or bytes from client-sent data. A `SandboxError`
  message may contain sizes: sample counts and rate, offsets in
  guest memory, and Wasmtime's trap text with fault address and stack frames.
  Billing records keep length anyway and the logs help with diagnosis.

### Split with vLLM

| Wheel                                                                        | vLLM                                                                    |
| ---------------------------------------------------------------------------- | ----------------------------------------------------------------------- |
| Guest, runtime, policy ceiling and enforcement, result checks, error wording | `VLLM_*` env parsing, limits from server config, mapping to HTTP status, logging of rejections |

Envs: `VLLM_MAX_AUDIO_DECODE_MEMORY_BYTES` (default 512 MiB, at most
3 GiB), `VLLM_MAX_AUDIO_DECODE_TIME_S` (default 180), `VLLM_AUDIO_DECODER_AOT`
(`auto`, `require`, `off`; the GPU image sets `require`). vLLM modules import
without the wheel; only a speech-to-text server then fails at startup.

## Calling context (facts)

- vLLM runs the decode in a dedicated thread pool, not on the event loop:
  `_preprocess_executor`, size `VLLM_MAX_AUDIO_PREPROCESS_WORKERS` (default 2),
  entered through `make_async_with_semaphore`. So at most that many decodes
  run at once; more requests wait on the semaphore.
- `wasmtime` calls its library through `ctypes`, which releases the GIL for
  the whole guest call. Probe: with 4 guest threads spinning, the main Python
  thread kept 92 % of its speed.
- A host function called by the guest re-takes the GIL and runs in the same
  worker thread. A normal decode makes one such call (`clock_time_get`, libc setup).
- A cancelled request does not stop its worker thread. Only the time limit
  frees the thread.

## Interface into the Wasm runtime

- Exports: `_initialize`, `memory`, `alloc`, `check_policy`, `decode`.
- Imports: the fixed WASI list. 4 inert stubs, the rest trap.
- Per call: new Store + Instance, dropped afterwards. Shared: Engine, Module,
  Linker.
- Struct layout: fixed, little-endian. No version field: host and guest ship
  in the same wheel and are built together.

Passing data. The host never picks an address in guest memory:

1. Host calls `alloc(n)`; the guest returns an offset in its linear memory.
2. Host copies policy and input bytes to that offset.
3. Host calls `decode(policy_off, policy_len, in_off, in_len, result_off)`.
4. Guest fills the result struct: status, demuxer, decoder, AAC type, rate,
   total sample count, and a table of
   segments (offset and count each).
5. Host copies the result and the samples out. The Store is dropped; the
   returned array owns its data and never points into guest memory.

Output segments. The guest does not know the output length before it has
decoded everything, so it collects samples in blocks that never move, not in
one growing buffer:

- Blocks start at 65,536 samples and each following block doubles size up to 2^20 samples (4 MiB).
- Reason: growing one buffer with `realloc` keeps the old and the new buffer
  alive together and leaves holes, so peak guest memory reaches 2–3 times the
  output size. The memory limit (512 MiB) is only twice the output limit
  (256 MiB). Wasm memory cannot shrink, so a temporary peak counts in full.
- Growing guest memory itself costs no copy: Wasmtime reserves 4 GiB of
  address space per instance by default and only makes more pages accessible.
  The copies avoided are the guest's own.
- Complexity cost, accepted: in the host, validate the untrusted table
  (segment count bounded, each run in bounds, counts sum to the total).
  Close to no extra code in the guest.
- Rejected: decoding twice (count, then fill an exact buffer). No table, but
  double the decode time.

Copies and checks:

- One copy in (input bytes, one `memmove`) and one copy out (samples, one
  `memmove` per segment into a preallocated array; 15–37 segments for 12
  minutes). No per-sample Python work. Probe: 50 MiB in takes 2.5 ms, 230 MiB
  out takes 88 ms.
- Pitfall in `wasmtime`'s Python API: `Memory.write` copies `bytes` twice
  (22 ms per 50 MiB). The host uses the direct pointer path instead.
- All offsets and counts from the guest are untrusted numbers. The host checks
  `offset + length <= memory size` itself before each copy.
  `Memory.read` does not raise on a bad range; it clamps like a Python slice
  (probe), so it cannot serve as the check.
- The host also checks count against the limits, the rate against the policy
  bounds, and that all samples are finite (vectorised, 43 ms per 230 MiB).
- Non-finite samples are an `AudioRejected` (4xx), not a `SandboxError`:
  a float WAV may legitimately contain NaN or Inf, so the guest is not at
  fault. The PyAV loader passed such samples on to the model.

## Limits

| Control | What it bounds | At the limit |
| --- | --- | --- |
| `Store.set_limits(memory_size=…)` | Guest linear memory. Host-enforced, holds against a compromised guest | `memory.grow` fails, guest `malloc` returns NULL → clean status |
| `Config.max_wasm_stack` | Wasmtime's native call stack | Trap |
| Link flags `--stack-first`, 1 MiB stack | Guest C stack (lives in linear memory). Stack sits at the bottom of memory, so an overflow wraps to just under 4 GiB and is out of bounds. This needs memory to end well below 4 GiB, hence the 3 GiB cap on `max_memory_bytes` | Trap |
| Epoch deadline | Wall-clock time | Trap `INTERRUPT` → `AudioRejected` |
| Input size, `max_samples` | Input and output size | Clean status |

- Host calls are not covered by the epoch; no import may block (`poll_oneoff`
  traps).
- Epoch interruption is a compile-time setting of the module. An AOT file
  built without it is rejected by an Engine with it.
- Configuration: `Limits` defaults in the wheel; vLLM sets them from `VLLM_*`
  env vars, like the existing decode limits.
- Memory default: 512 MiB. Measured need = upload + output +
  at most 30 MiB. Corpus: median 8 MiB, at most 161 MiB (1 h limits, native
  rate). Worst shapes at the 25 MB upload cap and 256 MiB byte limit: at most
  301 MiB. A deployment that raises the byte limit or the upload size must
  raise the memory limit to at least their sum plus 64 MiB.
- Time default: 180 s. One hour of 5.1 Opus (24 MiB, a legal
  upload under Privatemode's 1 h limit) takes 51 s in the guest on an idle
  machine (PyAV: 15 s) and hit a 60 s limit under load.

### Time limit

- The Engine has a counter (the epoch). A Store gets a deadline: "trap when
  the counter is N higher than now". Guest code checks the counter at loop
  starts and function entries.
- Wasmtime does not advance the counter itself. The host calls
  `Engine.increment_epoch()` from another thread; there is no other way to
  stop running guest code from outside.
- The counter is per Engine, so one increment moves the clock for all running
  decodes. Deadlines are therefore counted in ticks.
- Ticker: one daemon thread per `Decoder`, tick every 100 ms, sleeps while no
  decode runs. Deadline = time limit / tick, rounded up; exact to one tick.
  It runs while guests are busy, because guest calls release the GIL.

Cost, accepted: about 27 % of decode time in total (6–42 % per file on the
PoC guest). 12 minutes of audio still decode in 0.07–1.9 s.

- Cause: the check at each loop start may call the runtime, so the compiler
  keeps loop variables on the stack. Float loops, which codecs mostly are,
  suffer most. `-funroll-loops` and `-msimd128` do not help.
- Fuel costs the same and was rejected: its unit (instructions) is hard to
  set, and it does not free the worker thread at a known time.
- Possible later gain: Wasmtime draft PR #12990 (cheaper epoch checks), not
  evaluated.

## AOT

A `.cwasm` is the guest already compiled to native code by Wasmtime.

Facts (probe with the PoC guest on `wasmtime` 50.0.1):

| Question                               | Result                                                                                                                                                                                                                                   |
| -------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Works from Python?                     | Yes: `Module.serialize()`, `Module.deserialize_file()`                                                                                                                                                                                   |
| Load time                              | 3 ms, vs about 170 ms to compile the 1.7 MB guest at startup                                                                                                                                                                             |
| Size                                   | 4.5 MB                                                                                                                                                                                                                                   |
| Same output when compiled twice?       | Yes, byte-identical on one host                                                                                                                                                                                                          |
| Loads only under the right conditions? | Wasmtime checks this itself: wrong Config (epoch on/off) is rejected, CPU features the host lacks are rejected, non-artifacts are rejected. Wasmtime also requires the same Wasmtime version (documented; not testable with one version) |
| Is the file authenticated?             | No. A well-formed `.cwasm` is trusted native code. It must come only from our build, like any `.so`                                                                                                                                      |

### Portable build

The counterpart to manylinux is compiling for a named target instead of the
build machine's CPU:

- `Config.target = "x86_64-unknown-linux-gnu"` → uses only baseline x86_64
  features, not what the builder's CPU has. Probe: the output differs from a
  host-tuned build, loads on a normal Engine, and is not slower (0.93–1.02x).
- This also solves reproducibility: the builder's CPU no longer affects the
  output.
- Portable across x86_64 CPUs: yes. Across architectures: one `.cwasm` per
  target (e.g. a second one for aarch64). Across Wasmtime versions: no, it
  must be the exact version. The wheel therefore pins `wasmtime==<version>`.
- Compile it with the same `wasmtime` wheel that the image installs (from
  `runtime-wheels.json`), not the nixpkgs CLI. Then build-time and run-time
  library are the same file. Whether two different builds of one Wasmtime
  version accept each other's artifacts is unchecked.

### Picking the file at startup

The wheel ships `decode.wasm` and `decode.x86_64-linux.cwasm`. `Decoder` has
an `aot` mode:

| Mode             | Behaviour                                                                                                    | Use                               |
| ---------------- | ------------------------------------------------------------------------------------------------------------ | --------------------------------- |
| `auto` (default) | Try the `.cwasm`. If Wasmtime rejects it (other version, other CPU type), compile `decode.wasm` and log that | Dev venvs, tests, other platforms |
| `require`        | Only the `.cwasm`. Any failure is a startup error                                                            | Production image                  |
| `off`            | Always compile `decode.wasm`                                                                                 | Debugging                         |

The fallback needs no matching logic of ours: Wasmtime's own load check
decides.

### Lock-down for production

vLLM passes `aot` from `VLLM_AUDIO_DECODER_AOT`; the GPU image sets
`require`. A `.cwasm` that does not load stops the server at startup.

Follow-ups, in rising strength:

1. No `decode.wasm` in the image, so falling back is impossible, not just
   disabled. Without touching installed files: Nix builds a second wheel
   variant without `decode.wasm` for the image; the full wheel stays for dev
   and tests.
2. A `libwasmtime` built without the compiler, so the image holds no code
   that turns Wasm into native code. Wasmtime supports such builds; it means
   building the library ourselves instead of using the PyPI wheel. Not
   checked.

## Wasmtime version

- Source: always the PyPI wheel, hash-pinned in `runtime-wheels.json`. The
  image runs it and the build compiles the `.cwasm` with it. nixpkgs'
  Wasmtime is used nowhere.
- One pin, in `update-runtime-lock.py`. The wheel's `wasmtime==<version>`
  is generated from it.
- When to bump: on a Wasmtime security release, and with routine lock
  updates. A bump rebuilds the `.cwasm` in the same build; the suite is the
  gate.

## Evaluation

The decoder-compare suite (`media-lockdown/decoder-compare`, not in the repo), 303 cases at
16 kHz, wheel against the PyAV loader. Criterion: bit-identical to the PyAV
loader with x86 SIMD switched off (the code paths the guest runs), at most
2e-6 from the normal one.

- Verdicts: equal on every case but the two with non-finite samples, which
  only the wheel rejects. No crashes. One rejection message differs (the
  MPEG-PS case of "Format detection").
- Samples: all 255 decoded cases bit-identical to the no-SIMD reference, at
  most 9.5e-7 from the normal one.
- Time relative to PyAV: median 1.12x, 95th percentile 2.7x, worst 3.4x.
  Rejections cost a fixed 2–22 ms for the fresh instance.

Transcription accuracy (`media-lockdown/wer-check`, not in the repo): Continuum's five test
audio files, decoded locally through `load_audio_lockdown` and the wheel, sent
in a lossless codec to the production endpoint, compared with sending the original
file. Production limits (3600 s, 1 GiB), since two files exceed the vLLM
default of 600 s.

- whisper-large-v3: same transcripts; 0.07 % WER overall, all of it quote
  marks in one file.
- voxtral-mini-3b: within its run-to-run noise on four files.
- voxtral-mini-3b on the 27 min file (`long.mp3`): Voxtral drops small words
  late in long transcripts, also for the original file in production, and is
  not deterministic for identical input, see PM-713. A severe variant (17–19 % WER against
  6–8 %) appeared in 37 of 44 runs with the wheel's samples and 2 of 44 with
  the PyAV loader's, over three experiments. It is not specific to the wheel:
  - PyAV's samples with random one-step changes of the same size (12,677 of
    26 million 16-bit samples): 7 of 12 with one seed, 0 of 12 with another.
  - Guests patched to be closer to PyAV: 3 of 12 at 1,675 samples distance,
    0 of 16 at 979. Closeness does not predict the rate.
  - Six variants of the file cut at different start offsets: wheel 6 of 36,
    PyAV 7 of 36.
  - Every severe run starts at the same word (about 13 minutes in), whatever
    the input; the middle of the file is clean in all runs.

  Reading: the file sits at a tipping point of the model. Each exact input
  has its own stable rate, and any rounding-level difference can move it in
  either direction. Limits: one recording only; uploads were 16-bit. Details:
  `media-lockdown/audio-wasm-wheel/voxtral-sample-sensitivity.md` (not in the repo).

Why the samples differ from production, and why that stays
(same document):

- Cause: PyAV runs FFmpeg's SIMD x86 assembly routines, the guest the C ones.
  Same maths, different order of additions, fused multiply-add, and in one
  MP3 routine constants with fewer decimals. Resampler: every file not at
  16 kHz. Decoders: MP3, AAC, Opus, Vorbis; not FLAC, PCM, MP2.
- Production's samples are not one target: they change with the CPU's
  instruction-set level (3–6 distinct outputs per file).
- Wasm SIMD does not help. FFmpeg has Wasm SIMD code for HEVC only, and a
  guest built with `-msimd128` is bit-identical to the shipped one and no
  faster. Relaxed SIMD is host-dependent and was miscompiled.
- Rejected: C rewrites of the x86 routines that copy their operation order
  ("mirrors"). A prototype for the resampler and two MP3 routines works
  (93 of 255 cases bit-identical to PyAV instead of 41). A full match needs
  the FFT/MDCT as well, matches one CPU level only, patches FFmpeg, and
  costs speed. It would move single files across Voxtral's tipping point
  without making the model more robust.

## Deferred

| Question                                                | Boundary that holds meanwhile                                                          |
| ------------------------------------------------------- | -------------------------------------------------------------------------------------- |
| Where CI gets the wheel (tooling in progress)           | vLLM lockdown tests skip without the wheel; the wheel's own tests run in its Nix build |
| Coverage outside the suite: fuzzing, sandbox properties | Suite is the acceptance gate for this work                                             |
| CPU image: how to build it with the binary guest build  | Speech-to-text is not supported in the CPU image                                       |

## Limitations

- A small valid file can hold a decode worker for most of the time limit.
  The duration and byte limits count output samples; they do not bound the
  resampler's input work (input rate x channels x duration). Measured: a
  258 KB FLAC (598 s, 8 channels, 384 kHz) takes 48–56 s in the guest, about
  7x native. Two such uploads per minute occupy both default workers. The
  same attack works on the PyAV loader at about a seventh of the cost. The
  180 s time default makes one such file hold a worker longer; 60 s fails
  valid 1 h multichannel uploads under load. Accepted.
