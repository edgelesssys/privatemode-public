"""Runs the guest (`decode.wasm`, ABI in `guest/src/abi.rs`) in Wasmtime."""

import ctypes
import logging
import math
import struct
import threading
import time
import weakref
from collections.abc import Iterable
from contextlib import contextmanager
from pathlib import Path
from typing import Literal

import numpy as np
import numpy.typing as npt
import wasmtime
from PIL import Image

from ._policy import (
    _MAX_SIDE,
    _MODULE_MARGIN,
    FORMAT_IDS,
    SUPPORTED_FORMATS,
    ImageRejected,
    Limits,
    SandboxError,
    check_formats,
)

logger = logging.getLogger(__name__)

_MODULE_DIR = Path(__file__).parent
WASM_FILE = "decode.wasm"
AOT_FILE = "decode.x86_64-linux.cwasm"
AOT_TARGET = "x86_64-unknown-linux-gnu"
# x86-64-v2. The guest uses Wasm SIMD, which Cranelift emulates without them.
# Wasmtime refuses to load the precompiled module on a CPU that lacks one.
AOT_CPU_FLAGS = ("has_sse3", "has_ssse3", "has_sse41", "has_sse42", "has_popcnt")

_TICK_S = 0.1
# Native stack of guest code; must stay below the calling thread's stack (8 MiB
# by default on Linux). The guest's own stack lives in linear memory.
_MAX_WASM_STACK = 1 << 20
# The guest's `decode` refuses longer inputs.
_MAX_INPUT = (1 << 31) - 1

_PARAMS = struct.Struct("<QQII")
_RESULT = struct.Struct("<8I")
# wasmtime-py returns i32 values signed; guest offsets are unsigned.
_U32_MAX = 0xFFFFFFFF

# enum Status.
_DECODED, _REJECTED = 0, 1
# `ImageRejected.reason` per guest reason code (enum Reason).
_REASONS = (
    None,
    "format_not_allowed",
    "unsupported",
    "invalid_data",
    "pixel_limit",
    "out_of_memory",
)
# Pillow mode and bytes per pixel per layout (enum Layout).
_LAYOUTS = (None, ("L", 1), ("RGB", 3), ("RGBA", 4))
_FORMAT_NAMES = {i: name for name, i in FORMAT_IDS.items()}

_I32 = wasmtime.ValType.i32()
_EXPORTS = {
    "alloc": wasmtime.FuncType([_I32], [_I32]),
    "decode": wasmtime.FuncType([_I32] * 4, [_I32]),
}
# Exported by a WASI guest, i.e. with the deprecated formats; called once per
# instance before anything else.
_INITIALIZE = wasmtime.FuncType([], [])
_WASI = "wasi_snapshot_preview1"
_EFAULT = 21


def _random_get(caller: wasmtime.Caller, buf: int, buf_len: int) -> int:
    """Fills the range with zeros; EFAULT if it is not in guest memory.

    Never raises: wasmtime-py hands a host function's exception to whichever
    guest in the process traps next.
    """
    memory = caller.get("memory")
    buf, buf_len = buf & _U32_MAX, buf_len & _U32_MAX
    if not (
        isinstance(memory, wasmtime.Memory)
        and 0 < buf <= buf + buf_len <= memory.data_len(caller)
    ):
        return _EFAULT
    ctypes.memset(_base(memory, caller) + buf, 0, buf_len)
    return 0


def _from_other_host(e: BaseException) -> bool:
    """Whether `e` is another guest's pending host-function exception.

    wasmtime-py keeps one per process and raises it from `maybe_raise_last_exn`
    in whichever thread next sees a trap.
    """
    tb = e.__traceback__
    while tb is not None:
        if tb.tb_frame.f_code is wasmtime._func.maybe_raise_last_exn.__code__:
            return True
        tb = tb.tb_next
    return False


def _linker(engine: wasmtime.Engine) -> wasmtime.Linker:
    """Defines every import the guest may have.

    Wasmtime refuses to instantiate a module that imports anything else. Only
    the guest with the deprecated formats imports anything: `random_get`.
    """
    linker = wasmtime.Linker(engine)
    linker.define_func(
        _WASI,
        "random_get",
        wasmtime.FuncType([_I32, _I32], [_I32]),
        _random_get,
        access_caller=True,
    )
    return linker


def engine_config(target: str | None = None) -> wasmtime.Config:
    """The Engine config for loading and for precompiling the guest.

    Args:
        target: Target triple to compile for, with `AOT_CPU_FLAGS`; None for
            the host and its CPU features.

    """
    config = wasmtime.Config()
    config.epoch_interruption = True
    config.max_wasm_stack = _MAX_WASM_STACK
    if target is not None:
        config.target = target
        for flag in AOT_CPU_FLAGS:
            config.cranelift_flag_enable(flag)
    return config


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
            target=self._run, name="image-decoder-ticker", daemon=True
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


