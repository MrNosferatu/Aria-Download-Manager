"""The remote Android agent as a download engine.

Downloads sent to the phone show as rows like aria2's and qBittorrent's
(engine "remote", gid "rm-<job id>"), and the same pause / resume / remove
work on them. docs/use-cases/remote-android-downloader.md,
docs/protocol/remote-agent.md.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import hashlib
import json
import os
import socket
import time
import uuid
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable
from urllib.parse import parse_qs, urlparse

from .link import LAN, MAILBOX, OFFLINE, RELAY, Link, RelayHub
from .protocol import Channel, Identity, ProtocolError, b64, device_id, unb64

PREFIX = "rm-"
ENGINE = "remote"
PAIR_TIMEOUT = 120.0
SAVE_DELAY = 2.0

#: The agent's job status -> the row status the UIs know.
STATUS = {"queued": "waiting", "waiting_network": "waiting", "active": "active",
          "paused": "paused", "done": "complete", "error": "error"}


class RemoteError(Exception):
    def __init__(self, message: str, status: int = 400):
        self.status = status
        self.message = message
        super().__init__(message)


def is_gid(gid: str) -> bool:
    return str(gid or "").startswith(PREFIX)


def job_of(gid: str) -> str:
    return str(gid)[len(PREFIX):]


def parse_pair_link(text: str) -> dict:
    """adm-pair:1?id=..&pk=..&lan=..&relay=..&token=..&code=.. (§6 Pairing)."""
    text = (text or "").strip()
    if not text.startswith("adm-pair:"):
        raise RemoteError("not a pairing link (adm-pair:…)")
    parsed = urlparse(text)
    query = {k: v[0] for k, v in parse_qs(parsed.query).items()}
    if parsed.path.split("?")[0] not in ("1", "") and not text.startswith("adm-pair:1"):
        raise RemoteError("unsupported pairing link version")
    try:
        pk = base64.urlsafe_b64decode(query["pk"] + "=" * (-len(query["pk"]) % 4))
    except (KeyError, ValueError):
        raise RemoteError("the pairing link has no valid key") from None
    if len(pk) != 32:
        raise RemoteError("the pairing link has no valid key")
    if query.get("id") and query["id"] != device_id(pk):
        raise RemoteError("the pairing link's id does not match its key")
    if not query.get("code"):
        raise RemoteError("the pairing link has no code")
    if not query.get("lan") and not query.get("relay"):
        raise RemoteError("the pairing link gives no way to reach the phone")
    return {"pk": pk, "lan": query.get("lan", ""), "relay": query.get("relay", ""),
            "token": query.get("token", ""), "code": query["code"], "name": query.get("name", "")}


@dataclass
class Device:
    id: str
    pk: bytes
    name: str
    channel: Channel
    lan: str = ""
    relay: str = ""
    token: str = ""
    paired: bool = False
    paired_at: float = 0.0
    last_seen: float = 0.0
    agent: dict = field(default_factory=dict)
    jobs: dict[str, dict] = field(default_factory=dict)
    #: Sent, not yet accepted: job id -> the job.add body, plus "sentAt".
    pending: dict[str, dict] = field(default_factory=dict)
    #: job id -> path on this computer, once copied back.
    copied: dict[str, str] = field(default_factory=dict)
    #: Hidden right away on remove, until the phone confirms.
    removing: set[str] = field(default_factory=set)
    link: Link | None = None
    pair_code: str = ""
    pair_waiter: asyncio.Future | None = None
    #: The pairing request, resent as is on every connection until answered:
    #: a new one would take a new seq the phone may never see in order.
    pair_env: dict | None = None
    error: str = ""


@dataclass
class Copy:
    job_id: str
    final: Path
    part: Path
    offset: int = 0
    sha: Any = field(default_factory=hashlib.sha256)
    fh: Any = None
    started: float = field(default_factory=time.time)
    #: A torrent: the file being copied (its path in the torrent), and the ones
    #: after it as (path, where it goes).
    file: str | None = None
    rest: list = field(default_factory=list)
    done: int = 0


class RemoteEngine:
    def __init__(self, cfg, state_dir: Path, on_event: Callable[..., Any],
                 poke: Callable[[], None] = lambda: None):
        self.cfg = cfg
        self.dir = Path(state_dir) / "remote"
        self.on_event = on_event
        self.poke = poke
        self.me: Identity | None = None
        self.devices: dict[str, Device] = {}
        self.copies: dict[str, Copy] = {}
        #: (relay url, token) -> this computer's one connection to that relay.
        self.hubs: dict[tuple[str, str], RelayHub] = {}
        self._save_task: asyncio.Task | None = None
        self._started = False
        from .join import JoinDesk
        #: Pairing from a QR code this computer shows (remote/join.py).
        self.join = JoinDesk(self)

    # ---- settings -----------------------------------------------------------
    def _setting(self, key: str, default):
        section = self.cfg.get("remote", {})
        return section.get(key, default) if isinstance(section, dict) else default

    @property
    def enabled(self) -> bool:
        return bool(self._setting("enabled", True))

    @property
    def auto_copy(self) -> bool:
        return bool(self._setting("auto_copy", True))

    def copy_dir(self) -> Path:
        folder = str(self._setting("copy_dir", "") or self.cfg.get("aria2.options.dir", "")
                     or Path.home() / "Downloads")
        return Path(os.path.expanduser(folder))

    # ---- lifecycle ------------------------------------------------------------
    async def start(self) -> None:
        if not self.enabled or self._started:
            return
        self._started = True
        self.me = Identity.load_or_create(self.dir / "identity.key")
        self._load()
        for dev in self.devices.values():
            self._start_link(dev)

    async def stop(self) -> None:
        await self.join.stop()
        for dev in self.devices.values():
            if dev.link is not None:
                await dev.link.stop()
        for hub in list(self.hubs.values()):
            await hub.stop()
        self.hubs.clear()
        for copy in self.copies.values():
            if copy.fh:
                copy.fh.close()
        self.copies.clear()
        if self._save_task:
            self._save_task.cancel()
        if self._started:
            self._save()

    def hub(self, url: str, token: str = "") -> RelayHub:
        """This computer's connection to a relay, made once and shared."""
        key = (url, token)
        if key not in self.hubs:
            self.hubs[key] = RelayHub(self.me, url, token)
            self.hubs[key].on_change = self.poke
        return self.hubs[key]

    async def _drop_idle_hubs(self) -> None:
        for key, hub in list(self.hubs.items()):
            if not hub.wanted:
                del self.hubs[key]
                await hub.stop()

    def _start_link(self, dev: Device) -> None:
        dev.link = Link(self.me, dev.id, lan=dev.lan,
                        hub=self.hub(dev.relay, dev.token) if dev.relay else None,
                        on_env=lambda env, via, d=dev: self._on_env(d, env, via),
                        on_up=lambda via, d=dev: self._on_up(d, via),
                        on_change=self.poke)
        dev.link.start()

    # ---- persistence -------------------------------------------------------------
    @property
    def _state_file(self) -> Path:
        return self.dir / "state.json"

    def _load(self) -> None:
        try:
            data = json.loads(self._state_file.read_text())
        except (OSError, ValueError):
            return
        for raw in data.get("devices", []):
            try:
                pk = unb64(raw["pk"])
                channel = Channel.from_dict(self.me, raw["channel"]) if raw.get("channel") \
                    else Channel(self.me, pk)
                dev = Device(id=device_id(pk), pk=pk, name=raw.get("name", ""), channel=channel,
                             lan=raw.get("lan", ""), relay=raw.get("relay", ""),
                             token=raw.get("token", ""), paired=True,
                             paired_at=raw.get("pairedAt", 0), last_seen=raw.get("lastSeen", 0),
                             agent=raw.get("agent", {}), jobs=raw.get("jobs", {}),
                             pending=raw.get("pending", {}), copied=raw.get("copied", {}))
            except (KeyError, ValueError, TypeError):
                continue
            self.devices[dev.id] = dev

    def _save(self) -> None:
        self.dir.mkdir(parents=True, exist_ok=True)
        data = {"devices": [{
            "pk": b64(d.pk), "name": d.name, "lan": d.lan, "relay": d.relay, "token": d.token,
            "pairedAt": d.paired_at, "lastSeen": d.last_seen, "agent": d.agent,
            "jobs": d.jobs, "pending": d.pending, "copied": d.copied,
            "channel": d.channel.to_dict()} for d in self.devices.values() if d.paired]}
        tmp = self._state_file.with_suffix(".tmp")
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as fh:
            json.dump(data, fh)
        os.replace(tmp, self._state_file)

    def _dirty(self) -> None:
        if self._save_task and not self._save_task.done():
            return

        async def later():
            await asyncio.sleep(SAVE_DELAY)
            with contextlib.suppress(OSError):
                self._save()
        with contextlib.suppress(RuntimeError):
            self._save_task = asyncio.get_running_loop().create_task(later())

    # ---- sending ----------------------------------------------------------------------
    async def _send(self, dev: Device, kind: str, body: dict | None = None, *,
                    eph: bool = False, with_pk: bool = False) -> str | None:
        env = dev.channel.send(kind, body or {}, eph=eph, with_pk=with_pk)
        if not eph:
            self._dirty()
        if dev.link is None:
            return None
        return await dev.link.send(env)

    async def _on_up(self, dev: Device, via: str) -> None:
        if not dev.paired:
            if dev.pair_code:
                # Resent on every connection until the phone answers.
                await self._send_pair_request(dev)
            return
        await self._send(dev, "hello", self._hello(), eph=True)
        for env in dev.channel.resend():
            await dev.link.send(env)
        await self._send(dev, "sync.request", {"since_rev": 0}, eph=True)
        if via == LAN:
            self._auto_copy(dev)

    def _hello(self) -> dict:
        from .. import api  # the version, without importing it at module load
        return {"name": socket.gethostname(), "app": "aria-download-manager",
                "version": getattr(api, "VERSION", ""), "role": "manager",
                "features": ["jobs", "copy"]}

    async def _send_pair_request(self, dev: Device) -> None:
        if dev.pair_env is None:
            dev.pair_env = dev.channel.send(
                "pair.request", {"pk": b64(self.me.pk), "name": socket.gethostname(), "code": dev.pair_code},
                with_pk=True)
        await dev.link.send(dev.pair_env)

    # ---- receiving --------------------------------------------------------------------
    async def _on_env(self, dev: Device, env: dict, via: str) -> None:
        try:
            ready, acks = dev.channel.receive(env)
        except ProtocolError as exc:
            dev.error = str(exc)
            return
        for ack in acks:
            await dev.link.send(ack)
        if dev.channel.stalled():
            ready += dev.channel.skip_gap()
            await self._send(dev, "sync.request", {"since_rev": 0}, eph=True)
        dev.last_seen = time.time()
        for payload in ready:
            await self._handle(dev, payload["type"], payload["body"], via)
        self._dirty()
        self.poke()

    async def _handle(self, dev: Device, kind: str, body: dict, via: str) -> None:
        if kind == "pair.accept":
            dev.paired = True
            dev.paired_at = time.time()
            dev.pair_code = ""
            dev.pair_env = None
            dev.name = body.get("name") or dev.name
            if dev.pair_waiter and not dev.pair_waiter.done():
                dev.pair_waiter.set_result(True)
            self._save()
            await self._on_up(dev, via)
        elif kind == "pair.reject":
            if dev.pair_waiter and not dev.pair_waiter.done():
                dev.pair_waiter.set_exception(RemoteError(f"the phone refused: {body.get('reason') or 'no reason'}"))
        elif not dev.paired:
            return
        elif kind == "pair.revoke":
            self.on_event("warn", f"{dev.name or dev.id} unpaired itself from this computer")
            await self._forget(dev)
        elif kind == "hello":
            dev.name = body.get("name") or dev.name
            dev.agent.update({k: body[k] for k in ("version", "features", "free_bytes", "network")
                              if k in body})
            if body.get("lan"):
                dev.lan = str(body["lan"])
                dev.link.set_lan(dev.lan)
        elif kind == "sync.snapshot":
            jobs = {j["job_id"]: j for j in body.get("jobs", []) if isinstance(j, dict) and j.get("job_id")}
            dev.jobs = jobs
            for job_id in list(dev.pending):
                if job_id in jobs:
                    del dev.pending[job_id]
            dev.removing &= set(jobs)
            dev.agent.update(body.get("agent") or {})
            if via == LAN:
                self._auto_copy(dev)
        elif kind == "job.accepted":
            dev.pending.pop(body.get("job_id"), None)
        elif kind == "job.rejected":
            job = dev.pending.pop(body.get("job_id"), None)
            name = (job or {}).get("name") or (job or {}).get("url", "")
            self.on_event("error", f"{dev.name}: refused {name}: {body.get('message') or body.get('code')}")
        elif kind == "job.state":
            job_id = body.get("job_id")
            if not job_id:
                return
            before = dev.jobs.get(job_id, {}).get("status")
            dev.jobs[job_id] = body
            dev.pending.pop(job_id, None)
            if body.get("status") == "done" and before != "done":
                self.on_event("info", f"{dev.name}: finished {body.get('name', '')}")
                if via == LAN:
                    self._auto_copy(dev)
            elif body.get("status") == "error" and before != "error":
                err = body.get("error") or {}
                self.on_event("error", f"{dev.name}: {body.get('name', '')}: {err.get('message') or err.get('code')}")
        elif kind == "job.progress":
            job = dev.jobs.get(body.get("job_id"))
            if job is not None:
                job.update({k: body[k] for k in ("done", "total", "speed", "eta", "conns") if k in body})
        elif kind == "job.removed":
            dev.jobs.pop(body.get("job_id"), None)
            dev.pending.pop(body.get("job_id"), None)
            dev.removing.discard(body.get("job_id"))
        elif kind == "error":
            self.on_event("warn", f"{dev.name}: {body.get('message') or body.get('code')}")
        elif kind == "file.chunk":
            await self._on_chunk(dev, body)
        elif kind == "file.end":
            await self._on_end(dev, body)

    # ---- pairing ---------------------------------------------------------------------
    async def pair(self, link_text: str) -> dict:
        if not self._started:
            raise RemoteError("remote downloads are off (remote.enabled)", 409)
        info = parse_pair_link(link_text)
        dev_id = device_id(info["pk"])
        old = self.devices.get(dev_id)
        if old is not None:
            if old.paired:
                raise RemoteError(f"already paired with {old.name or dev_id}", 409)
            await self._forget(old)
        dev = Device(id=dev_id, pk=info["pk"], name=info["name"], channel=Channel(self.me, info["pk"]),
                     lan=info["lan"], relay=info["relay"], token=info["token"],
                     pair_code=info["code"])
        dev.pair_waiter = asyncio.get_running_loop().create_future()
        self.devices[dev_id] = dev
        self._start_link(dev)
        self.poke()
        try:
            await asyncio.wait_for(asyncio.shield(dev.pair_waiter), PAIR_TIMEOUT)
        except asyncio.TimeoutError:
            await self._forget(dev)
            raise RemoteError("the phone did not answer; is it on, and is the link still valid?", 504) from None
        except RemoteError:
            await self._forget(dev)
            raise
        self.on_event("info", f"Paired with {dev.name or dev.id}")
        return self._device_state(dev)

    async def unpair(self, dev_id: str) -> None:
        dev = self.devices.get(dev_id)
        if dev is None:
            raise RemoteError("no such device", 404)
        if dev.paired:
            await self._send(dev, "pair.revoke", {})
            await asyncio.sleep(0.2)
        await self._forget(dev)
        self.on_event("info", f"Unpaired {dev.name or dev.id}")

    async def _forget(self, dev: Device) -> None:
        self.devices.pop(dev.id, None)
        if dev.link is not None:
            await dev.link.stop()
        await self._drop_idle_hubs()
        self._save()
        self.poke()

    # ---- jobs ---------------------------------------------------------------------------
    def device(self, dev_id: str | None) -> Device:
        paired = [d for d in self.devices.values() if d.paired]
        if not dev_id and len(paired) == 1:
            return paired[0]
        for dev in paired:
            if dev.id == dev_id:
                return dev
        raise RemoteError("no such paired device", 404)

    async def add(self, dev_id: str | None, *, url: str, headers: dict | None = None,
                  page: str = "", name: str = "", folder: str = "", start: bool = True,
                  size: int | None = None, kind: str = "", files: list[str] | None = None) -> str:
        dev = self.device(dev_id)
        # An app from before torrents would take a magnet for a web link and
        # fail on the phone; said here instead. Unknown (not yet heard): sent.
        features = (dev.agent or {}).get("features")
        if kind == "torrent" and isinstance(features, list) and "torrent" not in features:
            raise RemoteError(f"the app on {dev.name or 'the phone'} is too old for torrents: "
                              "install the new one", 409)
        job_id = uuid.uuid4().hex
        body = {"job_id": job_id, "url": url, "mirrors": [], "headers": headers or {},
                "page": page, "name": name, "folder": folder or str(self._setting("folder", "") or ""),
                "size": size, "sha256": None, "start": start, "queue": None,
                "speed_limit": 0, "conns": int(self._setting("connections", 8) or 8)}
        if kind:
            body["kind"] = kind
        if files:
            body["files"] = list(files)
        dev.pending[job_id] = {**body, "sentAt": time.time()}
        await self._send(dev, "job.add", body)
        self.poke()
        return PREFIX + job_id

    def _locate(self, gid: str) -> tuple[Device, str]:
        job_id = job_of(gid)
        for dev in self.devices.values():
            if job_id in dev.jobs or job_id in dev.pending:
                return dev, job_id
        raise RemoteError("unknown download", 404)

    async def pause(self, gid: str) -> None:
        dev, job_id = self._locate(gid)
        await self._send(dev, "cmd.pause", {"job_ids": [job_id]})

    async def resume(self, gid: str) -> None:
        dev, job_id = self._locate(gid)
        await self._send(dev, "cmd.resume", {"job_ids": [job_id]})

    async def remove(self, gid: str, delete_files: bool = False) -> None:
        dev, job_id = self._locate(gid)
        if delete_files or dev.jobs.get(job_id, {}).get("status") != "done":
            await self._send(dev, "cmd.cancel", {"job_ids": [job_id], "delete_file": bool(delete_files)})
        await self._send(dev, "cmd.remove", {"job_ids": [job_id]})
        dev.removing.add(job_id)
        dev.pending.pop(job_id, None)
        self.poke()

    async def refresh(self, gid: str, url: str, headers: dict | None = None) -> None:
        dev, job_id = self._locate(gid)
        await self._send(dev, "cmd.refresh", {"job_id": job_id, "url": url, "headers": headers or {}})

    async def limit(self, gid: str | None, bytes_per_s: int, dev_id: str | None = None) -> None:
        if gid:
            dev, job_id = self._locate(gid)
        else:
            dev, job_id = self.device(dev_id), None
        await self._send(dev, "cmd.limit", {"job_id": job_id, "bytes_per_s": int(bytes_per_s)})

    # ---- copy back (LAN only) -------------------------------------------------------------
    def _auto_copy(self, dev: Device) -> None:
        if not self.auto_copy or dev.link is None or dev.link.state != LAN:
            return
        for job_id, job in dev.jobs.items():
            if (job.get("status") == "done" and job.get("added_by") == self.me.id
                    and job_id not in dev.copied and job_id not in self.copies):
                asyncio.get_running_loop().create_task(self._start_copy(dev, job_id, quiet=True))

    async def copy(self, gid: str) -> dict:
        dev, job_id = self._locate(gid)
        if dev.jobs.get(job_id, {}).get("status") != "done":
            raise RemoteError("it has not finished on the phone yet", 409)
        if dev.link is None or dev.link.state != LAN:
            raise RemoteError("copying back works on the same network only", 409)
        if job_id in self.copies:
            return {"ok": True, "copying": True}
        await self._start_copy(dev, job_id)
        return {"ok": True, "copying": True}

    async def _start_copy(self, dev: Device, job_id: str, quiet: bool = False) -> None:
        job = dev.jobs[job_id]
        folder = self.copy_dir()
        folder.mkdir(parents=True, exist_ok=True)
        name = os.path.basename(job.get("name") or job_id) or job_id
        files = [f for f in job.get("files") or [] if isinstance(f, dict) and f.get("path")]
        if files:
            plan = _torrent_plan(folder, files)
            if not plan:
                self.on_event("error", f"Copying {name} from {dev.name}: nothing to copy")
                return
            (first, dest), rest = plan[0], plan[1:]
            copy = Copy(job_id, dest, dest.with_name(dest.name + ".part"), file=first, rest=rest)
        else:
            final = _free_name(folder / name)
            copy = Copy(job_id, final, final.with_name(final.name + ".part"))
        copy.final.parent.mkdir(parents=True, exist_ok=True)
        copy.fh = open(copy.part, "wb")
        self.copies[job_id] = copy
        if not quiet:
            self.on_event("info", f"Copying {name} from {dev.name}")
        if not await dev.link.send_lan(self._file_get(dev, copy)):
            self._drop_copy(job_id)

    @staticmethod
    def _file_get(dev: Device, copy: Copy) -> dict:
        body = {"job_id": copy.job_id, "offset": copy.offset}
        if copy.file is not None:
            body["file"] = copy.file
        return dev.channel.send("file.get", body, eph=True)

    async def _on_chunk(self, dev: Device, body: dict) -> None:
        copy = self.copies.get(body.get("job_id"))
        if copy is None or body.get("file") != copy.file:
            return
        if int(body.get("offset", -1)) != copy.offset:
            # A chunk lost on the way: ask again from where this side is.
            await dev.link.send_lan(self._file_get(dev, copy))
            return
        data = base64.b64decode(body.get("data", ""))
        copy.fh.write(data)
        copy.sha.update(data)
        copy.offset += len(data)

    async def _on_end(self, dev: Device, body: dict) -> None:
        copy = self.copies.get(body.get("job_id"))
        if copy is None or body.get("file") != copy.file:
            return
        ok = int(body.get("size", -1)) == copy.offset and (
            not body.get("sha256") or body["sha256"] == copy.sha.hexdigest())
        copy.fh.close()
        copy.fh = None
        if ok and copy.rest:
            # A torrent: this file is in, on to the next one.
            os.replace(copy.part, copy.final)
            copy.done += 1
            copy.file, copy.final = copy.rest.pop(0)
            copy.part = copy.final.with_name(copy.final.name + ".part")
            copy.final.parent.mkdir(parents=True, exist_ok=True)
            copy.offset = 0
            copy.sha = hashlib.sha256()
            copy.fh = open(copy.part, "wb")
            if not await dev.link.send_lan(self._file_get(dev, copy)):
                self._drop_copy(copy.job_id)
            return
        del self.copies[copy.job_id]
        if ok:
            os.replace(copy.part, copy.final)
            if copy.file is not None:
                top = _torrent_top(copy.final, copy.file)
                dev.copied[copy.job_id] = str(top)
                self.on_event("info", f"Copied {top.name} ({copy.done + 1} files) from {dev.name} to {top.parent}")
            else:
                dev.copied[copy.job_id] = str(copy.final)
                self.on_event("info", f"Copied {copy.final.name} from {dev.name} to {copy.final.parent}")
        else:
            with contextlib.suppress(OSError):
                copy.part.unlink()
            self.on_event("error", f"Copying {copy.final.name} from {dev.name} failed: the file did not match")
        await self._send(dev, "file.done", {"job_id": copy.job_id, "ok": ok})

    def _drop_copy(self, job_id: str) -> None:
        copy = self.copies.pop(job_id, None)
        if copy is not None:
            if copy.fh:
                copy.fh.close()
            with contextlib.suppress(OSError):
                copy.part.unlink()

    # ---- what the UIs see ------------------------------------------------------------------
    def rows(self) -> list[dict]:
        out = []
        for dev in self.devices.values():
            if not dev.paired:
                continue
            link = dev.link.state if dev.link else OFFLINE
            for job_id, body in dev.pending.items():
                out.append(self._row(dev, job_id, {**body, "status": "pending"}, link))
            for job_id, job in dev.jobs.items():
                if job_id in dev.removing or job.get("status") == "cancelled":
                    continue
                out.append(self._row(dev, job_id, job, link))
        return out

    def _row(self, dev: Device, job_id: str, job: dict, link: str) -> dict:
        status = job.get("status")
        total = int(job.get("total") or job.get("size") or 0)
        done = int(job.get("done") or 0)
        speed = int(job.get("speed") or 0) if status == "active" else 0
        err = job.get("error") or {}
        copied = dev.copied.get(job_id, "")
        if status == "pending":
            stage = "sent" if link in (LAN, RELAY) else "queued"
        else:
            stage = "accepted"
        return {
            "gid": PREFIX + job_id,
            "engine": ENGINE,
            "status": STATUS.get(status, "waiting") if status != "pending" else "waiting",
            "name": job.get("name") or os.path.basename(str(job.get("url", "")).split("?")[0]) or job_id,
            "isMetadata": False,
            "total": total,
            "completed": done,
            "uploaded": 0,
            "progress": round(done / total * 100, 2) if total else (100.0 if status == "done" else 0.0),
            "downloadSpeed": speed,
            "uploadSpeed": 0,
            "connections": int(job.get("conns") or 0),
            "numSeeders": 0,
            "seeder": False,
            "dir": str(Path(copied).parent) if copied else "",
            "eta": job.get("eta") if speed else None,
            "numFiles": len(job.get("files") or []) or 1,
            "numPieces": 0,
            "pieceLength": 0,
            "isTorrent": False,
            "infoHash": "",
            "errorCode": err.get("code") if status == "error" else None,
            "errorMessage": err.get("message") if status == "error" else None,
            "following": None,
            "followedBy": [],
            "path": copied,
            "firstUri": job.get("url", ""),
            "device": {"id": dev.id, "name": dev.name or dev.id, "link": link},
            # Torrent rows stay plain rows here: the phone has no peers or pieces to show.
            "remote": {"stage": stage, "folder": job.get("folder", ""), "path": job.get("path", ""),
                       "kind": job.get("kind") or "",
                       "addedBy": job.get("added_by", self.me.id if status == "pending" else ""),
                       "mine": job.get("added_by", self.me.id) == self.me.id,
                       "copied": bool(copied), "copying": job_id in self.copies,
                       "canCopy": status == "done" and link == LAN},
        }

    def detail(self, gid: str) -> dict:
        dev, job_id = self._locate(gid)
        job = dev.jobs.get(job_id) or {**dev.pending.get(job_id, {}), "status": "pending"}
        row = self._row(dev, job_id, job, dev.link.state if dev.link else OFFLINE)
        return {"status": {"gid": gid, "status": row["status"], "totalLength": str(row["total"]),
                           "completedLength": str(row["completed"]), "dir": row["dir"]},
                "files": [], "uris": [{"uri": row["firstUri"], "status": "used"}] if row["firstUri"] else [],
                "options": {}, "servers": [], "peers": [], "pieceMap": "",
                "remote": {**row["remote"], "device": row["device"], "job": job}}

    def _device_state(self, dev: Device) -> dict:
        link = dev.link.state if dev.link else OFFLINE
        return {"id": dev.id, "name": dev.name or dev.id, "paired": dev.paired, "link": link,
                "online": link in (LAN, RELAY), "lan": dev.lan, "relay": dev.relay,
                "lastSeen": dev.last_seen, "pairedAt": dev.paired_at, "agent": dev.agent,
                "jobs": len(dev.jobs) + len(dev.pending),
                "error": dev.error or (dev.link.last_error if dev.link and link == OFFLINE else "")}

    def public_state(self) -> dict:
        return {"enabled": self.enabled and self._started, "id": self.me.id if self.me else "",
                "autoCopy": self.auto_copy,
                "devices": [self._device_state(d) for d in self.devices.values()]}


