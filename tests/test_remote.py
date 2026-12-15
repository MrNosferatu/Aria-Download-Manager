"""Downloads sent to a phone: the manager, the relay and a fake agent together.

    python3 tests/test_remote.py

The relay runs in-process, the phone is tests/fake_agent.py (it really
downloads, from a local web server), the manager is driven through its socket
the way the UIs drive it.
"""

from __future__ import annotations

import asyncio
import os
import sys
import tempfile
from pathlib import Path

import yaml
from aiohttp import web

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "relay"))
os.environ["XDG_DATA_HOME"] = tempfile.mkdtemp(prefix="aria-download-manager-test-data-")

from aria_download_manager.api import create_app  # noqa: E402
from aria_download_manager.config import DEFAULTS, Config  # noqa: E402

DEFAULTS["torrent"]["engine"] = "aria2"
import adm_relay  # noqa: E402
from tests.fake_agent import FakeAgent  # noqa: E402
from tests.fake_aria2 import serve  # noqa: E402
from tests.harness import IPCSession, ManagerRunner, check, free_port, summary, wait_for  # noqa: E402


async def web_server(files: dict[str, bytes]) -> tuple[web.AppRunner, str]:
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
        return web.Response(body=data[start:], status=206 if start else 200)

    app = web.Application()
    app.router.add_get("/f/{name}", handle)
    runner = web.AppRunner(app)
    await runner.setup()
    port = free_port()
    await web.TCPSite(runner, "127.0.0.1", port).start()
    return runner, f"http://127.0.0.1:{port}/f"


