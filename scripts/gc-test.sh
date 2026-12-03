#!/usr/bin/env bash
set -euo pipefail

image=${NICHE_TEST_IMAGE:-niche:local}
workdir=${RUNNER_TEMP:-$HOME/.cache/niche-build}
mkdir -p "$workdir"
fixture=$(mktemp -d "$workdir/gc-test.XXXXXX")
root_password=fixture-root-password
container=
cleanup() {
  local result=$?
  if [[ -n "$container" ]]; then
    if ((result != 0)); then docker logs "$container" >&2 || true; fi
    docker rm -fv "$container" >/dev/null || true
  fi
  rm -rf -- "$fixture"
}
trap cleanup EXIT

wait_for() {
  local deadline=$((SECONDS + 35))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      printf 'Timed out waiting for %s\n' "$*" >&2
      return 1
    fi
    sleep 0.2
  done
}

start_cache() {
  container=$(docker run -d --publish 127.0.0.1::9000 --mount type=volume,target=/data \
    -e NICHE_ROOT_PASSWORD="$root_password" -e NICHE_WRITER_PASSWORD="$AWS_SECRET_ACCESS_KEY" \
    -e NICHE_CACHE_MAX_GIB="$1" "$image")
  endpoint=$(docker port "$container" 9000/tcp)
  url="http://$endpoint/default"
  wait_for status_is 200 "$url/nix-cache-info"
}

status_is() {
  local expected=$1
  shift
  [[ $(curl -s --max-time 4 -o /dev/null -w '%{http_code}' "$@") == "$expected" ]]
}

export AWS_ACCESS_KEY_ID=writer AWS_SECRET_ACCESS_KEY=fixture-writer-password
export AWS_DEFAULT_REGION=us-east-1 AWS_EC2_METADATA_DISABLED=true
writer_auth=(--aws-sigv4 'aws:amz:us-east-1:s3' --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY")

start_cache 1
source_store="local?root=$fixture/source"
target_store="local?root=$fixture/restored"
printf 'Nix upload through the GC proxy: %s\n' "$fixture" > "$fixture/payload"
store_path=$(nix store add-path --store "$source_store" "$fixture/payload")
nix key generate-secret --key-name niche-test-1 > "$fixture/signing-key"
nix store sign --store "$source_store" --key-file "$fixture/signing-key" "$store_path"
nix copy --from "$source_store" --to "s3://default?scheme=http&endpoint=$endpoint" "$store_path"
nix copy --from "http://$endpoint" --to "$target_store" \
  --option trusted-public-keys "$(nix key convert-secret-to-public < "$fixture/signing-key")" "$store_path"
cmp "$fixture/payload" "$fixture/restored$store_path"

printf 'URL: nar/missing.nar.xz\n' > "$fixture/missing-info"
status_is 409 "${writer_auth[@]}" --upload-file "$fixture/missing-info" "$url/missing.narinfo"
status_is 404 "$url/missing.narinfo"
printf 'URL: https://example.invalid/payload.nar\n' > "$fixture/invalid-info"
status_is 400 "${writer_auth[@]}" --upload-file "$fixture/invalid-info" "$url/invalid.narinfo"
status_is 404 "$url/invalid.narinfo"
docker exec "$container" niche stats | grep '^GC ' >/dev/null
docker rm -fv "$container" >/dev/null
container=

# Run manual test passes against a fresh bucket without a competing background worker.
start_cache 0
NICHE_GC_TEST_ENDPOINT="$endpoint" NICHE_GC_TEST_PASSWORD="$root_password" \
  nix develop -c go test -count=1 -run '^TestGarbageCollection$' ./cmd/niche
