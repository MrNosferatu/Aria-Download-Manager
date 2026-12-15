"""Shared test harness: assertions, counters and small async helpers.

Kept in its own module so that every suite appends to the *same* counters. When
a suite is run directly it becomes ``__main__``, so importing counters from a
sibling suite would otherwise create a second, separate set of them.
"""

from __future__ import annotations

import asyncio
import contextlib
import itertools
import json
import os
import socket
import time

PASSED: list[str] = []
FAILED: list[str] = []


def check(name: str, condition: bool, detail: str = "") -> None:
    if condition:
        PASSED.append(name)
        print(f"  \033[32mPASS\033[0m {name}")
    else:
        FAILED.append(f"{name}{f' — {detail}' if detail else ''}")
        print(f"  \033[31mFAIL\033[0m {name}" + (f" — {detail}" if detail else ""))


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


async def wait_for(predicate, timeout: float, interval: float = 0.25) -> bool:
    """Poll `predicate` (sync or async) until it is truthy or time runs out."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = predicate()
        if asyncio.iscoroutine(result):
            result = await result
        if result:
            return True
        await asyncio.sleep(interval)
    return False


class IPCResponse:
    def __init__(self, status: int, body):
        self.status = status
        self._body = body

    async def json(self):
        return self._body

    async def text(self) -> str:
        return self._body if isinstance(self._body, str) else json.dumps(self._body)


class IPCSession:
    """The manager's socket, with the call shape the suites were written against.

    `async with session.get(path) as res:` then `res.status` / `await res.json()`.
    Each call opens its own connection, so a manager restart between calls is
    just a refused connection rather than a dead session.
    """

    def __init__(self, path: str):
        self.path = str(path)
        self._ids = itertools.count(1)

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        return False

    async def call(self, method: str, path: str, body=None, timeout: float = 30.0) -> IPCResponse:
        reader, writer = await asyncio.wait_for(
            asyncio.open_unix_connection(self.path, limit=64 * 1024 * 1024), timeout)
        try:
            request_id = next(self._ids)
            message = {"id": request_id, "method": method, "path": path}
            if body is not None:
                message["body"] = body
            writer.write((json.dumps(message) + "\n").encode())
            await writer.drain()
            while True:
                line = await asyncio.wait_for(reader.readline(), timeout)
                if not line:
                    raise ConnectionError("manager closed the connection")
                reply = json.loads(line)
                if reply.get("id") == request_id:
                    return IPCResponse(reply["status"], reply.get("body"))
        finally:
            writer.close()
            with contextlib.suppress(Exception):
                await writer.wait_closed()

    @contextlib.asynccontextmanager
    async def _request(self, method, path, body=None, timeout=30.0):
        yield await self.call(method, path, body, timeout)

    def get(self, path, timeout=30.0):
        return self._request("GET", path, timeout=timeout)

    def post(self, path, json=None, timeout=30.0):
        return self._request("POST", path, json, timeout)

    def delete(self, path, timeout=30.0):
        return self._request("DELETE", path, timeout=timeout)


#: The Go manager to test instead of the Python one (a path to its binary).
GO_BIN = os.environ.get("ADM_GO_BIN", "")


def _carry_defaults(path) -> None:
    """A suite that changed the Python defaults in memory (torrents on aria2)
    tells the Go manager through its config file instead."""
    import yaml
    from aria_download_manager.config import DEFAULTS

    data = yaml.safe_load(path.read_text(encoding="utf-8")) if path.is_file() else {}
    data = data or {}
    torrent = data.setdefault("torrent", {})
    if "engine" not in torrent and DEFAULTS["torrent"].get("engine", "auto") != "auto":
        torrent["engine"] = DEFAULTS["torrent"]["engine"]
        path.write_text(yaml.safe_dump(data), encoding="utf-8")


def _sync_call(sock: str, method: str, path: str):
    """One blocking request to the manager's socket (for sync predicates)."""
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(10)
        conn.connect(sock)
        conn.sendall((json.dumps({"id": 1, "method": method, "path": path}) + "\n").encode())
        data = b""
        while not data.endswith(b"\n"):
            chunk = conn.recv(1 << 20)
            if not chunk:
                break
            data += chunk
        for line in data.splitlines():
            reply = json.loads(line)
            if reply.get("id") == 1:
                return reply.get("body")
    return None


