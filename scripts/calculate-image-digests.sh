#!/usr/bin/env bash
# apart from being used in the CI, this script is part of the privatemode-public to help users with reproducing image hashes.
# therefore it also needs to work when executed in the repo 'privatemode-public'.
#
# Usage: calculate-image-digests.sh [--vllm] [host] [dir]
# --vllm also builds the vLLM inference image from vllm/, which needs far more
# resources than the other images. See docs/cookbook/verify-source.md.
set -eo pipefail

build_vllm=false
args=()
for arg in "$@"; do
  if [[ $arg == --vllm ]]; then
    build_vllm=true
  else
    args+=("$arg")
  fi
done

host="${args[0]}"
if [[ -z $host ]]; then
  host=$(hostname)
fi

dir="${args[1]}"
if [[ -z $dir ]]; then
  dir=$(mktemp -d)
fi

record_hash() {
  local image_name=$1 oci_dir=$2
  hash=$(jq -r '.manifests[0].digest' <"${oci_dir}/index.json")
  jq --arg image "${image_name}" --arg hash "${hash}" \
    '. + {($image): $hash}' "hashes-${host}.json" >tmp.json && mv tmp.json "hashes-${host}.json"
}

nix build .#privatemode-container-images.oss-oci-images --out-link "$dir/images"

echo '{}' >"hashes-$host.json"

for image in "${dir}/images/"*; do
  record_hash "$(basename "${image}")" "${image}"
done

if [[ $build_vllm == true ]]; then
  # Build and convert the image the way the published one was built.
  nix build ./vllm#image --cores 8 --max-jobs 1 --out-link "$dir/vllm.tar.zst"
  rm -rf "${dir:?}/vllm"
  GOMAXPROCS=8 nix shell --inputs-from ./vllm nixpkgs#skopeo --command skopeo copy --insecure-policy \
    --dest-compress-format=zstd "docker-archive:$dir/vllm.tar.zst" "oci:$dir/vllm:latest"
  record_hash vllm "$dir/vllm"
fi

echo "inspect image hashes by running: 'cat hashes-${host}.json'"
echo "delete temporary directory by running: 'rm -rf $dir'"
