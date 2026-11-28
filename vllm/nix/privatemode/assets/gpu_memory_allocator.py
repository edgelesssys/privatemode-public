# Holds GPU memory so that vLLM, started after it, sees a smaller GPU
# (emulateGpuMemory). On every visible GPU the free memory drops by --reserve-mib,
# the CUDA context included, until the process exits. --ready-file is written once
# the memory is held.
# Remove a stale --ready-file (it survives a container restart in an emptyDir),
# start it in the background and wait for the file; fail if the process exits
# first (any error), else the wait hangs. The waiter must remove the file: this
# process would do so too late, after the wait has seen the stale one.
import argparse
import json
import os
import sys
import time


def bytes_to_allocate(free_before, free_now, reserve):
    """Bytes to allocate so that free memory ends at free_before - reserve."""
    target_free = free_before - reserve
    if target_free < 0:
        raise ValueError(
            f"reserve {reserve >> 20} MiB exceeds free memory {free_before >> 20} MiB"
        )
    return max(free_now - target_free, 0)


def _log(rec):
    sys.stderr.write("GPUMEMALLOC " + json.dumps(rec) + "\n")
    sys.stderr.flush()


def reserve_all(reserve):
    import torch

    from vllm.third_party import pynvml

    pynvml.nvmlInit()
    held = []
    for dev in range(torch.cuda.device_count()):
        props = torch.cuda.get_device_properties(dev)
        handle = pynvml.nvmlDeviceGetHandleByUUID("GPU-" + str(props.uuid))

        def free(handle=handle):
            return pynvml.nvmlDeviceGetMemoryInfo(handle).free

        free_before = free()
        torch.zeros(1, device=dev)  # creates the CUDA context
        n = bytes_to_allocate(free_before, free(), reserve)
        held.append(torch.empty(n, dtype=torch.uint8, device=dev))
        _log(
            {
                "dev": dev,
                "name": props.name,
                "free_before_mib": free_before >> 20,
                "reserved_mib": (free_before - free()) >> 20,
                "free_after_mib": free() >> 20,
            }
        )
    return held


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--reserve-mib", type=int, required=True)
    parser.add_argument("--ready-file", required=True)
    args = parser.parse_args()
    if args.reserve_mib <= 0:
        parser.error("--reserve-mib must be > 0")

    _held = reserve_all(args.reserve_mib << 20)  # keeps the tensors alive
    open(args.ready_file, "w").close()
    _log({"ready": True, "pid": os.getpid()})
    while True:
        time.sleep(3600)


if __name__ == "__main__":
    main()
