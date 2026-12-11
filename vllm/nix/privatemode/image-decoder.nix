{
  pkgs,
  # TIFF, BMP, JPEG 2000, AVIF, PPM, TGA and PCX; with them the guest is a
  # WASI module with C libraries. Without them it is plain Wasm without
  # imports, and the wheel build (runtime.nix) drops them from the host's
  # ceiling. Removing them for good deletes, after setting this to false:
  # - here: this flag, `wasi`, cmakeStatic, deprecatedLibs, deprecatedLinkArgs
  #   and their uses (rustPlatform, target, RUSTFLAGS, --features);
  # - guest: src/deprecated, csrc, the `deprecated` feature and its
  #   dependencies in Cargo.toml (then update-lock.sh), the cfg lines in
  #   src/lib.rs; in src/abi.rs the "Deprecated formats" paragraph and the
  #   references to it in the header and in step 1;
  # - host: DEPRECATED_FORMATS in _policy.py (CEILING_FORMATS becomes
  #   SUPPORTED_FORMATS), the "27 with the deprecated formats" in its
  #   _MODULE_MARGIN comment, and its substitution in runtime.nix;
  #   `random_get` and `_initialize` in _decoder.py; the "Deprecated formats"
  #   tests.
  deprecatedFormats ? true,
}:
let
  inherit (pkgs) lib;
  wasi = pkgs.pkgsCross.wasi32;
  # The native rustc ships std for wasm32-unknown-unknown, nixpkgs' WASI cross
  # rustc for wasm32-wasip1.
  rustPlatform = if deprecatedFormats then wasi.rustPlatform else pkgs.rustPlatform;
  target = if deprecatedFormats then "wasm32-wasip1" else "wasm32-unknown-unknown";
  # The stack lives at the bottom of linear memory, so an overflow wraps below
  # address 0 and traps instead of overwriting data.
  stackSize = 1024 * 1024;
  # image 0.25.10 resolves zune-jpeg 0.5.15, which decodes some valid files
  # wrongly. The build uses 0.5.16-rc3 from crates.io instead, with only its
  # manifest version changed to 0.5.16 so that image's `^0.5.5` matches;
  # Cargo.lock records 0.5.16 without a source.
  zuneJpeg = {
    version = "0.5.16-rc3";
    # The crates.io index checksum.
    sha256 = "df4c448e855250a3ffd70f393894383667d049c05eca66dcdb4d3f2f194e90c6";
    releaseVersion = "0.5.16";
  };
  zuneJpegCrate = pkgs.fetchurl {
    name = "zune-jpeg-${zuneJpeg.version}.crate";
    url = "https://static.crates.io/crates/zune-jpeg/zune-jpeg-${zuneJpeg.version}.crate";
    inherit (zuneJpeg) sha256;
  };

  # Deprecated formats: the C libraries for TIFF and AVIF as static Wasm
  # libraries, nixpkgs' versions and sources. Removed with them.
  cmakeStatic = [
    "-DBUILD_SHARED_LIBS=OFF"
    "-DCMAKE_BUILD_TYPE=Release"
  ];
  deprecatedLibs = rec {
    dav1d = wasi.stdenv.mkDerivation {
      pname = "dav1d-wasi";
      inherit (pkgs.dav1d) version src;
      nativeBuildInputs = [
        pkgs.meson
        pkgs.ninja
        pkgs.nasm
      ];
      mesonFlags = [
        "-Ddefault_library=static"
        "-Denable_asm=false"
        "-Denable_tools=false"
        "-Denable_tests=false"
        "-Denable_examples=false"
        "-Dlogging=false"
      ];
      # Meson's threads dependency adds -pthread, which turns on Wasm atomics.
      # wasi-libc's single-threaded pthread stubs suffice: one thread.
      postPatch = ''
        substituteInPlace meson.build \
          --replace-fail "thread_dependency = dependency('threads')" "thread_dependency = declare_dependency()"
      '';
      # nixpkgs passes --undefined-version, which wasm-ld rejects.
      NIX_LDFLAGS = "";
      # wasi-libc hides clock_gettime under -std=c99 without a feature macro.
      NIX_CFLAGS_COMPILE = "-D_DEFAULT_SOURCE";
      dontStrip = true;
    };
    libyuv = wasi.stdenv.mkDerivation {
      pname = "libyuv-wasi";
      inherit (pkgs.libyuv) version src;
      nativeBuildInputs = [ pkgs.cmake ];
      cmakeFlags = cmakeStatic ++ [ "-DUNIT_TEST=OFF" ];
      NIX_CFLAGS_COMPILE = "-DLIBYUV_DISABLE_X86 -DLIBYUV_DISABLE_NEON";
      dontStrip = true;
    };
    libavif = wasi.stdenv.mkDerivation {
      pname = "libavif-wasi";
      inherit (pkgs.libavif) version src;
      nativeBuildInputs = [
        pkgs.cmake
        pkgs.pkg-config
      ];
      buildInputs = [
        dav1d
        libyuv
      ];
      cmakeFlags = cmakeStatic ++ [
        "-DAVIF_CODEC_DAV1D=SYSTEM"
        "-DAVIF_LIBYUV=SYSTEM"
        "-DAVIF_LIBSHARPYUV=OFF"
        "-DAVIF_JPEG=OFF"
        "-DAVIF_ZLIBPNG=OFF"
        "-DAVIF_LIBXML2=OFF"
        "-DAVIF_BUILD_APPS=OFF"
        "-DAVIF_BUILD_TESTS=OFF"
        "-DAVIF_ENABLE_WERROR=OFF"
      ];
      dontStrip = true;
    };
    zlib = wasi.zlib.overrideAttrs (old: {
      env = old.env // {
        NIX_LDFLAGS = "";
      };
    });
    xz = wasi.stdenv.mkDerivation {
      pname = "xz-wasi";
      inherit (pkgs.xz) version src;
      nativeBuildInputs = [ pkgs.cmake ];
      cmakeFlags = cmakeStatic ++ [
        "-DXZ_THREADS=no"
        "-DXZ_NLS=OFF"
        "-DXZ_TOOL_XZ=OFF"
        "-DXZ_TOOL_XZDEC=OFF"
        "-DXZ_TOOL_LZMADEC=OFF"
        "-DXZ_TOOL_LZMAINFO=OFF"
        "-DXZ_TOOL_SCRIPTS=OFF"
        "-DXZ_DOC=OFF"
        "-DBUILD_TESTING=OFF"
      ];
      NIX_LDFLAGS = "";
      dontStrip = true;
    };
    zstd = wasi.stdenv.mkDerivation {
      pname = "zstd-wasi";
      inherit (pkgs.zstd) version src;
      nativeBuildInputs = [ pkgs.cmake ];
      cmakeDir = "../build/cmake";
      cmakeFlags = cmakeStatic ++ [
        "-DZSTD_BUILD_PROGRAMS=OFF"
        "-DZSTD_BUILD_SHARED=OFF"
        "-DZSTD_BUILD_STATIC=ON"
        "-DZSTD_BUILD_TESTS=OFF"
        "-DZSTD_MULTITHREAD_SUPPORT=OFF"
        "-DZSTD_LEGACY_SUPPORT=OFF"
      ];
      NIX_LDFLAGS = "";
      dontStrip = true;
    };
    # Without the JPEG codecs: they recover from errors with setjmp/longjmp,
    # which needs Wasm exceptions. JPEG-compressed TIFFs are rejected.
    libtiff = wasi.stdenv.mkDerivation {
      pname = "libtiff-wasi";
      inherit (pkgs.libtiff) version src;
      nativeBuildInputs = [ pkgs.cmake ];
      buildInputs = [
        zlib
        xz
        zstd
      ];
      cmakeFlags = cmakeStatic ++ [
        "-Dtiff-tools=OFF"
        "-Dtiff-tests=OFF"
        "-Dtiff-contrib=OFF"
        "-Dtiff-docs=OFF"
        "-Dcxx=OFF"
        # JBIG reverses bits in place in the input, which tiff.c maps.
        "-Djbig=OFF"
        "-Dlerc=OFF"
        "-Dwebp=OFF"
        "-Dlibdeflate=OFF"
        "-Djpeg=OFF"
        "-Dold-jpeg=OFF"
        "-Djpeg12=OFF"
        "-Dzlib=ON"
        "-Dpixarlog=ON"
        "-Dlzma=ON"
        "-Dzstd=ON"
      ];
      NIX_LDFLAGS = "";
      dontStrip = true;
    };
    # The shims and the in-module WASI functions (guest/csrc).
    shims = wasi.stdenv.mkDerivation {
      name = "privatemode-image-decoder-shims";
      src = ./assets/privatemode-image-decoder/guest/csrc;
      dontConfigure = true;
      buildInputs = [
        libtiff
        libavif
      ];
      buildPhase = ''
        for f in tiff avif wasi_stubs; do
          $CC -O2 -Wall -Wextra -Werror -c $f.c -o $f.o
        done
        $AR rcs libshims.a tiff.o avif.o wasi_stubs.o
      '';
      installPhase = "install -Dm644 libshims.a $out/lib/libshims.a";
    };
  };
  # Plain archive inputs, whose members wasm-ld pulls in as referenced, in any
  # order.
  # crt1-reactor.o adds the `_initialize` export, which runs the C libraries'
  # static constructors.
  deprecatedLinkArgs =
    with deprecatedLibs;
    [
      "${wasi.wasilibc}/lib/wasm32-wasip1/crt1-reactor.o"
      "${shims}/lib/libshims.a"
      "${libtiff}/lib/libtiff.a"
      "${libavif}/lib/libavif.a"
      "${dav1d}/lib/libdav1d.a"
      "${libyuv}/lib/libyuv.a"
      "${lib.getLib zlib}/lib/libz.a"
      "${lib.getLib xz}/lib/liblzma.a"
      "${lib.getLib zstd}/lib/libzstd.a"
    ]
    # libtiff's allocators through tiff.c, which traps where they return NULL.
    ++ map (f: "--wrap=${f}") [
      "_TIFFmallocExt"
      "_TIFFcallocExt"
      "_TIFFreallocExt"
    ];
