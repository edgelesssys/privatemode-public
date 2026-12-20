{
  pkgs,
  pythonWheel,
  buildEnvironment,
  cudaToolkit,
  version,
  audioDecoder,
  imageDecoder,
}:
let
  inherit (pkgs) lib;
  cuda = pkgs.cudaPackages_13_2;
  # GCC 15 uses GCC 16's newer libgcc, not its compiler executables or C++
  # headers. Keep the link-time CRT and archives as well as the shared runtime.
  gccLinkSupport =
    pkgs.runCommand "gcc16-link-support"
      {
        inherit (pkgs.stdenv.cc.cc) version;
        passthru.lib = lib.getLib pkgs.stdenv.cc.cc;
        disallowedReferences = [ pkgs.stdenv.cc.cc ];
      }
      ''
        directory=lib/gcc/${pkgs.stdenv.hostPlatform.config}/${pkgs.stdenv.cc.cc.version}
        mkdir -p "$out/$directory"
        cp ${pkgs.stdenv.cc.cc}/"$directory"/*.{o,a} "$out/$directory/"
      '';
  runtimeCC = cuda.backendStdenv.cc.override { gccForLibs = gccLinkSupport; };
  runtimeStdenv = pkgs.overrideCC cuda.backendStdenv runtimeCC;
  runtimeNvcc =
    (cuda.cuda_nvcc.override {
      backendStdenv = runtimeStdenv;
      setupCudaHook = cuda.setupCudaHook.override { backendStdenv = runtimeStdenv; };
    }).overrideAttrs
      (old: {
        # Keep NVCC's relative layout, sharing the same-version NVVM files already
        # in the JIT closure. Do this after fixup so it never edits the shared input.
        postFixup = (old.postFixup or "") + ''
          rm -r "$out/nvvm"
          ln -s ${cuda.libnvvm} "$out/nvvm"
        '';
      });
  # Supported CPython options: extensions link against shared libpython; JIT
  # still needs the public headers and sysconfig, not the static interpreter.
  runtimePython = (pkgs.python314.override { stripTests = true; }).overrideAttrs (old: {
    configureFlags = old.configureFlags ++ [ "--without-static-libpython" ];
    # The debug output is not shipped, but its build-path DWARF otherwise gets
    # hashed into ELF build IDs that survive stripping in the runtime output.
    separateDebugInfo = false;
  });
  # Runtime JIT needs a compiler and headers, not the Torch build environment
  # or a second copy of NVRTC (provided by the pinned Python CUDA wheels).
  jitToolkit = pkgs.symlinkJoin {
    name = "vllm-cuda-jit-toolkit-13.2.2";
    paths = lib.concatMap (package: map (output: package.${output}) package.outputs) (
      with pkgs.cudaPackages_13_2;
      [
        runtimeNvcc
        cuda_cudart
        cuda_crt
        libnvvm
        cccl
      ]
    );
  };
  bakedFiles = [
    "chat_template_glm-5.3.jinja"
    "chat_template_glm-5.3-flash.jinja"
    "check_confidential_compute.py"
    "generation_config_voxtral.json"
    "gpu_memory_allocator.py"
    "restrict-vllm-network.py"
  ];
  tokenizer = pkgs.fetchurl {
    url = "https://openaipublic.blob.core.windows.net/encodings/o200k_base.tiktoken";
    sha256 = "446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d";
  };
  wheelLock = builtins.fromJSON (builtins.readFile ./runtime-wheels.json);
  fetchWheels = map (
    wheel:
    pkgs.fetchurl {
      inherit (wheel) url sha256;
      name = lib.replaceStrings [ "%2B" ] [ "+" ] (builtins.baseNameOf wheel.url);
    }
  );
  wheels = fetchWheels (
    lib.filter (
      wheel:
      !(lib.hasPrefix "flashinfer-jit-cache" wheel.name)
      && !(builtins.elem wheel.name [
        "nvidia-cutlass-dsl-libs-cu12"
        "nixl-cu12"
      ])
    ) wheelLock
  );
  pluginWheel =
    name:
    pkgs.stdenvNoCC.mkDerivation {
      name = "${name}-wheel";
      src = ./assets + "/${name}";
      nativeBuildInputs = [ pkgs.python314 ];
      PYTHONPATH = "${buildEnvironment}/${pkgs.python314.sitePackages}";
      dontConfigure = true;
      buildPhase = ''
        export HOME="$TMPDIR"
        python -m build --wheel --no-isolation --outdir "$out"
      '';
      dontInstall = true;
      dontFixup = true;
    };
  statLoggerWheel = pluginWheel "privatemode-stat-logger";
  mediaConnectorWheel = pluginWheel "privatemode-media-connector";
  # The .cwasm loads only with this exact Wasmtime: compile it with the wheel
  # the image installs, and pin the decoder wheel to it.
  wasmtime = lib.findFirst (wheel: wheel.name == "wasmtime") (throw "no wasmtime in lock") wheelLock;
  audioDecoderPython = pkgs.python314.withPackages (p: [
    p.numpy
    p.pytest
  ]);
  # Runs the decoder package at build time with the locked Wasmtime wheel. Its
  # manylinux libwasmtime needs libgcc_s, which only the image patches in.
  unpackWasmtime = ''
    ${audioDecoderPython}/bin/python -m zipfile -e ${
      builtins.head (fetchWheels [ wasmtime ])
    } "$TMPDIR/wasmtime"
    export LD_LIBRARY_PATH=${lib.getLib pkgs.stdenv.cc.cc}/lib
  '';
  audioGuestAot = pkgs.runCommand "privatemode-audio-decoder-aot" { } ''
    ${unpackWasmtime}
    mkdir "$out"
    PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$TMPDIR/wasmtime:${
      lib.fileset.toSource {
        root = ./assets/privatemode-audio-decoder;
        fileset = lib.fileset.fileFilter (
          file: file.hasExt "py"
        ) ./assets/privatemode-audio-decoder/privatemode_audio_decoder;
      }
    }" ${audioDecoderPython}/bin/python -m privatemode_audio_decoder.compile \
      ${audioDecoder.guestModule}/decode.wasm "$out/decode.x86_64-linux.cwasm"
  '';
  audioDecoderWheel = (pluginWheel "privatemode-audio-decoder").overrideAttrs {
    postPatch = ''
      cp ${audioDecoder.guestModule}/decode.wasm ${audioGuestAot}/decode.x86_64-linux.cwasm privatemode_audio_decoder/
      substituteInPlace pyproject.toml \
        --replace-fail '"wasmtime"' '"wasmtime==${wasmtime.version}"'
      python ${./check-decoder-ceiling.py} privatemode_audio_decoder/_policy.py \
        ${lib.escapeShellArg (builtins.toJSON audioDecoder.guestModule.components)}
    '';
    # Runs the package tests against the module files the wheel ships.
    doCheck = true;
    checkPhase = ''
      ${unpackWasmtime}
      PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$TMPDIR/wasmtime" ${audioDecoderPython}/bin/python \
        -m pytest -q -p no:cacheprovider privatemode_audio_decoder_test.py
    '';
  };
  # The image decoder's stages, built as the audio decoder's above.
  imageDecoderPython = pkgs.python314.withPackages (p: [
    p.numpy
    p.pillow
    p.pytest
  ]);
  imageGuestAot = pkgs.runCommand "privatemode-image-decoder-aot" { } ''
    ${unpackWasmtime}
    mkdir "$out"
    PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$TMPDIR/wasmtime:${
      lib.fileset.toSource {
        root = ./assets/privatemode-image-decoder;
        fileset = lib.fileset.fileFilter (
          file: file.hasExt "py"
        ) ./assets/privatemode-image-decoder/privatemode_image_decoder;
      }
    }" ${imageDecoderPython}/bin/python -m privatemode_image_decoder.compile \
      ${imageDecoder.guestModule}/decode.wasm "$out/decode.x86_64-linux.cwasm"
  '';
  imageDecoderWheel = (pluginWheel "privatemode-image-decoder").overrideAttrs {
    postPatch = ''
      cp ${imageDecoder.guestModule}/decode.wasm ${imageGuestAot}/decode.x86_64-linux.cwasm \
        privatemode_image_decoder/
      substituteInPlace pyproject.toml \
        --replace-fail '"wasmtime"' '"wasmtime==${wasmtime.version}"'
    ''
    # The host's ceiling follows the guest's.
    + lib.optionalString (!imageDecoder.deprecatedFormats) ''
      substituteInPlace privatemode_image_decoder/_policy.py --replace-fail \
        'DEPRECATED_FORMATS = ("TIFF", "BMP", "JPEG2000", "AVIF", "PPM", "TGA", "PCX")' \
        'DEPRECATED_FORMATS = ()'
    '';
    # Runs the package tests against the module files the wheel ships.
    doCheck = true;
    checkPhase = ''
      ${unpackWasmtime}
      PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$TMPDIR/wasmtime" ${imageDecoderPython}/bin/python \
        -m pytest -q -p no:cacheprovider privatemode_image_decoder_test.py
    '';
  };
  imageTools = [
    pkgs.bashInteractive
    pkgs.coreutils
    pkgs.util-linux
    pkgs.gnugrep
    pkgs.gnused
    pkgs.findutils
    runtimeCC
    pkgs.dockerTools.caCertificates
  ];
in
rec {
  inherit
    statLoggerWheel
    mediaConnectorWheel
    audioGuestAot
    audioDecoderWheel
    imageGuestAot
    imageDecoderWheel
    ;

  assets = pkgs.runCommand "vllm-assets" { } ''
    mkdir -p "$out/usr/share/vllm/assets/generation_config_voxtral" "$out/usr/share/vllm/tokenizers"
    install -m755 ${./entrypoint.sh} "$out/usr/share/vllm/entrypoint.sh"
    ${lib.concatMapStringsSep "\n" (name: ''
      cp ${./assets + "/${name}"} "$out/usr/share/vllm/assets/${name}"
    '') bakedFiles}
    cp ${./assets/generation_config_voxtral.json} "$out/usr/share/vllm/assets/generation_config_voxtral/generation_config.json"
    ln -s ${tokenizer} "$out/usr/share/vllm/tokenizers/o200k_base.tiktoken"
  '';

  pythonSupport = pkgs.runCommand "vllm-python-support" { } ''
    mkdir -p "$out"
    cp ${./assets/deepseek_logits_processor.py} "$out/deepseek_logits_processor.py"
    cp ${./assets/glm_logits_processor.py} "$out/glm_logits_processor.py"
    cp ${./assets/language_penalty.py} "$out/language_penalty.py"
    cp ${./assets/sitecustomize.py} "$out/privatemode_sitecustomize.py"
    # Keep Nix's own sitecustomize, and enable diagnostics only when requested.
    echo 'import os; os.environ.get("PRIVATEMODE_SITE_CUSTOMIZE") == "1" and __import__("privatemode_sitecustomize")' > "$out/privatemode.pth"
  '';

  runtimeEnvironment = buildEnvironment.overrideAttrs (old: {
    pname = "vllm";
    inherit version;
    name = "vllm-${version}-h100-b200-b300-python";
    meta = {
      description = "Privatemode vLLM fork with an offline CUDA JIT toolkit";
      homepage = "https://github.com/edgelesssys/vllm";
      license = [
        lib.licenses.asl20
        lib.licenses.unfreeRedistributable
      ];
      platforms = [ "x86_64-linux" ];
      mainProgram = "vllm";
    };
    nativeBuildInputs = (lib.remove pkgs.python314 old.nativeBuildInputs) ++ [
      runtimePython
      pkgs.makeWrapper
      pkgs.patch
    ];
    buildInputs = old.buildInputs ++ [
      jitToolkit
      pkgs.openssl
      pkgs.pcre2
      pkgs.elfutils
      pkgs.glib
      pkgs.libheif
      pkgs.tbb
      pkgs.libsndfile
    ];
    autoPatchelfIgnoreMissingDeps = [
      "libcuda.so.1"
      "libnvidia-ml.so.1"
      "libnvcuvid.so.1"
      "libnvidia-encode.so.1"
    ];
    preFixup = ''
      while IFS= read -r -d $'\0' file; do
        # CUDA cubins are ELF too, but have no dynamic section or RPATH.
        if isELF "$file" && ${pkgs.binutils}/bin/readelf -d "$file" 2>/dev/null | grep -E '\((RUNPATH|RPATH)\)' >/dev/null; then
          patchelf --remove-rpath "$file"
        fi
        # Only strip host ELF debugging data, never CUDA device objects. Keep
        # dynamic symbols, unwind tables and embedded GPU code intact.
        if isELF "$file" && ${pkgs.binutils}/bin/readelf -h "$file" 2>/dev/null | grep -F 'Advanced Micro Devices X86-64' >/dev/null; then
          ${pkgs.binutils}/bin/strip --strip-debug "$file"
          case "$file" in
            */triton/_C/libtriton.so|*/triton/_C/libproton.so|*/llvmlite/binding/libllvmlite.so|*/torch/lib/*.so|*/vllm/*.so|*/vllm/vllm-rs)
              ${pkgs.binutils}/bin/strip --strip-unneeded "$file" ;;
          esac
        fi
        # Wasmtime's .cwasm is x86-64 ELF too, and strip breaks it.
      done < <(find "$out" -type f ! -name '*.cubin' ! -name '*.cwasm' -print0)
      # autoPatchelf only sees DT_NEEDED, not cuDNN's dlopen of sibling
      # engines, NVRTC and cuBLASLt, or NVRTC's dlopen of its builtins.
      # Append after autoPatchelf so these runtime-only paths survive fixup.
      fixRuntimeDlopenPaths() {
        for file in "$out"/${pkgs.python314.sitePackages}/nvidia/cudnn/lib/*.so.9; do
          patchelf --add-rpath '$ORIGIN:$ORIGIN/../../cu13/lib' "$file"
        done
        patchelf --add-rpath '$ORIGIN' \
          "$out/${pkgs.python314.sitePackages}/nvidia/cu13/lib/libnvrtc.so.13"
      }
      postFixupHooks+=(fixRuntimeDlopenPaths)
      removeBuildReferences() {
        while IFS= read -r -d $'\0' file; do
          if isELF "$file"; then
            # patchelf leaves superseded RUNPATH strings in .dynstr. Never
            # scrub an active dynamic reference: fail instead of breaking it.
            if ${pkgs.binutils}/bin/readelf -d "$file" 2>/dev/null | grep -F -e '${buildEnvironment}' -e '${cudaToolkit}'; then
              echo "Active build-only ELF reference: $file" >&2
              return 1
            fi
            ${pkgs.removeReferencesTo}/bin/remove-references-to \
              -t ${buildEnvironment} -t ${cudaToolkit} "$file"
          fi
          # Keep .cwasm byte-identical to the wheel's, as above.
        done < <(find "$out" -type f ! -name '*.cubin' ! -name '*.cwasm' -print0)
      }
      postFixupHooks+=(removeBuildReferences)
    '';
    disallowedReferences = [
      buildEnvironment
      cudaToolkit
    ];
    installPhase = ''
      runHook preInstall
      export HOME="$TMPDIR"
      mkdir wheels
      ${lib.concatMapStringsSep "\n" (wheel: "ln -s ${wheel} wheels/${wheel.name}") wheels}
      uv pip install --offline --no-cache --no-deps --no-index --no-installer-metadata \
        --python ${runtimePython}/bin/python3 --prefix "$out" \
        wheels/*.whl ${pythonWheel}/*.whl ${statLoggerWheel}/*.whl ${mediaConnectorWheel}/*.whl \
        ${audioDecoderWheel}/*.whl ${imageDecoderWheel}/*.whl
      # The universal SoundFile wheel loads libsndfile through CFFI, so
      # autoPatchelf cannot discover it. Pin the fallback to our immutable ABI.
      substituteInPlace "$out/${pkgs.python314.sitePackages}/soundfile.py" \
        --replace-fail "_explicit_libname = 'libsndfile.so'" \
          "_explicit_libname = '${lib.getLib pkgs.libsndfile}/lib/libsndfile.so.1'"
      # FlashInfer and torch-c-dlpack-ext ship different top-level PEP 517
      # build_backend.py files. Concurrent installation races over this unused
      # source-build helper; neither installed package imports it at runtime.
      rm "$out/${pkgs.python314.sitePackages}/build_backend.py"
      # NIXL's wheel excludes these plugins' external vendor SDKs (see its
      # contrib/build-wheel.sh). None is used by the chart profiles. Omit the
      # unusable plugins, not their dependency errors; retain NIXL/UCX and all
      # plugins whose dependencies are actually packaged.
      for directory in nixl_cu13.libs/nixl .nixl_cu13.mesonpy.libs/plugins; do
        rm "$out/${pkgs.python314.sitePackages}/$directory/"libplugin_{OBJ,INFINIA,GPUNETIO}.so \
           "$out/${pkgs.python314.sitePackages}/$directory/libtelemetry_exporter_doca.so"
      done
      rm "$out/${pkgs.python314.sitePackages}/nixl_cu13.libs/ucx/"libuct_ib_mlx5_gdp.so*
      # Keep every model/head-dimension/dtype selector variant for the three
      # GPU families, including shared SM100f and FP8 KV cache kernels.
      # Metadata/checksums stay byte-identical; artifact downloads are disabled.
      python ${./prune-cubins.py} "$out/${pkgs.python314.sitePackages}" \
        --delete \
        > "$TMPDIR/pruned-cubins.json"
      cp ${pythonSupport}/* "$out/${pkgs.python314.sitePackages}/"
      # This CUDA 13 image needs only CUTLASS's cu13 flavor. Upstream's
      # metapackage defaults to cu12 even with the cu13 extra; describe this
      # deliberate runtime specialization instead of retaining false metadata.
      substituteInPlace "$out/${pkgs.python314.sitePackages}/nvidia_cutlass_dsl-4.8.0.dist-info/METADATA" \
        --replace-fail 'Requires-Dist: nvidia-cutlass-dsl-libs-cu12==4.8.0' \
                       'Requires-Dist: nvidia-cutlass-dsl-libs-cu13==4.8.0'
      # Match upstream's CUDA-specific NIXL installation, without the unused
      # CUDA 12 backend. Its dispatcher selects cu13 from Torch's build version.
      substituteInPlace "$out/${pkgs.python314.sitePackages}/nixl-1.5.2.dist-info/METADATA" \
        --replace-fail $'Requires-Dist: nixl-cu12==1.5.2\n' "" \
        --replace-fail $'Requires-Dist: nixl-cu12==1.5.2; extra == "cu12"\n' "" \
        --replace-fail $'Provides-Extra: cu12\n' ""
      # The Python Z3 bindings use libz3, not the standalone solver executable.
      rm "$out/bin/z3"
      # Nix Python processes .pth files through NIX_PYTHONPATH, unlike
      # PYTHONPATH alone. CUTLASS DSL publishes its imports via such a file.
      # Spawned Python processes must re-enter this wrapper to do the same.
      for executable in "$out"/bin/*; do
        wrapProgram "$executable" \
          --suffix NIX_PYTHONPATH : "$out/${pkgs.python314.sitePackages}" \
          --set PYTHONSAFEPATH 1 --set PYTHONNOUSERSITE 1 \
          --set NIX_PYTHONEXECUTABLE "$out/bin/python3"
      done
      makeWrapper ${runtimePython}/bin/python3 "$out/bin/python3" \
        --suffix NIX_PYTHONPATH : "$out/${pkgs.python314.sitePackages}" \
        --set PYTHONSAFEPATH 1 --set PYTHONNOUSERSITE 1 \
        --set NIX_PYTHONEXECUTABLE "$out/bin/python3"
      ln -s python3 "$out/bin/python"
      runHook postInstall
    '';
    installCheckPhase = ''
      runHook preInstallCheck
      "$out/bin/python3" -c 'import vllm; assert vllm.__version__ == "${version}"; import importlib.metadata as m; assert any(e.name == "privatemode_stat_logger" for e in m.entry_points(group="vllm.stat_logger_plugins")); assert any(e.name == "privatemode_media_connector" for e in m.entry_points(group="vllm.general_plugins")); print("vLLM version and baked plugin metadata passed")'
      # Loads the patched libwasmtime and the .cwasm as the image will.
      "$out/bin/python3" -c 'from privatemode_audio_decoder import Decoder; Decoder(aot="require"); print("Audio decoder AOT module loaded")'
      "$out/bin/python3" -c 'from privatemode_image_decoder import Decoder; Decoder(aot="require"); print("Image decoder AOT module loaded")'
      runHook postInstallCheck
    '';
  });

  # FlashInfer's JIT includes cuBLAS/NVRTC headers via CUDA_HOME/include.
  # Reuse the serving wheels here, not the duplicate Torch build environment.
  runtimeToolkit = pkgs.symlinkJoin {
    name = "vllm-cuda-runtime-toolkit-13.2.2";
    nativeBuildInputs = [ pkgs.makeWrapper ];
    paths = [
      jitToolkit
      "${runtimeEnvironment}/${pkgs.python314.sitePackages}/nvidia/cu13"
    ];
    # Wheels ship versioned runtimes only. FlashInfer's MoE/GEMM JIT links
    # these libraries through CUDA_HOME/lib64 (a symlink to lib), requiring
    # development linker names pointing to the same libraries used for serving.
    postBuild = ''
      for library in nvrtc cublas cublasLt; do
        test -e "$out/lib/lib$library.so.13"
        ln -s "lib$library.so.13" "$out/lib/lib$library.so"
      done
      # Nix's NVCC profile points at split package directories. JIT callers
      # such as DeepGEMM expect CUDA_HOME/bin/nvcc to find the joined toolkit
      # without supplying CUDA include/library flags themselves.
      rm "$out/bin/nvcc"
      makeWrapper ${runtimeNvcc}/bin/nvcc "$out/bin/nvcc" \
        --add-flags "-I$out/include -L$out/lib64"
    '';
  };

  # Keep the cache separate from the serving environment: it links against
  # that environment's Torch/CUDA libraries, without duplicating them.
  flashinferJitCache = pkgs.stdenvNoCC.mkDerivation {
    name = "flashinfer-jit-cache-cu130";
    dontUnpack = true;
    dontConfigure = true;
    dontBuild = true;
    dontStrip = true;
    nativeBuildInputs = [
      pkgs.uv
      runtimePython
      pkgs.autoPatchelfHook
    ];
    buildInputs = [
      runtimeEnvironment
      pkgs.stdenv.cc.cc.lib
    ];
    autoPatchelfIgnoreMissingDeps = [ "libcuda.so.1" ];
    installPhase = ''
      export HOME="$TMPDIR"
      mkdir wheels
      ${lib.concatMapStringsSep "\n" (wheel: "ln -s ${wheel} wheels/${wheel.name}") (
        fetchWheels (lib.filter (wheel: lib.hasPrefix "flashinfer-jit-cache" wheel.name) wheelLock)
      )}
      uv pip install --offline --no-cache --no-deps --no-index --no-installer-metadata \
        --python ${runtimePython}/bin/python3 --prefix "$out" wheels/*.whl
      # This image targets H100/B200/B300 only. The upstream shim also requires
      # providers for GPUs we do not ship; reflect our deliberate subset.
      substituteInPlace "$out/${pkgs.python314.sitePackages}/flashinfer_jit_cache-0.7.6.post1+cu130.dist-info/METADATA" \
        --replace-fail $'Requires-Dist: flashinfer-jit-cache-sm80==0.7.6.post1+cu130\n' "" \
        --replace-fail $'Requires-Dist: flashinfer-jit-cache-sm89==0.7.6.post1+cu130\n' "" \
        --replace-fail $'Requires-Dist: flashinfer-jit-cache-sm120f==0.7.6.post1+cu130\n' ""
    '';
    preFixup = ''
      addAutoPatchelfSearchPath ${runtimeEnvironment}/${pkgs.python314.sitePackages}/torch/lib
      addAutoPatchelfSearchPath ${runtimeEnvironment}/${pkgs.python314.sitePackages}/nvidia/cu13/lib
    '';
  };

  baseImage = pkgs.dockerTools.buildLayeredImage {
    name = "vllm";
    tag = version;
    compressor = "zstd";
    contents = pkgs.buildEnv {
      name = "vllm-image-root";
      paths = [
        runtimeEnvironment
        runtimeToolkit
        assets
      ]
      ++ imageTools;
      pathsToLink = [
        "/bin"
        "/sbin"
        "/etc"
        "/usr"
      ];
    };
    extraCommands = ''
      mkdir -p tmp etc vllm-workspace usr/share/vllm/tokenizers
      chmod 1777 tmp
      printf 'root:x:0:0:root:/vllm-workspace:/bin/bash\n' > etc/passwd
      printf 'root:x:0:\n' > etc/group
    '';
    config = {
      Entrypoint = [ "/usr/share/vllm/entrypoint.sh" ];
      Cmd = [ "serve" ];
      WorkingDir = "/vllm-workspace";
      # Links the GHCR package to the repository that builds it.
      Labels."org.opencontainers.image.source" = "https://github.com/edgelesssys/vllm";
      Env = [
        "PATH=/bin:/sbin"
        "HOME=/vllm-workspace"
        "TIKTOKEN_ENCODINGS_BASE=/usr/share/vllm/tokenizers"
        "PYTHONSAFEPATH=1"
        "PYTHONNOUSERSITE=1"
        "XDG_CACHE_HOME=/vllm-workspace/.cache"
        "VLLM_CACHE_ROOT=/vllm-workspace/.cache/vllm"
        "TRITON_CACHE_DIR=/vllm-workspace/.cache/triton"
        "CUDA_CACHE_PATH=/vllm-workspace/.cache/cuda"
        "HF_HOME=/vllm-workspace/.cache/huggingface"
        "FLASHINFER_WORKSPACE_BASE=/vllm-workspace/.cache/flashinfer"
        "FLASHINFER_NO_DOWNLOAD=1"
        "CUDA_HOME=${runtimeToolkit}"
        "CC=${runtimeCC}/bin/gcc"
        "CXX=${runtimeCC}/bin/g++"
        "LD_LIBRARY_PATH=/usr/local/nvidia/lib64:/usr/local/nvidia/lib:/run/opengl-driver/lib"
        # Contrast injects libcuda.so.1 here. Triton's supported override avoids
        # its unconditional /sbin/ldconfig lookup on this ldconfig-free image.
        "TRITON_LIBCUDA_PATH=/usr/local/nvidia/lib64"
        "NVIDIA_VISIBLE_DEVICES=all"
        "NVIDIA_DRIVER_CAPABILITIES=compute,utility,video"
        "VLLM_NO_USAGE_STATS=1"
        "VLLM_MEDIA_CONNECTOR=locked"
        "VLLM_AUDIO_DECODER_AOT=require"
        "VLLM_IMAGE_DECODER_AOT=require"
        "HF_HUB_OFFLINE=1"
        "PYTHONDONTWRITEBYTECODE=1"
        "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"
      ];
    };
  };

  # Append the cache rather than growing or repartitioning the base's large
  # runtime layer. Existing layers remain reusable by containerd.
  image = baseImage.override (old: {
    # dockerTools' base-layer reader does not include a zstd decompressor.
    fromImage = baseImage.override { compressor = "none"; };
    contents = [ ];
    # fromImage preserves layers but does not deduplicate their store paths.
    # Copy only the cache's new closure, not a second Torch/CUDA runtime.
    includeStorePaths = false;
    extraCommands = ''
      mkdir -p nix/store
      for path in $(comm -23 \
        <(sort ${pkgs.closureInfo { rootPaths = [ flashinferJitCache ]; }}/store-paths) \
        <(sort ${pkgs.closureInfo { rootPaths = [ old.contents ]; }}/store-paths)); do
        cp -a "$path" nix/store/
      done
    '';
    maxLayers = (old.maxLayers or 100) + 2;
    config = old.config // {
      Env = old.config.Env ++ [
        "NIX_PYTHONPATH=${flashinferJitCache}/${pkgs.python314.sitePackages}"
      ];
    };
  });
}
