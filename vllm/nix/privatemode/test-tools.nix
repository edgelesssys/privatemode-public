{ pkgs }:
let
  inherit (pkgs) lib;
  # Only test dependencies are exposed; Python and vLLM come from the image.
  python = pkgs.python314.withPackages (
    p: with p; [
      pytest
      pytest-asyncio
      tblib
    ]
  );
  # Patch tests read configs, tokenizers and processor settings from the Hub,
  # never model weights. Seed a read-only cache so they also work without
  # network. Each repo is pinned at the revision its tests name, else at the
  # Hub's main when seeded; `refs/main` points there.
  hubRepos = {
    "openai-community/gpt2" = {
      revision = "607a30d783dfa663caf39e06633721c8d4cfcd7e";
      files = {
        "config.json" = "0daed7749b4f02b8f76240d5444551d7b08712dab4d0adb8239c56ba823bb7b4";
        "merges.txt" = "1ce1664773c50f3e0cc8842619a93edc4624525b728b188a9e0be33b7726adc5";
        "tokenizer_config.json" = "5e04eb606e3a1583530a42e36c2a6b6615c86f34fe77e44d9ddeb43ff940931f";
        "tokenizer.json" = "8414cab924d8b9b33013f0d221c5862f365ee9be39c5c2bfae8a5a9e970478a6";
        "vocab.json" = "196139668be63f3b5d6574427317ae82f612a97c5d1cdaf36ed2256dbf636783";
      };
    };
    "facebook/opt-125m" = {
      revision = "27dcfa74d334bc871f3234de431e71c6eeba5dd6";
      files."config.json" = "54162c9cd0377110df1859dfabebb106fc0988c8aadb88207ce1ee0d34985df6";
    };
    # The sparse-indexer test's VllmConfig (create_vllm_config's default model).
    "Qwen/Qwen3-0.6B" = {
      revision = "c1899de289a04d12100db370d81485cdf75e47ca";
      files."config.json" = "660db3b73d788119c04535e48cf9be5f55bc3100841a718637ae695b442f27dd";
      licenses."QWEN3-0.6B-LICENSE" = {
        file = "LICENSE";
        hash = "832dd9e00a68dd83b3c3fb9f5588dad7dcf337a0db50f7d9483f310cd292e92e";
      };
    };
    # The GLM-5.3-Flash multimodal processor tests.
    "zai-org/GLM-5.3-Flash" = {
      revision = "46a050bec13002ad29ee795c16e61cf4fa3c4a9c";
      files = {
        "config.json" = "bb8f01c42cb92a52ca72e65afb4d5bd8d11aef083cd210e8de25dfb904f23e9f";
        "processor_config.json" = "aae38374c94b08cc9b0547c6e64f05b951bd9735cea571c6988f5ed552bed3ed";
        "tokenizer.json" = "19e773648cb4e65de8660ea6365e10acca112d42a854923df93db4a6f333a82d";
        "tokenizer_config.json" = "98b1271574f41abf89427ae2dda030d94dc9478f0edc5a8bd240db213c6fd5fc";
      };
      # Also covers nvidia/GLM-5.3-Flash-NVFP4 (MIT per its model card, no
      # license file), whose tokenizer files are the same as zai-org's.
      licenses."GLM-5.3-FLASH-LICENSE" = {
        file = "LICENSE";
        hash = "30b85b6b9659f2e78aa259f8faf5d920a68dee7c9ced3fa6dba1f19f2bc4fca1";
      };
    };
    # The watermark delay test renders chats with the deployed models' tokenizers.
    "nvidia/GLM-5.3-NVFP4" = {
      revision = "e3b8f9f2fad29727dfa95e766c5cac18ea1414bf";
      files = {
        "tokenizer.json" = "19e773648cb4e65de8660ea6365e10acca112d42a854923df93db4a6f333a82d";
        "tokenizer_config.json" = "77af7d4769cd62c107b90495cac9b0ba81573c86486821bfba2980c04285ec7a";
      };
      licenses."GLM-5.3-LICENSE" = {
        file = "LICENSE";
        hash = "96e1622099fc9d6b70c9760f007d99e66d7497eec636b63c60fe208401e9170c";
      };
    };
    "nvidia/GLM-5.3-Flash-NVFP4" = {
      revision = "da920bb0b9f4a06727223a349e55468e38352348";
      files = {
        "tokenizer.json" = "19e773648cb4e65de8660ea6365e10acca112d42a854923df93db4a6f333a82d";
        "tokenizer_config.json" = "98b1271574f41abf89427ae2dda030d94dc9478f0edc5a8bd240db213c6fd5fc";
      };
    };
    "openai/gpt-oss-120b" = {
      revision = "b5c939de8f754692c1647ca79fbf85e8c1e70f8a";
      files = {
        "tokenizer.json" = "0614fe83cadab421296e664e1f48f4261fa8fef6e03e63bb75c20f38e37d07d3";
        "tokenizer_config.json" = "9279e942392b742d633c7adbb89ebe002c98399db8926a7af5125c726f404070";
      };
      licenses = {
        "GPT-OSS-120B-LICENSE" = {
          file = "LICENSE";
          hash = "58d1e17ffe5109a7ae296caafcadfdbe6a7d176f0bc4ab01e12a689b0499d8bd";
        };
        "GPT-OSS-120B-USAGE_POLICY" = {
          file = "USAGE_POLICY";
          hash = "fc48d386a7a7ff8b066f743cfe62df683ab16892450f5bb7357bb4de261cd037";
        };
      };
    };
  };
  hubFile =
    repo: revision: name: hash:
    pkgs.fetchurl {
      url = "https://huggingface.co/${repo}/resolve/${revision}/${name}";
      sha256 = hash;
    };
  seedRepo =
    repo:
    { revision, files, ... }:
    let
      dir = "$out/huggingface/hub/models--${lib.replaceStrings [ "/" ] [ "--" ] repo}";
    in
    ''
      mkdir -p "${dir}/refs" "${dir}/snapshots/${revision}"
      printf %s ${revision} > "${dir}/refs/main"
      ${lib.concatStrings (
        lib.mapAttrsToList (name: hash: ''
          ln -s ${hubFile repo revision name hash} "${dir}/snapshots/${revision}/${name}"
        '') files
      )}
    '';
  licenses =
    lib.concatMapAttrs (
      repo: entry:
      lib.mapAttrs (_: license: hubFile repo entry.revision license.file license.hash) (
        entry.licenses or { }
      )
    ) hubRepos
    // {
      "GPT2-LICENSE" = pkgs.fetchurl {
        url = "https://raw.githubusercontent.com/openai/gpt-2/9b63575ef42771a015060c964af2c3da4cf7c8ab/LICENSE";
        sha256 = "0dbeda4bc78823b1d67ec0ee414d8690ee4cad826bc9c147b215adc3af202436";
      };
      "OPT-LICENSE.md" = pkgs.fetchurl {
        url = "https://raw.githubusercontent.com/facebookresearch/metaseq/f7ffa5fd61cf90f498a36d365c13dd7f1a912ff7/projects/OPT/MODEL_LICENSE.md";
        sha256 = "11203fa656a6dfd929ded198012b18d5d0f2b95e24d13298be37b70c327329a4";
      };
    };
in
pkgs.runCommand "vllm-image-test-tools" { } ''
  mkdir -p "$out/bin" "$out/lib"
  ln -s ${python}/${pkgs.python314.sitePackages} "$out/lib/python"
  cat > "$out/bin/pytest" <<'SH'
  #!/bin/sh
  exec python3 -m pytest "$@"
  SH
  chmod +x "$out/bin/pytest"
  ${lib.concatStrings (lib.mapAttrsToList seedRepo hubRepos)}
  mkdir -p "$out/share/licenses"
  ${lib.concatStrings (
    lib.mapAttrsToList (name: source: ''
      cp ${source} "$out/share/licenses/${name}"
    '') licenses
  )}
  echo 'OPT-175B is licensed under the OPT-175B license, Copyright (c) Meta Platforms, Inc. All Rights Reserved.' > "$out/share/licenses/OPT-NOTICE"
''
