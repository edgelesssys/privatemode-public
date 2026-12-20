# Nix-built vLLM

This is the Nix derivation for the vLLM image used in Privatemode. vLLM's CUDA
extensions and Rust artifacts are built from this fork's sources. Python
dependencies, NVIDIA libraries and FlashInfer's precompiled cubins are
hash-pinned wheels.

Since the CPU image is not used in production, we do not build it from source
but overlay this fork's Python files onto the release-matched upstream CPU
image. Its native binaries and generated `_version.py` remain upstream's.

The GPU image environment is restricted to H100 / B200 / B300 GPUs to keep it
small.

## License

The fork's sources are published under `vllm/` in Privatemode's public
repository, `edgelesssys/privatemode-public`. There, the root `LICENSE` is
Edgeless Systems' license and `vllm/LICENSE.upstream` is vLLM's Apache-2.0
license. This is why the fork's file headers read
`See LICENSE and vllm/LICENSE.upstream`. In the private `edgelesssys/vllm`
repository, vLLM's license is the root `LICENSE.upstream`; Edgeless Systems'
`LICENSE` exists only in the public repository.

## Build and check

From the repository root, using the committed `flake.lock`:

```sh
nix build .#image --out-link result-gpu --cores 8 --max-jobs 1
nix build .#cpuImage --out-link result-cpu --cores 8 --max-jobs 1
```

The GPU source build requires Linux Nix sandboxing (`sandbox = true`,
`sandbox-build-dir = /build`). Configure these on the daemon for a multi-user
installation. The CUDA derivation rejects other build paths: NVCC embeds
absolute source paths in device symbols. The sandbox keeps these paths, host
`__FILE__` strings and DeepGEMM's DWARF stable, independently of the host's
store and scratch locations. NVCC uses object-directory intermediates instead
of PID-bearing temporary names, and a distinct source-path random seed for each
CUDA compilation to stabilize its internal device symbols. The trimmed runtime
CPython disables separate debug information so discarded DWARF cannot affect
its ELF build IDs; the sandbox stabilizes its sysconfig and bytecode paths.

To produce the publication format, use the same pinned skopeo for both images:

```sh
export GOMAXPROCS=8
nix shell --inputs-from . nixpkgs#skopeo --command skopeo --insecure-policy copy \
  --dest-compress-format=zstd docker-archive:result-gpu oci:gpu-oci:latest
nix shell --inputs-from . nixpkgs#skopeo --command skopeo --insecure-policy copy \
  --dest-compress-format=zstd docker-archive:result-cpu oci:cpu-oci:latest
```

`--insecure-policy` accepts these unsigned, locally built archives; this step
does not pull from or push to a registry.

Compare the manifest digest in each layout's `index.json`, not just the Nix
output path. Identical Nix paths alone do not establish byte reproducibility.
Use empty destination layouts and put skopeo's `TMPDIR` on the intended scratch
filesystem; conversion temporarily needs space for both archive and OCI layers.

When qualifying changes, use Nix's `--rebuild` for locally built dependencies
as well as the images. `nix build --rebuild .#image` alone checks the final
archive, not its already-built CUDA, Rust or Python dependencies.

The normal package outputs are `vllm.bin` (the serving environment) and
`vllm.image` (a zstd-compressed Docker archive). Intermediate outputs
`src`, `buildEnvironment`, `cudaExtensions`, `rustArtifacts` and `pythonWheel`
allow inspecting and rebuilding individual stages. `audioDecoder.guestLibs`,
`audioDecoder.guestModule`, `audioGuestAot` and `audioDecoderWheel` are the
stages of the Wasm audio decoder; `imageDecoder.guestModule`, `imageGuestAot`
and `imageDecoderWheel` those of the Wasm image decoder.

Both vLLM images are built and published separately from the regular container
image CI. Build and publish both from a clean checkout of the commit:

```sh
GHCR_TOKEN=... nix/privatemode/publish-images.sh release   # usage: [--only gpu|cpu] release|dev
```

`release` tags `ghcr.io/edgelesssys/vllm:v<version>-nix-<commit>[-cpu]` and
accepts only commits on `v<version>-patches`. Production pins only these. `dev`
tags any commit as `dev-v<version>-nix-<commit>[-cpu]` for testing. The script
prints the chart values with the pushed digests. The application digest
updater leaves these images unchanged.

The build specifies `9.0;10.0;10.3` architectures instead of discovering a GPU.
It requires no GPU device or driver. Use `--cores 8 --max-jobs 1` for the
Ninja build; Cargo uses eight jobs and NVCC uses one thread per job. A build
without cached outputs needs at least 64 GiB of RAM, 128 GiB of free disk space
for sources, dependency closures, intermediate outputs and the OCI conversion,
and about 1.5 hours. Choose the Nix store and scratch filesystem
explicitly on constrained hosts. `TMPDIR` alone does not relocate the store.

Consumers can import `nix/privatemode/package.nix { inherit pkgs; }` using their
own nixpkgs instance. The standalone flake supplies a pinned instance.
Fetching the fork from the private `edgelesssys/vllm` repository requires
repository access, though its build dependencies are public. With a configured
GitHub CLI, supply credentials to the Nix evaluator only for the command's
lifetime:

```sh
(
  export NIX_CONFIG="${NIX_CONFIG:-}
access-tokens = github.com=$(gh auth token)"
  nix build .#vllm.image --cores 8 --max-jobs 1
)
```

Do not enable shell tracing or persist the token in a Nix file or lockfile.
`gh auth status` does not imply that `GH_TOKEN` is exported in the calling shell.
Consumers must pin both the fork revision and its NAR hash.

## Updating the package

