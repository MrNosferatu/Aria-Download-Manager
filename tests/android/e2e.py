"""End to end against the real Android agent (the AB Download Manager fork) in an emulator.

Started by tests/android/run.sh, which installs the app and pairs it through its UI.
The manager (in-process, as tests/test_remote.py runs it), a relay and a web server
run on this machine; the app reaches them at 10.0.2.2, the manager reaches the app's
LAN server through `adb forward`. RELAY_URL (as the emulator sees it) and
RELAY_TOKEN use another relay, e.g. the deployed one through an SSH tunnel.
"""

from __future__ import annotations

import asyncio
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import time
from pathlib import Path

import yaml
from aiohttp import web

ROOT = Path(__file__).resolve().parent.parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "relay"))
os.environ["XDG_DATA_HOME"] = tempfile.mkdtemp(prefix="adm-e2e-data-")

from aria_download_manager.api import create_app  # noqa: E402
from aria_download_manager.config import DEFAULTS, Config  # noqa: E402

DEFAULTS["torrent"]["engine"] = "aria2"
import adm_relay  # noqa: E402
from tests.fake_aria2 import serve  # noqa: E402
from tests.harness import IPCSession, ManagerRunner, check, free_port, summary, wait_for  # noqa: E402

ADB = os.path.expanduser("~/Android/Sdk/platform-tools/adb")
PKG = "com.abdownloadmanager.debug"
WORK = Path(os.environ.get("E2E_DIR", "/tmp/adm-android-e2e"))
RELAY_PORT = int(os.environ.get("RELAY_PORT", "17340"))
WEB_PORT = int(os.environ.get("WEB_PORT", "17341"))
LAN_FWD = int(os.environ.get("LAN_FWD", "17339"))
RELAY_TOKEN = os.environ.get("RELAY_TOKEN", "")
RELAY_URL = os.environ.get("RELAY_URL", "")  # e.g. wss://adm.example.org/adm/relay: use that one instead


def adb(*args: str) -> str:
    return subprocess.run([ADB, *args], capture_output=True, text=True, timeout=60).stdout


async def wait_file(path: Path, timeout: float = 600) -> str:
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if path.exists() and path.read_text().strip():
            return path.read_text().strip()
        await asyncio.sleep(0.5)
    raise TimeoutError(path)


def bencode(v) -> bytes:
    if isinstance(v, int):
        return b"i%de" % v
    if isinstance(v, str):
        v = v.encode()
    if isinstance(v, bytes):
        return b"%d:%s" % (len(v), v)
    if isinstance(v, list):
        return b"l" + b"".join(map(bencode, v)) + b"e"
    return b"d" + b"".join(bencode(k) + bencode(v[k]) for k in sorted(v)) + b"e"


def make_torrent(name: str, content: dict[str, bytes], web_seed: str) -> bytes:
    """A multi-file torrent whose only source is an HTTP web seed (BEP 19): the
    phone downloads real torrent data with no peers and no internet."""
    piece = 64 * 1024
    blob = b"".join(content.values())
    pieces = b"".join(hashlib.sha1(blob[i:i + piece]).digest() for i in range(0, len(blob), piece))
    info = {"name": name, "piece length": piece, "pieces": pieces,
            # paths inside the torrent's folder: its name is not repeated in them
            "files": [{"length": len(d), "path": p.split("/")[1:]} for p, d in content.items()]}
    return bencode({"info": info, "url-list": [web_seed], "announce": "http://127.0.0.1:1/announce"})


