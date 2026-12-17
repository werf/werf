#!/bin/bash
# Verify that the release builder uses the Go toolchain go.mod asks for: both the
# image pinned in trdl.yaml (release builds) and scripts/werf-builder/Dockerfile
# (the next rebuild of that image).
set -euo pipefail

script_dir="$(cd "$( dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
cd "$script_dir/.."

# Without a toolchain directive the go directive names the toolchain (go mod tidy drops an equal one).
want=$(awk '$1 == "toolchain" {t = $2; sub(/^go/, "", t)} $1 == "go" {g = $2} END {print (t != "" ? t : g)}' go.mod)
dockerfile=$(awk -F'[:@]' '/^FROM golang:/ {print $2}' scripts/werf-builder/Dockerfile | sed 's/-.*//')
image=$(awk '/^docker_image:/ {print $2}' trdl.yaml)

if [[ -z $want ]]; then
  echo "go.mod has no go directive." >&2
  exit 1
fi
if [[ $image != *@sha256:* ]]; then
  echo "trdl.yaml docker_image must be pinned by digest, got '$image'." >&2
  exit 1
fi

pinned=$(docker buildx imagetools inspect "$image" --format '{{range .Image.Config.Env}}{{println .}}{{end}}' | awk -F= '$1 == "GOLANG_VERSION" {print $2}')
if [[ -z $pinned ]]; then
  echo "No GOLANG_VERSION in the config of $image: pin a single-platform image manifest." >&2
  exit 1
fi

status=0
if [[ $dockerfile != "$want" ]]; then
  echo "go.mod asks for go$want, scripts/werf-builder/Dockerfile pins go$dockerfile." >&2
  status=1
fi
if [[ $pinned != "$want" ]]; then
  echo "go.mod asks for go$want, the builder image pinned in trdl.yaml has go$pinned." >&2
  status=1
fi
if [[ $status != 0 ]]; then
  echo "Update scripts/werf-builder/Dockerfile, rebuild the builder image and repin trdl.yaml." >&2
  exit 1
fi

echo "builder image and Dockerfile use go$want, matching go.mod"
