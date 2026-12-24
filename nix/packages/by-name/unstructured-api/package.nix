{
  lib,
  bashNonInteractive,
  buildEnv,
  coreutils,
  dejavu_fonts,
  dockerTools,
  fetchFromGitHub,
  fetchurl,
  libreoffice,
  makeFontsConf,
  poppler-utils,
  python3,
  runCommand,
  runtimeShell,
  tesseract,
}:
let
  version = "0.1.16";

  python = python3.override {
    self = python;
    packageOverrides = final: prev: {
      unstructured-pytesseract = final.buildPythonPackage rec {
        pname = "unstructured-pytesseract";
        version = "0.3.15";
        pyproject = true;

        src = final.fetchPypi {
          pname = "unstructured.pytesseract";
          inherit version;
          hash = "sha256-S4G8ds//Ti7zewSGPw5IvWYYTAs5w7K04BdIO8oac5Q=";
        };

        postPatch = ''
          substituteInPlace unstructured_pytesseract/pytesseract.py \
            --replace-fail "tesseract_cmd = 'tesseract'" "tesseract_cmd = '${lib.getExe tesseract}'"
        '';

        build-system = [ final.setuptools ];
        dependencies = with final; [
          packaging
          pillow
        ];

        pythonImportsCheck = [ "unstructured_pytesseract" ];
      };

      unstructured-inference = prev.unstructured-inference.overridePythonAttrs (_old: rec {
        version = "1.6.11";
        src = fetchFromGitHub {
          owner = "Unstructured-IO";
          repo = "unstructured-inference";
          tag = "v${version}";
          hash = "sha256-q5cLsGZweVBTxMhrARk3U+zOjm7LswbGfKbQ81ZIq1I=";
        };
        build-system = [ final.hatchling ];
        dependencies = with final; [
          accelerate
          huggingface-hub
          matplotlib
          numpy
          onnx
          onnxruntime
          opencv-python
          pandas
          pypdfium2
          rapidfuzz
          scipy
          timm
          torch
          transformers
        ];
      });

      unstructured = prev.unstructured.overridePythonAttrs (_old: rec {
        version = "0.22.18";
        src = fetchFromGitHub {
          owner = "Unstructured-IO";
          repo = "unstructured";
          tag = version;
          hash = "sha256-o1kPMsD95pcAQYLeRafkvsJ5Av95JA8adco73URP25s=";
        };

        # pi-heif is the decode-only build of pillow-heif with the same API.
        postPatch = ''
          substituteInPlace unstructured/partition/pdf.py \
            --replace-fail "from pi_heif import" "from pillow_heif import"
        '';

        build-system = [ final.hatchling ];
        pythonRelaxDeps = [
          "filelock"
          "installer"
        ];
        dependencies = with final; [
          beautifulsoup4
          charset-normalizer
          emoji
          filelock
          filetype
          html5lib
          installer
          langdetect
          lxml
          numba
          numpy
          psutil
          python-iso639
          python-magic
          python-oxmsg
          rapidfuzz
          regex
          requests
          spacy
          spacy-models.en_core_web_sm
          tqdm
          typing-extensions
          unstructured-client
          wrapt
        ];

        optional-dependencies = with final; {
          all-docs = [
            # audio
            openai-whisper
            # csv, tsv, xlsx
            pandas
            # doc, docx, odt
            python-docx
            # epub, odt, org, rst, rtf
            pypandoc
            # image, pdf
            google-cloud-vision
            pdf2image
            pdfminer-six
            pikepdf
            pillow-heif
            pypdf
            unstructured-inference
            unstructured-pytesseract
            # md
            markdown
            # ppt, pptx
            python-pptx
            # xlsx
            msoffcrypto-tool
            networkx
            openpyxl
            xlrd
          ];
        };

        # The nixpkgs tests are for a newer version and need optional-dependencies missing here.
        doCheck = false;

        pythonImportsCheck = [ "unstructured" ];
      });
    };
  };

  prepline-general = python.pkgs.buildPythonPackage {
    pname = "prepline-general";
    inherit version;
    pyproject = true;

    src = fetchFromGitHub {
      owner = "Unstructured-IO";
      repo = "unstructured-api";
      # Upstream does not tag releases. This commit sets the version to 0.1.16.
      rev = "14fedd55bc40cc5ec71fac3f3ad73a07feb2886b";
      hash = "sha256-21vm8ScCGOkXJpx+GI8Sc/W9osEIO9l6DrUPB1++kjc=";
    };

    build-system = [ python.pkgs.hatchling ];

    pythonRelaxDeps = [ "pypdf" ];

    dependencies =
      with python.pkgs;
      [
        backoff
        fastapi
        pandas
        psutil
        pypdf
        python-multipart
        requests
        unstructured
        uvicorn
      ]
      ++ unstructured.optional-dependencies.all-docs;

    # unstructured.partition.pdf compiles numba functions with `cache=True` on import, which fails
    # without a writable cache directory. The Nix sandbox has neither a writable home nor a writable
    # store, so give the imports check its own cache directory.
    preBuild = ''
      export NUMBA_CACHE_DIR=$(mktemp -d)
    '';

    pythonImportsCheck = [
      "prepline_general.api.app"
      "unstructured.partition.auto"
      "unstructured.partition.pdf"
    ];
  };

  pythonEnv = python.withPackages (_: [ prepline-general ]);

  # Models loaded by the API, pinned to a revision and served from an offline Hugging Face cache.
  # These are the models the upstream image downloads at build time.
  hfModels = [
    {
      repo = "unstructuredio/yolo_x_layout";
      rev = "7680d6f857780bcf8d49916aa2e8881bd49dee3e";
      files."yolox_l0.05.onnx" = "134301ca94fb0df8027be9a6dad1908fe6218af8ffa4d34f0819c7c2226195f3";
    }
    {
      repo = "microsoft/table-transformer-structure-recognition";
      rev = "f4d4bdc85c3fe4b1fa49658882a5d38bbdd0f343";
      files = {
        "config.json" = "9fa1108c9fbfac69086d23bdd26b9a2242a56a72766fed98c6dfaeaae59ebf76";
        "model.safetensors" = "f581da65a586591124cac9545b09b93e4e8bf28ce3a8357af6ac15ce94fce16b";
        "preprocessor_config.json" = "4bd6700976c66662678a521e529b06dca36df041c9d411884cb92e81bc5a6818";
      };
    }
  ];

  hfCache = runCommand "unstructured-api-hf-cache" { } (
    lib.concatMapStrings (
      model:
      let
        dir = "$out/models--${lib.replaceStrings [ "/" ] [ "--" ] model.repo}";
      in
      ''
        mkdir -p ${dir}/refs ${dir}/snapshots/${model.rev}
        printf '%s' ${model.rev} > ${dir}/refs/main
      ''
      + lib.concatStrings (
        lib.mapAttrsToList (name: sha256: ''
          ln -s ${
            fetchurl {
              url = "https://huggingface.co/${model.repo}/resolve/${model.rev}/${name}";
              inherit sha256;
            }
          } ${dir}/snapshots/${model.rev}/${name}
        '') model.files
      )
    ) hfModels
  );

  user = "notebook-user";
  uid = "1000";
  home = "/home/${user}";

  # The chart runs `scripts/app-start.sh` and replaces `logger_config.yaml` in the working directory.
  app = runCommand "unstructured-api-app" { inherit (prepline-general) src; } ''
    mkdir -p $out/scripts
    cp $src/logger_config.yaml $out/
    substitute $src/scripts/app-start.sh $out/scripts/app-start.sh \
      --replace-fail '#!/usr/bin/env bash' '#!${runtimeShell}'
    chmod +x $out/scripts/app-start.sh
  '';