async def main_async() -> None:
    tmp = Path(tempfile.mkdtemp(prefix="adm-remote-test-"))
    files = {"small.bin": os.urandom(300_000), "private.bin": os.urandom(120_000),
             "big.bin": os.urandom(3_000_000), "later.bin": os.urandom(50_000),
             "relayed.bin": os.urandom(70_000)}
    web_runner, base = await web_server(files)

    relay_app = adm_relay.create_app(str(tmp / "relay.db"))
    relay_runner = web.AppRunner(relay_app)
    await relay_runner.setup()
    relay_port = free_port()
    await web.TCPSite(relay_runner, "127.0.0.1", relay_port).start()
    relay_url = f"http://127.0.0.1:{relay_port}{adm_relay.PATH}"

    agent = FakeAgent(tmp / "phone", relay=relay_url)
    await agent.start(free_port())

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
        "remote": {"copy_dir": str(tmp / "copies")},
    }))
    cfg = Config(config_path)
    app = create_app(cfg)
    runner = ManagerRunner(app)
    task = asyncio.create_task(runner.serve())
    remote = None
    try:
        async with IPCSession(cfg.get("server.socket")) as ipc:
            async def call(method, path, body=None, timeout=60):
                res = await ipc.call(method, path, body, timeout=timeout)
                return res.status, await res.json()

            def snap():
                return app.state.store.snapshot

            def row(gid):
                return next((d for d in snap().get("downloads", []) if d["gid"] == gid), None)

            def my_id():
                return (snap().get("remote") or {}).get("id")

            def device():
                devices = (snap().get("remote") or {}).get("devices") or []
                return devices[0] if devices else {}

            check("manager came up", await wait_for(lambda: runner.started, 30))
            remote = app.state.remote
            check("the phone engine is there", remote is not None)

            # ---- pairing ---------------------------------------------------------------
            status, body = await call("POST", "/api/remote/pair", {"link": "adm-pair:1?pk=abc"})
            check("a broken pairing link is refused", status == 400, str(body))
            status, body = await call("POST", "/api/remote/pair", {"link": agent.pair_link()})
            check("pairing with the phone's link", status == 200 and body["device"]["paired"], str(body))
            check("the phone knows this computer now", len(agent.managers) == 1)
            check("the device shows on the LAN",
                  await wait_for(lambda: device().get("link") == "lan", 10), str(device()))
            status, body = await call("POST", "/api/remote/pair", {"link": agent.pair_link()})
            check("pairing twice is refused", status == 409, str(body))

            # ---- a download sent to the phone -----------------------------------------------
            status, body = await call("POST", "/api/intake/add", {
                "url": f"{base}/private.bin", "cookie": "session=ok", "referer": "https://site/page",
                "target": "phone", "source": "browser"})
            check("the browser's download is sent to the phone", status == 200
                  and body["gids"][0].startswith("rm-"), str(body))
            gid = body["gids"][0]
            check("it shows as a row", await wait_for(lambda: row(gid) is not None, 5))
            check("and finishes on the phone with the browser's cookie",
                  await wait_for(lambda: (row(gid) or {}).get("status") == "complete", 15), str(row(gid)))
            job = next(iter(j for j in agent.jobs.values() if j["name"] == "private.bin"))
            check("the phone has the file", Path(job["path"]).read_bytes() == files["private.bin"])
            check("headers went along", job["headers"].get("Referer") == "https://site/page")
            r = row(gid)
            check("the row names the device and how it is reached",
                  r["engine"] == "remote" and r["device"]["link"] == "lan" and r["total"] == 120_000, str(r))
            check("on the LAN it is copied back here by itself",
                  await wait_for(lambda: (row(gid) or {}).get("remote", {}).get("copied"), 10), str(row(gid)))
            copied = Path(row(gid)["path"])
            check("the copy is the same file", copied.parent == tmp / "copies"
                  and copied.read_bytes() == files["private.bin"], str(copied))

            # ---- a torrent, some of its files, copied back as its folder ---------------------
            magnet = "magnet:?xt=urn:btih:" + "ab" * 20 + "&dn=Show"
            agent.torrents[magnet] = {"Show/s1/e1.mkv": b"one" * 5000, "Show/s1/e2.mkv": b"two" * 5000,
                                      "Show/extras/x.txt": b"skip me"}
            (tmp / "copies" / "Show").mkdir(parents=True, exist_ok=True)  # taken: the copy goes beside it
            status, body = await call("POST", "/api/intake/add", {
                "url": magnet, "target": "phone", "torrentFiles": ["Show/s1/e1.mkv", "Show/s1/e2.mkv"]})
            check("a magnet goes to the phone", status == 200 and body["gids"][0].startswith("rm-"), str(body))
            tgid = body["gids"][0]
            check("as a torrent with the files chosen", await wait_for(
                lambda: [f["path"] for f in agent.jobs.get(tgid[3:], {}).get("files", [])]
                == ["Show/s1/e1.mkv", "Show/s1/e2.mkv"], 5), str(agent.jobs.get(tgid[3:])))
            check("its folder is copied back", await wait_for(
                lambda: (row(tgid) or {}).get("remote", {}).get("copied"), 10), str(row(tgid)))
            top = Path(row(tgid)["path"])
            check("beside the folder already there, with only the chosen files",
                  top == tmp / "copies" / "Show (1)"
                  and sorted(str(p.relative_to(top)) for p in top.rglob("*") if p.is_file()) == ["s1/e1.mkv", "s1/e2.mkv"]
                  and (top / "s1/e2.mkv").read_bytes() == b"two" * 5000, str(top))
            check("the row counts the files", row(tgid)["numFiles"] == 2 and row(tgid)["remote"]["kind"] == "torrent")

            # ---- a phone app from before torrents: told here, not failed there -----------------
            # The phone says hello again as an app from before torrents.
            saved_features = agent.features
            agent.features = ["jobs", "copy"]
            for mid in list(agent.managers):
                await agent.send(mid, "hello", {"name": agent.name, "lan": f"127.0.0.1:{agent.port}",
                                                "version": "fake", "features": agent.features,
                                                "free_bytes": 10**12}, eph=True)
            await asyncio.sleep(1.5)
            status, body = await call("POST", "/api/intake/add", {"url": "magnet:?xt=urn:btih:" + "ef" * 20,
                                                                  "target": device()["id"]})
            check("an old phone app is told it is too old for torrents", status == 409
                  and "too old" in str(body), f"{status} {body}")
            agent.features = saved_features
            for mid in list(agent.managers):
                await agent.send(mid, "hello", {"name": agent.name, "lan": f"127.0.0.1:{agent.port}",
                                                "version": "fake", "features": agent.features,
                                                "free_bytes": 10**12}, eph=True)
            await asyncio.sleep(1.5)

            # ---- "Send downloads to" the phone: the manager routes what nothing chose ---------
            status, body = await call("POST", "/api/remote/settings", {"send_to": device()["id"]})
            check("send_to is saved", status == 200 and body["send_to"] == device()["id"], str(body))
            magnet2 = "magnet:?xt=urn:btih:" + "cd" * 20 + "&dn=Clip"
            agent.torrents[magnet2] = {"Clip.mkv": b"clip" * 1000}
            # What the extension sends with the dialog off: no target, its own folder.
            status, body = await call("POST", "/api/intake/add", {
                "url": magnet2, "dir": "/home/you/Downloads", "cookie": "", "referer": "https://site/",
                "source": "site"})
            check("a captured magnet goes to the phone by itself", status == 200
                  and body["gids"][0].startswith("rm-"), str(body))
            check("…all of it", await wait_for(lambda: [f["path"] for f in agent.jobs.get(body["gids"][0][3:], {})
                                                     .get("files", [])] == ["Clip.mkv"], 5))
            status, body = await call("POST", "/api/downloads", {"url": f"{base}/small.bin"})
            check("so does one added in the manager", status == 200 and body["gids"][0].startswith("rm-"), str(body))
            status, body = await call("POST", "/api/intake/add", {"url": f"{base}/small.bin", "target": "local"})
            check("\"local\" (the dialog's This computer) stays here", status == 200
                  and not body["gids"][0].startswith("rm-"), str(body))
            status, _ = await call("POST", "/api/remote/settings", {"send_to": "nosuchphone"})
            status, body = await call("POST", "/api/intake/add", {"url": f"{base}/small.bin"})
            check("a phone no longer paired does not swallow downloads", status == 200
                  and not body["gids"][0].startswith("rm-")
                  and any("not paired" in (e.get("message") or "") for e in app.state.store.events), str(body))
            await call("POST", "/api/remote/settings", {"send_to": ""})

            # ---- pause, resume, remove -------------------------------------------------------
            os.environ["FAKE_AGENT_DELAY"] = "0.05"
            status, body = await call("POST", "/api/downloads", {"url": f"{base}/big.bin", "target": "phone"})
            big = body["gids"][0]
            check("a long one starts", await wait_for(lambda: (row(big) or {}).get("status") == "active", 10))
            check("progress arrives", await wait_for(lambda: (row(big) or {}).get("completed", 0) > 0, 10))
            status, _ = await call("POST", f"/api/download/{big}/pause")
            check("pause from the desktop", status == 200
                  and await wait_for(lambda: (row(big) or {}).get("status") == "paused", 10), str(row(big)))
            os.environ["FAKE_AGENT_DELAY"] = "0"
            status, _ = await call("POST", f"/api/download/{big}/resume")
            check("resume from the desktop finishes it",
                  await wait_for(lambda: (row(big) or {}).get("status") == "complete", 20), str(row(big)))
            big_job = agent.jobs[big[3:]]
            check("resumed, not restarted: the file is whole",
                  Path(big_job["path"]).read_bytes() == files["big.bin"])
            status, _ = await call("DELETE", f"/api/download/{big}?delete_files=true")
            check("remove with its file", status == 200
                  and await wait_for(lambda: row(big) is None and big[3:] not in agent.jobs, 10))
            check("the file on the phone is gone", not Path(big_job["path"]).exists())
            status, _ = await call("POST", f"/api/download/{gid}/options", {"options": {"split": "2"}})
            check("aria2-only actions are refused for the phone", status == 400)

            # ---- a refused link, then a fresh one -------------------------------------------------
            status, body = await call("POST", "/api/intake/add", {"url": f"{base}/private.bin", "target": "phone",
                                                                  "filename": "again.bin"})
            denied = body["gids"][0]
            check("the site refusing the phone shows as an error",
                  await wait_for(lambda: (row(denied) or {}).get("errorCode") == "http_403", 10), str(row(denied)))
            status, _ = await call("POST", f"/api/download/{denied}/refresh",
                                   {"url": f"{base}/private.bin", "cookie": "session=ok"})
            check("a fresh link with cookies gets it done",
                  status == 200 and await wait_for(lambda: (row(denied) or {}).get("status") == "complete", 10),
                  str(row(denied)))

            # ---- off the LAN: through the relay -------------------------------------------------
            await agent.stop_lan()
            check("the link falls back to the relay",
                  await wait_for(lambda: device().get("link") == "relay", 10), str(device()))
            status, body = await call("POST", "/api/intake/add", {"url": f"{base}/relayed.bin", "target": "phone"})
            relayed = body["gids"][0]
            check("a download goes through the relay",
                  await wait_for(lambda: (row(relayed) or {}).get("status") == "complete", 15), str(row(relayed)))
            check("and arrived that way", ("job.add", "relay") in agent.received)
            check("it is not copied back over the relay", not row(relayed)["remote"]["copied"])
            status, body = await call("POST", f"/api/download/{relayed}/copy")
            check("copying back on request is refused away from the LAN", status == 409, str(body))

            # ---- phone offline: stored on the relay ---------------------------------------------
            await agent.go_offline()
            check("the phone shows as unreachable (mail waits on the relay)",
                  await wait_for(lambda: device().get("link") == "mailbox", 10), str(device()))
            status, body = await call("POST", "/api/intake/add", {"url": f"{base}/later.bin", "target": "phone"})
            later = body["gids"][0]
            await asyncio.sleep(0.5)
            check("it waits as queued", (row(later) or {}).get("remote", {}).get("stage") == "queued"
                  and row(later)["status"] == "waiting", str(row(later)))
            await agent.go_online(lan=False)
            check("the phone picks it up when it comes back, and finishes it",
                  await wait_for(lambda: (row(later) or {}).get("status") == "complete", 15), str(row(later)))
            # Back on the network at a new address, the phone says hello: the
            # manager tries the LAN again at once.
            agent.port = free_port()
            await agent.start_lan()
            for mid in list(agent.managers):
                await agent.send(mid, "hello", {"name": agent.name, "lan": f"127.0.0.1:{agent.port}",
                                                "version": "fake", "features": agent.features,
                                                "free_bytes": 10**12}, eph=True)
            check("back on the LAN, the link switches back",
                  await wait_for(lambda: device().get("link") == "lan", 10), str(device()))
            check("and what finished meanwhile is copied back",
                  await wait_for(lambda: (row(later) or {}).get("remote", {}).get("copied")
                                 and (row(relayed) or {}).get("remote", {}).get("copied"), 10),
                  f"{row(later)} {row(relayed)}")

            # ---- the phone's other desktops' downloads are shown too -----------------------------
            other = FakeAgent(tmp / "unused")  # only for its key: a second desktop
            agent.managers[other.me.id] = __import__(
                "aria_download_manager.remote.protocol", fromlist=["Channel"]).Channel(agent.me, other.me.pk)
            agent.jobs["feed" * 8] = {"job_id": "feed" * 8, "added_by": other.me.id, "name": "theirs.iso",
                                      "url": "https://x/theirs.iso", "headers": {}, "folder": "",
                                      "path": str(tmp / "phone" / "theirs.iso"), "status": "paused",
                                      "error": None, "total": 10, "done": 5}
            await agent._state(agent.jobs["feed" * 8])
            check("a download another desktop sent is listed",
                  await wait_for(lambda: row("rm-" + "feed" * 8) is not None, 5))
            check("marked as not ours", row("rm-" + "feed" * 8)["remote"]["mine"] is False)

            # ---- settings -----------------------------------------------------------------------
            status, body = await call("POST", "/api/remote/settings", {"auto_copy": False, "folder": "ADM"})
            check("settings are saved", status == 200 and body["auto_copy"] is False and body["folder"] == "ADM"
                  and await wait_for(lambda: (snap().get("remote") or {}).get("autoCopy") is False, 5), str(body))
            status, _ = await call("POST", "/api/remote/settings", {"auto_copy": "yes"})
            check("a bad setting is refused", status == 400)
            status, body = await call("POST", "/api/downloads", {"url": f"{base}/small.bin", "target": "phone"})
            small = body["gids"][0]
            check("the phone folder setting is used",
                  await wait_for(lambda: (row(small) or {}).get("status") == "complete", 10)
                  and agent.jobs[small[3:]]["folder"] == "ADM", str(row(small)))
            await asyncio.sleep(0.5)
            check("with auto copy off, nothing comes back by itself", not row(small)["remote"]["copied"])
            status, _ = await call("POST", f"/api/download/{small}/copy")
            check("copy on request", status == 200
                  and await wait_for(lambda: (row(small) or {}).get("remote", {}).get("copied"), 10))

            # ---- pairing from a QR code the computer shows ---------------------------------------
            from aria_download_manager.remote import join as joinmod
            joinmod.lan_addresses = lambda: ["127.0.0.1"]  # the test's only network
            status, shown = await call("POST", "/api/remote/join")
            check("a QR code to scan", status == 200 and shown["state"] == "waiting"
                  and shown["link"].startswith("adm-join:1?") and shown["svg"].startswith("<svg"), str(shown)[:300])
            check("it names a way in over the LAN and the relay (a paired phone's)",
                  shown["lan"] and shown["relay"], str(shown)[:300])
            stranger = FakeAgent(tmp / "phone-x")
            await stranger.start(free_port())
            bad = shown["link"].replace("secret=", "secret=x")
            check("a wrong secret is refused", await stranger.join(bad) == 403)
            await stranger.stop()

            second = FakeAgent(tmp / "phone2", relay=relay_url, name="Second phone")
            await second.start(free_port())
            check("the phone hands its link over the LAN", await second.join(shown["link"]) == 200)

            async def join_state():
                return (await call("GET", "/api/remote/join"))[1]

            async def paired_now():
                return (await join_state())["state"] == "paired"
            check("and is paired, accepting on its own", await wait_for(paired_now, 15), str(await join_state()))
            check("the second phone knows this computer", my_id() in second.managers)
            check("the QR code is single use, and the listener is gone once paired",
                  await second.join(shown["link"]) is None)

            third = FakeAgent(tmp / "phone3", relay=relay_url, name="Third phone")
            await third.start(free_port())
            await asyncio.sleep(0.5)  # on the relay
            _, shown = await call("POST", "/api/remote/join")
            await third.join(shown["link"], via="relay")
            check("over the relay too (pair.offer)", await wait_for(paired_now, 15), str(await join_state()))
            names = lambda: sorted(d["name"] for d in (snap().get("remote") or {}).get("devices") or [])
            check("three phones listed", await wait_for(lambda: len(names()) == 3, 5), str(names()))
            relays = (snap().get("remote") or {}).get("relays", len(remote.hubs) if remote else None)
            check("one relay connection for all of them", relays == 1, str(relays))
            await second.stop_lan()
            await third.stop_lan()
            state_of = lambda n: next((d for d in (snap().get("remote") or {}).get("devices") or []
                                       if d["name"] == n), {}).get("link")
            check("both newer phones reachable through the one relay connection, steadily",
                  await wait_for(lambda: state_of("Second phone") == "relay"
                                 and state_of("Third phone") == "relay", 15)
                  and not await wait_for(lambda: state_of("Second phone") != "relay"
                                         or state_of("Third phone") != "relay", 4),
                  f"{state_of('Second phone')} {state_of('Third phone')}")
            status, body = await call("POST", "/api/downloads", {"url": f"{base}/small.bin", "target": third.me.id})
            check("a download reaches a phone through the shared relay connection", status == 200
                  and await wait_for(lambda: (row(body["gids"][0]) or {}).get("status") == "complete", 15),
                  str(row(body["gids"][0]) if status == 200 else body))
            _, shown = await call("POST", "/api/remote/join")
            _, stopped = await call("DELETE", "/api/remote/join")
            check("a QR code can be put away", stopped["state"] == "cancelled" and "svg" not in stopped)
            for extra in (second, third):
                await call("DELETE", f"/api/remote/device/{extra.me.id}")
                await extra.stop()
            check("back to the one phone", await wait_for(lambda: len(names()) == 1, 5), str(names()))

            # ---- persistence and unpairing --------------------------------------------------------
            state_file = Path(os.environ["XDG_DATA_HOME"]) / "aria-download-manager" / "remote" / "state.json"
            check("pairing is saved", await wait_for(lambda: state_file.exists(), 5))
            me = my_id()
            status, _ = await call("DELETE", f"/api/remote/device/{device()['id']}")
            check("unpair", status == 200 and not (snap().get("remote") or {}).get("devices")
                  or await wait_for(lambda: not (snap().get("remote") or {}).get("devices"), 5))
            check("the phone forgot this computer too",
                  await wait_for(lambda: me not in agent.managers, 5))
            check("its rows are gone", await wait_for(
                lambda: not any(d.get("engine") == "remote" for d in snap().get("downloads", [])), 5))
    finally:
        runner.stop()
        await asyncio.wait_for(task, 20)
        await agent.stop()
        await relay_runner.cleanup()
        await web_runner.cleanup()
        httpd.shutdown()


def main() -> int:
    asyncio.run(main_async())
    return summary()


if __name__ == "__main__":
    sys.exit(main())