The upgrade runs steps 1 to 4 (`.github/ci/upgrade/refresh-nix-pins.sh`) and
verifies the hand-pinned hashes and step 4 with
`.github/ci/upgrade/refresh-nix-pins.sh --check`.

1. Update the fork to the intended release, and the CPU base digest and archive
   hash in `cpu-image.nix` for the same release. `new-release-branch.sh` sets
   `version` in `package.nix` when it creates the release branch.
   Review upstream `requirements/build/cuda.txt`, `requirements/cuda.txt`,
   `requirements/kv_connectors.txt`, `CMakeLists.txt`, external-project CMake
   files and `rust/Cargo.lock`. Update `sources.nix` and the cargo vendor hash;
   use each kernel project's own submodules and CUTLASS revision, since its
   kernel implementations depend on those versions' APIs.
   Update release-specific metadata substitutions against those inputs.
2. Refresh the build wheel lock when the build requirements change, or when
   upstream's image moves to another Python or CUDA release
   (`docker/versions.json`). PyPI's Torch is built for one CUDA release only,
   so `--torch-backend` takes Torch from PyTorch's index for the image's CUDA:

   ```sh
   nix develop
   uv venv --python 3.14
   temporary=$(mktemp -d)
   uv pip compile requirements/build/cuda.txt \
     --python-version 3.14 --python-platform x86_64-manylinux_2_28 \
     --torch-backend cu132 \
     --only-binary :all: --no-header --format pylock.toml -o "$temporary/pylock.toml"
   .venv/bin/python nix/privatemode/lock-build-deps.py \
     "$temporary/pylock.toml" > nix/privatemode/wheels.json
   rm -r "$temporary"
   ```

3. Review the FlashInfer cubin URL, NIXL release, CUDA-specific media wheel
   pins and the Wasmtime wheel URL before resolving the serving lock. Bump
   Wasmtime on its security releases; the audio and image decoders' `.cwasm`
   files are recompiled with the locked wheel.

   ```sh
   .venv/bin/python nix/privatemode/update-runtime-lock.py <version>
   ```

   The resolver constrains Torch/CUDA to the build lock and media wheels to
   their runtime-lock URLs to keep native dependencies ABI-compatible. It reads
   upstream vLLM wheel metadata but excludes that wheel from the installed
   inputs. Like upstream's image, it overrides Torch's NCCL pin with
   `NCCL_VERSION` from `docker/Dockerfile`. Review every changed URL, version
   and digest. Audio dependencies are part of `runtime-wheels.json`.
4. Compare the serving lock with the versions upstream's CUDA image ships:

   ```sh
   python3 nix/privatemode/check-upstream-versions.py
   ```

   The lock comes from the vLLM wheel's metadata, but upstream's Dockerfile
   installs more than that metadata names. For example, it replaces Torch's
   NCCL with its `NCCL_VERSION`, and Torch's older NCCL made tensor-parallel
   decoding much slower. The check fails when the lock differs from an exact pin
   in upstream's CUDA requirements, or from the Dockerfile's CUDA, NCCL or Python
   version. It also fails when any other argument in `docker/versions.json` is
   new or has changed since `upstream-versions.json` reviewed it. For such an
   argument, find what it installs in upstream's image. If our image needs it,
   make the lock follow it, as `update-runtime-lock.py` does for NCCL.
   Otherwise, record the new value and why it doesn't apply in
   `upstream-versions.json`.
5. To bump the image decoder's guest crates, or after editing its
   `Cargo.toml`, run
   `nix/privatemode/assets/privatemode-image-decoder/guest/update-lock.sh`
   (arguments go to `cargo update`, e.g. `-p image`). The replaced zune-jpeg
   release candidate is pinned by version and checksum in
   `image-decoder.nix`. A release upgrade usually needs this step too: it
   moves the nixpkgs pin in `flake.lock`, which changes the Rust toolchain
   and C libraries of the audio and image decoder guests even when
   `Cargo.lock` is untouched, and it can move Pillow and Wasmtime in
   `runtime-wheels.json`. Run the full compare suites of both decoders
   before merging a decoder change and after such an upgrade. The
   deprecated image formats are removed through `deprecatedFormats` in
   `image-decoder.nix`, where the removal steps are listed.
6. Run formatting, Python lint and the image builds above.
7. Validate the exact image digest on the intended GPU profiles before rollout,
   including cold-cache/offline startup, security, logger accounting and cleanup.

## Security improvements over the upstream image

- **Pinned, baked code:** dependencies are hash-pinned; patches, templates and
  Python support modules are installed at build time rather than downloaded or
  modified during startup.
- **Position-independent Python:** the GPU image uses Nix-built CPython with
  PIE, allowing ASLR to randomize the interpreter executable's load address as
  well as its shared libraries. The CPU image retains upstream's interpreter.
- **Restricted Python imports:** `PYTHONSAFEPATH` and `PYTHONNOUSERSITE` prevent
  implicit imports from the working directory and user site-packages.
- **Offline defaults:** Hugging Face and FlashInfer downloads are disabled, as
  is vLLM usage reporting. Missing model or kernel artifacts fail instead of
  being fetched at runtime.
- **Confidential Computing mode:** the entrypoint sets
  `VLLM_CONFIDENTIAL_COMPUTE=1`, so vLLM uses staged host-device copies instead
  of pinned UVA buffers without relying on NVML detection.
- **Privilege and network isolation:** when configured through its
  `PRIVATEMODE_*` environment variables, the entrypoint installs network
  restrictions, switches to a numeric UID, drops all capabilities and enables
  no-new-privileges before starting vLLM.
- **Read-only serving environment:** deployments can mount the root filesystem
  read-only and provide private writable cache volumes under `/vllm-workspace`.
  The container runtime must enforce these mounts; the image alone does not.
