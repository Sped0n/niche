#!/usr/bin/env bash
set -euo pipefail

image=${NICHE_TEST_IMAGE:-niche:local}
workdir=${RUNNER_TEMP:-$HOME/.cache/niche-build}
mkdir -p "$workdir"
secrets=$(mktemp -d "$workdir/smoke.XXXXXX")
root_password='root /:@#%+! test'
writer_password='writer /:@#%+! test'
container=
state_volume=
cleanup() {
  local result=$?
  if [[ -n "$container" ]]; then
    if ((result != 0)); then docker logs "$container" >&2 || true; fi
    docker rm -fv "$container" >/dev/null || true
  fi
  if [[ -n "$state_volume" ]]; then docker volume rm "$state_volume" >/dev/null || true; fi
  rm -rf -- "$secrets"
}
trap cleanup EXIT

wait_ready() {
  for ((attempt = 0; attempt < 60; attempt++)); do
    if [[ $(docker inspect --format '{{.State.Health.Status}}' "$container") == healthy ]]; then
      return 0
    fi
    [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]] || return 1
    sleep 0.5
  done
  return 1
}

status_code=0
status_output=$(docker run --rm --network none "$image" healthcheck --quiet 2>&1) || status_code=$?
[[ "$status_code" == 1 && -z "$status_output" ]]

# A fresh volume must start under custom IDs without being prepared on the host.
puid=12345 pgid=23456
state_volume=$(docker volume create "niche-${secrets##*/}")
state_mount=(--mount "type=volume,src=$state_volume,target=/data/.niche")
start_with_state() {
  container=$(docker run -d --publish 127.0.0.1::9000 -e "PUID=$puid" -e "PGID=$pgid" \
    "${state_mount[@]}" --mount type=volume,target=/data/silo "$image")
  wait_ready
  url="http://$(docker port "$container" 9000/tcp)/default"
}

start_with_state
status_output=$(docker exec "$container" niche healthcheck --quiet 2>&1)
[[ -z "$status_output" ]]
[[ $(docker exec "$container" niche stats) == 'default: 1 objects, 51 bytes' ]]
[[ $(docker exec "$container" niche writer list) == '[]' ]]
created=$(docker exec "$container" niche writer create fresh-writer)
retired=$(docker exec "$container" niche writer create retired-writer)
fresh_auth=(--aws-sigv4 'aws:amz:us-east-1:s3' --user "fresh-writer:$(jq -er '.secretKey' <<< "$created")")
retired_auth=(--aws-sigv4 'aws:amz:us-east-1:s3' --user "retired-writer:$(jq -er '.secretKey' <<< "$retired")")
printf '%s\n' 'test payload' > "$secrets/payload"
curl -fsS "${fresh_auth[@]}" --upload-file "$secrets/payload" "$url/before-move"
curl -fsS "${retired_auth[@]}" --upload-file "$secrets/payload" "$url/before-move"
docker exec "$container" niche writer revoke retired-writer
archive_owner=$(docker cp "$container:/data/.niche/iam.zip" - | tar --numeric-owner -tvf - | awk '{print $2}')
[[ "$archive_owner" == "$puid/$pgid" ]]
docker stop "$container" >/dev/null
[[ $(docker inspect --format '{{.State.ExitCode}}' "$container") == 0 ]]
docker rm -v "$container" >/dev/null
container=

status_code=0
status_output=$(docker run --rm --network none -e "PUID=$((puid + 1))" -e "PGID=$pgid" \
  "${state_mount[@]}" "$image" 2>&1) || status_code=$?
[[ "$status_code" == 1 && "$status_output" == *'/data/.niche: not empty'* ]]

# Reuse only the backed-up state. Neither cache objects nor revoked keys should return.
start_with_state
[[ $(docker exec "$container" niche stats) == 'default: 1 objects, 51 bytes' ]]
[[ $(docker exec "$container" niche writer list) == '["fresh-writer"]' ]]
[[ $(curl -sS -o /dev/null -w '%{http_code}' "$url/before-move") == 404 ]]
[[ $(curl -sS -o /dev/null -w '%{http_code}' "${retired_auth[@]}" --upload-file "$secrets/payload" "$url/retired") == 403 ]]
curl -fsS "${fresh_auth[@]}" --upload-file "$secrets/payload" "$url/after-move"
[[ $(curl -fsS "$url/after-move") == 'test payload' ]]
docker rm -fv "$container" >/dev/null
container=

