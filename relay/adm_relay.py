#!/usr/bin/env python3
"""Relay for the remote Android agent (docs/protocol/remote-agent.md §5).

Runs on a VPS. The manager and the agent both dial out to it; it routes their
envelopes and keeps them in a mailbox while the receiver is offline. Payloads
are end-to-end encrypted: the relay only ever sees device ids, message ids and
sizes.

    python3 adm_relay.py --port 7340 --db /var/lib/adm-relay/mail.db

Put it behind a TLS reverse proxy (Caddy, nginx) at wss://<host>/adm/relay, or
give --cert/--key. Needs aiohttp and PyNaCl, nothing else.
"""

from __future__ import annotations

import argparse
import asyncio
import base64
import hashlib
import hmac
import json
import logging
import os
import sqlite3
import ssl
import time
from dataclasses import dataclass, field
from pathlib import Path

from aiohttp import WSMsgType, web
from nacl.signing import VerifyKey

log = logging.getLogger("adm-relay")

PATH = "/adm/relay"
AUTH_TIMEOUT = 10.0
MAX_ENVELOPE = 1024 * 1024
ID_LEN = 16


def device_id(pk: bytes) -> str:
    """base32(blake2b(pk, 10 bytes)), lowercase, no padding: 16 characters."""
    digest = hashlib.blake2b(pk, digest_size=10).digest()
    return base64.b32encode(digest).decode().lower().rstrip("=")


def _is_id(value) -> bool:
    return isinstance(value, str) and len(value) == ID_LEN and value.isalnum()


@dataclass
class Settings:
    ttl: float = 7 * 86400
    max_bytes: int = 50 * 1024 * 1024
    max_messages: int = 10_000
    token: str = ""


# ---------------------------------------------------------------- mailbox
class Mailbox:
    """Envelopes waiting for an offline device. SQLite, one row per envelope."""

    def __init__(self, path: str):
        if path != ":memory:":
            Path(path).parent.mkdir(parents=True, exist_ok=True)
        self.db = sqlite3.connect(path)
        self.db.execute(
            "CREATE TABLE IF NOT EXISTS mail ("
            " seq INTEGER PRIMARY KEY AUTOINCREMENT,"
            " to_id TEXT NOT NULL, msg_id TEXT NOT NULL, from_id TEXT NOT NULL,"
            " created REAL NOT NULL, body TEXT NOT NULL,"
            " UNIQUE (to_id, msg_id))")
        self.db.execute("CREATE INDEX IF NOT EXISTS mail_to ON mail (to_id, seq)")
        self.db.commit()

    def usage(self, to_id: str) -> tuple[int, int]:
        row = self.db.execute(
            "SELECT COUNT(*), COALESCE(SUM(LENGTH(body)), 0) FROM mail WHERE to_id = ?",
            (to_id,)).fetchone()
        return int(row[0]), int(row[1])

    def put(self, to_id: str, msg_id: str, from_id: str, body: str) -> bool:
        """False when the same message is already waiting (a resend)."""
        cur = self.db.execute(
            "INSERT OR IGNORE INTO mail (to_id, msg_id, from_id, created, body)"
            " VALUES (?, ?, ?, ?, ?)", (to_id, msg_id, from_id, time.time(), body))
        self.db.commit()
        return cur.rowcount == 1

    def waiting(self, to_id: str) -> list[str]:
        return [r[0] for r in self.db.execute(
            "SELECT body FROM mail WHERE to_id = ? ORDER BY seq", (to_id,))]

    def delete(self, to_id: str, msg_ids: list[str]) -> int:
        cur = self.db.executemany(
            "DELETE FROM mail WHERE to_id = ? AND msg_id = ?", [(to_id, m) for m in msg_ids])
        self.db.commit()
        return cur.rowcount

    def expire(self, ttl: float) -> int:
        cur = self.db.execute("DELETE FROM mail WHERE created < ?", (time.time() - ttl,))
        self.db.commit()
        return cur.rowcount

    def close(self) -> None:
        self.db.close()


