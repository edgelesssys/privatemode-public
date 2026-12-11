"""Runs the guest (`decode.wasm`, ABI in `guest/abi.h`) in Wasmtime."""

import ctypes
import logging
import math
import struct
import threading
import time
import weakref
from contextlib import contextmanager
from pathlib import Path
from typing import Literal, NoReturn

import numpy as np
import numpy.typing as npt
import wasmtime

from ._policy import (
    _MAX_MEMORY_BYTES,
    AAC_OBJECT_TYPES,
    AUDITED_AUDIO_FORMATS,
    MAX_FRAME_S,
    MAX_SAMPLE_RATE,
    MAX_SETUP_CHANGES,
    MIN_SAMPLE_RATE,
    AudioRejected,
    Limits,
    Policy,
    SandboxError,
)

logger = logging.getLogger(__name__)

_MODULE_DIR = Path(__file__).parent
WASM_FILE = "decode.wasm"
AOT_FILE = "decode.x86_64-linux.cwasm"
AOT_TARGET = "x86_64-unknown-linux-gnu"

_TICK_S = 0.1
# Native stack of guest code; must stay below the calling thread's stack (8 MiB
# by default on Linux). The guest's C stack lives in linear memory.
_MAX_WASM_STACK = 1 << 20

_POLICY = struct.Struct("<6IdQ128s256s")
_RESULT = struct.Struct("<iIIIIIq2I64s32s")
_SEGMENT = struct.Struct("<II")
_UINT64_MAX = (1 << 64) - 1
# wasmtime-py returns i32 values signed; guest offsets are unsigned.
_U32_MAX = 0xFFFFFFFF
# DEC_MIN_SEGMENT_SAMPLES in abi.h: every segment but the last holds at least this.
_MIN_SEGMENT_SAMPLES = 65536
_MAX_SEGMENTS = _MAX_MEMORY_BYTES // (4 * _MIN_SEGMENT_SAMPLES) + 1

# `AudioRejected.reason` per guest status (enum dec_status).
_REASONS = (
    "ok",
    "invalid",
    "audio_stream_count",
    "video_stream",
    "codec",
    "aac_object_type",
    "aac_config_change",
    "sample_rate_low",
    "sample_rate_high",
    "frame_too_long",
    "setup_changes",
    "too_long",
    "too_large",
    "no_audio",
    "out_of_memory",
)
_CODEC_NAME_CHARS = frozenset(b"abcdefghijklmnopqrstuvwxyz0123456789_.")

_I32 = wasmtime.ValType.i32()
_I64 = wasmtime.ValType.i64()
_EXPORTS = {
    "_initialize": wasmtime.FuncType([], []),
    "alloc": wasmtime.FuncType([_I32], [_I32]),
    "check_policy": wasmtime.FuncType([_I32] * 2, [_I32]),
    "decode": wasmtime.FuncType([_I32] * 5, []),
}
_WASI = "wasi_snapshot_preview1"
# Every import the guest may have, with its WASI signature. Wasmtime refuses to
# instantiate a module that imports anything else.
_WASI_IMPORTS: dict[str, tuple[list[wasmtime.ValType], list[wasmtime.ValType]]] = {
    "environ_get": ([_I32, _I32], [_I32]),
    "environ_sizes_get": ([_I32, _I32], [_I32]),
    "clock_time_get": ([_I32, _I64, _I32], [_I32]),
    "fd_close": ([_I32], [_I32]),
    "fd_fdstat_get": ([_I32, _I32], [_I32]),
    "fd_fdstat_set_flags": ([_I32, _I32], [_I32]),
    "fd_prestat_get": ([_I32, _I32], [_I32]),
    "fd_prestat_dir_name": ([_I32, _I32, _I32], [_I32]),
    "fd_read": ([_I32, _I32, _I32, _I32], [_I32]),
    "fd_seek": ([_I32, _I64, _I32, _I32], [_I32]),
    "fd_write": ([_I32, _I32, _I32, _I32], [_I32]),
    "path_open": ([_I32] * 5 + [_I64, _I64, _I32, _I32], [_I32]),
    "poll_oneoff": ([_I32, _I32, _I32, _I32], [_I32]),
    "proc_exit": ([_I32], []),
}
_EBADF = 8

# What the guest running on this thread did wrong in a host function.
# wasmtime-py hands a host function's exception to whichever thread traps next,
# so the exception that arrives may belong to another guest.
_violation = threading.local()


class _Violation(Exception):
    pass


def _violate(cause: str) -> NoReturn:
    _violation.cause = cause
    raise _Violation(cause)