async def web_server(files: dict[str, bytes], seeded: dict[str, bytes]) -> web.AppRunner:
    async def seed(request: web.Request):
        data = seeded.get(request.match_info["path"])
        if data is None:
            raise web.HTTPNotFound()
        start, end = 0, len(data) - 1
        if rng := request.headers.get("Range"):
            a, _, b = rng.split("=")[1].partition("-")
            start, end = int(a), int(b) if b else len(data) - 1
        body = data[start:end + 1]
        resp = web.Response(body=body, status=206 if rng else 200)
        resp.headers["Accept-Ranges"] = "bytes"
        if rng:
            resp.headers["Content-Range"] = f"bytes {start}-{end}/{len(data)}"
        return resp

    async def handle(request: web.Request):
        name = request.match_info["name"]
        if name not in files:
            raise web.HTTPNotFound()
        if name.startswith("private") and request.headers.get("Cookie") != "session=ok":
            raise web.HTTPForbidden()
        data = files[name]
        start = 0
        if rng := request.headers.get("Range"):
            start = int(rng.split("=")[1].split("-")[0])
        resp = web.StreamResponse(status=206 if start else 200)
        resp.content_length = len(data) - start
        resp.headers["Accept-Ranges"] = "bytes"
        if start:
            resp.headers["Content-Range"] = f"bytes {start}-{len(data) - 1}/{len(data)}"
        await resp.prepare(request)
        delay = float(os.environ.get("WEB_DELAY", "0.25"))
        for i in range(start, len(data), 64 * 1024):
            await resp.write(data[i:i + 64 * 1024])
            if delay and name.startswith("slow"):
                await asyncio.sleep(delay)
        await resp.write_eof()
        return resp

    app = web.Application()
    app.router.add_get("/f/{name}", handle)
    app.router.add_get("/seed/{path:.+}", seed)
    runner = web.AppRunner(app)
    await runner.setup()
    await web.TCPSite(runner, "0.0.0.0", WEB_PORT).start()
    return runner