# ---------------------------------------------------------------- relay
@dataclass
class Peer:
    id: str
    ws: web.WebSocketResponse
    #: While the mailbox is being handed over, live envelopes wait here so they
    #: arrive after the stored ones.
    draining: bool = True
    pending: list[str] = field(default_factory=list)
    watching: set[str] = field(default_factory=set)


class Relay:
    def __init__(self, mailbox: Mailbox, settings: Settings):
        self.mailbox = mailbox
        self.settings = settings
        self.peers: dict[str, Peer] = {}

    # ---- helpers ---------------------------------------------------------
    @staticmethod
    async def _send(ws: web.WebSocketResponse, frame: dict | str) -> bool:
        if ws.closed:
            return False
        try:
            await ws.send_str(frame if isinstance(frame, str) else json.dumps(frame))
            return True
        except (ConnectionError, RuntimeError):
            return False

    async def _presence(self, dev: str, online: bool) -> None:
        for peer in list(self.peers.values()):
            if dev in peer.watching:
                await self._send(peer.ws, {"t": "presence", "id": dev, "online": online})

    # ---- one connection ----------------------------------------------------
    async def handle(self, request: web.Request) -> web.WebSocketResponse:
        ws = web.WebSocketResponse(heartbeat=30, max_msg_size=MAX_ENVELOPE + 4096)
        await ws.prepare(request)
        dev = await self._auth(ws)
        if dev is None:
            await ws.close()
            return ws

        old = self.peers.get(dev)
        peer = Peer(dev, ws)
        self.peers[dev] = peer
        if old is not None:
            # The same device again (new network, app restart): the newest wins.
            await old.ws.close(message=b"replaced")
        else:
            await self._presence(dev, True)
        log.info("%s connected (%s)", dev, request.remote)

        await self._drain(peer)
        try:
            async for msg in ws:
                if msg.type != WSMsgType.TEXT:
                    continue
                try:
                    frame = json.loads(msg.data)
                except ValueError:
                    await self._send(ws, {"t": "error", "message": "not JSON"})
                    continue
                if isinstance(frame, dict):
                    await self._frame(peer, frame, msg.data)
        finally:
            if self.peers.get(dev) is peer:
                del self.peers[dev]
                await self._presence(dev, False)
            log.info("%s disconnected", dev)
        return ws

    async def _auth(self, ws: web.WebSocketResponse) -> str | None:
        nonce = os.urandom(32)
        await self._send(ws, {"t": "challenge", "nonce": base64.b64encode(nonce).decode()})
        try:
            msg = await ws.receive(timeout=AUTH_TIMEOUT)
            frame = json.loads(msg.data) if msg.type == WSMsgType.TEXT else {}
            if not isinstance(frame, dict) or frame.get("t") != "auth":
                raise ValueError("expected auth")
            if self.settings.token and not hmac.compare_digest(
                    str(frame.get("token", "")).encode(), self.settings.token.encode()):
                raise ValueError("bad token")
            pk = base64.b64decode(frame["pk"])
            VerifyKey(pk).verify(nonce, base64.b64decode(frame["sig"]))
        except Exception as exc:  # noqa: BLE001 - timeout, bad frame, bad signature: all refusals
            await self._send(ws, {"t": "denied", "message": str(exc) or type(exc).__name__})
            return None
        dev = device_id(pk)
        await self._send(ws, {"t": "ok", "id": dev})
        return dev

    async def _drain(self, peer: Peer) -> None:
        self.mailbox.expire(self.settings.ttl)
        for body in self.mailbox.waiting(peer.id):
            if not await self._send(peer.ws, body):
                return
        # Whatever arrived live meanwhile, in order, then straight through.
        while peer.pending:
            body = peer.pending.pop(0)
            if not await self._send(peer.ws, body):
                return
        peer.draining = False

    async def _frame(self, peer: Peer, frame: dict, raw: str) -> None:
        kind = frame.get("t")
        if kind == "env":
            await self._route(peer, frame.get("env"), raw)
        elif kind == "del":
            ids = [i for i in frame.get("ids") or [] if isinstance(i, str)]
            if ids:
                self.mailbox.delete(peer.id, ids)
        elif kind == "watch":
            ids = {i for i in frame.get("ids") or [] if _is_id(i)}
            peer.watching |= ids
            for dev in ids:
                await self._send(peer.ws, {"t": "presence", "id": dev, "online": dev in self.peers})
        elif kind == "unwatch":
            peer.watching -= set(frame.get("ids") or [])
        else:
            await self._send(peer.ws, {"t": "error", "message": f"unknown frame {kind!r}"})

    async def _route(self, sender: Peer, env, raw: str) -> None:
        if not isinstance(env, dict):
            await self._send(sender.ws, {"t": "error", "message": "env missing"})
            return
        msg_id, to = env.get("id"), env.get("to")
        if env.get("from") != sender.id:
            # Never let a device speak for another.
            await self._send(sender.ws, {"t": "error", "id": msg_id, "message": "from is not you"})
            return
        if not _is_id(to) or not isinstance(msg_id, str) or not msg_id:
            await self._send(sender.ws, {"t": "error", "id": msg_id, "message": "bad to or id"})
            return
        if len(raw) > MAX_ENVELOPE:
            await self._send(sender.ws, {"t": "error", "id": msg_id, "message": "too large"})
            return
        # Forward the frame as the sender wrote it: {"t":"env","env":{...}}.
        target = self.peers.get(to)
        if target is not None:
            if target.draining:
                target.pending.append(raw)
                return
            if await self._send(target.ws, raw):
                return
        if env.get("eph"):
            return  # progress ticks are worthless later
        count, size = self.mailbox.usage(to)
        if count >= self.settings.max_messages or size + len(raw) > self.settings.max_bytes:
            await self._send(sender.ws, {"t": "full", "id": msg_id, "to": to})
            return
        self.mailbox.put(to, msg_id, sender.id, raw)