def _from_other_host(e: BaseException) -> bool:
    """Whether `e` is a pending host-function exception, maybe another guest's.

    wasmtime-py keeps one per process and raises it from `maybe_raise_last_exn`
    in whichever thread next sees a trap.
    """
    tb = e.__traceback__
    while tb is not None:
        if tb.tb_frame.f_code is wasmtime._func.maybe_raise_last_exn.__code__:
            return True
        tb = tb.tb_next
    return False


def engine_config(target: str | None = None) -> wasmtime.Config:
    """The Engine config for loading and for precompiling the guest.

    Args:
        target: Target triple to compile for; None for the host.

    """
    config = wasmtime.Config()
    config.epoch_interruption = True
    config.max_wasm_stack = _MAX_WASM_STACK
    if target is not None:
        config.target = target
    return config


def _write(caller: wasmtime.Caller, off: int, data: bytes) -> None:
    memory = caller.get("memory")
    if not isinstance(memory, wasmtime.Memory):
        _violate("called WASI without exporting memory")
    off &= _U32_MAX
    if not 0 < off <= off + len(data) <= memory.data_len(caller):
        _violate("passed an out-of-bounds WASI pointer")
    ctypes.memmove(_base(memory, caller) + off, data, len(data))


def _environ_sizes_get(caller, count_off: int, size_off: int) -> int:
    _write(caller, count_off, b"\0" * 4)
    _write(caller, size_off, b"\0" * 4)
    return 0


def _clock_time_get(caller, clock_id: int, precision: int, time_off: int) -> int:
    _write(caller, time_off, b"\0" * 8)
    return 0


def _ebadf(caller, *args) -> int:
    return _EBADF


_INERT = {
    "environ_sizes_get": _environ_sizes_get,
    "clock_time_get": _clock_time_get,
    "fd_write": _ebadf,
    "fd_fdstat_get": _ebadf,
}


def _trap(name: str):
    def trap(caller, *args) -> NoReturn:
        _violate(f"called WASI function {name}")

    return trap


def _linker(engine: wasmtime.Engine) -> wasmtime.Linker:
    linker = wasmtime.Linker(engine)
    for name, (params, results) in _WASI_IMPORTS.items():
        linker.define_func(
            _WASI,
            name,
            wasmtime.FuncType(params, results),
            _INERT.get(name) or _trap(name),
            access_caller=True,
        )
    return linker


def _load_module(
    engine: wasmtime.Engine, aot: Literal["auto", "require", "off"]
) -> wasmtime.Module:
    if aot not in ("auto", "require", "off"):
        raise ValueError(f"Invalid aot mode: {aot!r}.")
    wasm, cwasm = _MODULE_DIR / WASM_FILE, _MODULE_DIR / AOT_FILE
    if aot != "off":
        try:
            return wasmtime.Module.deserialize_file(engine, str(cwasm))
        except wasmtime.WasmtimeError as e:
            if aot == "require":
                raise RuntimeError(f"Cannot load {cwasm}: {e}") from e
            if cwasm.exists():
                logger.warning("Cannot load %s (%s); compiling %s.", cwasm, e, wasm)
            else:
                logger.info("%s not found; compiling %s.", cwasm, wasm)
    try:
        return wasmtime.Module.from_file(engine, str(wasm))
    except (wasmtime.WasmtimeError, OSError) as e:
        raise RuntimeError(f"Cannot compile {wasm}: {e}") from e


def _base(memory: wasmtime.Memory, store) -> int:
    return ctypes.addressof(memory.data_ptr(store).contents)


class _Ticker:
    """Increments the Engine's epoch every tick while a guest call runs."""

    def __init__(self, engine: wasmtime.Engine) -> None:
        self._engine = engine
        self._cond = threading.Condition()
        self._active = 0
        self._stopped = False
        threading.Thread(
            target=self._run, name="audio-decoder-ticker", daemon=True
        ).start()

    def _run(self) -> None:
        while True:
            with self._cond:
                while not self._active and not self._stopped:
                    self._cond.wait()
                if self._stopped:
                    return
            time.sleep(_TICK_S)
            self._engine.increment_epoch()

    def stop(self) -> None:
        with self._cond:
            self._stopped = True
            self._cond.notify()

    @contextmanager
    def running(self):
        with self._cond:
            self._active += 1
            self._cond.notify()
        try:
            yield
        finally:
            with self._cond:
                self._active -= 1


