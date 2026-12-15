"""The manager's API: routes and validation by FastAPI, run in-process and served
only over the IPC socket (see ipc.py). Nothing here listens on the network."""

from __future__ import annotations

import asyncio
import contextlib
import base64
import binascii
import os
import re
import signal
import time
from contextlib import asynccontextmanager
from pathlib import Path
from urllib.parse import unquote
from typing import Any, Callable

import aiohttp
from fastapi import Body, FastAPI, HTTPException, Query, Request
from fastapi.responses import JSONResponse
from pydantic import BaseModel, Field

from . import files as filetools
from . import media as mediatools
from .config import Config, stringify
from .mediajobs import MediaJobs
from .history import History
from .ipc import IPCServer, socket_path_for
from .rpc import DETAIL_KEYS, STATUS_KEYS, Aria2Error, Aria2RPC
from .rules import ACTIONS, SPEED_SOURCES, RuleEngine
from .state import Poller, Store, aria2_only, normalize
from .session import KINDS as SESSION_KINDS, Session, matches as kind_matches
from .supervisor import Aria2Supervisor
from .timeline import Timeline
from . import priorities as priority
from . import compositor
from . import qbittorrent as qbt
from . import vpn as vpn_mod
from .finishing import Finisher
from .afterall import AfterAll
from .config import DEFAULT_STATE_DIR
from . import routing as routing_mod
from . import seeding
from . import slowmode
from . import appstart

VERSION = "1.1.1"

# --------------------------------------------------------------------------
# request models
# --------------------------------------------------------------------------
class AddRequest(BaseModel):
    target: str | None = None
    remoteFolder: str | None = None
    uris: list[str] = Field(default_factory=list)
    url: str | None = None
    options: dict[str, Any] = Field(default_factory=dict)
    position: int | None = None
    paused: bool = False
    # False => each URI becomes its own download.
    # True  => all URIs are treated as mirrors of one file.
    mirrors: bool = False


class TorrentRequest(BaseModel):
    data: str  # base64 of the .torrent / .metalink file
    kind: str = "torrent"  # "torrent" | "metalink"
    filename: str | None = None
    uris: list[str] = Field(default_factory=list)
    options: dict[str, Any] = Field(default_factory=dict)
    position: int | None = None
    paused: bool = False


class OptionsRequest(BaseModel):
    options: dict[str, Any]


class PositionRequest(BaseModel):
    pos: int
    how: str = "POS_SET"  # POS_SET | POS_CUR | POS_END


class RulesRequest(BaseModel):
    rules: list[dict[str, Any]] | None = None
    enabled: bool | None = None
    #: aria2 | measured | hybrid — which speed figure rules judge by.
    speed_source: str | None = None


class FilePrioritiesRequest(BaseModel):
    #: file index (aria2's, 1-based) -> 0 skip, 1 normal, 2 high, 3 maximum
    levels: dict[str, int]


class RoutingRequest(BaseModel):
    enabled: bool | None = None
    folders: dict[str, str] | None = None
    extensions: dict[str, list[str]] | None = None


class SelectFilesRequest(BaseModel):
    indices: list[int]


class MediaProbeRequest(BaseModel):
    """Ask what a media URL can be downloaded as.

    The extension sends the manifest URL it saw go past on the network, plus the
    request headers that fetched it — a manifest behind a login needs the same
    cookie the player used, or the probe gets an error page instead.
    """

    url: str
    referer: str | None = None
    cookie: str | None = None
    user_agent: str | None = None
    vpn: str = "auto"
    #: What the response claimed to be, when the sniffer saw it.
    content_type: str | None = None
    title: str | None = None


class MediaDownloadRequest(BaseModel):
    url: str
    #: One of the ids from a probe. Omitted means "the best one".
    variant_id: str | None = None
    #: A probe result may be passed straight back so the server need not refetch.
    variant: dict[str, Any] | None = None
    filename: str | None = None
    dir: str | None = None
    referer: str | None = None
    cookie: str | None = None
    user_agent: str | None = None
    content_type: str | None = None
    title: str | None = None
    vpn: str = "auto"


class BulkRequest(BaseModel):
    """One action applied to a chosen set of downloads.

    Distinct from the /api/global/* endpoints, which always mean *everything*.
    """

    gids: list[str] = Field(default_factory=list)
    #: pause | resume | remove
    action: str
    #: remove only: also delete what the downloads left on disk.
    delete_files: bool = False
    force: bool = False


class HistoryKeyRequest(BaseModel):
    """History keys are filesystem paths, so they travel in the body, not the URL."""

    key: str


class ProbeRequest(BaseModel):
    """What the download dialog asks before showing a link: size, name, kind."""

    url: str
    referer: str | None = None
    cookie: str | None = None
    userAgent: str | None = None
    #: The dialog's VPN choice for this link: auto, on or off.
    vpn: str = "auto"


class VpnRequest(BaseModel):
    enabled: bool | None = None
    folder: str | None = None
    server: str | None = None
    sites: list[str] | None = None


class ColumnRequest(BaseModel):
    title: str
    exact: bool = True
    #: "half", "two-thirds" or "full".
    width: str


class DownloadVpnRequest(BaseModel):
    on: bool


class AfterAllRequest(BaseModel):
    #: "shutdown", "suspend", or "" to do nothing (cancels a countdown too).
    action: str = ""


class PairRequest(BaseModel):
    link: str


class RefreshRequest(BaseModel):
    url: str
    headers: dict[str, str] = Field(default_factory=dict)
    cookie: str | None = None
    referer: str | None = None
    userAgent: str | None = None


class OpenRequest(BaseModel):
    #: Open the containing folder instead of the file itself.
    folder: bool = False
    #: History entry key, for /api/history/open.
    key: str | None = None
    #: One of that entry's recorded files, to open that file (a torrent's).
    file: str | None = None


class HistoryFetchRequest(BaseModel):
    """Fetch files a finished torrent skipped (or lost from disk)."""

    key: str
    #: aria2's 1-based file indices to fetch.
    indices: list[int] = Field(default_factory=list)
    #: Or each file's priority (index -> 0 don't download … 3 maximum), as the
    #: History detail's tree sets them; the chosen ones are those above 0.
    levels: dict[str, int] | None = None


class FloatRequest(BaseModel):
    """One of our windows just opened: float it on a tiling compositor."""

    title: str
    width: int = 0
    height: int = 0
    #: Whole-title match; otherwise the title only has to start so (a browser
    #: appends its own name to a page's title).
    exact: bool = False


class PickFolderRequest(BaseModel):
    start: str = ""
    title: str = "Save downloads to"


class IntakeRequest(BaseModel):
    """Deliberately lenient: the browser extension sends whatever the page gave it."""

    #: A paired phone's id (or "phone" for the only one): download it there.
    target: str | None = None
    #: The folder on the phone, relative to its download folder.
    remoteFolder: str | None = None
    #: A torrent sent to the phone: the files to download there, by their path
    #: in the torrent (the dialog's choice); absent for all of them.
    torrentFiles: list[str] | None = None
    url: str | None = None
    urls: list[str] = Field(default_factory=list)
    filename: str | None = None
    dir: str | None = None
    referer: str | None = None
    cookie: str | None = None
    userAgent: str | None = None
    headers: dict[str, str] | list[str] = Field(default_factory=dict)
    options: dict[str, Any] = Field(default_factory=dict)
    paused: bool = False
    source: str | None = None


# --------------------------------------------------------------------------
# helpers
# --------------------------------------------------------------------------
def clean_options(options: dict[str, Any] | None) -> dict[str, Any]:
    """Drop blanks and coerce everything to aria2's string/list-of-string form."""
    out: dict[str, Any] = {}
    for key, value in (options or {}).items():
        key = str(key).strip().lstrip("-")
        if not key or value is None:
            continue
        if isinstance(value, str) and not value.strip():
            continue
        if isinstance(value, (list, tuple)):
            items = [stringify(v) for v in value if str(v).strip()]
            if items:
                out[key] = items
            continue
        out[key] = stringify(value)
    return out


def remote_gid(gid: str) -> bool:
    return str(gid or "").startswith("rm-")


def _header_dict(lines) -> dict[str, str]:
    out: dict[str, str] = {}
    if isinstance(lines, str):
        lines = [lines]
    for line in lines or []:
        name, _, value = str(line).partition(":")
        if name.strip() and value.strip():
            out[name.strip()] = value.strip()
    return out


def _remote_headers(headers: dict | None, cookie: str | None, referer: str | None,
                    user_agent: str | None) -> dict[str, str]:
    """The request headers the phone replays: the browser's own, cookies and all."""
    out = {str(k): str(v) for k, v in (headers or {}).items() if k and v}
    if cookie:
        out["Cookie"] = cookie
    if referer:
        out["Referer"] = referer
    if user_agent:
        out["User-Agent"] = user_agent
    return out


def _remote_engine(cfg: Config, store: Store, poller: Poller):
    """The phone engine, or None without PyNaCl (the rest of the manager runs on)."""
    try:
        from .remote.engine import RemoteEngine
    except ImportError:
        return None
    return RemoteEngine(cfg, DEFAULT_STATE_DIR,
                        lambda level, message, **kw: store.add_event(level, message, **kw),
                        poke=poller.poke)


def split_uris(*sources: Any) -> list[str]:
    uris: list[str] = []
    for source in sources:
        if not source:
            continue
        candidates = source if isinstance(source, (list, tuple)) else [source]
        for candidate in candidates:
            for line in str(candidate).replace("\r", "\n").split("\n"):
                line = line.strip()
                if line:
                    uris.append(line)
    seen: set[str] = set()
    return [u for u in uris if not (u in seen or seen.add(u))]


FETCHABLE = re.compile(r"^(?:(?:https?|ftps?|sftp)://[^\s/?#]+|magnet:\?\S)", re.I)


def unfetchable(uris: list[str]) -> list[str]:
    """The lines that are not a link aria2 can fetch (http, ftp, sftp, magnet)."""
    return [u for u in uris if not FETCHABLE.match(u)]


def refuse_unfetchable(uris: list[str]) -> None:
    """Refuse the whole list over one bad line, before any of it is added:
    half a list added and an error shown sends the user back to add it again."""
    bad = unfetchable(uris)
    if bad:
        shown = ", ".join(f"“{u[:60]}”" for u in bad[:3]) + (f" and {len(bad) - 3} more" if len(bad) > 3 else "")
        raise HTTPException(400, f"Not a link: {shown}. Nothing was added.")


def piece_map(bitfield: str, num_pieces: int, buckets: int = 256) -> list[int]:
    """Downsample aria2's hex bitfield into 0-100 completion per bucket."""
    if not bitfield or num_pieces <= 0:
        return []
    bits: list[int] = []
    for char in bitfield:
        try:
            nibble = int(char, 16)
        except ValueError:
            continue
        bits.extend((nibble >> shift) & 1 for shift in (3, 2, 1, 0))
    bits = bits[:num_pieces]
    if not bits:
        return []
    buckets = max(1, min(buckets, len(bits)))
    size = len(bits) / buckets
    out: list[int] = []
    for index in range(buckets):
        start = int(index * size)
        end = max(start + 1, int((index + 1) * size))
        chunk = bits[start:end]
        out.append(round(sum(chunk) / len(chunk) * 100))
    return out