class _GoProc:
    """qbittorrent-nox as the Go manager runs it: its pid, from the snapshots."""

    def __init__(self):
        self.pid = None

    @property
    def returncode(self):
        if not self.pid:
            return 0
        try:
            os.kill(self.pid, 0)
        except ProcessLookupError:
            return 0
        except PermissionError:
            return None
        with contextlib.suppress(OSError):
            with open(f"/proc/{self.pid}/stat") as f:
                if f.read().split(")")[-1].split()[0] == "Z":
                    return 0
        return None


class _GoStore:
    def __init__(self, sock, proc):
        self._sock, self._proc = sock, proc

    @property
    def snapshot(self):
        try:
            snap = _sync_call(self._sock, "GET", "/api/state") or {}
        except OSError:
            return {}
        pid = (snap.get("qbittorrent") or {}).get("pid")
        if pid:
            self._proc.pid = pid
        return snap

    @property
    def events(self):
        try:
            return (_sync_call(self._sock, "GET", "/api/log?limit=1000") or {}).get("events", [])
        except OSError:
            return []


class _GoVpn:
    def __init__(self, sock):
        self._sock = sock

    def status(self):
        return _sync_call(self._sock, "GET", "/api/vpn") or {}


def _go_state(app, sock) -> None:
    """Point the suites' looks inside the app at the Go manager instead."""
    proc = _GoProc()
    app.state.store = _GoStore(sock, proc)
    app.state.vpn = _GoVpn(sock)
    qb = getattr(app.state, "qb", None)
    if qb is not None:
        with contextlib.suppress(AttributeError):
            qb.supervisor.proc = proc


class ManagerRunner:
    """Runs an app the way `python -m aria_download_manager` does, inside a test.

    With ADM_GO_BIN set, the Go binary runs on the same config instead."""

    def __init__(self, app):
        self.app = app
        self.started = False
        self._stop = asyncio.Event()
        if GO_BIN:
            _go_state(app, str(app.state.cfg.get("server.socket")))
        if not GO_BIN:
            from aria_download_manager.api import run

            self._run = run

    async def serve(self) -> None:
        if not GO_BIN:
            await self._run(self.app, self._stop, started=lambda: setattr(self, "started", True))
            return
        cfg = self.app.state.cfg
        sock = str(cfg.get("server.socket"))
        _carry_defaults(cfg.path)
        from aria_download_manager.config import DEFAULT_STATE_DIR

        # The suites read the state the Python module placed at import time.
        env = {**os.environ, "XDG_DATA_HOME": str(DEFAULT_STATE_DIR.parent)}
        proc = await asyncio.create_subprocess_exec(GO_BIN, "--config", str(cfg.path), env=env)
        try:
            while proc.returncode is None and not self._stop.is_set():
                if not self.started:
                    try:
                        _, writer = await asyncio.open_unix_connection(sock)
                        writer.close()
                        self.started = True
                    except OSError:
                        pass
                with contextlib.suppress(asyncio.TimeoutError):
                    await asyncio.wait_for(self._stop.wait(), 0.1)
        finally:
            if proc.returncode is None:
                proc.terminate()
                try:
                    await asyncio.wait_for(proc.wait(), 10)
                except asyncio.TimeoutError:
                    proc.kill()
                    await proc.wait()

    def stop(self) -> None:
        self._stop.set()


def summary() -> int:
    print(f"\n{'=' * 62}")
    print(f"{len(PASSED)} passed, {len(FAILED)} failed")
    for failure in FAILED:
        print(f"  \033[31mFAIL\033[0m {failure}")
    return 1 if FAILED else 0
