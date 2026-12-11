"""Convert uv's platform-specific wheel resolution into Nix fetchurl inputs.

The package must fetch hash-pinned wheels before its offline install, rather
than resolve dependencies during a build. This converts uv's pylock.toml into
the name/version/URL/SHA256 JSON records consumed by Nix for both wheel locks.
Optional trailing package names exclude locally built packages such as vLLM.
"""

import json
import sys
import tomllib

with open(sys.argv[1], "rb") as source:
    lock = tomllib.load(source)

# uv was asked for CPython 3.12 / x86_64-manylinux and binary-only
# distributions. Prefer its first wheel when both native and pure Python
# wheels are available (protobuf currently publishes both).
wheels = []
for package in lock["packages"]:
    # Optional trailing names exclude locally built packages (e.g. vllm).
    if package["name"] in sys.argv[2:]:
        continue
    wheel = package.get("archive") or package["wheels"][0]
    assert wheel["url"].endswith(".whl"), "Only remote wheel inputs are supported"
    # An older uv lists wheels for every platform, and the first may be macOS.
    platform = wheel["url"].removesuffix(".whl").rsplit("-", 1)[-1]
    glibc = platform.startswith(("manylinux", "linux_"))
    assert platform == "any" or (glibc and "x86_64" in platform), (
        f"Not a Linux x86_64 wheel: {wheel['url']}"
    )
    wheels.append(
        {
            "name": package["name"],
            "version": package["version"],
            "url": wheel["url"],
            "sha256": wheel["hashes"]["sha256"],
        }
    )
json.dump(wheels, sys.stdout, indent=2)
print()
