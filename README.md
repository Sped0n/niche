# niche

Self-hosted Nix binary cache powered by [Pigsty Silo](https://github.com/pgsty/silo).

## Usage

```sh
docker compose up --build -d
docker compose exec niche niche healthcheck
```

- Prebuilt image: `ghcr.io/sped0n/niche:latest` or `ghcr.io/sped0n/niche:<commit>`. Replace `image:` and remove `build: .` in [`compose.yml`](compose.yml).
- Reader URL: `http://localhost:9000` or `https://<host>` behind a reverse proxy. `/default` URLs also work.
- Publisher URL: `s3://default?endpoint=localhost:9000&scheme=http`. Use S3 writer credentials and HTTPS for remote uploads.
- Storage: `/data`, or separate mounts for `/data/.niche` (back up) and `/data/silo` (cache). The entrypoint sets ownership on empty storage directories, then drops privileges. It never changes ownership of populated storage.
- Nix clients: add the endpoint to `extra-substituters` and the public signing key to `extra-trusted-public-keys`.
- Publishers: sign store paths before upload. Keep the private signing key on the publisher.

| Command | Result |
| --- | --- |
| `docker compose exec niche niche healthcheck` | Cache readiness |
| `docker compose exec niche niche stats` | Object counts, sizes by object type, and GC budget usage and last pass |
| `docker compose exec niche niche writer create ci-runner` | Access key and secret as JSON. The secret is shown once. |
| `docker compose exec niche niche writer list` | Access key IDs as JSON |
| `docker compose exec niche niche writer revoke ci-runner` | Revokes the key without deleting objects |

Writer keys allow uploads, not deletions. Key rotation: create a new key, verify uploads with it, then revoke the old key.

| Optional variable | Value |
| --- | --- |
| `PUID`, `PGID` | Non-root UID and GID. Default: `10001:10001`. For automatic ownership setup, do not set Compose's `user:`. |
| `NICHE_TRUSTED_PUBLIC_KEY` | One Nix public key (`name:base64`). Require a valid signature on each `.narinfo` upload. Default: unset. |
| `NICHE_CACHE_PRIORITY` | Advertised cache priority. Default: `40`. |
| `NICHE_CACHE_MAX_GIB` | Start GC above this size and target 90% of it. Default: `0`, disabled. |
| `NICHE_ROOT_PASSWORD` | `minio` password |
| `NICHE_ROOT_PASSWORD_FILE` | Path to the `minio` password file |
| `NICHE_WRITER_PASSWORD` | `writer` password |
| `NICHE_WRITER_PASSWORD_FILE` | Path to the `writer` password file |

- Default passwords: generated and stored under `/data/.niche`.
- Password sources: at most one non-empty variable per account.
- Password files: password only, readable by the configured UID.
- Direct password variables: visible in `docker inspect`.

GC requires an unversioned bucket. The size limit is a target, not a quota. Passes run 10 minutes apart. GC protects entries less than one hour old and waits one hour after the last reference is gone before deleting a NAR. A sweep can return HTTP 503 to uploads; downloads stay available. With GC enabled, publish the NAR before its `.narinfo`.

With GC or signature enforcement enabled, upload `.narinfo` with a plain S3 `PutObject`. Signature enforcement applies only to new uploads and can leave unreferenced NARs when metadata is rejected.
