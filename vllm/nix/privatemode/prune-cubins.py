"""Prune release-metadata kernels incompatible with all supported GPU families.

FlashInfer's cubin wheels include kernels for GPUs outside this package's
H100/B200/B300 targets. Removing only provably incompatible kernels reduces
image size without dropping supported model, dtype or head-dimension variants.

Do not modify checksums, metadata headers, or any unclassified artifact. The
release's C++ selectors are compiled and executed on the CPU before deletion;
the CUDA loaders apply these selectors before loading the selected config.
"""

import argparse
import csv
import hashlib
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path


def function(source, name, result="bool"):
    start = source.index(result + " " + name + "(")
    opening = source.index("{", start)
    depth = 1
    end = opening + 1
    while depth:
        depth += (source[end] == "{") - (source[end] == "}")
        end += 1
    return source[start:end]


def check_selectors(site):
    data = site / "flashinfer/data"
    code = """
#include <cassert>
#include <cmath>
#include <cstdint>
#include <initializer_list>
#include <iostream>
#define TLLM_RUBIN_FEATURES
#define FLASHINFER_CHECK(condition, ...) assert(condition)
namespace tg { enum class CudaArch { Sm100a, Sm100f, Sm103a, Sm107a }; }
namespace gemm::trtllm::gen { using CudaArch = tg::CudaArch; }
constexpr int kSM_100=100, kSM_103=103, kSM_107=107, kSM_100f=10100;
"""
    checks = []
    for index, runner in enumerate(("batched_gemm", "gemm", "low_latency_gemm")):
        source = (data / f"csrc/trtllm_{runner}_runner.cu").read_text()
        selector = function(source, "isArchCompatible")
        code += f"namespace check{index} {{ {selector} }}\n"
        checks.append(f"""
for (int sm : {{90, 100, 103}})
  assert(!check{index}::isArchCompatible(sm, tg::CudaArch::Sm107a));
assert(check{index}::isArchCompatible(107, tg::CudaArch::Sm107a));
assert(check{index}::isArchCompatible(100, tg::CudaArch::Sm100f));
assert(check{index}::isArchCompatible(103, tg::CudaArch::Sm100f));
""")
    source = (data / "include/flashinfer/trtllm/fmha/fmhaKernels.cuh").read_text()
    code += function(source, "isSMCompatible")
    checks.append("""
for (int sm : {90, 100, 103}) assert(!isSMCompatible(sm, 107));
assert(isSMCompatible(107, 107));
assert(isSMCompatible(90, 90));
assert(isSMCompatible(100, kSM_100f));
assert(isSMCompatible(103, kSM_100f));
""")
    code += "\nint main() {" + "\n".join(checks) + "}\n"
    with tempfile.TemporaryDirectory() as temp:
        cpp = Path(temp) / "selectors.cpp"
        cpp.write_text(code)
        exe = Path(temp) / "selectors"
        subprocess.run(
            [
                os.environ.get("CXX", "c++"),
                "-std=c++17",
                "-UNDEBUG",
                str(cpp),
                "-o",
                str(exe),
            ],
            check=True,
        )
        subprocess.run([str(exe)], check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("site", type=Path)
    parser.add_argument("--delete", action="store_true")
    args = parser.parse_args()
    check_selectors(args.site)
    root = args.site / "flashinfer_cubin/cubins"
    headers = sorted(root.rglob("*MetaInfo.h"))
    assert len(headers) == 3, headers
    removed = []
    kept = 0
    for header in headers:
        source = header.read_text()
        if header.name == "flashInferMetaInfo.h":
            definition = source.split("struct TllmGenFmhaKernelMetaInfo\n{", 1)[
                1
            ].split("};", 1)[0]
            fields = re.findall(r"^\s+.+?\s+(\w+);$", definition, re.M)
            records = []
            for line in source.splitlines():
                if not line.startswith("{ DATA_TYPE_"):
                    continue
                values = next(csv.reader([line[1:-2]], skipinitialspace=True))
                assert len(fields) == len(values)
                meta = dict(zip(fields, values, strict=True))
                records.append(
                    (
                        meta["mSM"].removeprefix("kSM_"),
                        meta["mFuncName"],
                        meta["sha256"],
                    )
                )
        else:
            records = re.findall(
                r'\{nullptr, 0, \d+, "([^"]+)", \d+, "([0-9a-f]{64})"'
                r"(.*?)\}, gemm::SmVersion::Sm(\w+)\},",
                source,
                re.S,
            )
            records = [
                (
                    arch,
                    name[0].upper() + name[1:],
                    checksum,
                )
                for name, checksum, options, arch in records
            ]
        assert records, header
        bundle = header.parent.parent
        files = {p.stem: p for p in bundle.glob("*.cubin")}
        assert set(files) == {name for _, name, _ in records}, header
        # Several FMHA configurations share the same cubin. All records for
        # that file must agree on its architecture and digest before removal.
        unique = {}
        for arch, name, checksum in records:
            previous = unique.setdefault(name, (arch, checksum))
            assert previous == (arch, checksum), name
        for name, (arch, checksum) in unique.items():
            path = files[name]
            assert hashlib.sha256(path.read_bytes()).hexdigest() == checksum, path
            if arch in ("107", "107a"):
                removed.append(
                    {
                        "path": str(path.relative_to(root)),
                        "bytes": path.stat().st_size,
                        "sha256": checksum,
                        "reason": "architecture",
                    }
                )
            else:
                kept += 1
    assert removed and kept
    print(
        json.dumps(
            {
                "removed": removed,
                "removedBytes": sum(p["bytes"] for p in removed),
                "retainedRecords": kept,
            },
            indent=2,
        )
    )
    if args.delete:
        for item in removed:
            (root / item["path"]).unlink()


if __name__ == "__main__":
    main()