def _free_name(path: Path) -> Path:
    if not path.exists() and not path.with_name(path.name + ".part").exists():
        return path
    stem, suffix = path.stem, path.suffix
    for n in range(1, 1000):
        candidate = path.with_name(f"{stem} ({n}){suffix}")
        if not candidate.exists() and not candidate.with_name(candidate.name + ".part").exists():
            return candidate
    return path.with_name(f"{stem} ({uuid.uuid4().hex[:6]}){suffix}")


def _torrent_plan(folder: Path, files: list[dict]) -> list[tuple[str, Path]]:
    """Where each of a torrent's files goes: under `folder`, its own folder (the
    torrent's name, made unique once) when it has one, as on the phone."""
    plan: list[tuple[str, Path]] = []
    tops: dict[str, Path] = {}
    for f in files:
        path = str(f["path"])
        parts = [p for p in path.replace("\\", "/").split("/") if p]
        if not parts or any(p in (".", "..") for p in parts):
            continue
        if len(parts) == 1:
            plan.append((path, _free_name(folder / parts[0])))
            continue
        top = tops.get(parts[0])
        if top is None:
            top = tops[parts[0]] = _free_dir(folder / parts[0])
        plan.append((path, top.joinpath(*parts[1:])))
    return plan


def _free_dir(path: Path) -> Path:
    if not path.exists():
        return path
    for n in range(1, 1000):
        candidate = path.with_name(f"{path.name} ({n})")
        if not candidate.exists():
            return candidate
    return path.with_name(f"{path.name} ({uuid.uuid4().hex[:6]})")


def _torrent_top(final: Path, file: str) -> Path:
    """The torrent's own folder from one of its copied files (or the file itself)."""
    depth = len([p for p in file.replace("\\", "/").split("/") if p])
    return final if depth <= 1 else final.parents[depth - 2]