in
rec {
  inherit deprecatedFormats;

  # Fails unless the version line is the only difference.
  zuneJpegReplaced =
    pkgs.runCommand "zune-jpeg-${zuneJpeg.version}-as-${zuneJpeg.releaseVersion}" { }
      ''
        mkdir orig
        tar -xzf ${zuneJpegCrate} -C orig --strip-components=1
        # No build script: changing the manifest cannot change what runs at build time.
        test ! -e orig/build.rs
        grep -q '^build = false$' orig/Cargo.toml
        cp -r orig $out
        chmod -R u+w $out
        substituteInPlace $out/Cargo.toml \
          --replace-fail 'version = "${zuneJpeg.version}"' 'version = "${zuneJpeg.releaseVersion}"'
        diff -r orig $out | grep '^[<>]' > changed || true
        printf '%s\n' '< version = "${zuneJpeg.version}"' '> version = "${zuneJpeg.releaseVersion}"' > expected
        diff expected changed
      '';

  # The `#[no_mangle]` functions in src/lib.rs define the module's exports.
  guestModule = rustPlatform.buildRustPackage {
    pname = "privatemode-image-decoder-guest";
    version = "0.1.0";
    src = lib.fileset.toSource {
      root = ./assets/privatemode-image-decoder/guest;
      fileset = lib.fileset.unions [
        ./assets/privatemode-image-decoder/guest/Cargo.toml
        ./assets/privatemode-image-decoder/guest/Cargo.lock
        ./assets/privatemode-image-decoder/guest/src
      ];
    };
    cargoLock.lockFile = ./assets/privatemode-image-decoder/guest/Cargo.lock;
    # The [patch.crates-io] path in Cargo.toml. A second gif or zune-jpeg in
    # the lock would not be the one image uses; a zune-jpeg with a source is
    # not the replaced crate (cargo only warns about an unused patch). The
    # same check as in update-lock.sh.
    postPatch = ''
      mkdir replaced
      cp -r ${zuneJpegReplaced} replaced/zune-jpeg
      chmod -R u+w replaced
      for crate in gif zune-jpeg; do
        if [ "$(grep -c "^name = \"$crate\"$" Cargo.lock)" != 1 ]; then
          echo "Cargo.lock: $crate must resolve to the one crate image uses" >&2
          exit 1
        fi
      done
      if awk '/^name = "zune-jpeg"$/ { p = 1 } /^$/ { p = 0 } p && /^source = / { s = 1 } END { exit !s }' Cargo.lock; then
        echo "Cargo.lock: zune-jpeg must be the replaced crate, without a source" >&2
        exit 1
      fi
    '';
    env.RUSTFLAGS = lib.concatStringsSep " " (
      [
        "-C target-feature=+simd128"
        # nixpkgs' rustc ships no rust-lld.
        "-C linker=${pkgs.lld}/bin/wasm-ld"
        "-C link-arg=--stack-first"
        "-C link-arg=-zstack-size=${toString stackSize}"
      ]
      ++ lib.optionals deprecatedFormats (map (a: "-C link-arg=${a}") deprecatedLinkArgs)
    );
    # cargoBuildHook always passes the build platform's target.
    buildPhase = ''
      runHook preBuild
      cargo build -j "$NIX_BUILD_CORES" --offline --locked --release --target ${target} \
        ${lib.optionalString deprecatedFormats "--features deprecated"}
      runHook postBuild
    '';
    doCheck = false;
    installPhase = ''
      runHook preInstall
      install -Dm644 target/${target}/release/privatemode_image_decoder_guest.wasm "$out/decode.wasm"
      runHook postInstall
    '';
    # cargo-auditable would embed the dependency list as a custom section.
    auditable = false;
    dontStrip = true;
    allowedReferences = [ ];
  };
}
