import os
from pathlib import Path

from .cache_fixture import IMAGE, PASSWORD_ENV, WRITER, CacheTestCase, command


KEY_ENV = "NICHE_TRUSTED_PUBLIC_KEY"


class TestSignatures(CacheTestCase):
    def setUp(self) -> None:
        super().setUp()
        secret = command("nix", "key", "generate-secret", "--key-name", "niche-test-1").stdout
        self.signing_key = self.workdir / "signing-key"
        self.signing_key.write_bytes(secret)
        self.public_key = command("nix", "key", "convert-secret-to-public", input_data=secret).stdout.decode().strip()

    def test_rejects_multiple_public_keys(self) -> None:
        result = command(
            "docker", "run", "--rm", "--network", "none", "-e", f"{KEY_ENV}={self.public_key} {self.public_key}",
            IMAGE, check=False,
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn(f"{KEY_ENV} must be one Nix public key".encode(), result.stderr)

    def test_validates_nix_uploads_with_or_without_gc(self) -> None:
        source_store = f"local?root={self.workdir / 'source'}"
        payload = self.workdir / "payload"
        payload.write_bytes(b"test Nix path signatures\n")
        path = command("nix", "store", "add-path", "--store", source_store, str(payload)).stdout.decode().strip()
        command("nix", "store", "sign", "--store", source_store, "--key-file", str(self.signing_key), path)
        narinfo = Path(path).name.split("-", 1)[0] + ".narinfo"
        target = f"/default/{narinfo}"

        for gc_limit in ("0", "1"):
            with self.subTest(gc_limit=gc_limit), self.cache(
                env={**PASSWORD_ENV, "NICHE_CACHE_MAX_GIB": gc_limit, KEY_ENV: self.public_key}
            ) as cache:
                env = {
                    **os.environ,
                    "AWS_ACCESS_KEY_ID": WRITER[0],
                    "AWS_SECRET_ACCESS_KEY": WRITER[1],
                    "AWS_DEFAULT_REGION": "us-east-1",
                    "AWS_EC2_METADATA_DISABLED": "true",
                    "XDG_CACHE_HOME": str(self.workdir / f"xdg-cache-{gc_limit}"),
                }
                command(
                    "nix", "copy", "--from", source_store,
                    "--to", f"s3://default?scheme=http&endpoint={cache.endpoint}", path, env=env,
                )
                signed = self.expect_http(cache, target)
                lines = signed.splitlines(keepends=True)
                unsigned = b"".join(line for line in lines if not line.startswith(b"Sig: "))
                tampered = b"".join(
                    f"NarSize: {int(line.split()[1]) + 1}\n".encode() if line.startswith(b"NarSize: ") else line
                    for line in lines
                )
                for metadata in (unsigned, tampered):
                    self.expect_http(cache, target, method="PUT", body=metadata, credentials=WRITER, status=403)
                self.expect_http(cache, target + "?uploads", method="POST", credentials=WRITER, status=405)
                self.assertEqual(self.expect_http(cache, target), signed)

                restored = self.workdir / f"restored-{gc_limit}"
                command(
                    "nix", "copy", "--from", f"http://{cache.endpoint}", "--to", f"local?root={restored}",
                    "--option", "trusted-public-keys", self.public_key, path, env=env,
                )
                self.assertEqual((restored / path.lstrip("/")).read_bytes(), payload.read_bytes())