class _Run:
    """One Store and Instance of the guest, closed on leaving the `with` block.

    Closing frees the guest's memory even while tracebacks still reference the
    Store.

    Raises:
        SandboxError: If the guest cannot be instantiated, lacks an export or
            traps.
        AudioRejected: If the guest exceeds the time limit.

    """

    def __init__(self, decoder: "Decoder", limits: Limits) -> None:
        self._ticker = decoder._ticker
        self._policy = decoder._policy
        self._limits = limits
        self.store = wasmtime.Store(decoder._engine)
        try:
            self.store.set_limits(memory_size=limits.max_memory_bytes)
            # One tick extra: the first tick may come right after the call starts.
            self.store.set_epoch_deadline(math.ceil(limits.max_time_s / _TICK_S) + 1)
            instance = self.call(
                decoder._linker.instantiate, self.store, decoder._module
            )
            exports = instance.exports(self.store)
            memory = exports.get("memory")
            if not isinstance(memory, wasmtime.Memory):
                raise SandboxError("Guest exports no memory.")
            self.memory = memory
            self._funcs = {
                name: self._func(exports.get(name), name, ty)
                for name, ty in _EXPORTS.items()
            }
            self.export("_initialize")
        except BaseException:
            self.store.close()
            raise

    def __enter__(self) -> "_Run":
        return self

    def __exit__(self, *exc) -> None:
        self.store.close()

    def _func(self, func, name: str, ty: wasmtime.FuncType) -> wasmtime.Func:
        if not (
            isinstance(func, wasmtime.Func)
            and func.type(self.store).params == ty.params
            and func.type(self.store).results == ty.results
        ):
            raise SandboxError(f"Guest export {name} is missing or mistyped.")
        return func

    def call(self, func, *args):
        _violation.cause = None
        with self._ticker.running():
            try:
                return func(*args)
            except Exception as e:
                if error := self._error(e):
                    raise error from e
                raise

    def _error(self, e: Exception) -> SandboxError | AudioRejected | None:
        """The error to raise for `e`; None to let a host fault pass.

        Raises:
            SandboxError: Without a cause, if `e` may be another guest's.

        """
        # A WASI violation is checked first: it stays a SandboxError even when
        # the deadline passed at the same time.
        if _violation.cause:
            return SandboxError(f"Guest {_violation.cause}.")
        if isinstance(e, _Violation) or _from_other_host(e):
            raise SandboxError(
                "Guest trapped; the cause was lost to another guest's host error."
            ) from None
        # Only the epoch deadline raises INTERRUPT. Like the memory limit, the
        # time limit is a rejection of the input.
        if isinstance(e, wasmtime.Trap):
            if e.trap_code == wasmtime.TrapCode.INTERRUPT:
                return _rejected("time_limit", self._limits, self._policy)
            return SandboxError(f"Guest trapped: {e}")
        if isinstance(e, wasmtime.WasmtimeError):
            return SandboxError(f"Cannot run the guest: {e}")
        return None

    def export(self, name: str, *args) -> int:
        return self.call(self._funcs[name], self.store, *args)

    def _check_range(self, off: int, size: int) -> None:
        if not 0 < off <= off + size <= self.memory.data_len(self.store):
            raise SandboxError(f"Guest range {off}+{size} is out of bounds.")

    def put(self, data: npt.NDArray[np.uint8]) -> int:
        """Copies `data` into a fresh guest allocation; 0 if it failed."""
        off = self.export("alloc", max(data.size, 1)) & _U32_MAX
        if off == 0:
            return 0
        self._check_range(off, data.size)
        ctypes.memmove(
            _base(self.memory, self.store) + off, data.ctypes.data, data.size
        )
        return off

    def get(self, off: int, size: int) -> bytes:
        self._check_range(off, size)
        return ctypes.string_at(_base(self.memory, self.store) + off, size)

    def get_samples(
        self, segments: npt.NDArray[np.uint32], count: int
    ) -> npt.NDArray[np.float32]:
        """Copies the samples of a validated segment table into one array."""
        samples = np.empty(count, np.float32)
        base, pos = _base(self.memory, self.store), samples.ctypes.data
        for off, n in segments.tolist():
            ctypes.memmove(pos, base + off, 4 * n)
            pos += 4 * n
        return samples

    def check_segments(self, off: int, n: int, count: int) -> npt.NDArray[np.uint32]:
        """Reads the segment table; its runs must be in bounds and sum to `count`.

        `count` must fit in guest memory, which bounds the host's copy.
        """
        if not (
            0 < n <= min(count, _MAX_SEGMENTS)
            and 4 * count <= self.memory.data_len(self.store)
        ):
            raise SandboxError(f"Guest returned {n} segments for {count} samples.")
        table = np.frombuffer(self.get(off, _SEGMENT.size * n), "<u4").reshape(n, 2)
        offs, counts = table.astype(np.int64).T
        if not (
            (offs > 0).all()
            and (offs % 4 == 0).all()
            and (counts > 0).all()
            and (offs + 4 * counts <= self.memory.data_len(self.store)).all()
            and counts.sum() == count
        ):
            raise SandboxError("Guest returned an invalid segment table.")
        return table