in
{
  inherit python prepline-general;

  image = dockerTools.buildLayeredImage {
    name = "unstructured-api";
    tag = lib.continuumVersion;
    # Contrast's genpolicy only reads gzip layers. It needs /etc/passwd from the layers to resolve
    # the primary group of the non-root user, so this image must not use zstd.
    compressor = "gz";

    contents = buildEnv {
      name = "image-root";
      paths = [
        pythonEnv
        bashNonInteractive
        coreutils
        libreoffice
        poppler-utils
        tesseract
        dockerTools.caCertificates
      ];
      pathsToLink = [
        "/bin"
        "/etc"
      ];
    };

    # Contrast's genpolicy reads /etc/passwd and /etc/group from the image layers to pin the
    # container's user and groups in the runtime policy. It reads a symlink as an empty file, so these
    # must be regular files rather than links into the Nix store.
    fakeRootCommands = ''
      chmod u+w etc
      echo '${user}:x:${uid}:${uid}::${home}:/bin/sh' > etc/passwd
      echo '${user}:x:${uid}:' > etc/group
      mkdir -p .${home} tmp
      cp -r ${app}/. .${home}/
      chmod -R u+w .${home}
      chown -R ${uid}:${uid} .${home}
      chmod 1777 tmp
    '';

    config = {
      User = "${uid}:${uid}";
      WorkingDir = home;
      Entrypoint = [ "scripts/app-start.sh" ];
      Env = [
        "HOME=${home}"
        "PATH=/bin"
        "HF_HUB_CACHE=${hfCache}"
        "HF_HUB_OFFLINE=1"
        "FONTCONFIG_FILE=${makeFontsConf { fontDirectories = [ dejavu_fonts ]; }}"
      ];
    };
  };
}
