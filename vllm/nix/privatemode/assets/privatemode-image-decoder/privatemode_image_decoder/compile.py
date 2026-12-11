"""Precompiles the guest for any x86_64 Linux CPU with the x86-64-v2 features.

Usage: python -m privatemode_image_decoder.compile IN.wasm OUT.cwasm
"""

import sys
from pathlib import Path

import wasmtime

from ._decoder import AOT_TARGET, engine_config


def main() -> None:
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    engine = wasmtime.Engine(engine_config(AOT_TARGET))
    module = wasmtime.Module.from_file(engine, sys.argv[1])
    Path(sys.argv[2]).write_bytes(module.serialize())


if __name__ == "__main__":
    main()
