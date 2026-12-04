import io
import json
import tarfile

from .cache_fixture import (
    IMAGE,
    PASSWORD_ENV,
    ROOT_PASSWORD,
    WRITER,
    WRITER_PASSWORD,
    Cache,
    CacheTestCase,
    command,
)


PAYLOAD = b"test payload\n"


def create_writer(cache: Cache, name: str) -> tuple[str, str]:
    key = json.loads(cache.exec("writer", "create", name))
    return key["accessKey"], key["secretKey"]


class TestSmoke(CacheTestCase):
    def test_healthcheck_is_quiet_and_requires_readiness(self) -> None:
        result = command("docker", "run", "--rm", "--network", "none", IMAGE, "healthcheck", "--quiet", check=False)
        self.assertEqual((result.returncode, result.stdout, result.stderr), (1, b"", b""))
        with self.cache(docker_health=True) as cache:
            result = cache.cli("healthcheck", "--quiet")
            self.assertEqual((result.stdout, result.stderr), (b"", b""))
            self.assertIn(b"Priority: 40", self.expect_http(cache, "/nix-cache-info"))
            self.expect_http(cache, "/nix-cache-info", method="HEAD")

    def test_restores_writer_keys_from_state_with_an_empty_cache(self) -> None:
        uid, gid = 12345, 23456
        env = {"PUID": str(uid), "PGID": str(gid)}
        volume = command("docker", "volume", "create").stdout.decode().strip()
        self.addCleanup(command, "docker", "volume", "rm", volume)
        state = f"type=volume,src={volume},target=/data/.niche"
        mounts = (state, "type=volume,target=/data/silo")
        with self.cache(mounts=mounts, env=env) as cache:
            self.assertIn("Usage: 51 B across 1 object", cache.exec("stats").splitlines())
            self.assertEqual(json.loads(cache.exec("writer", "list")), [])
            fresh = create_writer(cache, "fresh-writer")
            retired = create_writer(cache, "retired-writer")
            for writer in (fresh, retired):
                self.expect_http(cache, "/default/before-move", method="PUT", body=PAYLOAD, credentials=writer)
            cache.exec("writer", "revoke", "retired-writer")
            archive = command("docker", "cp", f"{cache.container}:/data/.niche/iam.zip", "-").stdout
            with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
                entry = tar.getmember("iam.zip")
                self.assertEqual((entry.uid, entry.gid), (uid, gid))
            command("docker", "stop", cache.container)
            self.assertEqual(cache.state()["ExitCode"], 0)

        result = command(
            "docker", "run", "--rm", "--network", "none", "--mount", state,
            "-e", f"PUID={uid + 1}", "-e", f"PGID={gid}", IMAGE, check=False,
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn(b"/data/.niche: not empty", result.stderr)

        with self.cache(mounts=mounts, env=env) as cache:
            self.assertIn("Usage: 51 B across 1 object", cache.exec("stats").splitlines())
            self.assertEqual(json.loads(cache.exec("writer", "list")), ["fresh-writer"])
            self.expect_http(cache, "/default/before-move", status=404)
            self.expect_http(cache, "/default/retired", method="PUT", body=PAYLOAD, credentials=retired, status=403)
            self.expect_http(cache, "/default/after-move", method="PUT", body=PAYLOAD, credentials=fresh)
            self.assertEqual(self.expect_http(cache, "/default/after-move"), PAYLOAD)

    def test_writer_permissions_and_password_files_across_restarts(self) -> None:
        passwords = {"root": ROOT_PASSWORD, "writer": WRITER_PASSWORD}
        files = {name: self.workdir / name for name in passwords}
        for name, password in passwords.items():
            files[name].write_text(password + "\n")
            files[name].chmod(0o444)
        mounts = ("type=volume,target=/data",) + tuple(
            f"type=bind,src={file},dst=/run/secrets/{name},readonly" for name, file in files.items()
        )
        env = {f"NICHE_{name.upper()}_PASSWORD_FILE": f"/run/secrets/{name}" for name in files}
        with self.cache(mounts=mounts, env=env) as cache:
            self.expect_http(cache, "/default/smoke", method="PUT", body=PAYLOAD, credentials=WRITER)
            self.assertEqual(self.expect_http(cache, "/default/smoke"), PAYLOAD)
            self.expect_http(cache, "/default?list-type=2", status=403)
            writer = create_writer(cache, "ci-writer")
            self.assertEqual(writer[0], "ci-writer")
            self.assertTrue(writer[1])
            self.assertEqual(json.loads(cache.exec("writer", "list")), ["ci-writer"])
            self.assertNotEqual(cache.cli("writer", "create", "ci-writer", check=False).returncode, 0)
            self.expect_http(cache, "/default/ci-smoke", method="PUT", body=PAYLOAD, credentials=writer)
            self.assertEqual(self.expect_http(cache, "/default/ci-smoke", credentials=writer), PAYLOAD)
            self.expect_http(cache, "/default/ci-smoke", method="DELETE", credentials=writer, status=403)

            command("docker", "restart", cache.container)
            cache.wait_ready()
            self.assertIn("Usage: 77 B across 3 objects", cache.exec("stats").splitlines())
            self.expect_http(cache, "/default/ci-smoke", method="PUT", body=PAYLOAD, credentials=writer)
            cache.exec("writer", "revoke", "ci-writer")
            self.assertEqual(json.loads(cache.exec("writer", "list")), [])
            self.expect_http(cache, "/default/ci-smoke", method="PUT", body=PAYLOAD, credentials=writer, status=403)
            self.assertEqual(self.expect_http(cache, "/default/ci-smoke"), PAYLOAD)
            self.assertNotEqual(cache.cli("writer", "revoke", "writer", check=False).returncode, 0)
            self.expect_http(cache, "/default/smoke", method="PUT", body=PAYLOAD, credentials=WRITER)
            self.assertNotIn(writer[1].encode(), cache.logs())

            command("docker", "stop", cache.container)
            writer_file = files["writer"]
            writer_file.chmod(0o600)
            writer_file.write_text("incorrect writer password\n")
            writer_file.chmod(0o444)
            command("docker", "start", cache.container)
            result = command("docker", "wait", cache.container, timeout=30)
            self.assertEqual(result.stdout.strip(), b"1")
            writer_file.chmod(0o600)
            writer_file.write_text(WRITER_PASSWORD + "\n")
            writer_file.chmod(0o444)
            command("docker", "start", cache.container)
            cache.wait_ready()
            self.expect_http(cache, "/default/smoke", method="PUT", body=PAYLOAD, credentials=WRITER)

    def test_rejects_conflicting_password_sources(self) -> None:
        for role in ("ROOT", "WRITER"):
            with self.subTest(role=role):
                name = f"NICHE_{role}_PASSWORD"
                result = command(
                    "docker", "run", "--rm", "--network", "none",
                    "-e", f"{name}=conflicting-test-password", "-e", f"{name}_FILE=/run/secrets/unused",
                    IMAGE, check=False,
                )
                self.assertEqual(result.returncode, 1)
                self.assertIn(f"{name} and {name}_FILE".encode(), result.stderr)
                self.assertNotIn(b"conflicting-test-password", result.stderr)

    def test_stats_reports_usage_by_object_type(self) -> None:
        with self.cache(env=PASSWORD_ENV) as cache:
            self.expect_http(cache, "/default/nar/stats.nar.xz", method="PUT", body=b"x" * 2048, credentials=WRITER)
            self.expect_http(
                cache, "/default/stats.narinfo", method="PUT", body=b"URL: nar/stats.nar.xz\n", credentials=WRITER
            )
            lines = [line.strip() for line in cache.exec("stats").splitlines()]
            for line in (
                "Cache: default",
                "Usage: 2.1 KiB across 3 objects",
                "NARs: 1 object, 2.0 KiB",
                ".narinfo: 1 object, 22 B",
                "Other: 1 object, 51 B",
                "GC: disabled",
            ):
                self.assertIn(line, lines)

    def test_accepts_passwords_from_environment(self) -> None:
        with self.cache(env=PASSWORD_ENV) as cache:
            self.expect_http(cache, "/default/smoke", method="PUT", body=PAYLOAD, credentials=WRITER)
            self.assertIn("Usage: 64 B across 2 objects", cache.exec("stats").splitlines())
            create_writer(cache, "env-writer")
            self.assertEqual(json.loads(cache.exec("writer", "list")), ["env-writer"])
