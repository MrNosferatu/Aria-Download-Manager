"""How the manager reaches one phone: the LAN first, the relay otherwise.

docs/protocol/remote-agent.md §4, §5. The manager only ever dials out.

Both links carry the same frames, ``{"t": "env", "env": {...}}``. The relay
link is kept up whenever a relay is configured, even while the LAN works: it
is where the phone's messages wait while this computer was off, and it tells
whether the phone is online at all. Sending prefers the LAN.

The relay keeps one connection per identity (the newest wins), and every
phone is reached as this computer's one identity: so there is one
:class:`RelayHub` per relay, shared by the phones on it, which hands each
phone's envelopes to its :class:`Link` and the rest (a phone pairing from a
QR code) to whoever listens for strangers.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import logging
from typing import Awaitable, Callable

import aiohttp

from .protocol import Identity, b64, unb64

log = logging.getLogger(__name__)

LAN_PATH = "/adm"
CONNECT_TIMEOUT = 4.0
#: While on the relay, how often to look for the phone on the LAN again.
LAN_RETRY = 20.0
RELAY_RETRY_MAX = 60.0

#: Link states, as the UIs show them.
LAN, RELAY, MAILBOX, OFFLINE = "lan", "relay", "mailbox", "offline"


class RelayHub:
    """This computer's one connection to one relay, shared by every phone on it."""

    def __init__(self, me: Identity, url: str, token: str = ""):
        self.me = me
        self.url = url
        self.token = token
        self.links: dict[str, "Link"] = {}
        #: Envelopes from senders no Link is for: ``(env) -> awaitable``.
        self.strangers: Callable[[dict], Awaitable[None]] | None = None
        self.on_change: Callable[[], None] = lambda: None
        self._ws: aiohttp.ClientWebSocketResponse | None = None
        self._session: aiohttp.ClientSession | None = None
        self._task: asyncio.Task | None = None
        self.online: set[str] = set()
        self.last_error = ""

    @property
    def connected(self) -> bool:
        return self._ws is not None and not self._ws.closed

    @property
    def wanted(self) -> bool:
        return bool(self.links) or self.strangers is not None

    def start(self) -> None:
        if self._task is None:
            self._session = aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=None))
            self._task = asyncio.create_task(self._loop())

    async def stop(self) -> None:
        if self._task is not None:
            self._task.cancel()
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await self._task
            self._task = None
        if self._ws is not None:
            with contextlib.suppress(Exception):
                await self._ws.close()
            self._ws = None
        if self._session is not None:
            await self._session.close()
            self._session = None

    async def add(self, link: "Link") -> None:
        self.links[link.phone_id] = link
        self.start()
        if self.connected:
            with contextlib.suppress(ConnectionError, RuntimeError):
                await self._ws.send_str(json.dumps({"t": "watch", "ids": [link.phone_id]}))
            await link._relay_up()

    def remove(self, link: "Link") -> None:
        if self.links.get(link.phone_id) is link:
            del self.links[link.phone_id]

    async def send(self, frame: str) -> bool:
        ws = self._ws
        if ws is None or ws.closed:
            return False
        try:
            await ws.send_str(frame)
            return True
        except (ConnectionError, RuntimeError):
            return False

    async def _loop(self) -> None:
        delay = 1.0
        while True:
            try:
                ws = await asyncio.wait_for(self._session.ws_connect(
                    self.url, heartbeat=30, max_msg_size=2 * 1024 * 1024), CONNECT_TIMEOUT * 2)
                if not await self._auth(ws):
                    await ws.close()
                    raise ConnectionError(self.last_error or "relay refused us")
            except (aiohttp.ClientError, asyncio.TimeoutError, OSError, ConnectionError) as exc:
                self.last_error = f"relay: {exc or type(exc).__name__}"
                for link in list(self.links.values()):
                    link.last_error = self.last_error
                await asyncio.sleep(delay)
                delay = min(RELAY_RETRY_MAX, delay * 2)
                continue
            delay = 1.0
            self._ws = ws
            self.online = set()
            if self.links:
                await ws.send_str(json.dumps({"t": "watch", "ids": list(self.links)}))
            self.on_change()
            for link in list(self.links.values()):
                link.on_change()
            try:
                for link in list(self.links.values()):
                    await link._relay_up()
                await self._read(ws)
            finally:
                self._ws = None
                self.online = set()
                self.on_change()
                for link in list(self.links.values()):
                    link.on_change()
            await asyncio.sleep(1.0)

    async def _auth(self, ws) -> bool:
        challenge = await ws.receive_json(timeout=CONNECT_TIMEOUT * 2)
        nonce = unb64(challenge["nonce"])
        await ws.send_json({"t": "auth", "pk": b64(self.me.pk), "sig": b64(self.me.sign(nonce)),
                            "token": self.token})
        answer = await ws.receive_json(timeout=CONNECT_TIMEOUT * 2)
        if answer.get("t") != "ok":
            self.last_error = f"relay: {answer.get('message') or 'denied'}"
            return False
        return True

    async def _read(self, ws) -> None:
        async for msg in ws:
            if msg.type != aiohttp.WSMsgType.TEXT:
                continue
            try:
                frame = json.loads(msg.data)
            except ValueError:
                continue
            kind = frame.get("t") if isinstance(frame, dict) else None
            if kind == "env" and isinstance(frame.get("env"), dict):
                env = frame["env"]
                link = self.links.get(env.get("from"))
                handled = False
                try:
                    if link is not None:
                        await link.on_env(env, RELAY)
                        handled = True
                    elif self.strangers is not None:
                        await self.strangers(env)
                        handled = True
                except Exception as exc:  # noqa: BLE001 - one bad message must not drop the link
                    log.warning("remote: message from %s failed: %s", env.get("from"), exc)
                    handled = True
                if handled and env.get("id"):
                    # Handled: the relay may forget it (stored or not).
                    await ws.send_str(json.dumps({"t": "del", "ids": [env["id"]]}))
            elif kind == "presence" and isinstance(frame.get("id"), str):
                phone = frame["id"]
                if frame.get("online"):
                    self.online.add(phone)
                else:
                    self.online.discard(phone)
                if (link := self.links.get(phone)) is not None:
                    link._presence(bool(frame.get("online")))
            elif kind == "full":
                if (link := self.links.get(frame.get("to"))) is not None:
                    link.last_error = "the phone's mailbox on the relay is full"
                    link.on_change()


