#!/usr/bin/env bash
# Build the GPU and CPU images from the checked-out commit and push them to GHCR
# under the tags Privatemode pins. The first argument decides the kind of image:
#
#   release  v<vLLM version>-nix-<commit>[-cpu]. Only for a commit on
#            origin/v<version>-patches, the fork's release branch. Production
#            pins only these tags.
#   dev      dev-v<vLLM version>-nix-<commit>[-cpu]. Any commit, for example a
#            PR branch or a patch under test. For testing deployments only.
#
# The commit is shortened to 10 characters. The script refuses uncommitted
# changes, since the tag must name the built source, and builds the images from
# that commit itself. A tag that already holds other content is refused. A push
# of other content by a concurrent run before the re-check is detected. A tag
# that exists with the same content is skipped, so a rerun completes an
# interrupted push. The chart values for the pushed digests go to stdout, all
# progress to stderr.
#
# --only gpu|cpu builds and pushes just that image.
#
# Usage: publish-images.sh [--only gpu|cpu] release|dev
# Credentials: GHCR_TOKEN (pushes as GHCR_USER, default x-access-token).
# REGISTRY_IMAGE overrides the target repository (ghcr.io/edgelesssys/vllm).
set -euo pipefail

usage() {
  echo "usage: $0 [--only gpu|cpu] release|dev" >&2
  exit 2
}
images="gpu cpu"
if [[ ${1:-} == --only ]]; then
  [[ ${2:-} == gpu || ${2:-} == cpu ]] || usage
  images=$2
  shift 2
fi
[[ $# -eq 1 && ( $1 == release || $1 == dev ) ]] || usage
kind=$1
: "${GHCR_TOKEN:?set GHCR_TOKEN to a token that may write the package}"
registry_image=${REGISTRY_IMAGE:-ghcr.io/edgelesssys/vllm}
# A git error here (no checkout, dubious ownership) must stop the script.
top=$(git rev-parse --show-toplevel)
cd "$top"

if ! git diff --quiet HEAD --; then
  echo "the checkout has uncommitted changes: the tag would not name the built source" >&2
  exit 1
fi
rev=$(git rev-parse HEAD)
version=$(nix eval --raw .#vllm.version)
tag="v$version-nix-${rev::10}"
if [[ $kind == release ]]; then
  branch="v$version-patches"
  git fetch --quiet origin "$branch"
  if ! git merge-base --is-ancestor "$rev" FETCH_HEAD; then
    echo "$rev is not on origin/$branch: publish it as a dev image" >&2
    exit 1
  fi
else
  tag="dev-$tag"
fi

skopeo() { nix shell --inputs-from . nixpkgs#skopeo --command skopeo "$@"; }
# The README's publication format: the same thread count gives the same zstd layers.
export GOMAXPROCS=8
work=$(mktemp -d "${TMPDIR:-/tmp}/publish-images.XXXXXX")
trap 'rm -rf "$work"' EXIT

# Log in before the builds, so a bad token fails early. A private auth file
# keeps the token off the command line.
authfile="$work/auth.json"
printf %s "$GHCR_TOKEN" | skopeo login --authfile "$authfile" \
  --username "${GHCR_USER:-x-access-token}" --password-stdin "${registry_image%%/*}" >&2

for image in $images; do
  attr=image
  [[ $image == cpu ]] && attr=cpuImage
  echo "building .#$attr" >&2
  # The README's build settings: a cold CUDA build fits in 64 GiB of RAM with them.
  nix build ".#$attr" --out-link "$work/result-$image" --cores 8 --max-jobs 1 >&2
  skopeo --insecure-policy copy --dest-compress-format=zstd \
    "docker-archive:$work/result-$image" "oci:$work/oci-$image:latest" >&2
  skopeo inspect --raw "oci:$work/oci-$image:latest" >"$work/manifest-$image.json"
  skopeo manifest-digest "$work/manifest-$image.json" >"$work/digest-$image"
done

# Check every tag before pushing any: absent, or already this content.
to_push=""
for image in $images; do
  suffix=""
  [[ $image == cpu ]] && suffix="-cpu"
  ref="$registry_image:$tag$suffix"
  if skopeo inspect --raw --authfile "$authfile" "docker://$ref" >"$work/remote-$image.json" 2>"$work/inspect-$image.err"; then
    remote=$(skopeo manifest-digest "$work/remote-$image.json")
    if [[ $remote != "$(cat "$work/digest-$image")" ]]; then
      echo "$ref exists with other content ($remote): tags are never overwritten" >&2
      exit 1
    fi
    echo "$ref exists with this content, skipping it" >&2
  elif grep -q -i 'manifest unknown' "$work/inspect-$image.err"; then
    to_push="$to_push $image"
  else
    echo "cannot tell whether $ref exists:" >&2
    cat "$work/inspect-$image.err" >&2
    exit 1
  fi
done

for image in $to_push; do
  suffix=""
  [[ $image == cpu ]] && suffix="-cpu"
  ref="$registry_image:$tag$suffix"
  skopeo --insecure-policy copy --preserve-digests --dest-authfile "$authfile" \
    "oci:$work/oci-$image:latest" "docker://$ref" >&2
  # A concurrent run can push the same tag between the check and this push.
  skopeo inspect --raw --authfile "$authfile" "docker://$ref" >"$work/pushed-$image.json"
  if [[ $(skopeo manifest-digest "$work/pushed-$image.json") != "$(cat "$work/digest-$image")" ]]; then
    echo "$ref now holds other content: another run pushed it concurrently" >&2
    exit 1
  fi
done

# Privatemode's charts/continuum-application/values.yaml keys.
echo "workloads:"
if [[ $images == "gpu cpu" ]]; then
  echo "  imageSourceRevision: $rev"
else
  # The chart bumps all three together: one image alone leaves the revision open.
  echo "  # imageSourceRevision: $rev, only if the other image comes from this commit too"
fi
for image in $images; do
  if [[ $image == gpu ]]; then key=image suffix=""; else key=cpuImage suffix="-cpu"; fi
  echo "  $key:"
  echo "    repository: $registry_image"
  echo "    version: $tag$suffix@$(cat "$work/digest-$image")"
done
