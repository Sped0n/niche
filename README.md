# niche

Self-hosted Nix binary cache powered by [Pigsty Silo](https://github.com/pgsty/silo).

## Usage

```sh
docker compose up --build -d
docker compose exec niche niche status
```

- Prebuilt image: `ghcr.io/sped0n/niche:latest` or `ghcr.io/sped0n/niche:sha-<commit>`. Replace `image:` and remove `build: .` in [`compose.yml`](compose.yml).
- Local endpoint: `http://localhost:9000/nix-cache`. Remote endpoint: `https://<host>/nix-cache` behind a reverse proxy.
- Data volume: `/data`. Bind mounts require write access for UID and GID `10001`.
- Nix clients: add the endpoint to `extra-substituters` and the public signing key to `extra-trusted-public-keys`.
- Publishers: sign store paths before upload. Keep the private signing key on the publisher.

| Command | Result |
| --- | --- |
| `docker compose exec niche niche status` | Cache readiness |
| `docker compose exec niche niche stats` | Object count and total object bytes, not disk usage |
| `docker compose exec niche niche writer create ci-runner` | Access key and secret as JSON. The secret is shown once. |
| `docker compose exec niche niche writer list` | Access key IDs as JSON |
| `docker compose exec niche niche writer revoke ci-runner` | Revokes the key without deleting objects |

Writer keys allow uploads, not deletions. Key rotation: create a new key, verify uploads with it, then revoke the old key.

| Optional variable | Value |
| --- | --- |
| `NICHE_CACHE_PRIORITY` | Advertised cache priority. Default: `40`. |
| `NICHE_ROOT_PASSWORD` | `minio` password |
| `NICHE_ROOT_PASSWORD_FILE` | Path to the `minio` password file |
| `NICHE_WRITER_PASSWORD` | `writer` password |
| `NICHE_WRITER_PASSWORD_FILE` | Path to the `writer` password file |

- Default passwords: generated and stored under `/data/.niche`.
- Password sources: at most one non-empty variable per account.
- Password files: password only, readable by UID `10001`.
- Direct password variables: visible in `docker inspect`.
