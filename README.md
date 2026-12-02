# niche

Run a Nix binary cache in one Docker container. `niche` starts [Pigsty Silo](https://github.com/pgsty/silo) and creates the `nix-cache` bucket. Anyone can fetch objects. Listing and uploads require credentials. `niche` does not prune the cache.

## Usage

From this checkout, run:

```sh
docker compose up --build -d
docker compose exec niche niche status
```

`status` prints `ready` after `niche` sets up the bucket and Silo passes its health check. To use the published image instead, remove `build: .` from [`compose.yml`](compose.yml), set `image: ghcr.io/sped0n/niche:latest`, and run `docker compose up -d`. Use `sha-<commit>` instead of `latest` to select a specific build.

The Compose example binds port `9000` to localhost. For remote access, put the cache behind an HTTPS reverse proxy. Keep `/data` on a persistent volume. If you use a bind mount, give UID and GID `10001` write access to the directory before startup.

Add `http://localhost:9000/nix-cache` to `extra-substituters` for local use. For remote clients, use the HTTPS URL with the same `/nix-cache` path. Add the cache's public signing key to `extra-trusted-public-keys`. Sign store paths before uploading them and keep the private signing key on the publisher, not in `niche`.

Create, list, or revoke writer keys:

```sh
docker compose exec niche niche writer create ci-runner
docker compose exec niche niche writer list
docker compose exec niche niche writer revoke ci-runner
```

`create` uses the name as the S3 access key and prints the access key and generated secret as JSON. Save the secret when you create the key. `list` returns access key IDs without secrets. Writer keys can upload objects but cannot delete them. Revoking a key blocks future uploads with that key and leaves existing objects in place.

To rotate a key, create a new one, update the publisher, and verify that uploads work before revoking the old key.

Run `docker compose exec niche niche stats` to count objects and sum their sizes. The command scans the bucket and reports object bytes, not disk usage.

No environment variables are required. By default, `niche` generates passwords for `minio` and `writer` and stores them under `/data/.niche`.

- `NICHE_CACHE_PRIORITY`: advertised cache priority. Default: `40`.
- `NICHE_ROOT_PASSWORD`: `minio` password.
- `NICHE_ROOT_PASSWORD_FILE`: path to the `minio` password file.
- `NICHE_WRITER_PASSWORD`: `writer` password.
- `NICHE_WRITER_PASSWORD_FILE`: path to the `writer` password file.

A password and its corresponding `_FILE` variable cannot both be non-empty. Password files contain only the password and must be readable by UID `10001`. Passwords set directly in the environment are visible in `docker inspect`.
