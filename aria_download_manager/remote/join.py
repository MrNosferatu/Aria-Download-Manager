"""Pairing from a QR code: the computer shows it, the phone scans it.

A computer cannot scan, so the usual way round (the phone shows its pairing
link, the computer reads it) needs the link carried over by hand. Here the
computer shows an ``adm-join`` QR instead, naming itself and a one-time
secret; the phone scans it and hands its own pairing link back, with the
secret, over one of two ways in:

- the LAN: while the QR is shown, the manager listens on ``remote.join_port``
  (the only time it listens on the network at all), for one POST /adm/join;
- the relay: a ``pair.offer`` envelope addressed to this computer, for when
  the two are not on one network (needs a relay: ``remote.relay``, or the one
  a paired phone uses).

From there it is the usual pairing (pair.request, encrypted, with the
phone's code); the phone accepts on its own, because the request comes from
the computer it just scanned. docs/protocol/remote-agent.md §6.
"""

from __future__ import annotations

import asyncio
import contextlib
import hmac
import ipaddress
import json
import logging
import secrets
import socket
import subprocess
import time
from typing import TYPE_CHECKING
from urllib.parse import quote

from aiohttp import web

from .. import qr
from .protocol import Channel, ProtocolError, b64, sender_pk

if TYPE_CHECKING:
    from .engine import RemoteEngine

log = logging.getLogger(__name__)

JOIN_TTL = 300.0
JOIN_PORT = 7340
JOIN_PATH = "/adm/join"


def lan_addresses() -> list[str]:
    """This computer's private IPv4 addresses, the one the default route uses first."""
    found: list[str] = []
    with contextlib.suppress(OSError):
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.connect(("192.0.2.1", 9))  # no packet is sent: only picks the route
            found.append(s.getsockname()[0])
    with contextlib.suppress(OSError, subprocess.SubprocessError, ValueError):
        out = subprocess.run(["ip", "-4", "-j", "addr"], capture_output=True, text=True, timeout=3).stdout
        for iface in json.loads(out or "[]"):
            name = iface.get("ifname", "")
            if name == "lo" or name.startswith(("docker", "br-", "virbr", "veth")):
                continue
            for info in iface.get("addr_info", []):
                if info.get("family") == "inet" and info.get("local") not in found:
                    found.append(info["local"])
    usable = []
    for addr in found:
        with contextlib.suppress(ValueError):
            ip = ipaddress.ip_address(addr)
            if ip.is_private and not ip.is_loopback and not ip.is_link_local:
                usable.append(addr)
    return usable[:4]


