"""Resolve serving dependencies without building or importing vLLM.

The source-built image needs a complete serving lock, including audio extras,
whose native dependencies are ABI-compatible with the build's Torch/CUDA stack.
This resolver constrains those versions and the pinned media wheel URLs,
explicitly supplies FlashInfer cubins and architecture-specific JIT caches (not
on PyPI), and writes runtime-wheels.json through lock-build-deps.py. It runs
during upgrades, not image builds or startup.

Run in nix develop with the vLLM version as the only argument. The resolver uses
upstream wheel metadata, but excludes that wheel from the result: the package
always builds vLLM itself. Review the generated URLs, versions and hashes.
"""

import json
import re
import subprocess
import sys
import tempfile
from pathlib import Path

package = Path(__file__).resolve().parent
build = json.loads((package / "wheels.json").read_text())
previous = json.loads((package / "runtime-wheels.json").read_text())
cubins = next(wheel for wheel in previous if wheel["name"] == "flashinfer-cubin")
jit_cache = [
    wheel for wheel in previous if wheel["name"].startswith("flashinfer-jit-cache")
]
# Torch (and FlashInfer's nccl-extensions) pin an older NCCL than upstream's
# image, which overrides it with the Dockerfile's NCCL_VERSION. Torch's NCCL
# makes tensor-parallel decoding under load markedly slower. The CUDA build does
# not use NCCL, so only the serving lock overrides it.
nccl = re.search(
    r"^ARG NCCL_VERSION=(\S+)$",
    (package.parents[1] / "docker" / "Dockerfile").read_text(),
    re.MULTILINE,
)
if not nccl:
    sys.exit("docker/Dockerfile has no ARG NCCL_VERSION")
nccl = nccl.group(1)
with tempfile.TemporaryDirectory() as directory:
    directory = Path(directory)
    requirements = directory / "requirements.txt"
    requirements.write_text(
        f"vllm[audio]=={sys.argv[1]}\n"
        f"flashinfer-cubin @ {cubins['url']}\n"
        # Retain NIXL for the chart's patched KV-transfer support. Keep its
        # release pin in sync with upstream requirements/kv_connectors.txt.
        "nixl==1.5.2\n"
        # Runs the audio and image decoder wheels and compiles their .cwasm,
        # which loads only with this exact version. Their pins are read from
        # the lock.
        # By URL: the py3-none-any wheel, uv's first choice, holds only the
        # Windows library.
        "wasmtime @ https://files.pythonhosted.org/packages/d5/9d/"
        "97c109d4a25c716c4045644398d7e684e1d4fa5ec6c99412b5cba35a9a98/"
        "wasmtime-50.0.1-py3-none-manylinux1_x86_64.whl\n"
    )
    constraints = directory / "constraints.txt"
    constraints.write_text(
        "".join(
            f"{wheel['name']} @ {wheel['url']}\n"
            for wheel in build
            if wheel["name"] in ("torch", "triton")
            or (
                wheel["name"].startswith("nvidia-")
                and not wheel["name"].startswith("nvidia-nccl-")
            )
        )
        + "".join(
            f"{wheel['name']} @ {wheel['url']}\n"
            for wheel in previous
            if wheel["name"]
            in (
                "torchaudio",
                "torchvision",
                "av",
                "scipy",
                "soundfile",
                "soxr",
            )
        )
    )
    overrides = directory / "overrides.txt"
    # The build lock names the CUDA-major NCCL package. Fails if it has none.
    nccl_package = next(
        wheel["name"] for wheel in build if wheel["name"].startswith("nvidia-nccl-")
    )
    overrides.write_text(f"{nccl_package}=={nccl}\n")
    lock = directory / "pylock.toml"
    subprocess.run(
        [
            "uv",
            "pip",
            "compile",
            str(requirements),
            "--constraint",
            str(constraints),
            "--override",
            str(overrides),
            "--python-version",
            "3.12",
            "--python-platform",
            "x86_64-manylinux_2_39",
            "--only-binary",
            ":all:",
            "--no-header",
            "--format",
            "pylock.toml",
            "--output-file",
            str(lock),
        ],
        check=True,
        stdout=subprocess.DEVNULL,
    )
    result = subprocess.check_output(
        [sys.executable, str(package / "lock-build-deps.py"), str(lock), "vllm"],
        text=True,
    )
    # Speech-to-text uploads use the Wasm decoder. PyAV handles host resampling.
    # Neither torchcodec nor the system FFmpeg it loads is shipped.
    resolved = [w for w in json.loads(result) if w["name"] != "torchcodec"]
    flashinfer = next(w for w in resolved if w["name"] == "flashinfer-python")
    # Retain the reviewed CUDA/architecture subset. Resolving the shim would
    # pull every architecture; runtime.nix specializes its dependency metadata.
    # Fail an upgrade rather than silently retaining incompatible cache wheels.
    assert all(w["version"].split("+")[0] == flashinfer["version"] for w in jit_cache)
    resolved.extend(jit_cache)
    resolved.sort(key=lambda wheel: wheel["name"])
    (package / "runtime-wheels.json").write_text(json.dumps(resolved, indent=2) + "\n")
