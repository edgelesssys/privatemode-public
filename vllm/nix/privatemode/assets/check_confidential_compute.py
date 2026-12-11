#!/usr/bin/env python3
"""Refuse to start vLLM on a CUDA platform outside Confidential Computing mode.

The entrypoint runs this before vLLM. On a CC GPU, vLLM must use staged
host-device copies: its pinned UVA buffers read zeros there. The check asks vLLM
itself, so it also fails when an upgrade renames or drops the
VLLM_CONFIDENTIAL_COMPUTE override the entrypoint sets.
"""

import sys


def check() -> tuple[bool, str]:
    """Return whether vLLM may start and why."""
    from vllm.platforms import current_platform

    if not current_platform.is_cuda():
        return True, "not a CUDA platform, Confidential Computing check skipped"
    if not current_platform.is_confidential_compute():
        return False, (
            "vLLM does not run in NVIDIA Confidential Computing mode: "
            "VLLM_CONFIDENTIAL_COMPUTE=1 had no effect"
        )
    return True, "vLLM runs in NVIDIA Confidential Computing mode"


def main() -> int:
    ok, message = check()
    print(message if ok else f"error: {message}", file=sys.stderr)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