class JoinDesk:
    """At most one QR on show at a time, and what became of it."""

    def __init__(self, engine: RemoteEngine):
        self.engine = engine
        self.secret = ""
        self.expires = 0.0
        self.state = "idle"  # idle, waiting, pairing, paired, failed, expired, cancelled
        self.error = ""
        self.device: dict | None = None
        self.link = ""
        self.svg = ""
        self.lan: list[str] = []
        self.via_relay = False
        self._runner: web.AppRunner | None = None
        self._hub = None
        self._timer: asyncio.Task | None = None
        self._pairing: asyncio.Task | None = None

    # ---- settings --------------------------------------------------------------------
    def _relay(self) -> tuple[str, str]:
        url = str(self.engine._setting("relay", "") or "").strip()
        token = str(self.engine._setting("relay_token", "") or "").strip()
        if url:
            return url, token
        # None set here: the relay a paired phone already uses.
        for dev in self.engine.devices.values():
            if dev.paired and dev.relay:
                return dev.relay, dev.token
        return "", ""

    def status(self) -> dict:
        if self.state == "waiting" and time.time() > self.expires:
            self.state = "expired"
        out = {"state": self.state, "error": self.error, "device": self.device,
               "expires": self.expires, "lan": self.lan, "relay": self.via_relay}
        if self.state == "waiting":
            out.update(link=self.link, svg=self.svg)
        return out

    # ---- showing a QR -------------------------------------------------------------------
    async def start(self) -> dict:
        await self.stop("cancelled")
        eng = self.engine
        self.secret = secrets.token_urlsafe(16)
        self.expires = time.time() + JOIN_TTL
        self.state, self.error, self.device = "waiting", "", None

        self.lan = []
        addrs = lan_addresses()
        if addrs:
            port = await self._listen(int(eng._setting("join_port", JOIN_PORT) or JOIN_PORT))
            if port:
                self.lan = [f"{a}:{port}" for a in addrs]
        url, token = self._relay()
        self.via_relay = bool(url)
        if url:
            self._hub = eng.hub(url, token)
            self._hub.strangers = self._on_stranger
            self._hub.start()
        if not self.lan and not self.via_relay:
            await self.stop("failed")
            self.error = "no way in for the phone: no network address here, and no relay set"
            return self.status()

        pk = b64(eng.me.pk).replace("+", "-").replace("/", "_").rstrip("=")
        parts = [f"id={eng.me.id}", f"pk={pk}"]
        if self.lan:
            parts.append("lan=" + quote(",".join(self.lan), safe=""))
        if url:
            parts.append("relay=" + quote(url, safe=""))
            if token:
                parts.append("token=" + quote(token, safe=""))
        parts += [f"secret={self.secret}", "name=" + quote(socket.gethostname(), safe="")]
        self.link = "adm-join:1?" + "&".join(parts)
        self.svg = qr.svg(self.link)
        self._timer = asyncio.create_task(self._expire())
        eng.poke()
        return self.status()

    async def stop(self, state: str = "cancelled") -> None:
        if self._timer is not None and self._timer is not asyncio.current_task():
            self._timer.cancel()
        self._timer = None
        if self.state == "waiting":
            self.state = state
        self.secret = ""
        await self._close()

    async def _close(self) -> None:
        if self._runner is not None:
            with contextlib.suppress(Exception):
                await self._runner.cleanup()
            self._runner = None
        if self._hub is not None:
            if self._hub.strangers == self._on_stranger:
                self._hub.strangers = None
            self._hub = None
            await self.engine._drop_idle_hubs()

    async def _expire(self) -> None:
        await asyncio.sleep(max(0.0, self.expires - time.time()))
        if self.state == "waiting":
            await self.stop("expired")
            self.engine.poke()

    async def _listen(self, port: int) -> int:
        app = web.Application(client_max_size=16 * 1024)
        app.router.add_post(JOIN_PATH, self._on_post)
        runner = web.AppRunner(app, access_log=None)
        await runner.setup()
        for attempt in (port, 0):
            try:
                site = web.TCPSite(runner, "0.0.0.0", attempt)
                await site.start()
            except OSError:
                continue
            self._runner = runner
            server = site._server  # the port really bound, when asked for any
            sockets = getattr(server, "sockets", None) or []
            return sockets[0].getsockname()[1] if sockets else attempt
        await runner.cleanup()
        return 0

    # ---- the phone answering ------------------------------------------------------------
    async def _on_post(self, request: web.Request) -> web.Response:
        try:
            body = await request.json()
        except (ValueError, UnicodeDecodeError):
            return web.json_response({"ok": False, "error": "not JSON"}, status=400)
        if not isinstance(body, dict):
            return web.json_response({"ok": False, "error": "not an object"}, status=400)
        error = self._take(str(body.get("secret", "")), str(body.get("link", "")))
        if error:
            return web.json_response({"ok": False, "error": error}, status=403)
        return web.json_response({"ok": True, "name": socket.gethostname()})

    async def _on_stranger(self, env: dict) -> None:
        pk = sender_pk(env)
        if pk is None:
            return
        ch = Channel(self.engine.me, pk)
        try:
            ready, acks = ch.receive(env)
        except ProtocolError:
            return
        hub = self._hub
        for ack in acks:
            if hub is not None:
                await hub.send(json.dumps({"t": "env", "env": ack}, separators=(",", ":")))
        for payload in ready:
            if payload.get("type") != "pair.offer":
                continue
            body = payload.get("body") or {}
            link = str(body.get("link", ""))
            from .engine import RemoteError, parse_pair_link
            try:
                if parse_pair_link(link)["pk"] != pk:
                    continue  # a link for another phone than the one speaking
            except RemoteError:
                continue
            self._take(str(body.get("secret", "")), link)

    def _take(self, secret: str, link: str) -> str:
        """The phone's link with the right secret: pair with it. Else why not."""
        if self.state != "waiting" or not self.secret:
            return "no QR code is shown on this computer"
        if time.time() > self.expires:
            return "the QR code expired"
        if not hmac.compare_digest(secret.encode(), self.secret.encode()):
            return "wrong secret"
        self.secret = ""  # single use
        self.state = "pairing"
        self._pairing = asyncio.create_task(self._pair(link))
        return ""

    async def _pair(self, link: str) -> None:
        from .engine import RemoteError
        try:
            self.device = await self.engine.pair(link)
            self.state = "paired"
        except RemoteError as exc:
            self.state, self.error = "failed", exc.message
        except Exception as exc:  # noqa: BLE001 - said on the page, not lost
            log.exception("remote: pairing from a QR code failed")
            self.state, self.error = "failed", str(exc)
        if self._timer is not None:
            self._timer.cancel()
            self._timer = None
        await self._close()
        self.engine.poke()
