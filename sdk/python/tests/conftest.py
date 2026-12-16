"""The conformance test server: sdk/conformance/testserver, from
$TUPL_TESTSERVER as make sets it, or else built here with go, so the tests
never skip."""

from __future__ import annotations

import asyncio
import json
import os
import pathlib
import subprocess
import threading
from collections.abc import Callable, Iterator
from dataclasses import dataclass
from typing import Any

import pytest

import tupl

ROOT = pathlib.Path(__file__).resolve().parents[3]
CONFORMANCE = ROOT / "sdk" / "conformance"


@pytest.fixture(scope="session")
def helper(tmp_path_factory: pytest.TempPathFactory) -> str:
    if os.environ.get("TUPL_TESTSERVER"):
        return os.environ["TUPL_TESTSERVER"]
    out = tmp_path_factory.mktemp("bin")
    for name, pkg in (("tupl", "./cmd/tupl"), ("tupl-testserver", "./sdk/conformance/testserver")):
        subprocess.run(["go", "build", "-o", str(out / name), pkg], cwd=ROOT, check=True)
    return str(out / "tupl-testserver")


@dataclass
class Server:
    url: str
    keys: dict[str, str]
    # The admin listener, which serves /metrics.
    admin: str = ""


@pytest.fixture
def start(helper: str) -> Iterator[Callable[..., Server]]:
    """Starts the helper with these tupl serve flags; stops it at the end of
    the test, and fails the test if it doesn't stop cleanly."""
    procs: list[tuple[subprocess.Popen[str], list[str]]] = []

    def run(flags: dict[str, int] | None = None) -> Server:
        args = [helper, "--"] + [f"--{k}={v}" for k, v in sorted((flags or {}).items())]
        p = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        stderr: list[str] = []
        threading.Thread(target=lambda: stderr.extend(p.stderr or []), daemon=True).start()
        procs.append((p, stderr))
        assert p.stdout is not None
        line = p.stdout.readline()
        if not line:
            p.wait(10)
            raise RuntimeError(f"the test server exited before printing its address: {''.join(stderr)}")
        s = json.loads(line)
        return Server(s["url"], {**s["keys"], "none": ""}, s["admin"])

    yield run
    for p, stderr in procs:
        assert p.stdin is not None
        p.stdin.close()
        try:
            code = p.wait(10)
        except subprocess.TimeoutExpired:
            p.kill()
            raise AssertionError("the test server didn't stop when its stdin closed") from None
        assert code == 0, f"the test server exited with {code}: {''.join(stderr)}"


class Blocking:
    """An AsyncClient with blocking methods, run on a loop in another thread,
    so the same test checks both clients."""

    def __init__(self, ac: tupl.AsyncClient, loop: asyncio.AbstractEventLoop) -> None:
        self._ac, self._loop = ac, loop

    def _run(self, coro: Any) -> Any:
        return asyncio.run_coroutine_threadsafe(coro, self._loop).result()

    def using(self, c: Any) -> Blocking:
        return Blocking(self._ac.using(c), self._loop)

    def __repr__(self) -> str:
        return repr(self._ac)

    def __getattr__(self, name: str) -> Any:
        f = getattr(self._ac, name)
        if name in ("read", "lookup", "lookup_subjects"):

            async def collect(*a: Any, **k: Any) -> list[Any]:
                return [x async for x in f(*a, **k)]

            return lambda *a, **k: self._run(collect(*a, **k))
        return lambda *a, **k: self._run(f(*a, **k))


@pytest.fixture(params=["sync", "async"])
def make(request: pytest.FixtureRequest) -> Iterator[Callable[..., Any]]:
    """Makes clients of one kind, sync or async (blocking, through a loop in
    another thread), and closes them at the end of the test."""
    if request.param == "sync":
        clients: list[tupl.Client] = []

        def new(url: str, key: str | None = None, **kw: Any) -> tupl.Client:
            clients.append(tupl.Client(url, key, **kw))
            return clients[-1]

        yield new
        for c in clients:
            c.close()
        return
    loop = asyncio.new_event_loop()
    thread = threading.Thread(target=loop.run_forever, daemon=True)
    thread.start()
    aclients: list[tupl.AsyncClient] = []

    def new_async(url: str, key: str | None = None, **kw: Any) -> Blocking:
        async def build() -> tupl.AsyncClient:
            return tupl.AsyncClient(url, key, **kw)

        aclients.append(asyncio.run_coroutine_threadsafe(build(), loop).result())
        return Blocking(aclients[-1], loop)

    yield new_async
    for c in aclients:
        asyncio.run_coroutine_threadsafe(c.aclose(), loop).result()
    loop.call_soon_threadsafe(loop.stop)
    thread.join(5)
    loop.close()
