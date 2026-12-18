#!/bin/bash
# Verify that the release builder uses the Go toolchain go.mod asks for: both the
# image pinned in trdl.yaml (release builds) and scripts/werf-builder/Dockerfile
# (the next rebuild of that image).
set -euo pipefail

script_dir="$(cd "$( dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
cd "$script_dir/.."

# Without a toolchain directive (or with "toolchain default") the go directive names the toolchain
# (go mod tidy drops an equal one).
want=$(awk '{sub(/\/\/.*/, "")} $1 == "toolchain" && $2 != "default" {t = $2; sub(/^go/, "", t)} $1 == "go" {g = $2} END {print (t != "" ? t : g)}' go.mod)
# The Go versions of the base images of all stages ("go<version>"), or the images that are
# neither golang:<version> nor an earlier stage ("?<image>"). Like Docker, skip comment and
# empty lines, join lines ending with a backslash and skip FROM flags such as --platform.
dockerfile=$(awk '
  /^[ \t]*(#|$)/ {next}
  sub(/\\[ \t]*$/, "") {line = line $0 " "; next}
  {$0 = line $0; line = ""}
  toupper($1) == "FROM" {
    for (i = 2; $i ~ /^--/; i++);
    image = $i; sub(/^(docker\.io\/)?(library\/)?/, "", image)
    if (image ~ /^golang:/) {v = substr(image, 8); sub(/[-@].*/, "", v); print "go" v}
    else if (!(tolower(image) in stages)) print "?" image
    if (tolower($(i + 1)) == "as") stages[tolower($(i + 2))] = 1
  }' scripts/werf-builder/Dockerfile | sort -u | paste -sd' ' -)
image=$(awk '/^docker_image:/ {print $2}' trdl.yaml | tr -d "\"'")

if [[ -z $want ]]; then
  echo "go.mod has no go directive." >&2
  exit 1
fi
if [[ -z $dockerfile || $dockerfile == *'?'* ]]; then
  echo "Base images of scripts/werf-builder/Dockerfile must be golang:<version> images or earlier stages, got '$dockerfile'." >&2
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
if [[ $dockerfile != "go$want" ]]; then
  echo "go.mod asks for go$want, scripts/werf-builder/Dockerfile pins $dockerfile." >&2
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
