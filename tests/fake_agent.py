"""A stand-in for the Android agent, speaking docs/protocol/remote-agent.md.

Used by tests/test_remote.py, and the reference for the Android port: every
message the phone must send or answer is here, in the order it does.

It really downloads (aiohttp, honouring the job's headers, resuming with
Range), listens on the LAN like the phone, and keeps a relay connection.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import hashlib
import json
import os
import random
import time
from pathlib import Path

import aiohttp
from aiohttp import web

from aria_download_manager.remote.protocol import (Channel, Identity, ProtocolError, b64,
                                                   device_id, sender_pk, unb64)

CHUNK = 256 * 1024


class FakeAgent:
    def __init__(self, folder: Path, *, relay: str = "", token: str = "", name: str = "Test phone",
                 auto_accept: bool = True):
        self.me = Identity.generate()
        self.folder = Path(folder)
        self.folder.mkdir(parents=True, exist_ok=True)
        self.relay = relay
        self.token = token
        self.name = name
        self.auto_accept = auto_accept
        self.code = f"{random.randrange(10**6):06d}"
        self.port = 0
        #: manager id -> Channel (paired managers only)
        self.managers: dict[str, Channel] = {}
        self.lan_ws: dict[str, web.WebSocketResponse] = {}
        self.relay_ws = None
        self.jobs: dict[str, dict] = {}
        self.tasks: dict[str, asyncio.Task] = {}
        self.rev = 0
        self.received: list[tuple[str, str]] = []  # (type, via), for the tests
        self.delete_after_copy = False
        self._runner: web.AppRunner | None = None
        self._relay_task: asyncio.Task | None = None
        self._http: aiohttp.ClientSession | None = None
        self.lan_enabled = True
        self.features = ["jobs", "copy", "torrent"]
        #: link -> {path in the torrent: bytes}: what a torrent link "downloads"
        self.torrents: dict[str, dict[str, bytes]] = {}

    # ---- lifecycle ------------------------------------------------------------
    async def start(self, port: int) -> None:
        self.port = port
        self._http = aiohttp.ClientSession()
        await self.start_lan()
        if self.relay:
            self._relay_task = asyncio.create_task(self._relay_loop())

    async def start_lan(self) -> None:
        app = web.Application()
        app.router.add_get("/adm", self._lan_handler)
        self._runner = web.AppRunner(app)
        await self._runner.setup()
        await web.TCPSite(self._runner, "127.0.0.1", self.port).start()
        self.lan_enabled = True

    async def stop_lan(self) -> None:
        """The phone left the network."""
        self.lan_enabled = False
        for ws in list(self.lan_ws.values()):
            await ws.close()
        self.lan_ws.clear()
        if self._runner:
            await self._runner.cleanup()
            self._runner = None

    async def stop(self) -> None:
        for task in self.tasks.values():
            task.cancel()
        if self._relay_task:
            self._relay_task.cancel()
            with contextlib.suppress(BaseException):
                await self._relay_task
        if self.relay_ws is not None:
            await self.relay_ws.close()
        await self.stop_lan()
        if self._http:
            await self._http.close()

    async def go_offline(self) -> None:
        """Phone off (or no network): no LAN, no relay."""
        if self._relay_task:
            self._relay_task.cancel()
            with contextlib.suppress(BaseException):
                await self._relay_task
            self._relay_task = None
        if self.relay_ws is not None:
            await self.relay_ws.close()
        await self.stop_lan()

    async def go_online(self, lan: bool = True) -> None:
        if lan:
            await self.start_lan()
        if self.relay and self._relay_task is None:
            self._relay_task = asyncio.create_task(self._relay_loop())

    def pair_link(self) -> str:
        pk = base64.urlsafe_b64encode(self.me.pk).decode().rstrip("=")
        parts = [f"id={self.me.id}", f"pk={pk}", f"lan=127.0.0.1:{self.port}", f"code={self.code}",
                 f"name={self.name.replace(' ', '%20')}"]
        if self.relay:
            parts.append(f"relay={self.relay}")
        if self.token:
            parts.append(f"token={self.token}")
        return "adm-pair:1?" + "&".join(parts)

    async def join(self, qr_link: str, via: str = "lan") -> int | None:
        """Scanned a computer's adm-join QR: hand it this phone's pairing link.

        Over the LAN, a POST to one of the addresses it names (returns the
        status); over the relay, a pair.offer envelope to it. Either way the
        computer then sends the usual pair.request, which this phone accepts
        because it comes from the computer it scanned."""
        from urllib.parse import parse_qs, unquote, urlparse
        query = {k: v[0] for k, v in parse_qs(urlparse(qr_link).query).items()}
        pk = base64.urlsafe_b64decode(query["pk"] + "=" * (-len(query["pk"]) % 4))
        self.expect = device_id(pk)
        body = {"secret": query["secret"], "link": self.pair_link()}
        if via == "lan":
            last = None
            for address in unquote(query.get("lan", "")).split(","):
                if not address:
                    continue
                try:
                    async with self._http.post(f"http://{address}/adm/join", json=body,
                                               timeout=aiohttp.ClientTimeout(total=3)) as res:
                        last = res.status
                        if res.status == 200:
                            return 200
                except (aiohttp.ClientError, asyncio.TimeoutError, OSError):
                    continue
            return last
        ch = Channel(self.me, pk)
        await self._put(self.expect, ch.send("pair.offer", body, with_pk=True))
        return None

    # ---- transport ----------------------------------------------------------------
    async def _lan_handler(self, request: web.Request) -> web.WebSocketResponse:
        ws = web.WebSocketResponse(heartbeat=20, max_msg_size=4 * 1024 * 1024)
        await ws.prepare(request)
        peer = None
        try:
            async for msg in ws:
                if msg.type != aiohttp.WSMsgType.TEXT:
                    continue
                frame = json.loads(msg.data)
                env = frame.get("env") if frame.get("t") == "env" else None
                if not isinstance(env, dict):
                    continue
                peer = env.get("from")
                self.lan_ws[peer] = ws
                await self._on_env(env, "lan")
        finally:
            if peer and self.lan_ws.get(peer) is ws:
                del self.lan_ws[peer]
        return ws

    async def _relay_loop(self) -> None:
        while True:
            try:
                ws = await self._http.ws_connect(self.relay)
                challenge = await ws.receive_json()
                await ws.send_json({"t": "auth", "pk": b64(self.me.pk), "token": self.token,
                                    "sig": b64(self.me.sign(unb64(challenge["nonce"])))})
                if (await ws.receive_json()).get("t") != "ok":
                    raise ConnectionError("denied")
                self.relay_ws = ws
                # Connected again: whatever the managers have not acked goes out.
                for ch in self.managers.values():
                    for env in ch.resend():
                        await self._put(ch.peer_id, env)
                async for msg in ws:
                    if msg.type != aiohttp.WSMsgType.TEXT:
                        continue
                    frame = json.loads(msg.data)
                    if frame.get("t") == "env":
                        await self._on_env(frame["env"], "relay")
                        await ws.send_json({"t": "del", "ids": [frame["env"]["id"]]})
            except asyncio.CancelledError:
                raise
            except Exception:  # noqa: BLE001 - keep trying, like the phone does
                pass
            finally:
                self.relay_ws = None
            await asyncio.sleep(0.5)

    async def _put(self, manager_id: str, env: dict, lan_only: bool = False) -> bool:
        frame = json.dumps({"t": "env", "env": env})
        ws = self.lan_ws.get(manager_id)
        if ws is not None and not ws.closed:
            await ws.send_str(frame)
            return True
        if lan_only or self.relay_ws is None or self.relay_ws.closed:
            return False
        await self.relay_ws.send_str(frame)
        return True

    async def send(self, manager_id: str, kind: str, body: dict, eph: bool = False) -> None:
        ch = self.managers.get(manager_id)
        if ch is None:
            return
        await self._put(manager_id, ch.send(kind, body, eph=eph))

    async def broadcast(self, kind: str, body: dict, eph: bool = False) -> None:
        for manager_id in list(self.managers):
            await self.send(manager_id, kind, body, eph=eph)

    # ---- receiving ------------------------------------------------------------------
    async def _on_env(self, env: dict, via: str) -> None:
        sender = env.get("from")
        ch = self.managers.get(sender)
        if ch is None:
            # Unknown: only a pairing request, carrying its key, is opened.
            pk = sender_pk(env)
            if pk is None:
                return
            ch = Channel(self.me, pk)
            try:
                ready, acks = ch.receive(env)
            except ProtocolError:
                return
            for ack in acks:
                await self._put(sender, ack)
            for payload in ready:
                if payload["type"] == "pair.request":
                    await self._pair(ch, payload["body"], via)
            return
        try:
            ready, acks = ch.receive(env)
        except ProtocolError:
            return
        for ack in acks:
            await self._put(sender, ack)
        for payload in ready:
            self.received.append((payload["type"], via))
            await self._handle(sender, payload["type"], payload["body"])

    async def _pair(self, ch: Channel, body: dict, via: str) -> None:
        self.received.append(("pair.request", via))
        if body.get("code") != self.code or not self.auto_accept:
            await self._put(ch.peer_id, ch.send("pair.reject", {"reason": "wrong code"}))
            return
        self.managers[ch.peer_id] = ch
        self.code = f"{random.randrange(10**6):06d}"  # single use
        await self._put(ch.peer_id, ch.send("pair.accept", {"name": self.name}))

    async def _handle(self, mid: str, kind: str, body: dict) -> None:
        if kind == "hello":
            await self.send(mid, "hello", {"name": self.name, "lan": f"127.0.0.1:{self.port}",
                                           "version": "fake", "features": self.features,
                                           "free_bytes": 10**12}, eph=True)
        elif kind == "sync.request":
            await self.send(mid, "sync.snapshot", {"rev": self.rev, "jobs": list(self.jobs.values()),
                                                   "agent": {"free_bytes": 10**12}}, eph=True)
        elif kind == "job.add":
            await self._add(mid, body)
        elif kind in ("cmd.pause", "cmd.resume", "cmd.cancel", "cmd.remove"):
            for job_id in body.get("job_ids", []):
                await self._command(mid, kind, job_id, body)
        elif kind == "cmd.refresh":
            job = self.jobs.get(body.get("job_id"))
            if job:
                job["url"], job["headers"] = body["url"], body.get("headers") or {}
                self._start(job)
        elif kind == "file.get":
            asyncio.create_task(self._serve_file(mid, body))
        elif kind == "file.done":
            job = self.jobs.get(body.get("job_id"))
            if job and body.get("ok") and self.delete_after_copy:
                with contextlib.suppress(OSError):
                    os.unlink(job["path"])
        elif kind == "pair.revoke":
            self.managers.pop(mid, None)

    # ---- jobs -------------------------------------------------------------------------
    async def _add(self, mid: str, body: dict) -> None:
        job_id = body.get("job_id")
        if not job_id or not body.get("url"):
            await self.send(mid, "job.rejected", {"job_id": job_id, "code": "bad_request", "message": "no url"})
            return
        if job_id in self.jobs:
            await self.send(mid, "job.accepted", {"job_id": job_id})
            return
        if body.get("kind") == "torrent":
            await self._add_torrent(mid, body)
            return
        name = os.path.basename(body.get("name") or body["url"].split("?")[0].rstrip("/")) or job_id
        folder = self.folder / (body.get("folder") or "")
        folder.mkdir(parents=True, exist_ok=True)
        job = {"job_id": job_id, "added_by": mid, "name": name, "url": body["url"],
               "headers": body.get("headers") or {}, "folder": body.get("folder") or "",
               "path": str(folder / name), "status": "queued", "error": None,
               "total": int(body.get("size") or 0), "done": 0, "speed_limit": 0,
               "position": len(self.jobs), "added_at": int(time.time() * 1000),
               "finished_at": None, "sha256": None}
        self.jobs[job_id] = job
        await self.send(mid, "job.accepted", {"job_id": job_id})
        await self._state(job)
        if body.get("start", True):
            self._start(job)

    async def _add_torrent(self, mid: str, body: dict) -> None:
        """Like the app: the chosen files (all when none are named), under the folder."""
        content = self.torrents.get(body["url"])
        if content is None:
            await self.send(mid, "job.rejected", {"job_id": body["job_id"], "code": "torrent", "message": "unknown"})
            return
        wanted = set(body.get("files") or content)
        chosen = {p: d for p, d in content.items() if p in wanted}
        folder = self.folder / (body.get("folder") or "")
        for path, data in chosen.items():
            (folder / path).parent.mkdir(parents=True, exist_ok=True)
            (folder / path).write_bytes(data)
        name = next(iter(content)).split("/")[0]
        job = {"job_id": body["job_id"], "added_by": mid, "name": name, "url": body["url"], "headers": {},
               "folder": body.get("folder") or "", "path": str(folder / name), "status": "done", "error": None,
               "total": sum(map(len, chosen.values())), "done": sum(map(len, chosen.values())),
               "speed_limit": 0, "position": len(self.jobs), "added_at": int(time.time() * 1000),
               "finished_at": int(time.time() * 1000), "sha256": None, "kind": "torrent",
               "files": [{"path": p, "size": len(d)} for p, d in chosen.items()],
               "base": str(folder)}
        self.jobs[job["job_id"]] = job
        await self.send(mid, "job.accepted", {"job_id": job["job_id"]})
        await self._state(job)

    def _public(self, job: dict) -> dict:
        return {k: v for k, v in job.items() if k not in ("headers", "base")}

    async def _state(self, job: dict) -> None:
        self.rev += 1
        await self.broadcast("job.state", self._public(job))

    def _start(self, job: dict) -> None:
        old = self.tasks.pop(job["job_id"], None)
        if old:
            old.cancel()
        self.tasks[job["job_id"]] = asyncio.create_task(self._download(job))

    async def _download(self, job: dict) -> None:
        job["status"], job["error"] = "active", None
        await self._state(job)
        path = Path(job["path"])
        have = path.stat().st_size if path.exists() else 0
        headers = dict(job["headers"])
        if have:
            headers["Range"] = f"bytes={have}-"
        last = 0.0
        try:
            async with self._http.get(job["url"], headers=headers) as res:
                if res.status >= 400:
                    job["status"] = "error"
                    job["error"] = {"code": f"http_{res.status}", "message": f"the server answered {res.status}"}
                    await self._state(job)
                    return
                if res.status != 206:
                    have = 0
                job["total"] = have + int(res.headers.get("Content-Length") or 0)
                job["done"] = have
                started, start_done = time.monotonic(), have
                with open(path, "ab" if have else "wb") as fh:
                    async for chunk in res.content.iter_chunked(64 * 1024):
                        fh.write(chunk)
                        job["done"] += len(chunk)
                        now = time.monotonic()
                        if now - last >= 0.2:
                            last = now
                            speed = int((job["done"] - start_done) / max(now - started, 0.001))
                            await self.broadcast("job.progress", {
                                "job_id": job["job_id"], "done": job["done"], "total": job["total"],
                                "speed": speed, "eta": None, "conns": 1}, eph=True)
                        await asyncio.sleep(float(os.environ.get("FAKE_AGENT_DELAY", "0")))
        except asyncio.CancelledError:
            raise
        except aiohttp.ClientError as exc:
            job["status"], job["error"] = "error", {"code": "network", "message": str(exc)}
            await self._state(job)
            return
        job["status"], job["finished_at"] = "done", int(time.time() * 1000)
        job["sha256"] = hashlib.sha256(path.read_bytes()).hexdigest()
        await self._state(job)

    async def _command(self, mid: str, kind: str, job_id: str, body: dict) -> None:
        job = self.jobs.get(job_id)
        if job is None:
            await self.send(mid, "error", {"code": "unknown_job", "message": job_id})
            return
        task = self.tasks.pop(job_id, None)
        if kind == "cmd.resume":
            if job["status"] in ("paused", "error"):
                self._start(job)
            return
        if task:
            task.cancel()
            with contextlib.suppress(BaseException):
                await task
        if kind == "cmd.pause":
            if job["status"] in ("active", "queued"):
                job["status"] = "paused"
                await self._state(job)
        elif kind == "cmd.cancel":
            if job["status"] != "done":
                job["status"] = "cancelled"
            if body.get("delete_file"):
                with contextlib.suppress(OSError):
                    os.unlink(job["path"])
            await self._state(job)
        elif kind == "cmd.remove":
            del self.jobs[job_id]
            self.rev += 1
            await self.broadcast("job.removed", {"job_id": job_id})

    # ---- copy back --------------------------------------------------------------------
    async def _serve_file(self, mid: str, body: dict) -> None:
        job = self.jobs.get(body.get("job_id"))
        ch = self.managers[mid]
        if mid not in self.lan_ws:
            await self._put(mid, ch.send("error", {"code": "lan_only", "message": "copy back works on the LAN only"}))
            return
        if job is None or job["status"] != "done":
            await self._put(mid, ch.send("error", {"code": "unknown_job", "message": "not finished"}))
            return
        offset = int(body.get("offset") or 0)
        part = body.get("file")
        if part is not None:
            if part not in {f["path"] for f in job.get("files") or []}:
                await self._put(mid, ch.send("error", {"code": "unknown_file", "message": part}))
                return
            data = (Path(job["base"]) / part).read_bytes()
        else:
            data = Path(job["path"]).read_bytes()
        extra = {"file": part} if part is not None else {}
        for pos in range(offset, len(data), CHUNK):
            env = ch.send("file.chunk", {"job_id": job["job_id"], **extra, "offset": pos,
                                         "data": base64.b64encode(data[pos:pos + CHUNK]).decode()}, eph=True)
            if not await self._put(mid, env, lan_only=True):
                return
        await self._put(mid, ch.send("file.end", {"job_id": job["job_id"], **extra, "size": len(data),
                                                  "sha256": hashlib.sha256(data).hexdigest()}, eph=True),
                        lan_only=True)


def lan_id(agent: FakeAgent) -> str:
    return device_id(agent.me.pk)
