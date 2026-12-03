import hashlib
import hmac
import http.client
import json
import os
import subprocess
import sys
import time
import unittest
from collections.abc import Iterator, Mapping
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import parse_qsl, quote


IMAGE = os.environ.get("NICHE_TEST_IMAGE", "niche:local")
ROOT_PASSWORD = "root /:@#%+! test"
WRITER_PASSWORD = "writer /:@#%+! test"
WRITER = ("writer", WRITER_PASSWORD)
PASSWORD_ENV = {
    "NICHE_ROOT_PASSWORD": ROOT_PASSWORD,
    "NICHE_WRITER_PASSWORD": WRITER_PASSWORD,
}


def command(
    *args: str,
    check: bool = True,
    env: Mapping[str, str] | None = None,
    input_data: bytes | None = None,
    timeout: float = 45,
) -> subprocess.CompletedProcess[bytes]:
    result = subprocess.run(
        args, input=input_data, env=env, capture_output=True, timeout=timeout, check=False
    )
    if check and result.returncode != 0:
        output = (result.stdout + result.stderr).decode(errors="replace")
        raise RuntimeError(f"{args[0]} {args[1]} exited {result.returncode}\n{output}")
    return result


def _s3_headers(
    method: str, target: str, endpoint: str, body: bytes, credentials: tuple[str, str]
) -> dict[str, str]:
    """Sign the suite's already-escaped S3 paths with SigV4."""
    access_key, secret_key = credentials
    stamp = datetime.now(UTC).strftime("%Y%m%dT%H%M%SZ")
    scope = f"{stamp[:8]}/us-east-1/s3/aws4_request"
    digest = hashlib.sha256(body).hexdigest()
    headers = {"host": endpoint, "x-amz-content-sha256": digest, "x-amz-date": stamp}
    signed = ";".join(headers)
    canonical_headers = "".join(f"{name}:{value}\n" for name, value in headers.items())
    path, _, query = target.partition("?")
    pairs = sorted((quote(k, safe=""), quote(v, safe="")) for k, v in parse_qsl(query, keep_blank_values=True))
    canonical_query = "&".join(f"{key}={value}" for key, value in pairs)
    canonical = "\n".join((method, path, canonical_query, canonical_headers, signed, digest))
    canonical_digest = hashlib.sha256(canonical.encode()).hexdigest()
    to_sign = f"AWS4-HMAC-SHA256\n{stamp}\n{scope}\n{canonical_digest}"
    key = f"AWS4{secret_key}".encode()
    for component in scope.split("/"):
        key = hmac.digest(key, component.encode(), "sha256")
    signature = hmac.digest(key, to_sign.encode(), "sha256").hex()
    headers["authorization"] = (
        f"AWS4-HMAC-SHA256 Credential={access_key}/{scope}, SignedHeaders={signed}, Signature={signature}"
    )
    return headers


@dataclass(frozen=True)
class Response:
    status: int
    body: bytes


@dataclass(frozen=True)
class Cache:
    container: str

    def exec(self, *args: str, check: bool = True) -> str:
        return self.cli(*args, check=check).stdout.decode().strip()

    def cli(self, *args: str, check: bool = True) -> subprocess.CompletedProcess[bytes]:
        return command("docker", "exec", self.container, "niche", *args, check=check)

    def state(self) -> dict:
        return json.loads(command("docker", "inspect", self.container).stdout)[0]["State"]

    def logs(self) -> bytes:
        result = command("docker", "logs", self.container, check=False)
        return result.stdout + result.stderr

    @property
    def endpoint(self) -> str:
        endpoint = command("docker", "port", self.container, "9000/tcp").stdout.decode().strip()
        host, _, port = endpoint.partition(":")
        if host != "127.0.0.1" or not port.isdecimal():
            raise RuntimeError(f"test cache must bind to loopback: {endpoint!r}")
        return endpoint

    def request(
        self,
        method: str,
        target: str,
        *,
        body: bytes | None = None,
        credentials: tuple[str, str] | None = None,
    ) -> Response:
        endpoint = self.endpoint
        headers = _s3_headers(method, target, endpoint, body or b"", credentials) if credentials else {}
        connection = http.client.HTTPConnection(endpoint, timeout=4)
        try:
            connection.request(method, target, body=body, headers=headers)
            response = connection.getresponse()
            return Response(response.status, response.read())
        finally:
            connection.close()

    def wait_ready(self, *, docker_health: bool = False) -> None:
        deadline = time.monotonic() + 35
        while time.monotonic() < deadline:
            state = self.state()
            if not state["Running"]:
                raise RuntimeError("test container exited before becoming ready")
            if docker_health:
                if state["Health"]["Status"] == "healthy":
                    return
            else:
                try:
                    if self.request("GET", "/default/nix-cache-info").status == 200:
                        return
                except (OSError, http.client.HTTPException):
                    pass  # Silo or the frontend has not started listening yet.
            time.sleep(0.2)
        raise TimeoutError("test container did not become ready")


class CacheTestCase(unittest.TestCase):
    def setUp(self) -> None:
        base = Path(os.environ.get("RUNNER_TEMP") or Path.home() / ".cache/niche-build")
        base.mkdir(parents=True, exist_ok=True)
        self.workdir = Path(self.enterContext(TemporaryDirectory(prefix="niche-test-", dir=base)))

    @contextmanager
    def cache(
        self,
        *,
        mounts: tuple[str, ...] = ("type=volume,target=/data",),
        env: Mapping[str, str] | None = None,
        docker_health: bool = False,
    ) -> Iterator[Cache]:
        options = []
        for mount in mounts:
            options.extend(("--mount", mount))
        for name, value in (env or {}).items():
            options.extend(("-e", f"{name}={value}"))
        container = command("docker", "run", "-d", "-p", "127.0.0.1::9000", *options, IMAGE)
        cache = Cache(container.stdout.decode().strip())
        try:
            cache.wait_ready(docker_health=docker_health)
            yield cache
        except Exception:
            print(cache.logs().decode(errors="replace"), file=sys.stderr)
            raise
        finally:
            command("docker", "rm", "-fv", cache.container)

    def expect_http(
        self,
        cache: Cache,
        target: str,
        *,
        status: int = 200,
        method: str = "GET",
        body: bytes | None = None,
        credentials: tuple[str, str] | None = None,
    ) -> bytes:
        response = cache.request(method, target, body=body, credentials=credentials)
        self.assertEqual(response.status, status, f"{method} {target}: {response.body[:1024]!r}")
        return response.body
