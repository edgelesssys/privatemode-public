{ pkgs }:
let
  inherit (pkgs) lib;
  wasi = pkgs.pkgsCross.wasi32;
  # Demuxers and decoders: the ceilings in the decoder wheel's _policy.py, in
  # FFmpeg's configure names. Parsers: packet framing for raw ADTS, MP3/MP2
  # and FLAC, and durations in Ogg/Matroska. Nothing else is compiled in.
  components = {
    demuxer = [
      "wav"
      "flac"
      "ogg"
      "mp3"
      "aac"
      "mov"
      "matroska"
      "mpegps"
    ];
    decoder = [
      "pcm_u8"
      "pcm_s16le"
      "pcm_s24le"
      "pcm_s32le"
      "pcm_f32le"
      "pcm_mulaw"
      "pcm_alaw"
      "flac"
      "vorbis"
      "opus"
      "mp3float"
      "mp2"
      "aac"
    ];
    parser = [
      "aac"
      "flac"
      "mpegaudio"
      "opus"
      "vorbis"
    ];
  };
  # FFmpeg references clock() and signal(), which wasi-libc hides by default.
  wasiEmulation = {
    NIX_CFLAGS_COMPILE = "-D_WASI_EMULATED_PROCESS_CLOCKS -D_WASI_EMULATED_SIGNAL";
    NIX_LDFLAGS = "-lwasi-emulated-process-clocks -lwasi-emulated-signal";
  };
  # The C stack lives at the bottom of linear memory, so an overflow wraps
  # below address 0 and traps instead of overwriting data.
  stackSize = 1024 * 1024;
  # nixpkgs passes --undefined-version for LLVM linkers; wasm-ld rejects it,
  # which fails configure's link tests.
  zlib = wasi.zlib.overrideAttrs (old: {
    env = old.env // {
      NIX_LDFLAGS = "";
    };
  });
in
rec {
  # Audio-only FFmpeg static libraries: no programs, protocols, threads or asm.
  guestLibs = wasi.stdenv.mkDerivation {
    pname = "privatemode-audio-decoder-ffmpeg";
    inherit (pkgs.ffmpeg_9-headless) version src;
    nativeBuildInputs = [ pkgs.removeReferencesTo ];
    buildInputs = [ zlib ];
    env = wasiEmulation;
    configurePlatforms = [ ];
    configureFlags = [
      # Configure requires a working build-platform compiler.
      "--host-cc=${wasi.buildPackages.stdenv.cc}/bin/cc"
      "--enable-cross-compile"
      "--arch=wasm32"
      "--target-os=none"
      "--cc=${wasi.stdenv.cc.targetPrefix}clang"
      "--ar=${wasi.stdenv.cc.targetPrefix}ar"
      "--nm=${wasi.stdenv.cc.targetPrefix}nm"
      "--ranlib=${wasi.stdenv.cc.targetPrefix}ranlib"
      "--disable-everything"
      "--disable-autodetect"
      "--disable-iconv"
      # Enabled by default; the mov demuxer would parse IAMF boxes.
      "--disable-iamf"
      "--disable-pixelutils"
      "--disable-programs"
      "--disable-doc"
      "--disable-debug"
      "--disable-network"
      "--disable-runtime-cpudetect"
      "--disable-asm"
      "--disable-inline-asm"
      "--disable-pthreads"
      "--disable-avdevice"
      "--disable-avfilter"
      "--disable-swscale"
      "--enable-zlib"
      # Build-time tables; runtime-computed AAC tables differ from native ones.
      "--enable-hardcoded-tables"
    ]
    ++ lib.concatLists (
      lib.mapAttrsToList (kind: names: map (name: "--enable-${kind}=${name}") names) components
    );
    # The libraries embed the configure line.
    # Configure selects dependencies of requested components by itself.
    postConfigure = ''
      remove-references-to -t ${wasi.buildPackages.stdenv.cc} config.h
      sed -nE 's/^#define CONFIG_([A-Z0-9_]+)_(DEMUXER|DECODER|PARSER|BSF|PROTOCOL|MUXER|ENCODER|FILTER|HWACCEL|INDEV|OUTDEV) 1$/\L\2 \1/p' \
        config_components.h | LC_ALL=C sort > enabled-components
      printf '%s\n' ${
        lib.escapeShellArgs (
          lib.concatLists (lib.mapAttrsToList (kind: map (name: "${kind} ${name}")) components)
        )
      } | LC_ALL=C sort > requested-components
      if ! diff requested-components enabled-components; then
        echo "FFmpeg's enabled components (>) differ from the requested ones (<)" >&2
        exit 1
      fi
    '';
    disallowedReferences = [ wasi.buildPackages.stdenv.cc ];
    enableParallelBuilding = true;
    installTargets = [
      "install-libs"
      "install-headers"
    ];
    dontStrip = true;
  };

  # The shim's export_name attributes define the module's exports.
  guestModule = wasi.stdenv.mkDerivation {
    name = "privatemode-audio-decoder-guest";
    src = ./assets/privatemode-audio-decoder/guest;
    env = wasiEmulation;
    dontConfigure = true;
    # Explicit paths, not buildInputs: the static stdenv would propagate them
    # into the output's references.
    buildPhase = ''
      runHook preBuild
      $CC -mexec-model=reactor -O2 decode.c -I${guestLibs}/include \
        -L${guestLibs}/lib -L${lib.getLib zlib}/lib \
        -lavformat -lavcodec -lswresample -lavutil -lz -lm \
        -Wl,--stack-first -Wl,-z,stack-size=${toString stackSize} \
        -Wl,--strip-all -o decode.wasm
      runHook postBuild
    '';
    installPhase = ''
      runHook preInstall
      install -Dm644 decode.wasm "$out/decode.wasm"
      runHook postInstall
    '';
    allowedReferences = [ ];
    passthru = { inherit components; };
  };
}
