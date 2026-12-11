#!/usr/bin/env bash
# Re-resolves Cargo.lock against the replaced zune-jpeg the Nix build uses,
# with the cargo of the flake's nixpkgs pin. Needs network unless arguments
# say otherwise. Arguments go to `cargo update`, e.g. `-p image`; without
# arguments the lock is only brought in line with Cargo.toml.
set -euo pipefail
cd "$(dirname "$0")"
repo=$(git rev-parse --show-toplevel)
build() {
  nix build --impure --no-link --print-out-paths --expr "
    let
      lock = (builtins.fromJSON (builtins.readFile $repo/flake.lock)).nodes.nixpkgs.locked;
      pkgs = import (builtins.fetchTarball {
        url = \"https://github.com/\${lock.owner}/\${lock.repo}/archive/\${lock.rev}.tar.gz\";
        sha256 = lock.narHash;
      }) { };
    in $1"
}
replaced=$(build "(import $repo/nix/privatemode/image-decoder.nix { inherit pkgs; }).zuneJpegReplaced")
cargo=$(build "pkgs.cargo")
mkdir -p replaced
ln -sfn "$replaced" replaced/zune-jpeg
if [ $# -gt 0 ]; then
  "$cargo/bin/cargo" update "$@"
else
  "$cargo/bin/cargo" metadata --format-version 1 > /dev/null
fi
# The same check as the guest build's (image-decoder.nix): one gif and one
# zune-jpeg, the one image uses; zune-jpeg the replaced crate, without a source.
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