async def main_async() -> None:
    WORK.mkdir(parents=True, exist_ok=True)
    for f in WORK.glob("*.flag"):
        f.unlink()
    tmp = Path(tempfile.mkdtemp(prefix="adm-e2e-"))
    files = {"small.bin": os.urandom(300_000), "private.bin": os.urandom(120_000),
             "slow.bin": os.urandom(4_000_000), "offline.bin": os.urandom(90_000)}
    show = {"Show/s1/e1.mkv": os.urandom(700_000), "Show/s1/e2.mkv": os.urandom(450_000),
            "Show/extras/skip.txt": os.urandom(90_000)}
    files["show.torrent"] = make_torrent("Show", show, f"http://10.0.2.2:{WEB_PORT}/seed/")
    web_runner = await web_server(files, show)
    base = f"http://10.0.2.2:{WEB_PORT}/f"

    relay_runner = None
    if not RELAY_URL:
        relay_app = adm_relay.create_app(str(tmp / "relay.db"))
        relay_runner = web.AppRunner(relay_app)
        await relay_runner.setup()
        await web.TCPSite(relay_runner, "0.0.0.0", RELAY_PORT).start()
    # The relay as the phone sees it: this machine's LAN address, which this
    # machine reaches as well (a link the phone hands over is used as is).
    from aria_download_manager.remote import join as joinmod
    host_ip = (joinmod.lan_addresses() or ["10.0.2.2"])[0]
    relay_phone = RELAY_URL or f"ws://{host_ip}:{RELAY_PORT}{adm_relay.PATH}"
    (WORK / "relay_phone.txt").write_text(relay_phone)

    rpc_port = free_port()
    httpd, _fake = serve(rpc_port, secret="s")
    config_path = tmp / "config.yaml"
    config_path.write_text(yaml.safe_dump({
        "server": {"socket": str(tmp / "manager.sock")},
        "poll_interval": 0.25,
        "aria2": {"managed": False, "rpc": {"host": "127.0.0.1", "port": rpc_port, "secret": "s"},
                  "options": {"dir": str(tmp / "downloads")}},
        "history": {"enabled": False},
        "rules_enabled": False,
        "remote": {"copy_dir": str(tmp / "copies"), "auto_copy": True},
    }))
    cfg = Config(config_path)
    app = create_app(cfg)
    runner = ManagerRunner(app)
    task = asyncio.create_task(runner.serve())
    try:
        async with IPCSession(cfg.get("server.socket")) as ipc:
            async def call(method, path, body=None, timeout=150):
                res = await ipc.call(method, path, body, timeout=timeout)
                return res.status, await res.json()

            def snap():
                return app.state.store.snapshot

            def row(gid):
                return next((d for d in snap().get("downloads", []) if d["gid"] == gid), None)

            def device():
                devices = (snap().get("remote") or {}).get("devices") or []
                return devices[0] if devices else {}

            check("manager came up", await wait_for(lambda: runner.started, 30))
            (WORK / "ready.flag").write_text("1")
            print("waiting for the pairing link in", WORK / "link.txt", flush=True)
            link = await wait_file(WORK / "link.txt")
            # 10.0.2.2 is this machine as the emulator sees it; here it is localhost.
            link = link.replace("10.0.2.2", "127.0.0.1")
            print("pairing (accept on the phone)…", flush=True)
            (WORK / "pairing.flag").write_text("1")
            status, body = await call("POST", "/api/remote/pair", {"link": link})
            check("paired with the phone", status == 200 and body.get("device", {}).get("paired"), str(body))
            check("the phone shows on the LAN",
                  await wait_for(lambda: device().get("link") == "lan", 30), str(device()))

            # ---- a download with cookies -------------------------------------------------
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/private.bin", "target": "phone", "filename": "private.bin",
                "cookie": "session=ok", "referer": "http://example.org/"})
            check("sent to the phone", status == 200 and str((body.get("gids") or [""])[0]).startswith("rm-"), str(body))
            gid = (body.get("gids") or [None])[0]
            check("finished on the phone", await wait_for(lambda: (row(gid) or {}).get("status") == "complete", 90),
                  str(row(gid)))
            r = row(gid) or {}
            copied = (r.get("remote") or {}).get("copied")
            check("copied back over the LAN", await wait_for(
                lambda: bool(((row(gid) or {}).get("remote") or {}).get("copied")), 60), str(row(gid)))
            path = ((row(gid) or {}).get("remote") or {}).get("path") or ""
            got = next((tmp / "copies").glob("private*"), None)
            check("the copy matches the original", got is not None and got.read_bytes() == files["private.bin"],
                  str(got))

            # ---- a torrent, two of its three files, copied back as its folder ---------------
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/show.torrent", "target": "phone",
                "torrentFiles": ["Show/s1/e1.mkv", "Show/s1/e2.mkv"]})
            tgid = (body.get("gids") or [None])[0]
            check("a torrent sent to the phone", status == 200 and str(tgid).startswith("rm-"), str(body))
            check("…downloaded there (web seed)", await wait_for(
                lambda: (row(tgid) or {}).get("status") == "complete", 120), str(row(tgid)))
            check("…only the chosen files counted", (row(tgid) or {}).get("total") == 1_150_000
                  and (row(tgid) or {}).get("numFiles") == 2, str(row(tgid)))
            check("…its folder copied back", await wait_for(
                lambda: bool(((row(tgid) or {}).get("remote") or {}).get("copied")), 60), str(row(tgid)))
            top = Path((row(tgid) or {}).get("path") or tmp / "none")
            got = sorted(str(p.relative_to(top)) for p in top.rglob("*") if p.is_file()) if top.is_dir() else []
            check("…with the chosen files intact", got == ["s1/e1.mkv", "s1/e2.mkv"]
                  and (top / "s1/e1.mkv").read_bytes() == show["Show/s1/e1.mkv"]
                  and (top / "s1/e2.mkv").read_bytes() == show["Show/s1/e2.mkv"], f"{top} {got}")
            status, body = await call("DELETE", f"/api/download/{tgid}?delete_files=true")
            check("…removed with its files", status == 200 and await wait_for(lambda: row(tgid) is None, 30), str(body))
            left = subprocess.run([ADB, "shell", "find /sdcard/Download -path '*Show/s1*'"],
                                  capture_output=True, text=True)
            check("…gone from the phone too", await wait_for(lambda: not subprocess.run(
                [ADB, "shell", "find /sdcard/Download -path '*Show/s1/*'"], capture_output=True, text=True).stdout.strip(), 15),
                  left.stdout)

            # ---- optional: a real magnet, its metadata from the swarm ----------------------
            # E2E_MAGNET=magnet:?… (a well-seeded legal torrent): the phone asks DHT and
            # the trackers for the metadata, then downloads; stopped once data flows.
            if os.environ.get("E2E_MAGNET"):
                status, body = await call("POST", "/api/intake/add", {
                    "url": os.environ["E2E_MAGNET"], "target": "phone"})
                mgid = (body.get("gids") or [None])[0]
                check("a magnet sent to the phone", status == 200 and str(mgid).startswith("rm-"), str(body))
                check("…its metadata from the swarm", await wait_for(
                    lambda: (row(mgid) or {}).get("total", 0) > 0, 240), str(row(mgid)))
                check("…and data flowing", await wait_for(
                    lambda: (row(mgid) or {}).get("completed", 0) > 0, 240), str(row(mgid)))
                status, body = await call("DELETE", f"/api/download/{mgid}?delete_files=true")
                check("…removed with its files", status == 200 and await wait_for(lambda: row(mgid) is None, 30),
                      str(body))

            # ---- refused without the cookie -----------------------------------------------
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/private.bin", "target": "phone", "filename": "nocookie.bin"})
            gid2 = (body.get("gids") or [None])[0]
            check("a refused download shows the error", await wait_for(
                lambda: (row(gid2) or {}).get("status") == "error", 90), str(row(gid2)))
            check("…as http_403", (row(gid2) or {}).get("errorCode") == "http_403", str(row(gid2)))
            status, body = await call("DELETE", f"/api/download/{gid2}")
            check("removing it", status == 200, str(body))
            check("…goes from the list", await wait_for(lambda: row(gid2) is None, 30))

            # ---- pause / resume of a slow one --------------------------------------------
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/slow.bin", "target": "phone", "filename": "slow.bin"})
            gid3 = (body.get("gids") or [None])[0]
            check("slow one runs", await wait_for(lambda: (row(gid3) or {}).get("status") == "active", 60),
                  str(row(gid3)))
            check("progress arrives", await wait_for(lambda: ((row(gid3) or {}).get("completed") or 0) > 0, 30),
                  str(row(gid3)))
            status, body = await call("POST", f"/api/download/{gid3}/pause")
            check("pause", status == 200, str(body))
            check("…paused on the phone", await wait_for(lambda: (row(gid3) or {}).get("status") == "paused", 30),
                  str(row(gid3)))
            status, body = await call("POST", f"/api/download/{gid3}/resume")
            check("resume", status == 200, str(body))
            check("…finishes", await wait_for(lambda: (row(gid3) or {}).get("status") == "complete", 180),
                  str(row(gid3)))
            got = None
            if await wait_for(lambda: bool(((row(gid3) or {}).get("remote") or {}).get("copied")), 90):
                got = next((tmp / "copies").glob("slow*"), None)
            check("resumed file copied back intact", got is not None and got.read_bytes() == files["slow.bin"],
                  str(row(gid3)))

            # ---- the phone away from the network: through the relay only -----------------
            (WORK / "lan_off.flag").write_text("1")
            print("cutting the LAN (adb forward removed)", flush=True)
            # Removing the forward keeps open sockets: restarting adb closes them.
            adb("kill-server")
            adb("start-server")
            check("falls back to the relay", await wait_for(lambda: device().get("link") == "relay", 90),
                  str(device()))
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/offline.bin", "target": "phone", "filename": "relayed.bin"})
            gid4 = (body.get("gids") or [None])[0]
            check("a download through the relay finishes",
                  await wait_for(lambda: (row(gid4) or {}).get("status") == "complete", 90), str(row(gid4)))
            check("…not copied off the LAN", not ((row(gid4) or {}).get("remote") or {}).get("copied"))

            # ---- phone off: held on the relay ---------------------------------------------
            print("phone off: killing the app", flush=True)
            adb("shell", "am", "force-stop", PKG)
            check("the phone goes away", await wait_for(lambda: device().get("link") in ("mailbox", "offline"), 120),
                  str(device()))
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/small.bin", "target": "phone", "filename": "held.bin"})
            gid5 = (body.get("gids") or [None])[0]
            await asyncio.sleep(3)
            check("held while the phone is off", (row(gid5) or {}).get("status") == "waiting", str(row(gid5)))
            print("phone on again", flush=True)
            adb("shell", "monkey", "-p", PKG, "-c", "android.intent.category.LAUNCHER", "1")
            adb("forward", f"tcp:{LAN_FWD}", "tcp:7339")
            check("delivered and finished once the phone is back",
                  await wait_for(lambda: (row(gid5) or {}).get("status") == "complete", 180), str(row(gid5)))
            check("back on the LAN", await wait_for(lambda: device().get("link") == "lan", 90), str(device()))
            check("held one copied back", await wait_for(
                lambda: bool(((row(gid5) or {}).get("remote") or {}).get("copied")), 90), str(row(gid5)))

            # ---- unpair from the computer --------------------------------------------------
            dev_id = device().get("id")
            status, body = await call("DELETE", f"/api/remote/device/{dev_id}")
            check("unpairing", status == 200, str(body))

            # ---- pairing from the computer's QR code -----------------------------------------
            async def join_state():
                return (await call("GET", "/api/remote/join"))[1]

            async def joined():
                return (await join_state()).get("state") == "paired"

            def open_on_phone(link: str) -> None:
                # As the camera or Lens would hand it over (the in-app scanner
                # calls the same joinComputer).
                adb("shell", f"am start -a android.intent.action.VIEW -d '{link}'")

            await asyncio.sleep(2)
            status, shown = await call("POST", "/api/remote/join")
            check("a QR code to show, with this machine's LAN address",
                  status == 200 and shown.get("lan") and shown.get("svg", "").startswith("<svg"), str(shown)[:300])
            open_on_phone(shown["link"])
            check("the phone pairs from it over the LAN, accepting on its own",
                  await wait_for(joined, 60), str(await join_state()))
            check("the re-paired phone shows on the LAN",
                  await wait_for(lambda: device().get("link") == "lan", 60), str(device()))
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/small.bin", "target": "phone", "filename": "after-qr.bin"})
            gid6 = (body.get("gids") or [None])[0]
            check("a download after pairing by QR finishes",
                  await wait_for(lambda: (row(gid6) or {}).get("status") == "complete", 90), str(row(gid6)))

            status, _ = await call("DELETE", f"/api/remote/device/{device().get('id')}")
            await asyncio.sleep(2)
            joinmod.lan_addresses = lambda: []  # as if on another network
            await call("POST", "/api/remote/settings", {"relay": relay_phone, "relay_token": RELAY_TOKEN})
            status, shown = await call("POST", "/api/remote/join")
            check("a relay-only QR code", status == 200 and not shown.get("lan") and shown.get("relay"),
                  str(shown)[:300])
            open_on_phone(shown["link"])
            check("the phone pairs from it through the relay (pair.offer)",
                  await wait_for(joined, 90), str(await join_state()))
            check("and is reachable", await wait_for(lambda: device().get("link") in ("lan", "relay"), 60),
                  str(device()))
            status, body = await call("DELETE", f"/api/remote/device/{device().get('id')}")
            (WORK / "done.flag").write_text("1")
    finally:
        runner.stop()
        task.cancel()
        await web_runner.cleanup()
        if relay_runner:
            await relay_runner.cleanup()
        httpd.shutdown()
    summary()


if __name__ == "__main__":
    asyncio.run(main_async())