# ---------------------------------------------------------------- app
def create_app(db: str = ":memory:", settings: Settings | None = None) -> web.Application:
    settings = settings or Settings()
    relay = Relay(Mailbox(db), settings)
    app = web.Application()
    app["relay"] = relay
    app.router.add_get(PATH, relay.handle)
    app.router.add_get("/healthz", lambda _r: web.Response(text="ok"))

    async def expiry(app: web.Application):
        async def loop():
            while True:
                await asyncio.sleep(3600)
                gone = relay.mailbox.expire(settings.ttl)
                if gone:
                    log.info("expired %d message(s)", gone)
        task = asyncio.create_task(loop())
        yield
        task.cancel()
        for peer in list(relay.peers.values()):
            await peer.ws.close(message=b"shutdown")
        relay.mailbox.close()

    app.cleanup_ctx.append(expiry)
    return app


def main(argv: list[str] | None = None) -> None:
    env = os.environ.get
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--host", default=env("ADM_RELAY_HOST", "127.0.0.1"),
                    help="listen address (default 127.0.0.1, behind a TLS proxy)")
    ap.add_argument("--port", type=int, default=int(env("ADM_RELAY_PORT", "7340")))
    ap.add_argument("--db", default=env("ADM_RELAY_DB", "adm-relay.db"))
    ap.add_argument("--ttl-days", type=float, default=float(env("ADM_RELAY_TTL_DAYS", "7")))
    ap.add_argument("--max-mb", type=float, default=float(env("ADM_RELAY_MAX_MB", "50")),
                    help="per-mailbox size cap")
    ap.add_argument("--max-messages", type=int, default=int(env("ADM_RELAY_MAX_MESSAGES", "10000")))
    ap.add_argument("--token", default=env("ADM_RELAY_TOKEN", ""),
                    help="shared secret clients must send; empty = any paired key may connect")
    ap.add_argument("--cert", default=env("ADM_RELAY_CERT", ""))
    ap.add_argument("--key", default=env("ADM_RELAY_KEY", ""))
    args = ap.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")

    settings = Settings(ttl=args.ttl_days * 86400, max_bytes=int(args.max_mb * 1024 * 1024),
                        max_messages=args.max_messages, token=args.token)
    tls = None
    if args.cert:
        tls = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
        tls.load_cert_chain(args.cert, args.key or None)
    web.run_app(create_app(args.db, settings), host=args.host, port=args.port,
                ssl_context=tls, print=None)


if __name__ == "__main__":
    main()