class Decoder:
    """Decodes audio in a fresh WebAssembly sandbox per call. Thread-safe.

    Not fork-safe: a forked child has no ticker, so time limits never fire.

    Args:
        policy: Allowed demuxers and decoders.
        limits: Limits of each decode, unless `decode` overrides them.
        aot: "auto" loads the precompiled module if Wasmtime accepts it and
            else compiles `decode.wasm`; "require" only loads the precompiled
            module; "off" always compiles.

    Raises:
        RuntimeError: If the module cannot be loaded, imports something the
            host does not provide, lacks or mistypes an export, or lacks a
            demuxer or decoder of `policy`.

    """

    def __init__(
        self,
        policy: Policy = Policy(),  # noqa: B008
        limits: Limits = Limits(),  # noqa: B008
        aot: Literal["auto", "require", "off"] = "auto",
    ) -> None:
        self._policy = policy
        self._limits = limits
        self._engine = wasmtime.Engine(engine_config())
        self._module = _load_module(self._engine, aot)
        self._linker = _linker(self._engine)
        self._ticker = _Ticker(self._engine)
        # Not at exit: a fork may have copied the ticker's lock held.
        weakref.finalize(self, self._ticker.stop).atexit = False
        self._check_policy()

    @property
    def limits(self) -> Limits:
        return self._limits

    def _check_policy(self) -> None:
        policy = np.frombuffer(self._pack_policy(self._limits, None), np.uint8)
        try:
            with _Run(self, self._limits) as run:
                off = run.put(policy)
                if not off:
                    raise SandboxError("Out of memory.")
                status = run.export("check_policy", off, policy.size)
        # AudioRejected: the startup run exceeded the time limit.
        except (SandboxError, AudioRejected) as e:
            raise RuntimeError(f"Cannot run the audio decoder: {e}") from e
        names = (*self._policy.formats, *self._policy.codecs)
        if status == 0:
            return
        if 0 < status <= len(names):
            raise RuntimeError(
                f"Audio decoder build lacks the demuxer or decoder "
                f"'{names[status - 1]}'."
            )
        raise RuntimeError(f"Audio decoder rejected the policy (status {status}).")

    def _pack_policy(self, limits: Limits, sr: int | None) -> bytes:
        return _POLICY.pack(
            MIN_SAMPLE_RATE,
            MAX_SAMPLE_RATE,
            MAX_FRAME_S,
            MAX_SETUP_CHANGES,
            sr or 0,
            sum(1 << t for t in AAC_OBJECT_TYPES),
            math.inf if limits.max_duration_s is None else limits.max_duration_s,
            _UINT64_MAX
            if limits.max_decode_bytes is None
            else min(limits.max_decode_bytes, _UINT64_MAX),
            ",".join(self._policy.formats).encode(),
            ",".join(self._policy.codecs).encode(),
        )

    def decode(
        self, data: bytes, sr: int | None, *, limits: Limits | None = None
    ) -> tuple[npt.NDArray[np.float32], int]:
        """Decode `data` to mono float32 samples.

        Args:
            data: The uploaded file.
            sr: Output sample rate; None for the rate of the first frame.
            limits: Replaces all of the Decoder's limits for this call, e.g.
                `dataclasses.replace(decoder.limits, max_duration_s=...)`.

        Returns:
            The samples, owned by the caller, and their sample rate.

        Raises:
            AudioRejected: If the input is invalid, not allowed, has non-finite
                samples, or exceeds the duration, size, memory or time limit.
            SandboxError: If the guest traps for another reason or returns an
                invalid result.

        """
        if sr is not None and not 0 < sr <= 0x7FFFFFFF:
            raise ValueError(f"Invalid sample rate: {sr}.")
        limits = limits or self._limits
        src = np.frombuffer(data, np.uint8)
        if src.size > _U32_MAX:
            raise _rejected("out_of_memory", limits, self._policy)
        policy = np.frombuffer(self._pack_policy(limits, sr), np.uint8)
        with _Run(self, limits) as run:
            policy_off = run.put(policy)
            data_off = run.put(src)
            result_off = run.put(np.zeros(_RESULT.size, np.uint8))
            if not (policy_off and data_off and result_off):
                raise _rejected("out_of_memory", limits, self._policy)
            run.export(
                "decode", policy_off, policy.size, data_off, src.size, result_off
            )
            (
                status,
                rate,
                count,
                segments_off,
                segments_count,
                aac_count,
                value,
                *aac_types,
                _,
                decoder,
            ) = _RESULT.unpack(run.get(result_off, _RESULT.size))
            if not 0 <= status < len(_REASONS) or aac_count > 2:
                raise SandboxError(
                    "Guest returned an invalid status or AAC object type count."
                )
            if status:
                raise _rejected(
                    _REASONS[status],
                    limits,
                    self._policy,
                    value,
                    aac_types[:aac_count],
                    decoder,
                )
            if not (
                rate == sr
                if sr is not None
                else MIN_SAMPLE_RATE <= rate <= MAX_SAMPLE_RATE
            ):
                raise SandboxError(f"Guest returned sample rate {rate}.")
            if (
                limits.max_decode_bytes is not None
                and 4 * count > limits.max_decode_bytes
            ) or (
                limits.max_duration_s is not None
                and count > rate * limits.max_duration_s
            ):
                raise SandboxError(f"Guest returned {count} samples.")
            segments = run.check_segments(segments_off, segments_count, count)
            samples = run.get_samples(segments, count)
        if not np.isfinite(samples).all():
            del samples  # the traceback would keep it alive
            raise AudioRejected("non_finite", "Audio contains non-finite samples.")
        return samples, rate


