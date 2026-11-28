{
  pkgs,
  version,
  src,
  assets,
  pythonSupport,
  statLoggerWheel,
  mediaConnectorWheel,
}:
let
  # The CPU dummy combines release-matched native binaries and generated
  # version metadata with the fork's Python sources.
  base = pkgs.dockerTools.pullImage {
    imageName = "vllm/vllm-openai-cpu";
    imageDigest = "sha256:ffaba3989b9b96d95a576143c872a4110ce9800f5199b6a36eb27bdff1cbbe05";
    sha256 = "sha256-2McFU4aO9D78Fq5Fg6wv0+HH3ZEOGV9maxs6+aJ8e5I=";
    finalImageTag = "v${version}";
    os = "linux";
    arch = "amd64";
  };
  patchedPython =
    pkgs.runCommand "vllm-${version}-cpu-patched-python"
      {
        nativeBuildInputs = [ pkgs.python312 ];
      }
      ''
        mkdir -p "$out/opt/venv/lib/python3.12/site-packages"
        python - ${base} "$out" ${src} <<'PY'
        import json, pathlib, runpy, shutil, sys, tarfile
        root = pathlib.Path(sys.argv[2])
        prefix = "opt/venv/lib/python3.12/site-packages/vllm/"
        with tarfile.open(sys.argv[1]) as image:
            manifest = json.load(image.extractfile("manifest.json"))
            for layer in manifest[0]["Layers"]:
                with tarfile.open(fileobj=image.extractfile(layer), mode="r|*") as archive:
                    for member in archive:
                        name = member.name.removeprefix("./")
                        if name.startswith(prefix) and name.endswith(".py") and member.isfile():
                            assert ".." not in pathlib.PurePosixPath(name).parts
                            target = root / name
                            target.parent.mkdir(parents=True, exist_ok=True)
                            target.write_bytes(archive.extractfile(member).read())
        assert (root / prefix / "__init__.py").is_file()
        version = root / prefix / "_version.py"
        assert runpy.run_path(str(version))["__version__"].split("+")[0] == "${version}"
        original_version = version.read_bytes()
        for source in sorted((pathlib.Path(sys.argv[3]) / "vllm").rglob("*.py")):
            relative = source.relative_to(pathlib.Path(sys.argv[3]) / "vllm")
            if relative == pathlib.Path("_version.py"):
                continue
            target = root / prefix / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, target)
        assert version.read_bytes() == original_version
        PY
        cp ${pythonSupport}/* "$out/opt/venv/lib/python3.12/site-packages/"
        python -m zipfile -e ${statLoggerWheel}/*.whl "$out/opt/venv/lib/python3.12/site-packages"
        python -m zipfile -e ${mediaConnectorWheel}/*.whl "$out/opt/venv/lib/python3.12/site-packages"
        python -m compileall -q "$out/opt/venv/lib/python3.12/site-packages"
        find "$out" -type d -name __pycache__ -prune -exec rm -r {} +
      '';
in
pkgs.dockerTools.buildLayeredImage {
  name = "vllm-cpu";
  tag = version;
  fromImage = base;
  passthru = {
    baseImage = base;
    inherit patchedPython;
  };
  compressor = "zstd";
  contents = [
    patchedPython
    assets
  ];
  config = {
    Entrypoint = [ "/usr/share/vllm/entrypoint.sh" ];
    Cmd = [ "serve" ];
    WorkingDir = "/vllm-workspace";
    # Links the GHCR package to the repository that builds it.
    Labels."org.opencontainers.image.source" = "https://github.com/edgelesssys/vllm";
    Env = [
      "PATH=/opt/venv/bin:/opt/binutils/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
      "VIRTUAL_ENV=/opt/venv"
      "LD_PRELOAD=/usr/lib/x86_64-linux-gnu/libtcmalloc_minimal.so.4:/opt/venv/lib/libiomp5.so"
      "CC=/usr/bin/gcc-15"
      "CXX=/usr/bin/g++-15"
      "COMPILER_PATH=/opt/binutils/bin"
      "HOME=/vllm-workspace"
      "TIKTOKEN_ENCODINGS_BASE=/usr/share/vllm/tokenizers"
      "PYTHONSAFEPATH=1"
      "PYTHONNOUSERSITE=1"
      "PYTHONDONTWRITEBYTECODE=1"
      "HF_HUB_OFFLINE=1"
      "VLLM_NO_USAGE_STATS=1"
      "VLLM_MEDIA_CONNECTOR=locked"
      "XDG_CACHE_HOME=/vllm-workspace/.cache"
      "CCACHE_DIR=/vllm-workspace/.cache/ccache"
      "UV_CACHE_DIR=/vllm-workspace/.cache/uv"
      "HF_HOME=/vllm-workspace/.cache/huggingface"
      "VLLM_CACHE_ROOT=/vllm-workspace/.cache/vllm"
    ];
  };
}
