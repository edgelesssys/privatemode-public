"""Assemble the vLLM wheel without rebuilding its CUDA and Rust artifacts.

Nix builds native artifacts separately from wheel assembly. Upstream setup.py
invokes native build steps; this adapter supplies their outputs through
VLLM_NATIVE_OUTPUTS and disables compilation. Upstream setup.py generates metadata,
entry points and platform tag so installers see the expected package interface.
"""

import os
import runpy
import shutil
from pathlib import Path

import setuptools
from setuptools.command.build_ext import build_ext


class InstalledExtensions(build_ext):
    def run(self):
        # Native files are package data; ext_modules retains the platform tag.
        pass

    def get_outputs(self):
        return []


native_files = []
for output in os.environ["VLLM_NATIVE_OUTPUTS"].split(":"):
    source = Path(output) / "vllm"
    for path in sorted(source.rglob("*")):
        if path.is_file():
            relative = path.relative_to(source)
            destination = Path("vllm") / relative
            destination.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, destination)
            native_files.append(str(relative))

upstream_setup = setuptools.setup


def setup(**kwargs):
    kwargs["cmdclass"] = {"build_ext": InstalledExtensions}
    kwargs["rust_extensions"] = []
    kwargs["package_data"].setdefault("vllm", []).extend(sorted(set(native_files)))
    return upstream_setup(**kwargs)


setuptools.setup = setup
runpy.run_path("setup.py", run_name="__main__")