printf '%s
' "$root_password" > "$secrets/root"
printf '%s
' "$writer_password" > "$secrets/writer"
# The files are inside a private host directory and individually mounted read-only.
chmod 0444 "$secrets/root" "$secrets/writer"
container=$(docker run -d --publish 127.0.0.1::9000 --mount type=volume,target=/data   --mount "type=bind,src=$secrets/root,dst=/run/secrets/root,readonly"   --mount "type=bind,src=$secrets/writer,dst=/run/secrets/writer,readonly"   -e NICHE_ROOT_PASSWORD_FILE=/run/secrets/root   -e NICHE_WRITER_PASSWORD_FILE=/run/secrets/writer "$image")
wait_ready
url="http://$(docker port "$container" 9000/tcp)/default"
writer_auth=(--aws-sigv4 'aws:amz:us-east-1:s3' --user "writer:$writer_password")
[[ $(curl -fsS "${url%/default}/nix-cache-info") == *'Priority: 40' ]]
curl -fsSI "${url%/default}/nix-cache-info" >/dev/null
curl -fsS "${writer_auth[@]}" --upload-file "$secrets/payload" "$url/smoke"
[[ $(curl -fsS "$url/smoke") == 'test payload' ]]
[[ $(curl -sS -o /dev/null -w '%{http_code}' "$url?list-type=2") == 403 ]]

created=$(docker exec "$container" niche writer create ci-writer)
access_key=$(jq -er '.accessKey' <<< "$created")
secret_key=$(jq -er '.secretKey' <<< "$created")
[[ "$access_key" == ci-writer && -n "$secret_key" ]]
ci_auth=(--aws-sigv4 'aws:amz:us-east-1:s3' --user "$access_key:$secret_key")
[[ $(docker exec "$container" niche writer list) == '["ci-writer"]' ]]
if docker exec "$container" niche writer create ci-writer >/dev/null 2>&1; then
  echo 'duplicate writer creation unexpectedly succeeded' >&2
  exit 1
fi
curl -fsS "${ci_auth[@]}" --upload-file "$secrets/payload" "$url/ci-smoke"
[[ $(curl -fsS "${ci_auth[@]}" "$url/ci-smoke") == 'test payload' ]]
[[ $(curl -sS -o /dev/null -w '%{http_code}' "${ci_auth[@]}" -X DELETE "$url/ci-smoke") == 403 ]]

docker restart "$container" >/dev/null
wait_ready
url="http://$(docker port "$container" 9000/tcp)/default"
[[ $(docker exec "$container" niche stats) == 'default: 3 objects, 77 bytes' ]]
curl -fsS "${ci_auth[@]}" --upload-file "$secrets/payload" "$url/ci-smoke"
docker exec "$container" niche writer revoke ci-writer
[[ $(docker exec "$container" niche writer list) == '[]' ]]
[[ $(curl -sS -o /dev/null -w '%{http_code}' "${ci_auth[@]}" --upload-file "$secrets/payload" "$url/ci-smoke") == 403 ]]
[[ $(curl -fsS "$url/ci-smoke") == 'test payload' ]]
if docker exec "$container" niche writer revoke writer >/dev/null 2>&1; then
  echo 'revoking the parent writer unexpectedly succeeded' >&2
  exit 1
fi
curl -fsS "${writer_auth[@]}" --upload-file "$secrets/payload" "$url/smoke"
[[ $(docker logs "$container" 2>&1) != *"$secret_key"* ]]

docker stop "$container" >/dev/null
chmod 0600 "$secrets/writer"
printf '%s\n' 'incorrect writer password' > "$secrets/writer"
chmod 0444 "$secrets/writer"
docker start "$container" >/dev/null
[[ $(timeout 30s docker wait "$container") == 1 ]]
chmod 0600 "$secrets/writer"
printf '%s\n' "$writer_password" > "$secrets/writer"
chmod 0444 "$secrets/writer"
docker start "$container" >/dev/null
wait_ready
url="http://$(docker port "$container" 9000/tcp)/default"
curl -fsS "${writer_auth[@]}" --upload-file "$secrets/payload" "$url/smoke"
docker rm -fv "$container" >/dev/null
container=

for role in ROOT WRITER; do
  password_env="NICHE_${role}_PASSWORD"
  file_env="${password_env}_FILE"
  status_code=0
  status_output=$(docker run --rm --network none \
    -e "$password_env=conflicting-test-password" \
    -e "$file_env=/run/secrets/unused" "$image" 2>&1) || status_code=$?
  [[ "$status_code" == 1 && "$status_output" == *"$password_env and $file_env"* ]]
  [[ "$status_output" != *'conflicting-test-password'* ]]
done

container=$(docker run -d --publish 127.0.0.1::9000 --mount type=volume,target=/data \
  -e "NICHE_ROOT_PASSWORD=$root_password" -e "NICHE_WRITER_PASSWORD=$writer_password" "$image")
wait_ready
url="http://$(docker port "$container" 9000/tcp)/default"
curl -fsS "${writer_auth[@]}" --upload-file "$secrets/payload" "$url/smoke"
[[ $(docker exec "$container" niche stats) == 'default: 2 objects, 64 bytes' ]]
docker exec "$container" niche writer create env-writer >/dev/null
[[ $(docker exec "$container" niche writer list) == '["env-writer"]' ]]