def disposition_name(value: str) -> str:
    """The file name in a Content-Disposition header, RFC 5987 form first."""
    star = re.search(r"filename\*\s*=\s*([^;]+)", value, re.I)
    if star:
        raw = star.group(1).strip().strip('"')
        if "''" in raw:
            raw = raw.split("''", 1)[1]
        return os.path.basename(unquote(raw))
    plain = re.search(r'filename\s*=\s*("([^"]*)"|[^;]+)', value, re.I)
    if plain:
        return os.path.basename((plain.group(2) if plain.group(2) is not None
                                 else plain.group(1)).strip())
    return ""


def probe_headers(status: int, headers: Any) -> dict[str, Any]:
    """What a probe learns from a response: size, name, type, resumability."""
    out: dict[str, Any] = {"contentType": headers.get("Content-Type", "")}
    size = None
    total = re.search(r"/(\d+)\s*$", headers.get("Content-Range", ""))
    if total:
        size = int(total.group(1))
    elif status != 206 and headers.get("Content-Length", "").isdigit():
        size = int(headers["Content-Length"])
    out["size"] = size
    out["resumable"] = status == 206 or headers.get("Accept-Ranges", "").lower() == "bytes"
    out["name"] = disposition_name(headers.get("Content-Disposition", ""))
    return out


def magnet_name(uri: str) -> str:
    from urllib.parse import parse_qs, urlsplit

    try:
        return (parse_qs(urlsplit(uri).query).get("dn") or [""])[0]
    except ValueError:
        return ""


def decode_b64(data: str, what: str) -> str:
    payload = data.split(",", 1)[1] if data.startswith("data:") else data
    payload = payload.strip()
    try:
        base64.b64decode(payload, validate=True)
    except (binascii.Error, ValueError) as exc:
        raise HTTPException(400, f"{what} is not valid base64: {exc}") from exc
    return payload


async def run(app: FastAPI, stop: asyncio.Event, started: Callable[[], None] | None = None) -> None:
    """Run the manager until `stop` is set.

    Takes the place of a web server: startup (the socket, aria2c, the poller) and
    shutdown are the app's lifespan, and there are no connections to serve other
    than the ones the socket accepts itself.
    """
    async with app.router.lifespan_context(app):
        if started:
            started()
        await stop.wait()


def _reported_target(wanted: str, paths: list, root: str) -> str:
    """`wanted` if it is one of the reported file paths, or a folder of the
    download's tree: inside its folder `root` and holding one of them."""
    paths = [p for p in paths if p]
    if wanted in paths:
        return wanted
    folder = wanted.rstrip("/")
    base = root.rstrip("/")
    if (folder and base and os.path.normpath(folder) == folder and folder.startswith(base + "/")
            and any(p.startswith(folder + "/") for p in paths)):
        return folder
    raise HTTPException(404, "that file is not part of this download")


