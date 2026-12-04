import os
import time

from .cache_fixture import PASSWORD_ENV, ROOT_PASSWORD, WRITER, CacheTestCase, command


class TestGarbageCollection(CacheTestCase):
    def test_proxy_requires_local_nar_to_exist_before_publishing(self) -> None:
        with self.cache(env={**PASSWORD_ENV, "NICHE_CACHE_MAX_GIB": "1"}) as cache:
            for body, status in (
                (b"URL: nar/missing.nar.xz\n", 409),
                (b"URL: https://example.invalid/payload.nar\n", 400),
            ):
                with self.subTest(status=status):
                    self.expect_http(
                        cache, "/default/path.narinfo", method="PUT", body=body, credentials=WRITER, status=status
                    )
                    self.expect_http(cache, "/default/path.narinfo", status=404)
            # Readiness does not wait for the asynchronous GC report.
            deadline = time.monotonic() + 5
            stats = cache.exec("stats")
            while "Last pass: not available yet" in stats and time.monotonic() < deadline:
                time.sleep(0.1)
                stats = cache.exec("stats")
            self.assertIn("GC: 51 B / 1.0 GiB (0.0% of budget)", stats.splitlines())
            self.assertRegex(stats, r"Last pass: .+ ago; 0 B reclaimed; 0 NARs pending")

    def test_evicts_unreferenced_payload_after_grace_period(self) -> None:
        # Only the Go integration case advances GC's clock. Leave the background worker off.
        with self.cache(env=PASSWORD_ENV) as cache:
            command(
                "nix", "develop", "-c", "go", "test", "-count=1", "-run", "^TestGarbageCollection$", "./cmd/niche",
                env={**os.environ, "NICHE_GC_TEST_ENDPOINT": cache.endpoint, "NICHE_GC_TEST_PASSWORD": ROOT_PASSWORD},
                timeout=180,
            )