class _Rejection(Exception):
    """A rejection before the decode's details are attached.

    `message` selects the message where a reason has several; default `reason`.
    """

    def __init__(
        self, reason: str, format_id: int = 0, message: str | None = None
    ) -> None:
        super().__init__(reason)
        self.reason = reason
        self.format_id = format_id
        self.message = message or reason


class _Run:
    """One Store and Instance of the guest, closed on leaving the `with` block.

    Closing frees the guest's memory even while tracebacks still reference the
    Store.

    Raises:
        _Rejection: If the guest traps.
        SandboxError: If the guest cannot be instantiated or lacks an export.

    """

    def __init__(self, decoder: "Decoder", limits: Limits) -> None:
        self._ticker = decoder._ticker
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
            if (init := exports.get("_initialize")) is not None:
                self.call(self._func(init, "_initialize", _INITIALIZE), self.store)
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
        with self._ticker.running():
            try:
                return func(*args)
            except wasmtime.Trap as e:
                # Only the epoch deadline raises INTERRUPT. A Rust guest cannot
                # report running out of memory; it aborts like a panic does.
                if e.trap_code == wasmtime.TrapCode.INTERRUPT:
                    raise _Rejection("time_limit") from e
                raise _Rejection("guest_abort") from e
            except wasmtime.WasmtimeError as e:
                raise SandboxError(f"Cannot run the guest: {e}") from e
            except Exception as e:
                if not _from_other_host(e):
                    raise
                # wasmtime-py raises it in place of this guest's trap or error.
                raise _Rejection("guest_abort") from None

    def export(self, name: str, *args) -> int:
        return self.call(self._funcs[name], self.store, *args) & _U32_MAX

    def _check_range(self, off: int, size: int) -> None:
        if not 0 < off <= off + size <= self.memory.data_len(self.store):
            raise SandboxError(f"Guest range {off}+{size} is out of bounds.")

    def put(self, data: npt.NDArray[np.uint8]) -> int:
        """Copies `data` into a fresh guest allocation; 0 if it failed."""
        # The guest allocates at least 1 byte, also for empty data.
        off = self.export("alloc", data.size)
        if off == 0:
            return 0
        self._check_range(off, data.size)
        ctypes.memmove(
            _base(self.memory, self.store) + off, data.ctypes.data, data.size
        )
        return off

    def get(self, off: int, size: int) -> npt.NDArray[np.uint8]:
        """Copies a guest range into a new host array, without the GIL."""
        self._check_range(off, size)
        out = np.empty(size, np.uint8)
        ctypes.memmove(out.ctypes.data, _base(self.memory, self.store) + off, size)
        return out


