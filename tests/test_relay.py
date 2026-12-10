"""The VPS relay for the remote Android agent (relay/adm_relay.py).

    python3 tests/test_relay.py

Runs the relay in-process on a free port and talks to it the way the manager
and the agent do. Needs aiohttp and PyNaCl.
"""

from __future__ import annotations

import asyncio
import base64
import json
import sys
import tempfile
import time
import uuid
from pathlib import Path

from aiohttp import ClientSession, WSMsgType, web
from nacl.signing import SigningKey

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "relay"))

import adm_relay  # noqa: E402
from tests.harness import check, free_port, summary  # noqa: E402


class Device:
    def __init__(self, session: ClientSession, url: str, key: SigningKey | None = None):
        self.session, self.url = session, url
        self.key = key or SigningKey.generate()
        self.id = adm_relay.device_id(bytes(self.key.verify_key))
        self.ws = None

    async def connect(self, token: str = "", sign_with: SigningKey | None = None) -> dict:
        self.ws = await self.session.ws_connect(self.url)
        challenge = await self.ws.receive_json(timeout=5)
        nonce = base64.b64decode(challenge["nonce"])
        signer = sign_with or self.key
        await self.ws.send_json({
            "t": "auth", "token": token,
            "pk": base64.b64encode(bytes(self.key.verify_key)).decode(),
            "sig": base64.b64encode(signer.sign(nonce).signature).decode()})
        return await self.ws.receive_json(timeout=5)

    async def send(self, to: str, eph: bool = False, sender: str | None = None, box: str = "x") -> str:
        msg_id = str(uuid.uuid4())
        await self.ws.send_json({"t": "env", "env": {
            "v": 1, "from": sender or self.id, "to": to, "id": msg_id, "seq": 1,
            "eph": eph, "nonce": "n", "box": box}})
        return msg_id

    async def recv(self, timeout: float = 1.0) -> dict | None:
        try:
            msg = await self.ws.receive(timeout=timeout)
        except asyncio.TimeoutError:
            return None
        return json.loads(msg.data) if msg.type == WSMsgType.TEXT else None

    async def recv_all(self, timeout: float = 0.5) -> list[dict]:
        out = []
        while (frame := await self.recv(timeout)) is not None:
            out.append(frame)
        return out

    async def close(self) -> None:
        if self.ws is not None:
            await self.ws.close()


async def serve(db: str, settings: adm_relay.Settings) -> tuple[web.AppRunner, str]:
    app = adm_relay.create_app(db, settings)
    runner = web.AppRunner(app)
    await runner.setup()
    port = free_port()
    await web.TCPSite(runner, "127.0.0.1", port).start()
    return runner, f"http://127.0.0.1:{port}{adm_relay.PATH}"


def env_ids(frames: list[dict]) -> list[str]:
    return [f["env"]["id"] for f in frames if f.get("t") == "env"]