class Link:
    """The connections to one paired phone.

    ``on_env(env, via)`` gets every envelope from the phone; ``on_up(via)`` is
    called when a connection comes up (time to resend and resync)."""

    def __init__(self, me: Identity, phone_id: str, *, lan: str = "",
                 hub: RelayHub | None = None,
                 on_env: Callable[[dict, str], Awaitable[None]],
                 on_up: Callable[[str], Awaitable[None]],
                 on_change: Callable[[], None] = lambda: None):
        self.me = me
        self.phone_id = phone_id
        self.lan = lan
        self.hub = hub
        self.on_env = on_env
        self.on_up = on_up
        self.on_change = on_change
        self._lan_ws: aiohttp.ClientWebSocketResponse | None = None
        self._session: aiohttp.ClientSession | None = None
        self._tasks: list[asyncio.Task] = []
        self._lan_wake = asyncio.Event()
        self.last_error = ""

    @property
    def phone_online_relay(self) -> bool:
        return self.hub is not None and self.phone_id in self.hub.online

    # ---- state ----------------------------------------------------------------
    @property
    def state(self) -> str:
        if self._lan_ws is not None and not self._lan_ws.closed:
            return LAN
        if self.hub is not None and self.hub.connected:
            return RELAY if self.phone_online_relay else MAILBOX
        return OFFLINE

    def set_lan(self, address: str) -> None:
        """The phone told us its current LAN address: try it now."""
        if address and address != self.lan:
            self.lan = address
            self._lan_wake.set()

    def poke_lan(self) -> None:
        self._lan_wake.set()

    # ---- lifecycle --------------------------------------------------------------
    def start(self) -> None:
        if self._tasks:
            return
        self._session = aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=None))
        self._tasks = [asyncio.create_task(self._lan_loop())]
        if self.hub is not None:
            self._tasks.append(asyncio.create_task(self.hub.add(self)))

    async def stop(self) -> None:
        if self.hub is not None:
            self.hub.remove(self)
        for task in self._tasks:
            task.cancel()
        for task in self._tasks:
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await task
        self._tasks = []
        if self._lan_ws is not None:
            with contextlib.suppress(Exception):
                await self._lan_ws.close()
        self._lan_ws = None
        if self._session is not None:
            await self._session.close()
            self._session = None

    # ---- relay (through the hub) ----------------------------------------------------
    async def _relay_up(self) -> None:
        self.on_change()
        await self.on_up(RELAY)

    def _presence(self, online: bool) -> None:
        self.on_change()
        if online:
            # It just came back: its LAN address may work again too.
            self._lan_wake.set()

    # ---- sending ------------------------------------------------------------------
    async def send(self, env: dict) -> str | None:
        """Put one envelope on the best link. Returns the link used, or None.

        Through the relay it is delivered at once or kept in the phone's
        mailbox; with no link at all it waits (unacked) for the next one."""
        frame = json.dumps({"t": "env", "env": env}, separators=(",", ":"))
        ws = self._lan_ws
        if ws is not None and not ws.closed:
            try:
                await ws.send_str(frame)
                return LAN
            except (ConnectionError, RuntimeError):
                pass
        if self.hub is not None and await self.hub.send(frame):
            return RELAY
        return None

    async def send_lan(self, env: dict) -> bool:
        """LAN only (copy back)."""
        ws = self._lan_ws
        if ws is None or ws.closed:
            return False
        try:
            await ws.send_str(json.dumps({"t": "env", "env": env}, separators=(",", ":")))
            return True
        except (ConnectionError, RuntimeError):
            return False

    # ---- LAN --------------------------------------------------------------------------
    async def _lan_loop(self) -> None:
        while True:
            if self.lan:
                try:
                    ws = await asyncio.wait_for(self._session.ws_connect(
                        f"ws://{self.lan}{LAN_PATH}", heartbeat=20,
                        max_msg_size=4 * 1024 * 1024), CONNECT_TIMEOUT)
                except (aiohttp.ClientError, asyncio.TimeoutError, OSError) as exc:
                    self.last_error = f"LAN {self.lan}: {exc or type(exc).__name__}"
                else:
                    self._lan_ws = ws
                    self.on_change()
                    try:
                        await self.on_up(LAN)
                        await self._read(ws, LAN)
                    finally:
                        self._lan_ws = None
                        self.on_change()
            self._lan_wake.clear()
            with contextlib.suppress(asyncio.TimeoutError):
                await asyncio.wait_for(self._lan_wake.wait(), LAN_RETRY)

    # ---- reading (LAN) --------------------------------------------------------------
    async def _read(self, ws, via: str) -> None:
        async for msg in ws:
            if msg.type != aiohttp.WSMsgType.TEXT:
                continue
            try:
                frame = json.loads(msg.data)
            except ValueError:
                continue
            if isinstance(frame, dict) and frame.get("t") == "env" and isinstance(frame.get("env"), dict):
                env = frame["env"]
                if env.get("from") != self.phone_id:
                    continue
                try:
                    await self.on_env(env, via)
                except Exception as exc:  # noqa: BLE001 - one bad message must not drop the link
                    log.warning("remote: message from %s failed: %s", self.phone_id, exc)