class Decoder:
    """Decodes images in a fresh WebAssembly sandbox per call. Thread-safe.

    Not fork-safe: a forked child has no ticker, so time limits never fire.

    Args:
        formats: Allowed formats by Pillow name; a non-empty subset of
            `CEILING_FORMATS`; by default `SUPPORTED_FORMATS`. Repeated names
            are dropped.
        limits: Limits of each decode, unless `decode` overrides them.
        aot: "auto" loads the precompiled module if Wasmtime accepts it and
            else compiles `decode.wasm`; "require" only loads the precompiled
            module; "off" always compiles.

    Raises:
        ValueError: If `formats` is empty or names a format outside the ceiling.
        RuntimeError: If the module cannot be loaded or instantiated, e.g.
            because it imports something `_linker` does not define. Not a
            `SandboxError`.

    """

    def __init__(
        self,
        formats: Iterable[str] = SUPPORTED_FORMATS,
        limits: Limits = Limits(),  # noqa: B008
        aot: Literal["auto", "require", "off"] = "auto",
    ) -> None:
        self._formats = check_formats(formats)
        self._allowed = sum(1 << (FORMAT_IDS[f] - 1) for f in self._formats)
        self._limits = limits
        self._engine = wasmtime.Engine(engine_config())
        self._module = _load_module(self._engine, aot)
        self._linker = _linker(self._engine)
        self._ticker = _Ticker(self._engine)
        # Not at exit: a fork may have copied the ticker's lock held.
        weakref.finalize(self, self._ticker.stop).atexit = False
        try:
            with _Run(self, limits):
                pass
        except (SandboxError, _Rejection) as e:
            raise RuntimeError(f"Cannot run the image decoder: {e}") from e

    @property
    def limits(self) -> Limits:
        return self._limits

    def decode(self, data: bytes, *, limits: Limits | None = None) -> Image.Image:
        """Decode `data` with its EXIF orientation applied.

        Args:
            data: The uploaded file.
            limits: Replaces all of the Decoder's limits for this call, e.g.
                `dataclasses.replace(decoder.limits, max_pixels=...)`.

        Returns:
            A new image in mode L, RGB or RGBA, with the pixels and size only.
            It does not reference guest memory.

        Raises:
            ImageRejected: If the input is invalid or not allowed, exceeds a
                limit, or the guest traps.
            SandboxError: If the guest returns an invalid result.

        """
        limits = self._limits if limits is None else limits
        try:
            return self._decode(data, limits)
        except _Rejection as e:
            fmt = _FORMAT_NAMES.get(e.format_id)
            raise ImageRejected(
                e.reason, self._message(e.message, fmt, limits)
            ) from e.__cause__

    def _decode(self, data: bytes, limits: Limits) -> Image.Image:
        src = np.frombuffer(data, np.uint8)
        budget = limits.max_memory_bytes - src.size - _MODULE_MARGIN
        if budget <= 0 or src.size > _MAX_INPUT:
            raise _Rejection("out_of_memory")
        params = np.frombuffer(
            _PARAMS.pack(limits.max_pixels, budget, self._allowed, 0), np.uint8
        )
        with _Run(self, limits) as run:
            in_off = run.put(src)
            params_off = run.put(params)
            result_off = run.put(np.zeros(_RESULT.size, np.uint8))
            if not (in_off and params_off and result_off):
                raise _Rejection("out_of_memory")
            if run.export("decode", in_off, src.size, params_off, result_off):
                raise SandboxError("Guest refused the call.")
            result = _RESULT.unpack(run.get(result_off, _RESULT.size))
            mode, width, height, off, size = self._check(result, limits)
            pixels = run.get(off, size)
        if mode == "RGB":
            # Pillow stores RGB with 4 bytes per pixel, so this unpacks a copy.
            return Image.frombytes(mode, (width, height), pixels, "raw", mode, 0, 1)
        # The image keeps `pixels`, its only reference, alive.
        return Image.frombuffer(mode, (width, height), pixels, "raw", mode, 0, 1)

    def _check(
        self, result: tuple[int, ...], limits: Limits
    ) -> tuple[str, int, int, int, int]:
        """Validates the guest's result block, except the pixels' range.

        Returns:
            Pillow mode, width, height, pixel offset and pixel length.

        Raises:
            _Rejection: If the guest rejected the input, or the image exceeds
                `_MAX_SIDE`.
            SandboxError: If any field is out of its range or inconsistent.

        """
        status, reason, format_id, width, height, layout, off, size = result
        if format_id and format_id not in _FORMAT_NAMES:
            raise SandboxError(f"Guest returned format id {format_id}.")
        if status == _REJECTED and 0 < reason < len(_REASONS):
            name = _REASONS[reason]
            if name == "format_not_allowed" and (
                format_id == 0 or self._allowed_id(format_id)
            ):
                raise SandboxError(f"Guest refused allowed format id {format_id}.")
            raise _Rejection(name, format_id)
        if status != _DECODED or reason != 0:
            raise SandboxError(f"Guest returned status {status}, reason {reason}.")
        if not self._allowed_id(format_id):
            raise SandboxError(f"Guest decoded format id {format_id}.")
        if not 0 < layout < len(_LAYOUTS):
            raise SandboxError(f"Guest returned layout {layout}.")
        mode, bytes_per_pixel = _LAYOUTS[layout]
        if not (
            width > 0
            and height > 0
            and width * height <= limits.max_pixels
            and size == width * height * bytes_per_pixel
        ):
            raise SandboxError(
                f"Guest returned {width}x{height} {mode} in {size} bytes."
            )
        if width > _MAX_SIDE or height > _MAX_SIDE:
            raise _Rejection("pixel_limit", message="side_limit")
        return mode, width, height, off, size

    def _allowed_id(self, format_id: int) -> bool:
        return format_id > 0 and bool(self._allowed >> (format_id - 1) & 1)

    def _message(self, key: str, format: str | None, limits: Limits) -> str:
        return {
            "format_not_allowed": (
                f"Image format {format} is not allowed. "
                f"Allowed formats: {', '.join(self._formats)}."
            ),
            "unsupported": (
                "Image format or variant is not supported. "
                f"Allowed formats: {', '.join(self._formats)}."
            ),
            "invalid_data": "Image data is invalid or truncated.",
            # The guest's rejection does not say which of its two bounds.
            "pixel_limit": (
                f"Image exceeds the limit of {limits.max_pixels} pixels or of "
                f"{_MAX_SIDE} pixels in width or height."
            ),
            "side_limit": f"Image exceeds {_MAX_SIDE} pixels in width or height.",
            "out_of_memory": "Image decoding exceeded the memory limit.",
            "time_limit": (
                f"Image decoding exceeded the time limit of {limits.max_time_s}s."
            ),
            "guest_abort": "Image decoding failed.",
        }[key]
