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
allow inspecting and rebuilding individual stages. `guestLibs`, `guestModule`,
`guestAot` and `audioDecoderWheel` are the stages of the Wasm audio decoder.

Both vLLM images are built and published separately from the regular container
image CI. After qualification, set `workloads.image.version` and
`workloads.cpuImage.version` to the published tags and digests; the application
digest updater leaves these independently released images unchanged.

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

1. Update the fork to the intended release, `version` in `package.nix`, and the CPU base digest
   and archive hash in `cpu-image.nix` for the same release.
   Review upstream `requirements/build/cuda.txt`, `requirements/cuda.txt`,
   `requirements/kv_connectors.txt`, `CMakeLists.txt`, external-project CMake
   files and `rust/Cargo.lock`. Update `sources.nix` and the cargo vendor hash;
   use each kernel project's own submodules and CUTLASS revision, since its
   kernel implementations depend on those versions' APIs.
   Update release-specific metadata substitutions against those inputs.
2. Refresh the build wheel lock when the build requirements change:

   ```sh
   nix develop
   uv venv --python 3.12
   temporary=$(mktemp -d)
   uv pip compile requirements/build/cuda.txt \
     --python-version 3.12 --python-platform x86_64-manylinux_2_28 \
     --only-binary :all: --no-header --format pylock.toml -o "$temporary/pylock.toml"
   .venv/bin/python nix/privatemode/lock-build-deps.py \
     "$temporary/pylock.toml" > nix/privatemode/wheels.json
   rm -r "$temporary"
   ```

3. Review the FlashInfer cubin URL, NIXL release, CUDA-specific media wheel
   pins and the Wasmtime wheel URL before resolving the serving lock. Bump
   Wasmtime on its security releases; the audio decoder's `.cwasm` is
   recompiled with the locked wheel.

   ```sh
   .venv/bin/python nix/privatemode/update-runtime-lock.py 0.32.0
   ```

   The resolver constrains Torch/CUDA to the build lock and media wheels to
   their runtime-lock URLs to keep native dependencies ABI-compatible. It reads
   upstream vLLM wheel metadata but excludes that wheel from the installed
   inputs. Review every changed URL, version and digest. Audio dependencies
   are part of `runtime-wheels.json`.
4. Run formatting, Python lint and the image builds above.
5. Validate the exact image digest on the intended GPU profiles before rollout,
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
- **Privilege and network isolation:** when configured through its
  `PRIVATEMODE_*` environment variables, the entrypoint installs network
  restrictions, switches to a numeric UID, drops all capabilities and enables
  no-new-privileges before starting vLLM.
- **Read-only serving environment:** deployments can mount the root filesystem
  read-only and provide private writable cache volumes under `/vllm-workspace`.
  The container runtime must enforce these mounts; the image alone does not.
