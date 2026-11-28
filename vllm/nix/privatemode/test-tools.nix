{ pkgs }:
let
  # Only test dependencies are exposed; Python and vLLM come from the image.
  python = pkgs.python312.withPackages (
    p: with p; [
      pytest
      pytest-asyncio
      tblib
    ]
  );
  # Existing patch tests need only GPT-2's tokenizer and OPT's config, not
  # model weights. Seed a read-only cache so they also work without network.
  gpt2Revision = "607a30d783dfa663caf39e06633721c8d4cfcd7e";
  gpt2 =
    pkgs.lib.mapAttrs
      (
        name: hash:
        pkgs.fetchurl {
          url = "https://huggingface.co/openai-community/gpt2/resolve/${gpt2Revision}/${name}";
          sha256 = hash;
        }
      )
      {
        "config.json" = "0daed7749b4f02b8f76240d5444551d7b08712dab4d0adb8239c56ba823bb7b4";
        "merges.txt" = "1ce1664773c50f3e0cc8842619a93edc4624525b728b188a9e0be33b7726adc5";
        "tokenizer_config.json" = "5e04eb606e3a1583530a42e36c2a6b6615c86f34fe77e44d9ddeb43ff940931f";
        "tokenizer.json" = "8414cab924d8b9b33013f0d221c5862f365ee9be39c5c2bfae8a5a9e970478a6";
        "vocab.json" = "196139668be63f3b5d6574427317ae82f612a97c5d1cdaf36ed2256dbf636783";
      };
  optRevision = "27dcfa74d334bc871f3234de431e71c6eeba5dd6";
  optConfig = pkgs.fetchurl {
    url = "https://huggingface.co/facebook/opt-125m/resolve/${optRevision}/config.json";
    sha256 = "54162c9cd0377110df1859dfabebb106fc0988c8aadb88207ce1ee0d34985df6";
  };
  gpt2License = pkgs.fetchurl {
    url = "https://raw.githubusercontent.com/openai/gpt-2/9b63575ef42771a015060c964af2c3da4cf7c8ab/LICENSE";
    sha256 = "0dbeda4bc78823b1d67ec0ee414d8690ee4cad826bc9c147b215adc3af202436";
  };
  optLicense = pkgs.fetchurl {
    url = "https://raw.githubusercontent.com/facebookresearch/metaseq/f7ffa5fd61cf90f498a36d365c13dd7f1a912ff7/projects/OPT/MODEL_LICENSE.md";
    sha256 = "11203fa656a6dfd929ded198012b18d5d0f2b95e24d13298be37b70c327329a4";
  };
in
pkgs.runCommand "vllm-image-test-tools" { } ''
  mkdir -p "$out/bin" "$out/lib"
  ln -s ${python}/${pkgs.python312.sitePackages} "$out/lib/python"
  cat > "$out/bin/pytest" <<'SH'
  #!/bin/sh
  exec python3 -m pytest "$@"
  SH
  chmod +x "$out/bin/pytest"
  gpt2="$out/huggingface/hub/models--openai-community--gpt2"
  mkdir -p "$gpt2/refs" "$gpt2/snapshots/${gpt2Revision}"
  printf %s ${gpt2Revision} > "$gpt2/refs/main"
  ${pkgs.lib.concatStrings (
    pkgs.lib.mapAttrsToList (name: source: ''
      ln -s ${source} "$gpt2/snapshots/${gpt2Revision}/${name}"
    '') gpt2
  )}
  opt="$out/huggingface/hub/models--facebook--opt-125m"
  mkdir -p "$opt/refs" "$opt/snapshots/${optRevision}"
  printf %s ${optRevision} > "$opt/refs/main"
  ln -s ${optConfig} "$opt/snapshots/${optRevision}/config.json"
  mkdir -p "$out/share/licenses"
  cp ${gpt2License} "$out/share/licenses/GPT2-LICENSE"
  cp ${optLicense} "$out/share/licenses/OPT-LICENSE.md"
  echo 'OPT-175B is licensed under the OPT-175B license, Copyright (c) Meta Platforms, Inc. All Rights Reserved.' > "$out/share/licenses/OPT-NOTICE"
''
