#!/usr/bin/env bash
set -euo pipefail

builder_image() {
  awk -v replacement="${1:-}" '
    tolower($1) == "from" && tolower($(NF-1)) == "as" && $NF == "build" {
      if (replacement == "") {
        print $(NF-2)
      } else {
        start = index($0, $(NF-2))
        $0 = substr($0, 1, start - 1) replacement substr($0, start + length($(NF-2)))
      }
    }
    replacement != "" { print }
  ' Dockerfile
}

current_image=$(builder_image)
if [[ ! "$current_image" =~ ^golang:[^[:space:]]+$ ]]; then
  echo 'Dockerfile must have one golang build stage' >&2
  exit 1
fi

nix_version=$(nix develop --command env GOTOOLCHAIN=local GO111MODULE=off go env GOVERSION)
if [[ ! "$nix_version" =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  printf 'Nix must provide a stable Go patch release, got %s\n' "$nix_version" >&2
  exit 1
fi
version=${nix_version#go}
module_version=$(awk '$1 == "go" {print $2}' go.mod)

tag="golang:$version-alpine"
next_image=$current_image
if [[ ! "$current_image" =~ ^"$tag"@sha256:[0-9a-f]{64}$ ]]; then
  if ! digest=$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$tag" |
    jq -er '
      select(any(.manifests[]?; .platform.os == "linux" and .platform.architecture == "amd64")) |
      select(any(.manifests[]?; .platform.os == "linux" and .platform.architecture == "arm64")) |
      .digest | select(type == "string" and test("^sha256:[0-9a-f]{64}$"))
    '); then
    printf 'Could not resolve %s for linux/amd64 and linux/arm64; go.mod and Dockerfile unchanged\n' "$tag" >&2
    exit 1
  fi
  next_image="$tag@$digest"
fi

if [[ "$module_version" == "$version" && "$current_image" == "$next_image" ]]; then
  exit 0
fi

# Prepare both edits before replacing either file.
scratch=$(mktemp -d "$PWD/.go-sync.XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
cp -p go.mod Dockerfile "$scratch/"
nix develop --command env GOTOOLCHAIN=local go mod edit -modfile="$scratch/go.mod" -go="$version"
builder_image "$next_image" > "$scratch/Dockerfile"
mv -- "$scratch/go.mod" go.mod
mv -- "$scratch/Dockerfile" Dockerfile
printf 'Go %s: go.mod and Dockerfile synchronized\n' "$version"
