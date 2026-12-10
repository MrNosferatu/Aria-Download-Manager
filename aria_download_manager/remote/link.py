"""How the manager reaches one phone: the LAN first, the relay otherwise.

docs/protocol/remote-agent.md §4, §5. The manager only ever dials out.

Both links carry the same frames, ``{"t": "env", "env": {...}}``. The relay
link is kept up whenever a relay is configured, even while the LAN works: it
is where the phone's messages wait while this computer was off, and it tells
whether the phone is online at all. Sending prefers the LAN.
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


class Link:
    """The connections to one paired phone.

    ``on_env(env, via)`` gets every envelope from the phone; ``on_up(via)`` is
    called when a connection comes up (time to resend and resync)."""

    def __init__(self, me: Identity, phone_id: str, *, lan: str = "", relay: str = "",
                 token: str = "",
                 on_env: Callable[[dict, str], Awaitable[None]],
                 on_up: Callable[[str], Awaitable[None]],
                 on_change: Callable[[], None] = lambda: None):
        self.me = me
        self.phone_id = phone_id
        self.lan = lan
        self.relay = relay
        self.token = token
        self.on_env = on_env
        self.on_up = on_up
        self.on_change = on_change
        self._lan_ws: aiohttp.ClientWebSocketResponse | None = None
        self._relay_ws: aiohttp.ClientWebSocketResponse | None = None
        self.phone_online_relay = False
        self._session: aiohttp.ClientSession | None = None
        self._tasks: list[asyncio.Task] = []
        self._lan_wake = asyncio.Event()
        self.last_error = ""

    # ---- state ----------------------------------------------------------------
    @property
    def state(self) -> str:
        if self._lan_ws is not None and not self._lan_ws.closed:
            return LAN
        if self._relay_ws is not None and not self._relay_ws.closed:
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
        if self.relay:
            self._tasks.append(asyncio.create_task(self._relay_loop()))

    async def stop(self) -> None:
        for task in self._tasks:
            task.cancel()
        for task in self._tasks:
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await task
        self._tasks = []
        for ws in (self._lan_ws, self._relay_ws):
            if ws is not None:
                with contextlib.suppress(Exception):
                    await ws.close()
        self._lan_ws = self._relay_ws = None
        if self._session is not None:
            await self._session.close()
            self._session = None

    # ---- sending ------------------------------------------------------------------
    async def send(self, env: dict) -> str | None:
        """Put one envelope on the best link. Returns the link used, or None.

        Through the relay it is delivered at once or kept in the phone's
        mailbox; with no link at all it waits (unacked) for the next one."""
        frame = json.dumps({"t": "env", "env": env}, separators=(",", ":"))
        for ws, via in ((self._lan_ws, LAN), (self._relay_ws, RELAY)):
            if ws is None or ws.closed:
                continue
            try:
                await ws.send_str(frame)
                return via
            except (ConnectionError, RuntimeError):
                continue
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

    # ---- relay ---------------------------------------------------------------------
    async def _relay_loop(self) -> None:
        delay = 1.0
        while True:
            try:
                ws = await asyncio.wait_for(self._session.ws_connect(
                    self.relay, heartbeat=30, max_msg_size=2 * 1024 * 1024), CONNECT_TIMEOUT * 2)
                if not await self._relay_auth(ws):
                    await ws.close()
                    raise ConnectionError(self.last_error or "relay refused us")
            except (aiohttp.ClientError, asyncio.TimeoutError, OSError, ConnectionError) as exc:
                self.last_error = f"relay: {exc or type(exc).__name__}"
                await asyncio.sleep(delay)
                delay = min(RELAY_RETRY_MAX, delay * 2)
                continue
            delay = 1.0
            self._relay_ws = ws
            self.phone_online_relay = False
            await ws.send_str(json.dumps({"t": "watch", "ids": [self.phone_id]}))
            self.on_change()
            try:
                await self.on_up(RELAY)
                await self._read(ws, RELAY)
            finally:
                self._relay_ws = None
                self.phone_online_relay = False
                self.on_change()
            await asyncio.sleep(1.0)

    async def _relay_auth(self, ws) -> bool:
        challenge = await ws.receive_json(timeout=CONNECT_TIMEOUT * 2)
        nonce = unb64(challenge["nonce"])
        await ws.send_json({"t": "auth", "pk": b64(self.me.pk), "sig": b64(self.me.sign(nonce)),
                            "token": self.token})
        answer = await ws.receive_json(timeout=CONNECT_TIMEOUT * 2)
        if answer.get("t") != "ok":
            self.last_error = f"relay: {answer.get('message') or 'denied'}"
            return False
        return True

    # ---- reading -------------------------------------------------------------------
    async def _read(self, ws, via: str) -> None:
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
                if env.get("from") != self.phone_id:
                    continue
                try:
                    await self.on_env(env, via)
                except Exception as exc:  # noqa: BLE001 - one bad message must not drop the link
                    log.warning("remote: message from %s failed: %s", self.phone_id, exc)
                if via == RELAY and env.get("id"):
                    # Handled: the relay may forget it (stored or not).
                    await ws.send_str(json.dumps({"t": "del", "ids": [env["id"]]}))
            elif kind == "presence" and frame.get("id") == self.phone_id:
                was = self.phone_online_relay
                self.phone_online_relay = bool(frame.get("online"))
                self.on_change()
                if self.phone_online_relay and not was:
                    # It just came back: its LAN address may work again too.
                    self._lan_wake.set()
            elif kind == "full":
                self.last_error = "the phone's mailbox on the relay is full"
                self.on_change()

