{
  pkgs,
  lib ? pkgs.lib,
}:
let
  version = "0.35.0";
  lock = builtins.fromJSON (builtins.readFile ./wheels.json);
  wheels = map (
    wheel:
    pkgs.fetchurl {
      inherit (wheel) url sha256;
      # uv checks the filename against the wheel's version, so a local version
      # (torch 2.14.0+cu132) must keep its "+".
      name = lib.replaceStrings [ "%2B" ] [ "+" ] (builtins.baseNameOf wheel.url);
    }
  ) lock;
in
rec {
  inherit version;

  # Both images consume the fork's modified sources, not exported patches.
  # Keep package assets and CI out of the native build's source inputs.
  src = lib.fileset.toSource {
    root = ../..;
    fileset = lib.fileset.unions [
      ../../CMakeLists.txt
      ../../cmake
      ../../csrc
      ../../rust
      ../../vllm
      ../../tools
      ../../requirements
      ../../setup.py
      ../../pyproject.toml
      ../../README.md
      ../../LICENSE.upstream
    ];
  };

  buildEnvironment = pkgs.stdenv.mkDerivation {
    name = "vllm-${version}-build-environment";
    dontUnpack = true;
    dontConfigure = true;
    dontBuild = true;
    nativeBuildInputs = with pkgs; [
      uv
      python314
      autoPatchelfHook
    ];
    buildInputs = with pkgs; [
      stdenv.cc.cc.lib
      zlib
      rdma-core
      numactl
      libfabric
      openmpi
      pmix
      ucx
    ];
    # Supplied by the NVIDIA driver at runtime, not by the build environment.
    autoPatchelfIgnoreMissingDeps = [ "libcuda.so.1" ];
    dontStrip = true;
    # Do not shrink upstream RPATHs against the builder's filesystem. Remove
    # them deterministically, then let autoPatchelf resolve declared inputs.
    dontPatchELF = true;
    preFixup = ''
      while IFS= read -r -d $'\0' file; do
        if isELF "$file"; then
          patchelf --remove-rpath "$file"
        fi
      done < <(find "$out" -type f -print0)
    '';
    # Import checks must not write timestamp-based bytecode into the output.
    env.PYTHONDONTWRITEBYTECODE = "1";
    installPhase = ''
      runHook preInstall
      export HOME="$TMPDIR"
      mkdir wheels
      ${lib.concatMapStringsSep "\n" (wheel: ''
        ln -s ${wheel} wheels/${wheel.name}
      '') wheels}
      # Installer metadata records scratch paths and wheel ctimes, which
      # differ across stores. Provenance is already pinned in wheels.json.
      uv pip install --offline --no-cache --no-deps --no-index --no-installer-metadata \
        --python ${pkgs.python314}/bin/python3 --prefix "$out" \
        wheels/*.whl
      runHook postInstall
    '';
    doInstallCheck = true;
    installCheckPhase = ''
      runHook preInstallCheck
      export PYTHONPATH="$out/${pkgs.python314.sitePackages}"
      python -c 'import torch; assert torch.__version__.split("+")[0] == "2.14.0"; assert torch.version.cuda == "13.2"; print("PyTorch", torch.__version__, "CUDA", torch.version.cuda)'
      runHook postInstallCheck
    '';
  };

  cudaToolkit = pkgs.symlinkJoin {
    name = "vllm-cuda-toolkit-13.2.2";
    paths =
      lib.concatMap (package: map (output: package.${output}) package.outputs) (
        with pkgs.cudaPackages_13_2;
        [
          cuda_nvcc
          cuda_cudart
          cuda_crt
          cuda_nvrtc
          libnvvm
          cccl
        ]
      )
      ++ [ "${buildEnvironment}/${pkgs.python314.sitePackages}/nvidia/cu13" ];
  };

  cargoDeps = pkgs.rustPlatform.fetchCargoVendor {
    name = "vllm-${version}-cargo-deps";
    inherit src;
    cargoRoot = "rust";
    hash = "sha256-1jOWcegpPbyxfx9gpaK92zAITIAd9NHPAj25p5BmUf4=";
  };

  kernelSources = import ./sources.nix { inherit pkgs; };

  cudaExtensions = pkgs.cudaPackages_13_2.backendStdenv.mkDerivation {
    name = "vllm-${version}-cuda-extensions-h100-b200-b300";
    inherit src;
    nativeBuildInputs = with pkgs; [
      cmake
      ninja
      python314
    ];
    buildInputs = with pkgs; [
      cudaToolkit
      elfutils
    ];
    env = {
      PYTHONPATH = "${buildEnvironment}/${pkgs.python314.sitePackages}";
      PYTHONDONTWRITEBYTECODE = "1";
      CUDA_HOME = "${cudaToolkit}";
      CUDA_PATH = "${cudaToolkit}";
      TORCH_CUDA_ARCH_LIST = "9.0;10.0;10.3";
      MAX_JOBS = "8";
      # PID-bearing tmpxft names otherwise survive in host ELF STT_FILE entries.
      NVCC_PREPEND_FLAGS = "--objdir-as-tempdir";
    };
    # The fixed sandbox path stabilizes __FILE__, DWARF and source-path-derived
    # CUDA symbols in CMake and the nested DeepGEMM build.
    preUnpack = ''
      if [ "$NIX_BUILD_TOP" != /build ]; then
        echo "CUDA reproducibility requires sandbox = true and sandbox-build-dir = /build" >&2
        exit 1
      fi
    '';
    # cpp_extension's import probes CUDA availability. All paths are known
    # here; compiling the DeepGEMM binding must not query a GPU or its driver.
    postPatch = ''
      cp -r ${kernelSources.flashAttention} flash-attention
      chmod -R u+w flash-attention
      cp -r ${kernelSources.deepgemm} deepgemm
      chmod -R u+w deepgemm
      # This optional backtrace dependency is loaded with dlopen, so ordinary
      # ELF dependency scanning cannot retain its runtime search path.
      substituteInPlace deepgemm/third-party/deep_jit/include/deep_jit/utils/exception.hpp \
        --replace-fail '::dlopen("libdw.so.1"' '::dlopen("${lib.getLib pkgs.elfutils}/lib/libdw.so.1"'
      # Read the literal compiler flags without executing cpp_extension.
      substituteInPlace cmake/utils.cmake flash-attention/cmake/utils.cmake \
        --replace-fail 'from torch.utils.cpp_extension import COMMON_NVCC_FLAGS' \
        "import ast, pathlib, torch; tree = ast.parse((pathlib.Path(torch.__file__).parent / 'utils/cpp_extension.py').read_text()); COMMON_NVCC_FLAGS = next(ast.literal_eval(n.value) for n in tree.body if isinstance(n, ast.Assign) and any(isinstance(t, ast.Name) and t.id == 'COMMON_NVCC_FLAGS' for t in n.targets))"
      # DeepGEMM's host-only TORCH_LIBRARY binding uses CUDAExtension for
      # include/link flags. Suppress its import-time hardware query only in
      # the build script, retaining upstream's extension and ABI settings.
      substituteInPlace deepgemm/setup.py \
        --replace-fail 'from torch.utils.cpp_extension import CUDAExtension, CUDA_HOME' \
          $'torch.cuda.is_available = lambda: False\nfrom torch.utils.cpp_extension import CUDAExtension, CUDA_HOME'
    '';
    preConfigure = ''
      cmakeFlagsArray+=("-DFETCHCONTENT_SOURCE_DIR_VLLM-FLASH-ATTN=$PWD/flash-attention")
      cmakeFlagsArray+=("-DDEEPGEMM_SRC_DIR=$PWD/deepgemm")
    '';
    # Catch binding/header dependencies before the long GPU kernel build.
    preBuild = ''
      ninja -j1 _deep_gemm_C
    '';
    cmakeFlags = [
      "-DVLLM_PYTHON_EXECUTABLE=${pkgs.python314}/bin/python3"
      "-DCUDA_TOOLKIT_ROOT_DIR=${cudaToolkit}"
      "-DCMAKE_CUDA_COMPILER=${cudaToolkit}/bin/nvcc"
      # Extended-lambda device symbols include a PID even with object-directory
      # temporaries. NVCC needs a stable, distinct seed for each source file.
      "-DCMAKE_CUDA_COMPILER_LAUNCHER=${pkgs.writeShellScript "seed-nvcc" ''
        for argument do
          case "$argument" in
            *.cu) exec "$@" "--frandom-seed=$argument" ;;
          esac
        done
        echo "No CUDA source argument found for deterministic NVCC seed" >&2
        exit 1
      ''}"
      "-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON"
      "-DCMAKE_INSTALL_RPATH=${buildEnvironment}/${pkgs.python314.sitePackages}/torch/lib"
      "-DVLLM_TARGET_DEVICE=cuda"
      # CUDA 13 upstream maps 10.3 to 10.0 generic/family-compatible kernels.
      "-DTORCH_CUDA_ARCH_LIST=9.0;10.0;10.3"
      "-DNVCC_THREADS=1"
      "-DFETCHCONTENT_FULLY_DISCONNECTED=ON"
      "-DFETCHCONTENT_SOURCE_DIR_CUTLASS=${kernelSources.cutlass}"
      "-DFETCHCONTENT_SOURCE_DIR_FLASHMLA=${kernelSources.flashmla}"
      "-DFETCHCONTENT_SOURCE_DIR_DEEPSELECT=${kernelSources.deepselect}"
      "-DFETCHCONTENT_SOURCE_DIR_FLASHKDA=${kernelSources.flashkda}"
      "-DFETCHCONTENT_SOURCE_DIR_FMHA_SM100=${kernelSources.fmhaSm100}"
      "-DFETCHCONTENT_SOURCE_DIR_TML_FA4=${kernelSources.tmlFa4}"
      # Keep upstream's packaging branch, not its editable-source symlinks.
      "-DFETCHCONTENT_SOURCE_DIR_TRITON_KERNELS=${kernelSources.triton}"
    ];
    enableParallelBuilding = true;
    # Do not import CUDA extensions or invoke any GPU checks.
    doInstallCheck = true;
    installCheckPhase = ''
      runHook preInstallCheck
      for extension in _C_stable_libtorch _moe_C_stable_libtorch _flashmla_C _flashmla_extension_C _deepselect_C; do
        test -s "$out/vllm/$extension.abi3.so"
      done
      test -f "$out/vllm/third_party/triton_kernels/__init__.py"
      test -s "$out/vllm/third_party/triton_kernels/matmul_ogs.py"
      runHook postInstallCheck
    '';
  };

  # Build the release-matched Rust frontend without importing vLLM or
  # starting the engine.
  rustArtifacts = pkgs.stdenv.mkDerivation {
    name = "vllm-${version}-rust-artifacts";
    inherit src;
    inherit cargoDeps;
    cargoRoot = "rust";
    nativeBuildInputs = with pkgs; [
      cargo
      rustc
      rustPlatform.cargoSetupHook
      pkg-config
      cmake
      perl
      python314
    ];
    # pcre2-sys's vendored build enumerates C files without sorting them,
    # making the linked binary depend on filesystem directory order.
    buildInputs = with pkgs; [
      openssl
      pcre2
    ];
    env = {
      PYTHONPATH = "${buildEnvironment}/${pkgs.python314.sitePackages}";
      PYTHONDONTWRITEBYTECODE = "1";
      CARGO_NET_OFFLINE = "true";
      CARGO_BUILD_JOBS = "8";
      VLLM_RS_BUILD_VERSION = version;
      SETUPTOOLS_SCM_PRETEND_VERSION = version;
      # Use Nix's OpenSSL rather than building another vendored copy.
      OPENSSL_NO_VENDOR = "1";
    };
    dontUseCmakeConfigure = true;
    dontConfigure = true;
    buildPhase = ''
      runHook preBuild
      export HOME="$TMPDIR"
      # Cargo's vendored panic locations otherwise embed the scratch path.
      export RUSTFLAGS="--remap-path-prefix=$NIX_BUILD_TOP=/build"
      python tools/build_rust.py --release
      runHook postBuild
    '';
    installPhase = ''
      runHook preInstall
      mkdir -p "$out/vllm"
      cp vllm/vllm-rs "$out/vllm/"
      runHook postInstall
    '';
    doInstallCheck = true;
    installCheckPhase = ''
      runHook preInstallCheck
      "$out/vllm/vllm-rs" --version
      runHook postInstallCheck
    '';
  };

  pythonWheel = pkgs.stdenvNoCC.mkDerivation {
    name = "vllm-${version}-h100-b200-b300-wheel";
    inherit src;
    nativeBuildInputs = [ pkgs.python314 ];
    env = {
      PYTHONPATH = "${buildEnvironment}/${pkgs.python314.sitePackages}";
      PYTHONDONTWRITEBYTECODE = "1";
      VLLM_NATIVE_OUTPUTS = "${cudaExtensions}:${rustArtifacts}";
      VLLM_VERSION_OVERRIDE = version;
      VLLM_TARGET_DEVICE = "cuda";
      CUDA_HOME = "${cudaToolkit}";
    };
    postPatch = ''
      substituteInPlace setup.py \
        --replace-fail 'from torch.utils.cpp_extension import CUDA_HOME, ROCM_HOME' \
        'CUDA_HOME, ROCM_HOME = os.environ["CUDA_HOME"], None'
    '';
    dontConfigure = true;
    buildPhase = ''
      runHook preBuild
      export HOME="$TMPDIR"
      python ${./assemble-wheel.py} bdist_wheel --dist-dir "$out"
      runHook postBuild
    '';
    dontInstall = true;
    dontFixup = true;
  };

  inherit
    (import ./runtime.nix {
      inherit
        pkgs
        pythonWheel
        buildEnvironment
        cudaToolkit
        version
        audioDecoder
        imageDecoder
        ;
    })
    runtimeEnvironment
    assets
    pythonSupport
    statLoggerWheel
    mediaConnectorWheel
    audioGuestAot
    audioDecoderWheel
    imageGuestAot
    imageDecoderWheel
    image
    ;

  audioDecoder = import ./audio-decoder.nix { inherit pkgs; };

  imageDecoder = import ./image-decoder.nix { inherit pkgs; };

  cpuImage = import ./cpu-image.nix {
    inherit
      pkgs
      version
      src
      assets
      pythonSupport
      statLoggerWheel
      mediaConnectorWheel
      ;
  };

  bin = runtimeEnvironment;
}