# --------------------------------------------------------------------------
# app factory
# --------------------------------------------------------------------------
def create_app(cfg: Config) -> FastAPI:
    rpc = Aria2RPC(
        host=str(cfg.get("aria2.rpc.host", "127.0.0.1")),
        port=int(cfg.get("aria2.rpc.port", 6800)),
        secret=str(cfg.get("aria2.rpc.secret", "")),
    )
    store = Store()
    supervisor = Aria2Supervisor(
        cfg, rpc, lambda level, message, **kw: store.add_event(level, message, **kw)
    )
    engine = RuleEngine(cfg, rpc, store)
    poller = Poller(
        rpc,
        store,
        supervisor,
        engine,
        float(cfg.get("poll_interval", 1.0)),
        float(cfg.get("poll_interval_idle", 5.0)),
    )
    download_only = seeding.DownloadOnly(
        cfg, rpc, lambda level, message, **kw: store.add_event(level, message, **kw))
    router = routing_mod.Router(
        cfg, rpc, lambda level, message, **kw: store.add_event(level, message, **kw))
    # The finish rules' extracting and commands (finishing.py), and the file
    # types they can be limited to, by the same lists sorting uses.
    finisher = Finisher(lambda level, message, **kw: store.add_event(level, message, **kw))
    engine.finisher = finisher
    engine.category_of = router.category_of
    # Shut down or suspend once everything is done: a one-off (afterall.py).
    after_all = AfterAll(cfg, store, finisher,
                         lambda level, message, **kw: store.add_event(level, message, **kw))

    def keep_existing(options: dict) -> dict:
        """With `continue` on, aria2 takes a file already at the path for a
        partial copy and writes the rest on top of it. A file it did not start
        (no .aria2 beside it) is someone else's: keep it, and let aria2 give
        the new download a numbered name instead."""
        resume = options.get("continue", cfg.get("aria2.options.continue", "false"))
        name = str(options.get("out") or "").strip()
        if str(resume).strip().lower() != "true" or not name:
            return options
        folder = str(options.get("dir") or cfg.get("aria2.options.dir") or "")
        path = Path(folder).expanduser() / name
        if path.exists() and not Path(f"{path}.aria2").exists():
            options = {**options, "continue": "false"}
        return options

    def prepare_add(options: dict, uris=None, torrent=None) -> dict:
        prepared = router.apply(download_only.prepare(options), uris=uris, torrent=torrent)
        return prepared if torrent is not None else keep_existing(prepared)

    rpc.prepare_add = prepare_add

    def aria2_view(observer):
        """An observer that acts through aria2's RPC sees aria2's rows only."""
        return lambda snapshot: observer(aria2_only(snapshot))

    # Torrents go to qBittorrent when it is up (see qbittorrent.py).
    qb = qbt.QBEngine(cfg, lambda level, message, **kw: store.add_event(level, message, **kw))
    # Downloads through a VPN, each by its own choice or its site (vpn.py).
    vpn = vpn_mod.Vpn(cfg, DEFAULT_STATE_DIR,
                      lambda level, message, **kw: store.add_event(level, message, **kw))
    qb.prepare_torrent = lambda options, data: router.apply(options, torrent=data)
    # One switch that caps every download's speed, and gives it back (slowmode.py).
    slow = slowmode.SlowMode(cfg, rpc, qb,
                             lambda level, message, **kw: store.add_event(level, message, **kw))
    poller.sources.append(qb.poll)
    # Downloads on a paired phone (remote/): rows like any other engine's.
    remote = _remote_engine(cfg, store, poller)
    if remote is not None:
        poller.remote_sources.append(remote.rows)
        poller.extras["remote"] = remote.public_state
    else:
        poller.extras["remote"] = lambda: {"enabled": False, "devices": [],
                                           "error": "PyNaCl is not installed"}
    # The session pause: transfers halted, every download's state kept (session.py).
    session = Session(DEFAULT_STATE_DIR / "session.json",
                      lambda level, message, **kw: store.add_event(level, message, **kw))
    session.bind(rpc, qb)
    poller.session = session
    poller.extras["session"] = session.public_state
    poller.extras["capturedAt"] = lambda: store.captured_at
    poller.extras["qbittorrent"] = qb.public_state
    poller.observers.append(aria2_view(router.observe))
    poller.observers.append(aria2_view(download_only.observe))
    poller.extras["torrent"] = download_only.public_state
    poller.extras["slowMode"] = slow.public_state
    # A magnet's metadata fetch has done its job the moment the real torrent
    # exists. aria2 keeps the finished husk in its stopped list, where it shows
    # as a completed download whose file is missing; drop it instead.
    cleared_metadata: set[str] = set()

    async def _drop_metadata(gid: str) -> None:
        try:
            await rpc.remove_result(gid)
        except Exception:
            cleared_metadata.discard(gid)  # try again on a later tick

    def forget_metadata(snapshot: dict) -> None:
        live = set()
        for row in snapshot.get("downloads", []):
            live.add(row.get("gid"))
            if not (row.get("isMetadata") and row.get("status") == "complete"):
                continue
            # Only once it has actually produced the torrent download.
            if not row.get("followedBy") or row["gid"] in cleared_metadata:
                continue
            cleared_metadata.add(row["gid"])
            asyncio.get_running_loop().create_task(_drop_metadata(row["gid"]))
        cleared_metadata.intersection_update(live)

    poller.observers.append(aria2_view(forget_metadata))

    # A site that will only hand a file to the browser (a captcha, a login, a
    # link good for one request) answers aria2 with a web page, which aria2
    # then saves under the file's name: a "driver.exe" that is MediaFire's
    # "verify you're human" page. Catch that from the first bytes, stop it,
    # delete the page and say what happened, rather than leave a fake file.
    sniffed: set[str] = set()

    async def _drop_page(row: dict) -> None:
        gid, path = row["gid"], row["path"]
        try:
            await _remove_from_aria2(gid, force=True, purge=True)
        finally:
            await asyncio.to_thread(filetools.delete, [path], [row.get("dir") or os.path.dirname(path)])
            store.add_event(
                "error",
                f"{os.path.basename(path)}: the site sent a web page instead of the file "
                "(usually a captcha, a login or a one-time link). Download it in the browser.",
                gid=gid, url=row.get("firstUri") or "")

    def catch_pages(snapshot: dict) -> None:
        live = set()
        for row in snapshot.get("downloads", []):
            gid = row.get("gid")
            live.add(gid)
            if gid in sniffed or row.get("isTorrent") or row.get("isMetadata"):
                continue
            if row.get("status") not in ("active", "complete") or not row.get("completed"):
                continue
            path = row.get("path") or ""
            if not filetools.expects_binary(path):
                sniffed.add(gid)
                continue
            verdict = filetools.starts_like_html(path)
            if verdict is None:
                continue  # its first bytes are not written yet; look next tick
            sniffed.add(gid)
            if verdict:
                asyncio.get_running_loop().create_task(_drop_page(row))
        sniffed.intersection_update(live)

    poller.observers.append(aria2_view(catch_pages))
    history = History(cfg)
    file_priorities = priority.FilePriorities(
        history.path.parent / "priorities.json", rpc, cfg, download_only,
        lambda level, message, **kw: store.add_event(level, message, **kw))
    download_only.exempt = file_priorities.holding
    poller.observers.append(aria2_view(file_priorities.observe))
    # Before the history, so a recorded download carries its "added" time too.
    timeline = Timeline(history.path.parent / "timeline.json")
    poller.observers.append(timeline.observe)
    poller.observers.append(history.observe)
    poller.observers.append(lambda snapshot: _enrich_history_soon())
    media_jobs = MediaJobs(
        on_event=lambda level, message, **kw: store.add_event(level, message, **kw),
        max_parallel=int(cfg.get("media.max_parallel", 2) or 2),
    )
    # The poller already carries a hook for extra snapshot sections and nothing
    # had used it: media jobs ride along with every state frame, so both
    # front-ends see them without polling anything new.
    poller.extras["media"] = media_jobs.public_state
    poller.extras["vpn"] = vpn.status
    poller.extras["finishing"] = finisher.public_state
    poller.extras["afterAll"] = after_all.status
    poller.observers.append(after_all.observe)
    poller.observers.append(lambda snapshot: vpn.observe(snapshot, rpc))

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        # First, and fatal if it fails: the socket is the only way in, and a
        # second manager must find out before it touches aria2c.
        await ipc.start()
        await rpc.start()
        store.add_event("info", f"Aria Download Manager {VERSION} starting")
        try:
            await supervisor.start()
        except Exception as exc:
            supervisor.last_error = str(exc)
            store.add_event("error", f"aria2c unavailable: {exc}")
        # Say whether aria2c came up now, not after the first poll: against an
        # RPC port that never answers, that poll takes a full timeout to fail.
        store.set_snapshot({**store.snapshot, "ts": time.time(), "aria2": supervisor.status()})
        # A managed aria2c already got the cap on its command line; an adopted
        # or external one has to be told.
        if download_only.enabled:
            try:
                await download_only.apply()
            except Exception as exc:
                store.add_event("error", f"Could not cap torrent uploads: {exc}")
        if slow.enabled:
            try:
                await rpc.change_global_option({"max-overall-download-limit": slow.limit})
            except Exception as exc:
                store.add_event("error", f"Could not turn slow mode on: {exc}")
        await qb.start()
        await vpn.start()
        if remote is not None:
            try:
                await remote.start()
            except Exception as exc:
                store.add_event("error", f"Remote downloads unavailable: {exc}")
        poller.start()
        store.add_event("info", f"IPC socket listening at {ipc.path}")
        try:
            yield
        finally:
            store.publish({"type": "shutdown", "data": {"ok": True}})
            await ipc.stop()
            await media_jobs.shutdown()
            history.save(force=True)
            timeline.save(force=True)
            await poller.stop()
            if remote is not None:
                await remote.stop()
            await qb.stop()
            await vpn.stop()
            await supervisor.stop()
            await rpc.close()

    app = FastAPI(title="Aria Download Manager", version=VERSION, lifespan=lifespan)
    ipc = IPCServer(app, store, socket_path_for(cfg))
    app.state.cfg = cfg
    app.state.rpc = rpc
    app.state.store = store
    app.state.supervisor = supervisor
    app.state.engine = engine
    app.state.poller = poller
    app.state.history = history
    app.state.media_jobs = media_jobs
    app.state.ipc = ipc
    app.state.qb = qb
    app.state.remote = remote
    app.state.vpn = vpn
    app.state.finisher = finisher
    app.state.after_all = after_all

    @app.exception_handler(qbt.QBError)
    async def qbittorrent_error_handler(request: Request, exc: qbt.QBError):
        code = exc.status if exc.status in (400, 404, 409, 415) else 502
        return JSONResponse(status_code=code, content={"ok": False, "error": exc.message})

    def _remote() -> Any:
        if remote is None:
            raise HTTPException(501, "remote downloads need PyNaCl (pip install PyNaCl)")
        return remote

    if remote is not None:
        from .remote.engine import RemoteError

        @app.exception_handler(RemoteError)
        async def remote_error_handler(request: Request, exc: RemoteError):
            return JSONResponse(status_code=exc.status, content={"ok": False, "error": exc.message})

    @app.exception_handler(Aria2Error)
    async def aria2_error_handler(request: Request, exc: Aria2Error):
        return JSONResponse(
            status_code=502,
            content={"ok": False, "error": exc.message, "code": exc.code, "method": exc.method},
        )

    @app.exception_handler(aiohttp.ClientError)
    async def rpc_unreachable_handler(request: Request, exc: aiohttp.ClientError):
        """Distinguish "aria2 is down" from "aria2 replied with an HTTP error"."""
        if isinstance(exc, aiohttp.ClientResponseError):
            # We reached aria2; it just did not like this request.
            return JSONResponse(
                status_code=502,
                content={
                    "ok": False,
                    "error": f"aria2 replied HTTP {exc.status}: {exc.message}",
                },
            )
        hint = (
            "aria2c is not running."
            if supervisor.managed
            else f"No aria2c reachable at {rpc.url}."
        )
        detail = supervisor.last_error or str(exc)
        return JSONResponse(
            status_code=503,
            content={"ok": False, "error": f"{hint} {detail}".strip()},
        )

    # ---- meta ------------------------------------------------------------
    @app.get("/api/state")
    async def get_state():
        return store.snapshot

    @app.get("/api/config")
    async def get_config():
        return cfg.public()

    @app.post("/api/restart")
    async def restart_manager():
        """Exit so the service manager brings us back, rereading config.yaml."""

        async def bye():
            await asyncio.sleep(0.2)
            os.kill(os.getpid(), signal.SIGTERM)

        asyncio.create_task(bye())
        return {"ok": True, "restarting": True}

    @app.post("/api/aria2/restart")
    async def aria2_restart():
        await supervisor.restart()
        poller.poke()
        return {"ok": True, "status": supervisor.status()}

    @app.get("/api/log")
    async def get_log(limit: int = 200):
        return {"events": store.event_list(limit), "triggers": engine.trigger_log[:100]}

    # ---- adding ----------------------------------------------------------
    async def _add_to_qb(uris: list[str], options: dict, paused: bool,
                         headers: dict[str, str] | None = None,
                         maybe_torrent: bool = False,
                         existing: list[str] | None = None) -> tuple[list[str], list[str]]:
        """Hand qBittorrent the torrents among ``uris``: (its gids, what is left for aria2).

        A .torrent link (with ``maybe_torrent``, any link the browser named as a
        .torrent file) is fetched here, with the browser's headers, and only
        goes to qBittorrent if it really is a torrent; anything else stays with
        aria2, as does everything while qBittorrent is not up.
        """
        if not qb.ready:
            return [], list(uris)
        gids: list[str] = []
        rest: list[str] = []
        for uri in uris:
            if qbt.is_magnet(uri):
                gids.append(await qb.add_magnet(uri, options, paused, existing=existing))
            elif ((maybe_torrent or qbt.is_torrent_url(uri))
                  and (data := await qb.fetch_torrent(uri, headers or {}))):
                name = os.path.basename(uri.split("?")[0])
                gids.append(await qb.add_torrent(data, options, paused, filename=name,
                                                 existing=existing))
            else:
                rest.append(uri)
        return gids, rest

    async def _probe_link(url: str, headers: dict[str, str], seconds: float = 15,
                          proxy: str | None = None) -> dict[str, Any]:
        """A HEAD (or a one-byte ranged GET) for a link's size, name and kind.

        ``proxy``: through the VPN, for a link that will download through it,
        so not even the probe goes out over the normal connection."""
        info: dict[str, Any] = {"ok": True, "kind": "file", "size": None, "name": "",
                                "contentType": "", "resumable": None, "finalUrl": url}
        timeout = aiohttp.ClientTimeout(total=seconds)
        try:
            async with aiohttp.ClientSession(timeout=timeout) as session:
                res = await session.head(url, headers=headers, allow_redirects=True, proxy=proxy)
                if res.status >= 400:
                    res.release()
                    res = await session.get(url, allow_redirects=True, proxy=proxy,
                                            headers={**headers, "Range": "bytes=0-0"})
                async with res:
                    if res.status < 400:
                        info.update(probe_headers(res.status, res.headers))
                        info["finalUrl"] = str(res.url)
                    else:
                        info["error"] = f"the server answered {res.status}"
        except (aiohttp.ClientError, asyncio.TimeoutError, ValueError) as exc:
            # Shown in the dialogs: one line, short. A server that misbehaves
            # can put its raw bytes in the parser's message.
            text = (str(exc) or exc.__class__.__name__).strip().splitlines()[0]
            info["error"] = text if len(text) <= 120 else text[:117] + "…"
        return info

    async def _route_by_server_name(uri: str, options: dict) -> dict:
        """Sort a link whose name says nothing by the name its server gives.

        Asked before the add, so the file starts in its type's folder and
        nothing is ever written to the wrong one. A server that does not
        answer in time leaves it in the download folder.
        """
        headers: dict[str, str] = {}
        for line in options.get("header") or []:
            key, _, value = str(line).partition(":")
            if value:
                headers[key.strip()] = value.strip()
        if options.get("referer"):
            headers["Referer"] = str(options["referer"])
        if options.get("user-agent"):
            headers["User-Agent"] = str(options["user-agent"])
        proxy = options.get("all-proxy") or None
        info = await _probe_link(uri, headers, seconds=6, proxy=proxy)
        name = info.get("name") or os.path.basename(str(info.get("finalUrl", "")).split("?")[0])
        if routing_mod.extension_of(name):
            folder = router.folder_for(router.category_of(name))
            if folder != router.base_dir():
                options = dict(options, dir=folder)
        return options

    async def _to_phone(target: str, uris: list[str], headers: dict, *, page: str = "",
                        name: str = "", folder: str = "", paused: bool = False, source: str = "",
                        torrent_files: list[str] | None = None) -> dict:
        r = _remote()
        device = None if target in ("phone", "remote") else target
        gids = []
        for uri in uris:
            torrent = uri.startswith("magnet:") or uri.lower().split("?")[0].endswith(".torrent")
            gids.append(await r.add(device, url=uri, headers=headers, page=page,
                                    name=name if len(uris) == 1 and not torrent else "", folder=folder,
                                    start=not paused, kind="torrent" if torrent else "",
                                    files=torrent_files if torrent and len(uris) == 1 else None))
        poller.poke()
        store.add_event("info", f"Sent {os.path.basename(uris[0].split('?')[0]) or uris[0]}"
                        + (f" (+{len(uris) - 1} more)" if len(uris) > 1 else "") + " to the phone",
                        gids=gids, source=source or "manager")
        return {"ok": True, "gids": gids, "count": len(gids), "existing": []}

    def _route(target: str | None) -> str | None:
        """Where a download goes: the request's own choice ("local" = this
        computer), else remote.send_to. A send_to phone that is no longer paired
        does not swallow downloads: they stay here, and the log says why."""
        if target:
            return None if target in ("local", "computer") else target
        default = str((cfg.get("remote", {}) or {}).get("send_to") or "").strip()
        if not default or remote is None:
            return None
        paired = [d for d in remote.devices.values() if d.paired]
        if (default == "phone" and len(paired) == 1) or any(d.id == default for d in paired):
            return default
        store.add_event("warn", "Send downloads to: that phone is not paired any more; downloading here",
                        source="manager")
        return None

    async def _add_uris(req: AddRequest) -> dict:
        uris = split_uris(req.uris, req.url)
        if not uris:
            raise HTTPException(400, "no URI given")
        refuse_unfetchable(uris)
        req.target = _route(req.target)
        if req.target:
            options = clean_options(req.options)
            headers = _remote_headers(_header_dict(options.get("header")), None,
                                      options.get("referer"), options.get("user-agent"))
            return await _to_phone(req.target, uris, headers, page=options.get("referer", ""),
                                   name=options.get("out", ""), folder=req.remoteFolder or "",
                                   paused=req.paused)
        options = clean_options(req.options)
        # Torrents never use the VPN; for links it is chosen per download.
        net = options.pop(vpn_mod.CHOICE_KEY, "auto")
        if req.paused:
            options["pause"] = "true"
        qb_gids, uris = await _add_to_qb(uris, options, req.paused)
        if not uris:
            poller.poke()
            store.add_event("info", f"Queued {len(qb_gids)} torrent(s) in qBittorrent", gids=qb_gids)
            return {"ok": True, "gids": qb_gids}
        # A magnet says nothing about what it holds. With sorting on, hold the
        # torrent its metadata produces for the moment it takes to pick the
        # folder — moving it afterwards would strand the files aria2 has
        # already created. Someone who asked to choose files keeps their pause.
        chooses_files = "pause-metadata" in options
        hold = router.wants_paused_metadata(options, uris)
        if hold:
            options["pause-metadata"] = "true"
        gids: list[str] = []
        if req.mirrors:
            gids.append(await rpc.add_uri(uris, vpn.route(uris, {**options, vpn_mod.CHOICE_KEY: net}),
                                          req.position))
        else:
            for index, uri in enumerate(uris):
                position = None if req.position is None else req.position + index
                one = vpn.route([uri], {**options, vpn_mod.CHOICE_KEY: net})
                if router.needs_name(uri, one):
                    one = await _route_by_server_name(uri, one)
                gids.append(await rpc.add_uri([uri], one, position))
        if hold or chooses_files:
            for gid in gids:
                router.expect(gid, resume=hold and not chooses_files, forced=router.forced(options))
        gids = qb_gids + gids
        poller.poke()
        store.add_event(
            "info",
            f"Queued {len(gids)} download(s)" + (" as mirrors" if req.mirrors else ""),
            gids=gids,
        )
        return {"ok": True, "gids": gids}

    @app.post("/api/downloads")
    async def add_downloads(req: AddRequest):
        return await _add_uris(req)

    @app.post("/api/downloads/file")
    async def add_file(req: TorrentRequest):
        payload = decode_b64(req.data, req.kind)
        options = clean_options(req.options)
        # A metalink is HTTP downloads and may use the VPN; a torrent never does.
        net = options.pop(vpn_mod.CHOICE_KEY, "auto")
        if req.paused:
            options["pause"] = "true"
        if req.kind == "metalink":
            options = vpn.route(req.uris, {**options, vpn_mod.CHOICE_KEY: net})
            gids = await rpc.add_metalink(payload, options, req.position)
        elif qb.ready:
            gids = [await qb.add_torrent(base64.b64decode(payload), options, req.paused,
                                         filename=req.filename or "")]
        else:
            gids = [await rpc.add_torrent(payload, req.uris, options, req.position)]
        poller.poke()
        store.add_event("info", f"Added {req.kind} {req.filename or ''}".strip(), gids=gids)
        return {"ok": True, "gids": gids}

    # ---- media streams ---------------------------------------------------
    #: A manifest is a text file listing streams; anything much larger than this
    #: is not a manifest, and slurping it would mean downloading the video into
    #: memory to find out.
    MANIFEST_LIMIT = 4 * 1024 * 1024

    def _media_headers(req) -> dict[str, str]:
        """The headers that made the browser's own request work.

        A stream behind a login is fetched with the page's cookie; without it a
        probe gets an error page and reports no variants at all.
        """
        headers: dict[str, str] = {}
        if getattr(req, "cookie", None):
            headers["Cookie"] = req.cookie
        if getattr(req, "referer", None):
            headers["Referer"] = req.referer
        if getattr(req, "user_agent", None):
            headers["User-Agent"] = req.user_agent
        return headers

    def _media_proxy(req) -> str | None:
        """A stream goes through the VPN by its own host or its page's."""
        choice = getattr(req, "vpn", "auto")
        if vpn.wants(req.url, choice) or vpn.wants(getattr(req, "referer", None) or "", choice):
            return vpn.proxy_url
        return None

    async def _probe_media(req) -> mediatools.Probe:
        kind = mediatools.kind_for(req.url, req.content_type or "")
        headers = _media_headers(req)
        proxy = _media_proxy(req)

        if kind == "direct":
            # Nothing to parse: the URL is the file. A HEAD is enough to confirm
            # it is reachable and learn its type.
            content_type = req.content_type or ""
            try:
                async with aiohttp.ClientSession() as session:
                    async with session.head(req.url, headers=headers, proxy=proxy,
                                            allow_redirects=True,
                                            timeout=aiohttp.ClientTimeout(total=15)) as res:
                        content_type = res.headers.get("Content-Type", content_type)
            except (aiohttp.ClientError, asyncio.TimeoutError):
                pass
            probe = mediatools.parse_direct(req.url, content_type)
            probe.title = req.title or ""
            return probe

        try:
            async with aiohttp.ClientSession() as session:
                async with session.get(req.url, headers=headers, proxy=proxy,
                                       allow_redirects=True,
                                       timeout=aiohttp.ClientTimeout(total=25)) as res:
                    if res.status >= 400:
                        raise HTTPException(
                            502, f"the stream host answered {res.status} for that manifest")
                    content_type = res.headers.get("Content-Type", req.content_type or "")
                    body = await res.content.read(MANIFEST_LIMIT)
        except aiohttp.ClientError as exc:
            raise HTTPException(502, f"could not fetch the manifest: {exc}") from exc
        except asyncio.TimeoutError as exc:
            raise HTTPException(504, "timed out fetching the manifest") from exc

        probe = mediatools.parse(body.decode("utf-8", "replace"), str(res.url), content_type)
        probe.title = req.title or ""
        return probe

    @app.post("/api/media/probe")
    async def media_probe(req: MediaProbeRequest):
        """What can be downloaded from this stream, and in what qualities."""
        probe = await _probe_media(req)
        return {"ok": True, **probe.as_dict(),
                "ffmpeg": bool(media_jobs.ffmpeg_path())}

    @app.post("/api/media/download")
    async def media_download(req: MediaDownloadRequest):
        """Queue a chosen variant.

        A progressive file is an ordinary download and goes to aria2 with
        everything else. A segmented stream cannot: it is a manifest, so it goes
        to ffmpeg, which fetches the segments and muxes them into one file.
        """
        variant = req.variant
        probe_title = req.title or ""
        if not variant:
            probe = await _probe_media(req)
            if not probe.variants:
                raise HTTPException(
                    422, probe.unsupported or "nothing downloadable in that stream")
            chosen = None
            if req.variant_id:
                chosen = next((v for v in probe.variants if v.id == req.variant_id), None)
                if chosen is None:
                    raise HTTPException(404, f"no variant {req.variant_id} in that stream")
            variant = (chosen or probe.variants[0]).as_dict()
            probe_title = probe_title or probe.title

        directory = req.dir or stringify(cfg.get("aria2.options.dir", "")) or str(Path.home() / "Downloads")

        if variant.get("kind") == "direct":
            options = {"dir": directory}
            if req.filename:
                options["out"] = req.filename
            headers = _media_headers(req)
            if headers.get("Referer"):
                options["referer"] = headers["Referer"]
            if headers.get("Cookie"):
                options["header"] = [f"Cookie: {headers['Cookie']}"]
            if headers.get("User-Agent"):
                options["user-agent"] = headers["User-Agent"]
            if proxy := _media_proxy(req):
                options["all-proxy"] = proxy
            gid = await rpc.add_uri([variant["url"]], clean_options(options), None)
            store.captured_at = time.time()
            poller.poke()
            store.add_event("info", f"Queued {req.filename or variant['url']}", gids=[gid])
            return {"ok": True, "kind": "direct", "gids": [gid]}

        if not media_jobs.ffmpeg_path():
            raise HTTPException(
                503,
                "ffmpeg is not installed. A segmented stream is a list of parts, "
                "and ffmpeg is what fetches them and muxes them into one file.")

        name = req.filename or mediatools.suggested_name(
            req.url, probe_title, variant.get("height"))
        if not name.lower().endswith((".mp4", ".mkv", ".webm", ".m4a")):
            name += ".mp4"
        job = media_jobs.start(variant, name, directory, _media_headers(req), proxy=_media_proxy(req))
        store.captured_at = time.time()
        poller.poke()
        return {"ok": True, "kind": "stream", "job": job.as_dict()}

    # ---- per-download ----------------------------------------------------
    @app.get("/api/download/{gid}")
    async def download_detail(gid: str):
        # What the automatic actions did to it, for the detail's foot.
        triggers = engine.triggers_for(gid)
        if remote_gid(gid):
            return {**_remote().detail(gid), "triggers": triggers}
        if qbt.is_gid(gid):
            return {**await qb.detail(gid), "triggers": triggers}
        status = await rpc.tell_status(gid, DETAIL_KEYS)
        results = await rpc.multicall(
            [
                ("aria2.getFiles", [gid]),
                ("aria2.getUris", [gid]),
                ("aria2.getOption", [gid]),
                ("aria2.getServers", [gid]),
            ]
        )
        files, uris, options, servers = (results + [None] * 4)[:4]
        peers = None
        if status.get("bittorrent") and status.get("status") == "active":
            try:
                peers = await rpc.get_peers(gid)
            except Aria2Error:
                peers = None
        levels = file_priorities.levels(gid, files or [])
        files = [
            {
                **f,
                "priority": levels.get(str(f.get("index")), priority.NORMAL),
                # Wanted, but held back until the higher tiers finish.
                "waitingForTier": levels.get(str(f.get("index"))) != priority.SKIP
                and f.get("selected") != "true",
            }
            for f in (files or [])
        ]
        held = file_priorities.download_only_for(gid)
        if held is not None:
            held = held or download_only.enabled
        return {
            "status": status,
            "files": files,
            "uris": uris or [],
            "options": {
                **(options or {}),
                seeding.KEY: "true" if (held if held is not None else seeding.is_download_only(options or {}))
                else "false",
            },
            "servers": servers or [],
            "peers": (peers or [])[:60],
            "pieceMap": piece_map(
                status.get("bitfield", ""), int(status.get("numPieces") or 0)
            ),
            "triggers": triggers,
        }

    @app.post("/api/download/{gid}/pause")
    async def pause(gid: str, force: bool = False):
        if remote_gid(gid):
            await _remote().pause(gid)
        elif qbt.is_gid(gid):
            await qb.pause(gid)
        else:
            await rpc.pause(gid, force=force)
        poller.poke()
        return {"ok": True}

    @app.post("/api/download/{gid}/resume")
    async def resume(gid: str):
        if remote_gid(gid):
            await _remote().resume(gid)
        elif qbt.is_gid(gid):
            await qb.resume(gid)
        else:
            await rpc.unpause(gid)
        poller.poke()
        return {"ok": True}

    async def _owned_paths(gid: str) -> tuple[list[str], list[str]]:
        """A download's file paths and the roots they may be deleted within.

        Read *before* the download is removed: once aria2 has dropped it, there
        is nothing left to ask about the files it wrote.
        """
        paths: list[str] = []
        roots: list[str] = []
        try:
            for entry in await rpc.get_files(gid):
                if path := entry.get("path"):
                    paths.append(path)
        except Aria2Error:
            pass
        try:
            status = await rpc.tell_status(gid, ["dir"])
            if own_dir := (status or {}).get("dir"):
                roots.append(own_dir)
        except Aria2Error:
            pass
        if global_dir := stringify(cfg.get("aria2.options.dir", "")):
            roots.append(global_dir)
        return paths, roots

    EMPTY_REMOVAL = {"deleted": [], "missing": [], "refused": [], "bytes": 0}

    async def _stop_and_delete(gid: str, force: bool, purge: bool) -> dict:
        """Stop a download, then delete what it wrote — strictly in that order.

        The paths have to be read before the download goes (aria2 forgets them),
        but the bytes can only be deleted after it has stopped: a still-running
        download simply rewrites its `.aria2` control file into the gap.
        """
        paths, roots = await _owned_paths(gid)
        await _remove_from_aria2(gid, force=force, purge=purge)
        if not paths:
            return dict(EMPTY_REMOVAL)
        return await asyncio.to_thread(filetools.delete, paths, roots)

    async def _remove_from_aria2(gid: str, force: bool, purge: bool) -> None:
        try:
            await rpc.remove(gid, force=force)
        except Aria2Error:
            # Already stopped: nothing to remove, only a result to purge.
            purge = True
        if purge:
            try:
                await rpc.remove_result(gid)
            except Aria2Error:
                pass

    @app.delete("/api/download/{gid}")
    async def remove(
        gid: str,
        force: bool = False,
        purge: bool = True,
        delete_files: bool = False,
    ):
        """Remove a download, optionally taking its bytes with it.

        aria2 never deletes anything itself, so without `delete_files` a removed
        download leaves its part file and `.aria2` control file on disk forever.
        """
        if remote_gid(gid):
            # Removed on the phone; with delete_files its file there goes too.
            await _remote().remove(gid, delete_files)
            poller.poke()
            return {"ok": True}
        if qbt.is_gid(gid):
            # qBittorrent deletes its own files, and only its own.
            await qb.remove(gid, delete_files)
            if delete_files:
                history.remove(gid)
            poller.poke()
            return {"ok": True}
        if delete_files:
            removal = await _stop_and_delete(gid, force=force, purge=purge)
            # Its files are gone: no record left behind saying "File missing".
            history.remove(gid)
        else:
            removal = None
            await _remove_from_aria2(gid, force=force, purge=purge)
        poller.poke()
        if removal is None:
            return {"ok": True}
        if removal["deleted"]:
            store.add_event(
                "info",
                f"Removed and deleted {len(removal['deleted'])} file(s), "
                f"freeing {removal['bytes']} bytes",
            )
        for refusal in removal["refused"]:
            store.add_event(
                "warn", f"Could not delete {refusal['path']}: {refusal['reason']}"
            )
        return {"ok": True, "files": removal}

    @app.post("/api/downloads/bulk")
    async def bulk(req: BulkRequest):
        """Apply one action to a chosen set of downloads.

        Best-effort per gid: one failure does not abandon the rest, and the
        response says exactly which ones did not take.
        """
        if req.action not in ("pause", "resume", "remove"):
            raise HTTPException(400, "action must be pause, resume or remove")
        if not req.gids:
            raise HTTPException(400, "no gids given")

        done: list[str] = []
        failed: list[dict] = []
        removal_total = {"deleted": [], "missing": [], "refused": [], "bytes": 0}

        for gid in req.gids:
            try:
                if remote_gid(gid):
                    if req.action == "pause":
                        await _remote().pause(gid)
                    elif req.action == "resume":
                        await _remote().resume(gid)
                    else:
                        await _remote().remove(gid, req.delete_files)
                elif qbt.is_gid(gid):
                    if req.action == "pause":
                        await qb.pause(gid)
                    elif req.action == "resume":
                        await qb.resume(gid)
                    else:
                        await qb.remove(gid, req.delete_files)
                        if req.delete_files:
                            history.remove(gid)
                elif req.action == "pause":
                    await rpc.pause(gid, force=req.force)
                elif req.action == "resume":
                    await rpc.unpause(gid)
                elif req.delete_files:
                    one = await _stop_and_delete(gid, force=req.force, purge=True)
                    for key in ("deleted", "missing", "refused"):
                        removal_total[key].extend(one[key])
                    removal_total["bytes"] += one["bytes"]
                    history.remove(gid)
                else:
                    await _remove_from_aria2(gid, force=req.force, purge=True)
                done.append(gid)
            except (Aria2Error, qbt.QBError, HTTPException) as exc:
                failed.append({"gid": gid, "error": str(getattr(exc, "detail", exc))})
            except Exception as exc:  # RemoteError
                failed.append({"gid": gid, "error": getattr(exc, "message", str(exc))})

        poller.poke()
        verb = {"pause": "Paused", "resume": "Resumed", "remove": "Removed"}[req.action]
        message = f"{verb} {len(done)} download(s)"
        if req.delete_files and removal_total["deleted"]:
            message += (
                f", deleting {len(removal_total['deleted'])} file(s) "
                f"({removal_total['bytes']} bytes)"
            )
        if failed:
            message += f", {len(failed)} failed"
        store.add_event("info" if not failed else "warn", message)
        return {
            "ok": True,
            "done": done,
            "failed": failed,
            "files": removal_total if req.delete_files else None,
            "message": message,
        }

    @app.post("/api/download/{gid}/options")
    async def set_download_options(gid: str, req: OptionsRequest):
        _not_remote(gid)
        options = clean_options(req.options)
        if qbt.is_gid(gid):
            applied = await qb.set_options(gid, options)
            if not applied:
                raise HTTPException(400, "none of those options apply to a qBittorrent torrent")
            poller.poke()
            return {"ok": True, "applied": applied}
        if file_priorities.has(gid) and seeding.KEY in options:
            # File priorities own this torrent's seeding options while it has
            # tiers to go; they apply download-only when the last tier runs.
            wanted = seeding.truthy(options.pop(seeding.KEY))
            await file_priorities.set_download_only(gid, wanted)
            if wanted:
                options.pop("max-upload-limit", None)  # the floor is applied with it
            if not options:
                poller.poke()
                return {"ok": True, "applied": {}}
        options = download_only.translate(options)
        if not options:
            raise HTTPException(400, "no options given")
        await rpc.change_option(gid, options)
        poller.poke()
        return {"ok": True, "applied": options}

    @app.post("/api/download/{gid}/position")
    async def set_position(gid: str, req: PositionRequest):
        if req.how not in ("POS_SET", "POS_CUR", "POS_END"):
            raise HTTPException(400, "how must be POS_SET, POS_CUR or POS_END")
        _not_remote(gid)
        if qbt.is_gid(gid):
            position = await qb.move(gid, req.pos, req.how)
        else:
            position = await rpc.change_position(gid, req.pos, req.how)
        poller.poke()
        return {"ok": True, "position": position}

    @app.post("/api/download/{gid}/select")
    async def select_files(gid: str, req: SelectFilesRequest):
        _not_remote(gid)
        if qbt.is_gid(gid):
            await qb.select(gid, req.indices)
            poller.poke()
            return {"ok": True, "select-file": ",".join(str(i) for i in req.indices)}
        # A plain selection replaces any priorities rather than fighting them.
        file_priorities.entries.pop(gid, None)
        value = ",".join(str(i) for i in req.indices) if req.indices else ""
        await rpc.change_option(gid, {"select-file": value})
        poller.poke()
        return {"ok": True, "select-file": value}

    @app.post("/api/download/{gid}/files")
    async def set_file_priorities(gid: str, req: FilePrioritiesRequest):
        _not_remote(gid)
        try:
            if qbt.is_gid(gid):
                change = await qb.set_levels(gid, req.levels)
            else:
                status = await rpc.tell_status(gid, ["status", "bittorrent"])
                if status.get("bittorrent") and status.get("status") in ("complete", "removed"):
                    # aria2 forgets a finished download's selection for good.
                    raise HTTPException(
                        409, "aria2c cannot download more of a torrent once it has finished. "
                             "Add the torrent again to choose more files.")
                change = await file_priorities.set(gid, req.levels)
        except ValueError as exc:
            raise HTTPException(400, str(exc)) from exc
        poller.poke()
        return {"ok": True, "changed": change}

    def _not_remote(gid: str) -> None:
        if remote_gid(gid):
            raise HTTPException(400, "not available for a download on the phone")

    # ---- the phone (remote/) ------------------------------------------------
    @app.get("/api/remote")
    async def remote_state():
        return poller.extras["remote"]()

    #: send_to: where downloads go when nothing chose ("" this computer, a
    #: paired phone's id, or "phone" for the only one).
    REMOTE_SETTINGS = {"auto_copy": bool, "copy_dir": str, "folder": str, "send_to": str,
                       "relay": str, "relay_token": str}

    @app.get("/api/remote/settings")
    async def remote_settings():
        section = cfg.get("remote", {}) or {}
        return {key: section.get(key) for key in REMOTE_SETTINGS}

    @app.post("/api/remote/settings")
    async def set_remote_settings(body: dict = Body(...)):
        changes = {}
        for key, kind in REMOTE_SETTINGS.items():
            if key in body:
                value = body[key]
                if kind is bool and not isinstance(value, bool):
                    raise HTTPException(400, f"{key} must be true or false")
                changes[key] = kind(value).strip() if kind is str else value
        if not changes:
            raise HTTPException(400, "nothing to change")
        for holder in (cfg.data, cfg._user):
            if not isinstance(holder.get("remote"), dict):
                holder["remote"] = {}
            holder["remote"].update(changes)
        cfg.save()
        poller.poke()
        return {"ok": True, **{key: (cfg.get("remote", {}) or {}).get(key) for key in REMOTE_SETTINGS}}

    @app.post("/api/remote/pair")
    async def remote_pair(req: PairRequest):
        device = await _remote().pair(req.link)
        poller.poke()
        return {"ok": True, "device": device}

    # Pairing from a QR code this computer shows; the phone scans it.
    @app.post("/api/remote/join")
    async def remote_join_start():
        eng = _remote()
        if not eng._started:
            raise HTTPException(409, "remote downloads are off (remote.enabled)")
        return await eng.join.start()

    @app.get("/api/remote/join")
    async def remote_join_status():
        return _remote().join.status()

    @app.delete("/api/remote/join")
    async def remote_join_stop():
        await _remote().join.stop("cancelled")
        return _remote().join.status()

    @app.delete("/api/remote/device/{device_id}")
    async def remote_unpair(device_id: str):
        await _remote().unpair(device_id)
        poller.poke()
        return {"ok": True}

    @app.post("/api/download/{gid}/copy")
    async def remote_copy(gid: str):
        if not remote_gid(gid):
            raise HTTPException(400, "only a download on the phone can be copied here")
        result = await _remote().copy(gid)
        poller.poke()
        return result

    @app.post("/api/download/{gid}/refresh")
    async def remote_refresh(gid: str, req: RefreshRequest):
        """A fresh link (and cookies) for a phone download the site refused."""
        if not remote_gid(gid):
            raise HTTPException(400, "only a download on the phone takes a fresh link")
        await _remote().refresh(gid, req.url, _remote_headers(req.headers, req.cookie, req.referer, req.userAgent))
        poller.poke()
        return {"ok": True}

    @app.post("/api/download/{gid}/retry")
    async def retry(gid: str):
        if remote_gid(gid):
            await _remote().resume(gid)
            poller.poke()
            return {"ok": True, "detail": "asked the phone to try again"}
        detail = await (qb.retry(gid) if qbt.is_gid(gid) else engine._restart(gid))
        poller.poke()
        store.add_event("info", f"Retry {gid}: {detail}", gid=gid)
        return {"ok": True, "detail": detail}

    # ---- global ----------------------------------------------------------
    def _kind(kind: str) -> str:
        kind = (kind or "all").lower()
        if kind not in SESSION_KINDS:
            raise HTTPException(400, f"kind must be one of {', '.join(SESSION_KINDS)}")
        return kind

    async def _aria2_unfinished() -> list[dict]:
        """aria2's running, queued and paused downloads, read now (not the last poll)."""
        active, waiting = (await rpc.multicall([
            ("aria2.tellActive", [STATUS_KEYS]),
            ("aria2.tellWaiting", [0, 1000, STATUS_KEYS]),
        ]) + [None, None])[:2]
        return [normalize(item) for item in (active or []) + (waiting or [])]

    @app.post("/api/global/pause-all")
    async def pause_all(force: bool = False, kind: str = "all"):
        """Pause every download, or only torrents / only direct links (`kind`)."""
        kind = _kind(kind)
        if kind == "all":
            await rpc.pause_all(force=force)
            await qb.pause_all()
        else:
            for row in await _aria2_unfinished():
                if not kind_matches(row, kind):
                    continue
                if row["status"] in ("active", "waiting") or row["gid"] in session.held:
                    with contextlib.suppress(Aria2Error):
                        await rpc.pause(row["gid"], force=force)
            if kind == "torrent":
                await qb.pause_all()
            store.add_event("info", f"Paused all {'torrents' if kind == 'torrent' else 'direct downloads'}")
        poller.poke()
        return {"ok": True, "kind": kind}

    @app.post("/api/global/resume-all")
    async def resume_all(kind: str = "all"):
        """Resume every download, or only torrents / only direct links (`kind`)."""
        kind = _kind(kind)
        if kind == "all":
            await rpc.unpause_all()
            await qb.resume_all()
        else:
            for row in await _aria2_unfinished():
                if kind_matches(row, kind) and row["status"] == "paused":
                    with contextlib.suppress(Aria2Error):
                        await rpc.unpause(row["gid"])
            if kind == "torrent":
                await qb.resume_all()
            store.add_event("info", f"Resumed all {'torrents' if kind == 'torrent' else 'direct downloads'}")
        poller.poke()
        return {"ok": True, "kind": kind}

    @app.get("/api/session")
    async def session_state():
        return session.public_state()

    @app.post("/api/session/pause")
    async def pause_session():
        """Halt every transfer; each download keeps the state it is in."""
        rows = await _aria2_unfinished()
        polled = await qb.poll()
        if polled:
            rows += polled[0]
        held = await session.pause(rows)
        poller.poke()
        return {"ok": True, "held": held, **session.public_state()}

    @app.post("/api/session/resume")
    async def resume_session():
        """Carry on from where the session was paused."""
        started = await session.resume()
        poller.poke()
        return {"ok": True, "started": started, **session.public_state()}

    @app.post("/api/global/purge")
    async def purge_all(history_too: bool = Query(True, alias="history")):
        """Clear finished and failed downloads off the list, files kept.

        aria2 forgets its results, finished and failed torrents leave
        qBittorrent (one still sharing is active, so it stays), and the
        history that lists the ones neither engine holds any more is cleared;
        purging aria2 alone left torrents and past rows where they were.
        `?history=false` purges the engines only.
        """
        try:
            await rpc.purge_results()
        except (Aria2Error, aiohttp.ClientError):
            pass
        torrents = await qb.remove_finished()
        forgotten = history.clear() if history_too else 0
        poller.poke()
        store.add_event("info", f"Cleared finished and failed downloads from the list ({torrents} torrent(s), "
                                f"{forgotten} history entr{'y' if forgotten == 1 else 'ies'}). Files on disk were kept.")
        return {"ok": True, "torrents": torrents, "forgotten": forgotten}

    @app.get("/api/global/options")
    async def get_global_options():
        options = await rpc.get_global_option()
        options[seeding.KEY] = "true" if download_only.enabled else "false"
        if download_only.enabled:
            # Live it is held at the floor; show what applies once this is off.
            options["max-overall-upload-limit"] = download_only.configured_upload_limit()
        options[slowmode.KEY] = "true" if slow.enabled else "false"
        options[slowmode.LIMIT_KEY] = slow.limit
        options[appstart.KEY] = "true" if appstart.enabled() else "false"
        if slow.enabled:
            # Live it runs at the slow limit; show the normal one.
            options["max-overall-download-limit"] = slow.configured_limit()
        options.update(qb.queue_options())
        return options

    @app.post("/api/global/options")
    async def set_global_options(req: OptionsRequest):
        options = clean_options(req.options)
        if not options:
            raise HTTPException(400, "no options given")
        # Not an aria2 option: it must never reach aria2c's command line.
        wanted = options.pop(seeding.KEY, None)
        slow_wanted = options.pop(slowmode.KEY, None)
        slow_limit = options.pop(slowmode.LIMIT_KEY, None)
        autostart = options.pop(appstart.KEY, None)
        if slow_limit is not None:
            try:
                slow_limit = slowmode.valid_limit(slow_limit)
            except ValueError as exc:
                raise HTTPException(400, str(exc)) from None
        # qBittorrent's queue limits: the manager's own, never aria2 options.
        queue = {k: options.pop(k) for k in list(options) if k in qbt.QUEUE_OPTIONS}
        queue_applied: dict[str, str] = {}
        if queue:
            try:
                queue_applied = await qb.set_queue_limits(queue)
            except ValueError as exc:
                raise HTTPException(400, str(exc)) from None
            except qbt.QBError as exc:
                # Saved already; qBittorrent picks it up when it next starts.
                store.add_event("warn", f"qBittorrent did not take the new queue limits: {exc}")
                queue_applied = {k: str(v) for k, v in queue.items()}
        if wanted is not None and seeding.truthy(wanted) != download_only.enabled:
            await download_only.set(seeding.truthy(wanted))
            await qb.set_download_only()
        if slow_wanted is not None or slow_limit is not None:
            await slow.set(None if slow_wanted is None else slowmode.truthy(slow_wanted), slow_limit)
        slow_applied = {k: v for k, v in ((slowmode.KEY, slow_wanted), (slowmode.LIMIT_KEY, slow_limit))
                        if v is not None}
        if autostart is not None:
            on = seeding.truthy(autostart)
            if on != appstart.enabled():
                try:
                    appstart.set_enabled(on)
                except OSError as exc:
                    raise HTTPException(500, f"Could not change the login entry: {exc}") from None
                store.add_event("info", "The manager window opens at login" if on
                                else "The manager window no longer opens at login")
            slow_applied[appstart.KEY] = "true" if on else "false"
        if not options:
            applied = {**queue_applied, **slow_applied}
            if wanted is not None:
                applied[seeding.KEY] = wanted
            store.add_event("info", "Global options updated: " + ", ".join(applied))
            poller.poke()
            return {"ok": True, "applied": applied, "pending": {}}
        held = download_only.enabled and "max-overall-upload-limit" in options
        slow_held = slow.enabled and "max-overall-download-limit" in options
        live_options = dict(options)
        if held:
            # Saved for when download-only is switched off; the floor stays live.
            live_options.pop("max-overall-upload-limit")
        if slow_held:
            # Saved for when slow mode is switched off; the slow limit stays live.
            live_options.pop("max-overall-download-limit")
        if live_options:
            await rpc.change_global_option(live_options)
        try:
            await qb.set_global_limits(options)
        except qbt.QBError as exc:
            store.add_event("warn", f"qBittorrent did not take the new limits: {exc}")
        # Mirror into config so a manager/aria2c restart keeps the change.
        persistable = {k: v for k, v in options.items() if not isinstance(v, list)}
        cfg.data["aria2"]["options"].update(persistable)
        cfg._user.setdefault("aria2", {}).setdefault("options", {}).update(persistable)
        cfg.save()

        # aria2 only accepts a subset of its options through changeGlobalOption.
        # For the rest it answers OK and changes nothing, so taking that OK at
        # face value reported success for edits that never happened — the value
        # reappeared unchanged on the next read. Ask aria2 what it actually
        # holds now and split the answer honestly: what is live, and what is
        # only written down and waiting for aria2c to restart.
        try:
            live = await rpc.get_global_option()
        except Exception:  # never fail the write because the read-back failed
            live = {}
        applied, pending = {}, {}
        for key, value in options.items():
            if (isinstance(value, list) or not live or (held and key == "max-overall-upload-limit")
                    or (slow_held and key == "max-overall-download-limit")):
                applied[key] = value
            elif str(live.get(key)) == str(value):
                applied[key] = value
            else:
                pending[key] = value

        if wanted is not None:
            applied[seeding.KEY] = wanted
        applied.update(queue_applied)
        applied.update(slow_applied)
        note = "Global options updated: " + ", ".join(applied) if applied else ""
        if pending:
            note = (note + "; " if note else "") + (
                "saved for next aria2c start (not changeable while running): "
                + ", ".join(pending)
            )
        store.add_event("info", note)
        poller.poke()
        return {"ok": True, "applied": applied, "pending": pending}

    # ---- rules -----------------------------------------------------------
    @app.get("/api/routing")
    async def get_routing():
        return router.public_state()

    @app.post("/api/routing")
    async def set_routing(req: RoutingRequest):
        router.save(enabled=req.enabled, folders=req.folders, extensions=req.extensions)
        return {"ok": True, **router.public_state()}

    # ---- VPN for downloads -------------------------------------------------
    @app.get("/api/vpn")
    async def get_vpn():
        return vpn.status()

    @app.post("/api/vpn")
    async def set_vpn(req: VpnRequest):
        """Turn the VPN on or off, pick its config, edit the site list.

        wireproxy is started again only when what it runs on changed; the
        site list applies to the next download added."""
        before = (vpn.enabled, str(vpn.folder()), vpn.server)
        vpn.save(enabled=req.enabled, folder=req.folder, server=req.server, sites=req.sites)
        if (vpn.enabled, str(vpn.folder()), vpn.server) != before:
            await vpn.reload()
        poller.poke()
        return {"ok": True, **vpn.status()}

    @app.post("/api/download/{gid}/vpn")
    async def set_download_vpn(gid: str, req: DownloadVpnRequest):
        """Send one download through the VPN or direct, whatever its site.

        aria2 takes the new route at once and keeps what is on disk."""
        if qbt.is_gid(gid):
            raise HTTPException(409, "Torrents can’t use the VPN.")
        if req.on and not vpn.enabled:
            raise HTTPException(409, "Turn on the VPN in Settings first.")
        status = (await rpc.tell_status(gid, ["status"])).get("status")
        if status in ("complete", "removed", "error"):
            raise HTTPException(409, "This download has stopped. Add it again to change how it connects.")
        await rpc.change_option(gid, {"all-proxy": vpn.proxy_url if req.on else ""})
        vpn.routed[gid] = req.on
        poller.poke()
        store.add_event("info", f"{gid} now " + ("uses the VPN" if req.on else "connects directly"), gid=gid)
        return {"ok": True, "vpn": req.on}

    @app.post("/api/after-all")
    async def set_after_all(req: AfterAllRequest):
        """When the downloads finish: shut down, suspend, or nothing (one-off)."""
        try:
            after_all.set(req.action)
        except ValueError as exc:
            raise HTTPException(400, str(exc)) from exc
        poller.poke()
        return {"ok": True, **after_all.status()}

    @app.get("/api/rules")
    async def get_rules():
        return {
            "enabled": engine.enabled,
            "speed_source": engine.speed_source(),
            "speed_sources": list(SPEED_SOURCES),
            "rules": cfg.rules,
            "actions": list(ACTIONS),
            "triggers": engine.trigger_log[:100],
            "state": engine.public_state(),
        }

    @app.post("/api/rules")
    async def set_rules(req: RulesRequest):
        if req.enabled is not None:
            cfg.data["rules_enabled"] = bool(req.enabled)
        if req.speed_source is not None:
            choice = req.speed_source.strip().lower()
            if choice not in SPEED_SOURCES:
                raise HTTPException(
                    400, f"speed_source must be one of: {', '.join(SPEED_SOURCES)}"
                )
            cfg.data["rules_speed_source"] = choice
            cfg._user["rules_speed_source"] = choice
        if req.rules is not None:
            problems: list[str] = []
            names: set[str] = set()
            for rule in req.rules:
                for problem in engine.validate(rule):
                    problems.append(f"{rule.get('name', '?')}: {problem}")
                name = str(rule.get("name", ""))
                if name in names:
                    problems.append(f"duplicate rule name {name!r}")
                names.add(name)
            if problems:
                raise HTTPException(400, "; ".join(problems))
            cfg.rules = req.rules
        cfg.save()
        store.add_event("info", "Rules updated")
        return {
            "ok": True,
            "enabled": engine.enabled,
            "speed_source": engine.speed_source(),
            "rules": cfg.rules,
        }

    @app.post("/api/rules/{name}/toggle")
    async def toggle_rule(name: str, enabled: bool | None = Body(default=None, embed=True)):
        rules = cfg.rules
        for rule in rules:
            if rule.get("name") == name:
                rule["enabled"] = (not rule.get("enabled", True)) if enabled is None else bool(enabled)
                cfg.rules = rules
                cfg.save()
                store.add_event(
                    "info", f"Rule {name} {'enabled' if rule['enabled'] else 'disabled'}"
                )
                return {"ok": True, "rule": rule}
        raise HTTPException(404, f"no rule named {name!r}")

    # ---- finished-download history --------------------------------------
    @app.get("/api/history")
    async def history_list(limit: int = 200, status: str | None = None):
        return {"summary": history.summary(), "entries": history.list(limit, status)}

    # A finished torrent's file list and magnet are not in the snapshot: they
    # are fetched once, right after it finishes, while aria2 (or qBittorrent)
    # still has it.
    enrich_task: dict[str, asyncio.Task | None] = {"task": None}

    def _enrich_history_soon() -> None:
        if history.pending_files and not (enrich_task["task"] and not enrich_task["task"].done()):
            enrich_task["task"] = asyncio.get_running_loop().create_task(_enrich_history())

    async def _enrich_history() -> None:
        for key in list(history.pending_files):
            entry = history.entries.get(key)
            gid = (entry or {}).get("gid", "")
            try:
                if not gid:
                    raise ValueError("no gid")
                if qbt.is_gid(gid):
                    detail = await qb.detail(gid)
                    files = detail.get("files") or []
                    magnet = entry.get("url", "") if str(entry.get("url", "")).startswith("magnet:") else ""
                    if not magnet and entry.get("infoHash"):
                        magnet = _magnet(entry["infoHash"], entry.get("name", ""), [])
                else:
                    status = await rpc.tell_status(gid, ["bittorrent", "infoHash"])
                    files = await rpc.get_files(gid)
                    trackers = [t for tier in (status.get("bittorrent") or {}).get("announceList") or [] for t in tier]
                    magnet = entry.get("url", "") if str(entry.get("url", "")).startswith("magnet:") else ""
                    if status.get("infoHash"):
                        magnet = magnet or _magnet(status["infoHash"], entry.get("name", ""), trackers)
                history.set_files(key, gid, files, magnet)
            except Exception:  # noqa: BLE001 — gone already, or not a torrent after all
                history.pending_files.discard(key)

    def _magnet(info_hash: str, name: str, trackers: list[str]) -> str:
        from urllib.parse import quote

        parts = [f"magnet:?xt=urn:btih:{info_hash}"]
        if name:
            parts.append(f"dn={quote(name)}")
        parts += [f"tr={quote(t, safe='')}" for t in trackers]
        return "&".join(parts)

    @app.get("/api/history/{key:path}")
    async def history_entry(key: str):
        """One finished download, with its files checked against the disk."""
        entry = history.detail(key)
        if not entry:
            raise HTTPException(404, "no such history entry")
        return entry

    @app.post("/api/history/fetch")
    async def history_fetch(req: HistoryFetchRequest):
        """Add a finished torrent again for the files it skipped or lost.

        It goes back into the same folder choosing the picked files plus the
        ones already on disk; aria2 verifies the pieces it finds there
        (check-integrity), so nothing finished is downloaded twice. When it
        finishes, it is recorded over the same entry (keyed by its path).
        """
        entry = history.detail(req.key)
        if not entry:
            raise HTTPException(404, "no such history entry")
        magnet = entry.get("magnet") or (entry.get("url") if str(entry.get("url", "")).startswith("magnet:") else "")
        if not magnet:
            raise HTTPException(409, "this entry has no magnet link or info hash to add it again by")
        have = {f["index"] for f in entry.get("files") or [] if f.get("selected") and f.get("exists")}
        if req.levels is not None:
            # The tree says it all: what is set to "don't download" stays out,
            # even a file already there.
            wanted = {int(i) for i, level in req.levels.items() if int(level) > 0}
            chosen = sorted(wanted)
        else:
            chosen = sorted(set(int(i) for i in req.indices) | have)
        if not chosen:
            raise HTTPException(400, "pick at least one file")
        directory = entry.get("dir") or router.base_dir()
        if qbt.is_gid(entry.get("gid", "")) and qb.ready:
            gid = await qb.add_magnet(magnet, {"dir": directory, "pause-metadata": "true"})
            asyncio.get_running_loop().create_task(_qb_select_when_ready(gid, chosen, req.levels))
        else:
            gid = await rpc.add_uri([magnet], {
                "dir": directory,
                "select-file": ",".join(str(i) for i in chosen),
                "check-integrity": "true",
            })
        history.set_levels(req.key, {int(i): int(v) for i, v in (req.levels or {}).items()} or {i: 1 for i in chosen})
        store.add_event("info", f"Fetching {len(set(chosen) - have)} more file(s) of {entry.get('name', '')}", gid=gid)
        poller.poke()
        return {"ok": True, "gid": gid, "select-file": chosen}

    async def _qb_select_when_ready(gid: str, chosen: list[int], levels: dict | None = None) -> None:
        """qBittorrent knows a magnet's files only once its metadata is in."""
        for _ in range(240):
            try:
                if (await qb.detail(gid)).get("files"):
                    if levels:
                        await qb.set_levels(gid, {str(i): int(v) for i, v in levels.items()})
                    else:
                        await qb.select(gid, chosen)
                    await qb.client.simple("recheck", [qbt.hash_of(gid)])
                    await qb.resume(gid)
                    return
            except Exception:  # noqa: BLE001 — not there yet
                pass
            await asyncio.sleep(1)

    @app.post("/api/history/readd")
    async def history_readd(req: HistoryKeyRequest):
        """Queue a past download again from its recorded URL."""
        entry = history.get(req.key)
        if not entry:
            raise HTTPException(404, "no such history entry")
        url = entry.get("url")
        if not url:
            raise HTTPException(
                409, "no URL was recorded for this entry (torrent or metadata download)"
            )
        options = {}
        if entry.get("dir"):
            options["dir"] = entry["dir"]
        if qbt.is_magnet(url) and qb.ready:
            gid = await qb.add_magnet(url, clean_options(options))
            poller.poke()
            store.add_event("info", f"Re-added from history: {entry.get('name') or url}")
            return {"ok": True, "gid": gid}
        if entry.get("name"):
            options["out"] = os.path.basename(entry["name"])
        gid = await rpc.add_uri([url], vpn.route([url], clean_options(options)))
        poller.poke()
        store.add_event("info", f"Re-added from history: {entry.get('name') or url}")
        return {"ok": True, "gid": gid}

    @app.post("/api/history/remove")
    async def history_remove(req: HistoryKeyRequest):
        if not history.remove(req.key):
            raise HTTPException(404, "no such history entry")
        return {"ok": True}

    @app.post("/api/history-clear")
    async def history_clear(purge_aria2: bool = True):
        """Clear the record *and* aria2's own finished results.

        Clearing only our own file left every finished download still listed,
        because aria2 keeps its results until they are purged or it restarts —
        which read as "clear did nothing".
        """
        removed = history.clear()
        purged = False
        if purge_aria2:
            try:
                await rpc.purge_results()
                purged = True
            except (Aria2Error, aiohttp.ClientError):
                pass
        poller.poke()
        store.add_event(
            "info",
            f"History cleared ({removed} record(s))"
            + (" and aria2's finished results purged" if purged else ""),
        )
        return {"ok": True, "removed": removed, "purgedAria2Results": purged}

    # ---- browser intake ---------------------------------------------------
    @app.get("/api/intake/ping")
    async def intake_ping():
        return {
            "ok": True,
            "name": "Aria Download Manager",
            "version": VERSION,
            "aria2": supervisor.status().get("running", False),
            "torrentEngine": qbt.ENGINE if qb.ready else "aria2",
            "defaultDir": cfg.get("aria2.options.dir"),
            "socket": ipc.path,
        }

    @app.post("/api/intake/probe")
    async def intake_probe(req: ProbeRequest):
        """Size, server-side name and kind of a link, for the download dialog.

        A HEAD first; servers that refuse it get a one-byte ranged GET, which
        also says whether the download can resume. Never fails the dialog: an
        unreachable link just comes back with nothing known.
        """
        if qbt.is_magnet(req.url):
            return {"ok": True, "kind": "torrent", "magnet": True,
                    "name": magnet_name(req.url)}
        headers: dict[str, str] = {}
        if req.cookie:
            headers["Cookie"] = req.cookie
        if req.referer:
            headers["Referer"] = req.referer
        if req.userAgent:
            headers["User-Agent"] = req.userAgent
        through = vpn.wants(req.url, req.vpn)
        info = await _probe_link(req.url, headers, proxy=vpn.proxy_url if through else None)
        # Whether it will download through the VPN, so the dialog's switch
        # starts where the site list puts it; the switch shows while it is on.
        info["vpn"] = through
        info["vpnEnabled"] = vpn.enabled
        if not info["name"]:
            info["name"] = os.path.basename(str(info["finalUrl"]).split("?")[0].rstrip("/"))
        # A link named as a file that answers with a web page: the site only
        # gives the file to a browser (MediaFire's captcha comes back as
        # "download_repair.php"). Keep the link's own name, and say so.
        asked = unquote(os.path.basename(req.url.split("?")[0].rstrip("/")))
        info["page"] = ("html" in info["contentType"].lower()
                        and filetools.expects_binary(asked or str(info["name"])))
        if info["page"] and asked:
            info["name"] = asked
        if ("bittorrent" in info["contentType"].lower()
                or str(info["name"]).lower().endswith(".torrent")):
            info["kind"] = "torrent"
        return info

    @app.get("/api/folders")
    async def folders(name: str = ""):
        """The folders a download can go to, for the dialog's folder menu.

        The download folder, the sorting folders, and the one this file's
        type belongs in (``suggested``), which the dialogs preselect.
        """
        base = router.base_dir()
        presets = [{"label": "Downloads", "path": base, "category": ""}]
        seen = {base}
        for category in routing_mod.CATEGORIES:
            path = router.folder_for(category)
            if path in seen:
                continue
            seen.add(path)
            presets.append({"label": os.path.basename(path.rstrip("/")) or category.capitalize(),
                            "path": path, "category": category})
        # The folder this file's type belongs in, whether or not sorting is on:
        # the dialogs start there (a .zip in Archives), and the user can still
        # pick another.
        suggested = router.folder_for(router.category_of(name)) if name else ""
        # The extensions behind each type, so a dialog adding many links can
        # say where each one goes before adding them.
        return {"base": base, "sorting": router.enabled, "presets": presets,
                "suggested": suggested, "picker": compositor.picker_available(),
                "extensions": router.extensions()}

    @app.post("/api/pick-folder")
    async def pick_folder(req: PickFolderRequest):
        """Open a native folder chooser (zenity, kdialog or yad) and return the pick."""
        chosen = await compositor.pick_folder(req.start or router.base_dir(), req.title)
        if chosen is None:
            raise HTTPException(501, "no folder picker installed (zenity, kdialog or yad)")
        return {"ok": True, "path": chosen}

    @app.post("/api/download/{gid}/open")
    async def open_download(gid: str, req: OpenRequest):
        """Open a download's file, or its folder, on the desktop.

        Only paths the manager itself reported for that download are opened,
        never one sent by the caller.
        """
        row = next((d for d in store.snapshot.get("downloads", []) if d.get("gid") == gid), None)
        if not row:
            raise HTTPException(404, "no such download")
        if req.file:
            # One of its files (a torrent's tree), as aria2 or qBittorrent lists
            # them, or a folder of its tree that holds one.
            files = (await qb.detail(gid)).get("files") if qbt.is_gid(gid) else await rpc.get_files(gid)
            target = _reported_target(req.file, [f.get("path") for f in files or []], row.get("dir") or "")
            return await _open_reported(target, os.path.dirname(target), req.folder)
        return await _open_reported(row.get("path") or "", row.get("dir") or "", req.folder)

    @app.post("/api/history/open")
    async def open_history(req: OpenRequest):
        """Open a past download's file, or its folder, from what history recorded."""
        entry = history.get(req.key or "")
        if not entry:
            raise HTTPException(404, "no such history entry")
        if req.file:
            # Only a file the manager recorded for this entry, or a folder of
            # its tree that holds one, never any path.
            target = _reported_target(req.file, [f.get("path") for f in entry.get("files") or []], entry.get("dir") or "")
            return await _open_reported(target, os.path.dirname(target), req.folder)
        return await _open_reported(entry.get("path") or "", entry.get("dir") or "", req.folder)

    async def _open_reported(path: str, folder: str, want_folder: bool) -> dict:
        target = (folder or os.path.dirname(path)) if want_folder else path
        if not target or not os.path.exists(target):
            raise HTTPException(410, "the file is no longer there" if not want_folder else "the folder is no longer there")
        if not await compositor.open_path(target):
            raise HTTPException(501, "nothing to open it with (xdg-open is not installed)")
        return {"ok": True, "opened": target}

    @app.post("/api/window/float")
    async def float_window(req: FloatRequest):
        """Float the window titled so (niri, Hyprland), unless turned off.

        Windows cannot ask a tiling compositor to float them, so the dialog and
        the DankBar window ask the manager, which asks the compositor.
        """
        if not cfg.get("desktop.float_windows", True):
            return {"ok": True, "floated": ""}
        size = (max(0, min(req.width, 4000)), max(0, min(req.height, 4000)))
        return {"ok": True, "floated": await compositor.float_window(req.title, *size, exact=req.exact)}

    @app.post("/api/window/resize")
    async def resize_window(req: FloatRequest):
        """Resize a window (the download dialog fitting what it shows)."""
        size = (max(0, min(req.width, 4000)), max(0, min(req.height, 4000)))
        return {"ok": True, "by": await compositor.resize_window(req.title, *size, exact=req.exact)}

    @app.post("/api/window/column")
    async def size_window_column(req: ColumnRequest):
        """Open the DankBar window's column at a width when it opens tiled."""
        if req.width not in compositor.COLUMN_WIDTHS:
            raise HTTPException(400, f"width must be one of: {', '.join(compositor.COLUMN_WIDTHS)}")
        return {"ok": True, **await compositor.size_column(req.title, req.width, exact=req.exact)}

    @app.post("/api/window/focus")
    async def focus_window(req: FloatRequest):
        """Focus the window titled so if it is open elsewhere (niri, Hyprland).

        The DankBar window's "open" asks first: one left on another
        workspace is brought forward rather than closed unseen.
        """
        return {"ok": True, **await compositor.focus_window(req.title, exact=req.exact)}

    @app.post("/api/window/maximize")
    async def maximize_window(req: FloatRequest):
        """Fill the screen with the window titled so, or put it back (niri, Hyprland).

        niri ignores a floating window's own maximize request, so the DankBar
        window's maximize button asks the manager.
        """
        return {"ok": True, **await compositor.toggle_maximize(req.title, exact=req.exact)}

    @app.post("/api/intake/add")
    async def intake_add(req: IntakeRequest):
        uris = split_uris(req.urls, req.url)
        if not uris:
            raise HTTPException(400, "no url given")
        refuse_unfetchable(uris)
        req.target = _route(req.target)
        if req.target:
            extra = req.headers if isinstance(req.headers, dict) else _header_dict(req.headers)
            headers = _remote_headers(extra, req.cookie, req.referer, req.userAgent)
            result = await _to_phone(req.target, uris, headers, page=req.referer or "",
                                     name=os.path.basename((req.filename or "").strip()),
                                     folder=req.remoteFolder or "", paused=req.paused,
                                     source=req.source or "browser", torrent_files=req.torrentFiles)
            store.captured_at = time.time()
            return result

        options = clean_options(req.options)
        net = options.pop(vpn_mod.CHOICE_KEY, "auto")
        headers: list[str] = list(options.pop("header", []) or []) if isinstance(
            options.get("header"), list
        ) else ([options.pop("header")] if options.get("header") else [])
        if isinstance(req.headers, dict):
            headers.extend(f"{k}: {v}" for k, v in req.headers.items() if k and v)
        else:
            headers.extend(str(h) for h in req.headers if str(h).strip())
        if req.cookie:
            headers.append(f"Cookie: {req.cookie}")
        if headers:
            options["header"] = headers
        if req.referer:
            options["referer"] = req.referer
        if req.userAgent:
            options["user-agent"] = req.userAgent
        if req.dir:
            options["dir"] = str(req.dir)
        if req.filename:
            # 'out' must stay a bare filename; a path here would escape dir.
            options["out"] = os.path.basename(req.filename.strip()) or req.filename.strip()
        if req.paused:
            options["pause"] = "true"

        fetch_headers: dict[str, str] = {}
        for line in headers:
            name, _, value = str(line).partition(":")
            if name.strip() and value.strip():
                fetch_headers[name.strip()] = value.strip()
        if req.referer:
            fetch_headers["Referer"] = req.referer
        if req.userAgent:
            fetch_headers["User-Agent"] = req.userAgent
        torrent_options = {k: v for k, v in options.items()
                           if k in ("dir", "pause", "download-only", "pause-metadata",
                                    "max-download-limit", "max-upload-limit")}
        # A browser download is often named only by its Content-Disposition.
        named_torrent = (req.filename or "").strip().lower().endswith(".torrent")
        existing: list[str] = []
        qb_gids, rest = await _add_to_qb(uris, torrent_options, req.paused, fetch_headers,
                                         maybe_torrent=named_torrent, existing=existing)
        gids = qb_gids + [await rpc.add_uri([uri], vpn.route([uri], {**options, vpn_mod.CHOICE_KEY: net}), None)
                          for uri in rest]
        store.captured_at = time.time()
        poller.poke()
        origin = req.source or "browser"
        store.add_event(
            "info",
            f"Browser queued {os.path.basename(uris[0].split('?')[0]) or uris[0]}"
            + (f" (+{len(uris) - 1} more)" if len(uris) > 1 else ""),
            gids=gids,
            source=origin,
        )
        # Torrents that were already there: the download dialog must not
        # treat them as its own (and remove them when it is closed).
        return {"ok": True, "gids": gids, "count": len(gids), "existing": existing}

    return app
