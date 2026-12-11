/* wasi-libc's WASI imports, defined in the module so that wasm-ld resolves
 * them here instead of importing them: empty environment, clock 0, every fd
 * EBADF, proc_exit traps. random_get stays an import: Rust's standard library
 * references it under its own symbol. */
#include <stdint.h>

#define STUB(name) __attribute__((used)) int32_t __imported_wasi_snapshot_preview1_##name
#define EBADF 8

STUB(environ_get)(int32_t a, int32_t b) { (void)a; (void)b; return 0; }
STUB(environ_sizes_get)(int32_t count, int32_t size) {
    *(uint32_t *)(uintptr_t)count = 0;
    *(uint32_t *)(uintptr_t)size = 0;
    return 0;
}
STUB(clock_time_get)(int32_t id, int64_t precision, int32_t out) {
    (void)id; (void)precision;
    *(uint64_t *)(uintptr_t)out = 0;
    return 0;
}
STUB(fd_close)(int32_t fd) { (void)fd; return EBADF; }
STUB(fd_fdstat_get)(int32_t fd, int32_t out) { (void)fd; (void)out; return EBADF; }
STUB(fd_prestat_get)(int32_t fd, int32_t out) { (void)fd; (void)out; return EBADF; }
STUB(fd_prestat_dir_name)(int32_t fd, int32_t p, int32_t n) { (void)fd; (void)p; (void)n; return EBADF; }
STUB(fd_seek)(int32_t fd, int64_t off, int32_t wh, int32_t out) { (void)fd; (void)off; (void)wh; (void)out; return EBADF; }
STUB(fd_write)(int32_t fd, int32_t iov, int32_t n, int32_t out) { (void)fd; (void)iov; (void)n; (void)out; return EBADF; }
__attribute__((used, noreturn)) void __imported_wasi_snapshot_preview1_proc_exit(int32_t code) {
    (void)code;
    __builtin_trap();
}