def _rejected(
    reason: str,
    limits: Limits,
    policy: Policy,
    value: int = 0,
    aac_types: list[int] | tuple[()] = (),
    decoder: bytes = b"",
) -> AudioRejected:
    """The rejection for a guest status, with vLLM's error message.

    Raises:
        SandboxError: If the details contradict the status or the limits.

    """
    if reason == "invalid":
        types = sorted(t for f in policy.formats for t in AUDITED_AUDIO_FORMATS[f])
        message = (
            f"Audio is invalid or not one of the supported formats: {', '.join(types)}."
        )
    elif reason == "codec":
        name = decoder.split(b"\0")[0]
        if _CODEC_NAME_CHARS.issuperset(name):
            message = f"Audio codec '{name.decode() or None}' is not supported."
        else:
            message = "Audio codec is not supported."
    elif reason == "too_long":
        if limits.max_duration_s is None:
            raise SandboxError("Guest reported a duration limit that is not set.")
        message = f"Audio exceeds maximum allowed duration of {limits.max_duration_s}s."
    elif reason == "too_large":
        if limits.max_decode_bytes is None:
            raise SandboxError("Guest reported a size limit that is not set.")
        message = (
            f"Audio decode exceeded {limits.max_decode_bytes / (1 << 20):.0f} MiB."
        )
    else:
        if not {
            "audio_stream_count": 0 <= value != 1,
            "sample_rate_low": 0 <= value < MIN_SAMPLE_RATE,
            "sample_rate_high": MAX_SAMPLE_RATE < value <= _U32_MAX,
            "aac_object_type": not aac_types or aac_types[-1] not in AAC_OBJECT_TYPES,
        }.get(reason, True):
            raise SandboxError(f"Guest returned inconsistent details for {reason}.")
        aac_name = "/".join(map(str, aac_types)) or "unknown"
        message = {
            "audio_stream_count": f"Expected exactly one audio stream, found {value}.",
            "video_stream": "Video streams are not supported.",
            "aac_object_type": f"AAC object type {aac_name} is not supported.",
            "aac_config_change": "AAC codec configuration changes are not supported.",
            "sample_rate_low": (
                f"Audio sample rate {value} Hz is below {MIN_SAMPLE_RATE} Hz."
            ),
            "sample_rate_high": (
                f"Audio sample rate {value} Hz is above {MAX_SAMPLE_RATE} Hz."
            ),
            "frame_too_long": f"Audio frame is longer than {MAX_FRAME_S}s.",
            "setup_changes": (
                "Audio changes its sample rate or channel layout too often."
            ),
            "no_audio": "No audio found in the input.",
            "out_of_memory": "Audio decoding exceeded the memory limit.",
            "time_limit": (
                f"Audio decoding exceeded the time limit of {limits.max_time_s}s."
            ),
        }[reason]
    return AudioRejected(reason, message)