async def main_async() -> None:
    check("device id is 16 lowercase base32 chars",
          len(adm_relay.device_id(b"k" * 32)) == 16 and adm_relay.device_id(b"k" * 32).islower())

    tmp = Path(tempfile.mkdtemp(prefix="adm-relay-test-"))
    db = str(tmp / "mail.db")
    runner, url = await serve(db, adm_relay.Settings(max_messages=3))
    async with ClientSession() as session:
        phone, desk = Device(session, url), Device(session, url)

        # ---- auth -------------------------------------------------------------
        ok = await phone.connect()
        check("a signed challenge is accepted and names the device",
              ok == {"t": "ok", "id": phone.id}, str(ok))
        bad = Device(session, url)
        denied = await bad.connect(sign_with=SigningKey.generate())
        check("a signature from another key is refused", denied.get("t") == "denied", str(denied))
        await bad.close()

        # ---- live routing -----------------------------------------------------
        await desk.connect()
        sent = await desk.send(phone.id)
        got = await phone.recv()
        check("an envelope reaches an online device as sent",
              got and got["env"]["id"] == sent and got["env"]["from"] == desk.id, str(got))
        await desk.send(phone.id, sender=phone.id)
        err = await desk.recv()
        check("an envelope claiming another sender is refused",
              err and err.get("t") == "error" and "from" in err.get("message", ""), str(err))
        check("and never delivered", await phone.recv(0.3) is None)

        # ---- presence ---------------------------------------------------------
        await desk.ws.send_json({"t": "watch", "ids": [phone.id]})
        p = await desk.recv()
        check("watch answers with presence now", p == {"t": "presence", "id": phone.id, "online": True}, str(p))
        await phone.close()
        p = await desk.recv()
        check("and on change", p == {"t": "presence", "id": phone.id, "online": False}, str(p))

        # ---- mailbox ----------------------------------------------------------
        stored = [await desk.send(phone.id), await desk.send(phone.id)]
        await desk.send(phone.id, eph=True)
        await desk.send(phone.id)  # third stored message: at the cap of 3
        over = await desk.send(phone.id)
        full = await desk.recv()
        check("a full mailbox tells the sender", full and full.get("t") == "full" and full.get("id") == over, str(full))

        phone = Device(session, url, phone.key)
        await phone.connect()
        frames = await phone.recv_all()
        ids = env_ids(frames)
        check("stored mail is delivered on connect, in order",
              ids[:2] == stored and len(ids) == 3, str(ids))
        check("progress ticks for an offline device were dropped",
              not any(f["env"].get("eph") for f in frames if f.get("t") == "env"))
        presence = await desk.recv()
        check("the watcher sees it come back", presence and presence.get("online") is True, str(presence))

        await phone.close()
        phone = Device(session, url, phone.key)
        await phone.connect()
        check("undeleted mail is delivered again", len(env_ids(await phone.recv_all())) == 3)
        await phone.ws.send_json({"t": "del", "ids": ids})
        await asyncio.sleep(0.2)
        await phone.close()
        phone = Device(session, url, phone.key)
        await phone.connect()
        check("deleted mail is gone", env_ids(await phone.recv_all()) == [])

        # ---- a second connection of the same device replaces the first --------
        again = Device(session, url, phone.key)
        await again.connect()
        await asyncio.sleep(0.2)
        check("the older connection is closed", phone.ws.closed or (await phone.recv(0.5)) is None)
        sent = await desk.send(phone.id)
        got = await again.recv()
        check("and mail goes to the newer one", got and got["env"]["id"] == sent, str(got))
        await again.close()
        await desk.close()
    await runner.cleanup()

    # ---- survives a restart; expiry -----------------------------------------
    runner, url = await serve(db, adm_relay.Settings())
    async with ClientSession() as session:
        a, b = Device(session, url), Device(session, url)
        await a.connect()
        kept = await a.send(b.id)
        await a.close()
    await runner.cleanup()
    runner, url = await serve(db, adm_relay.Settings())
    async with ClientSession() as session:
        b2 = Device(session, url, b.key)
        await b2.connect()
        check("mail survives a relay restart", env_ids(await b2.recv_all()) == [kept])
        await b2.close()
    await runner.cleanup()

    box = adm_relay.Mailbox(db)
    box.db.execute("UPDATE mail SET created = ?", (time.time() - 8 * 86400,))
    box.db.commit()
    check("mail older than the TTL expires", box.expire(7 * 86400) >= 1 and box.waiting(b.id) == [])
    box.close()

    # ---- shared token ---------------------------------------------------------
    runner, url = await serve(":memory:", adm_relay.Settings(token="s3cret"))
    async with ClientSession() as session:
        d = Device(session, url)
        check("with a token set, a client without it is refused", (await d.connect()).get("t") == "denied")
        await d.close()
        d = Device(session, url)
        check("and one with it is let in", (await d.connect(token="s3cret")).get("t") == "ok")
        await d.close()
    await runner.cleanup()


def main() -> int:
    asyncio.run(main_async())
    return summary()


if __name__ == "__main__":
    sys.exit(main())
