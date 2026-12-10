"""Snapshot polling, normalisation and fan-out to the socket's stream subscribers."""

from __future__ import annotations

import asyncio
import itertools
import os
import time
from collections import deque
from typing import Any

from .rpc import STATUS_KEYS, Aria2RPC

#: Samples kept per download, and the shortest span worth dividing by. At the
#: default 1s poll interval this measures speed over roughly three seconds.
SPEED_SAMPLES = 4
MIN_SPEED_WINDOW = 1.5


def _int(value: Any, default: int = 0) -> int:
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


#: aria2 names a magnet's metadata fetch after the torrent, with this in front.
METADATA_PREFIX = "[METADATA]"


def derive_name(item: dict) -> str:
    bt = item.get("bittorrent") or {}
    info = bt.get("info") or {}
    if info.get("name"):
        return str(info["name"])
    files = item.get("files") or []
    if files:
        path = files[0].get("path") or ""
        if path:
            return os.path.basename(path.rstrip("/")) or path
        uris = files[0].get("uris") or []
        if uris and uris[0].get("uri"):
            return os.path.basename(uris[0]["uri"].split("?")[0]) or uris[0]["uri"]
    if item.get("infoHash"):
        return f"[metadata] {item['infoHash'][:16]}"
    return item.get("gid", "?")


def is_metadata(item: dict) -> bool:
    """A magnet's metadata fetch: the throwaway download aria2 runs first.

    It is a real download to aria2 — it finishes, lands in the stopped list and
    reports a path that is not a file — but to a person it is just the wait
    before the torrent itself starts.

    aria2 marks it by the name, but where that name appears varies: a finished
    one reports `bittorrent` with only the announce list and no `info` at all,
    and the prefix is left on the file path alone. The path is also the tell
    that this is not a file: a real download's is absolute, this one is just
    the name.
    """
    files = item.get("files") or []
    path = str((files[0].get("path") if files else "") or "")
    name = str(((item.get("bittorrent") or {}).get("info") or {}).get("name") or "")
    if not (name.startswith(METADATA_PREFIX) or path.startswith(METADATA_PREFIX)):
        return False
    return not os.path.isabs(path)


def shown_speed(row: dict) -> int:
    """The one speed a download shows, everywhere it is shown.

    aria2's own figure is a long average that lags a stall; the measured one
    (bytes written over a few seconds) is what actually arrived. The measured
    one wins when the two clearly disagree. qBittorrent's figure is its own,
    and nothing is measured against it.
    """
    speed = int(row.get("downloadSpeed") or 0)
    measured = None if row.get("engine") == "qbittorrent" else row.get("measuredSpeed")
    if measured is not None and abs(measured - speed) > max(65536, speed * 0.35):
        return int(measured)
    return speed


def normalize(item: dict) -> dict:
    total = _int(item.get("totalLength"))
    done = _int(item.get("completedLength"))
    speed = _int(item.get("downloadSpeed"))
    up_speed = _int(item.get("uploadSpeed"))
    files = item.get("files") or []
    eta = None
    if speed > 0 and total > done:
        eta = round((total - done) / speed)
    metadata = is_metadata(item)
    name = derive_name(item)
    if metadata:
        # Shown as the torrent it is fetching, not as aria2's internal name.
        name = name[len(METADATA_PREFIX):].strip() or name
    return {
        "gid": item.get("gid", ""),
        "engine": "aria2",
        "status": item.get("status", "unknown"),
        "name": name,
        "isMetadata": metadata,
        "total": total,
        "completed": done,
        "uploaded": _int(item.get("uploadLength")),
        "progress": round(done / total * 100, 2) if total else 0.0,
        "downloadSpeed": speed,
        "uploadSpeed": up_speed,
        "connections": _int(item.get("connections")),
        "numSeeders": _int(item.get("numSeeders")),
        "seeder": item.get("seeder") == "true",
        "dir": item.get("dir", ""),
        "eta": eta,
        "numFiles": len(files),
        # Set while aria2 checks a finished file against its checksum (or a
        # torrent's pieces): how far it got, and whether it is queued for it.
        "verifiedLength": _int(item.get("verifiedLength")),
        "verifyPending": item.get("verifyIntegrityPending") == "true",
        "numPieces": _int(item.get("numPieces")),
        "pieceLength": _int(item.get("pieceLength")),
        "isTorrent": bool(item.get("bittorrent")),
        "infoHash": item.get("infoHash", ""),
        "errorCode": item.get("errorCode"),
        "errorMessage": item.get("errorMessage"),
        "following": item.get("following"),
        "followedBy": item.get("followedBy") or [],
        "path": (files[0].get("path") if files else "") or "",
        "firstUri": next(
            (
                u.get("uri")
                for f in files
                for u in (f.get("uris") or [])
                if u.get("uri")
            ),
            "",
        ),
    }


def aria2_only(snapshot: dict) -> dict:
    """The snapshot as aria2 alone sees it: no other engine's rows."""
    return {**snapshot, "downloads": [d for d in snapshot.get("downloads", []) if d.get("engine", "aria2") == "aria2"]}


class Store:
    """Latest snapshot + rolling event log + stream subscriber queues."""

    def __init__(self, max_events: int = 500):
        self.snapshot: dict[str, Any] = {
            "ts": 0.0,
            "downloads": [],
            "global": {},
            "counts": {},
            "aria2": {},
            "rules": {},
        }
        self.events: deque[dict] = deque(maxlen=max_events)
        self._subscribers: set[asyncio.Queue] = set()
        self._ids = itertools.count(1)
        #: When the browser last handed over a download (0: not since start).
        #: In every snapshot, so a bar that only polls can still animate on it.
        self.captured_at = 0.0

    # ---- pub/sub ---------------------------------------------------------
    def subscribe(self) -> asyncio.Queue:
        queue: asyncio.Queue = asyncio.Queue(maxsize=32)
        self._subscribers.add(queue)
        return queue

    def unsubscribe(self, queue: asyncio.Queue) -> None:
        self._subscribers.discard(queue)

    @property
    def has_subscribers(self) -> bool:
        """Is any UI actually watching the stream right now?"""
        return bool(self._subscribers)

    def publish(self, message: dict) -> None:
        for queue in list(self._subscribers):
            if queue.full():  # slow client: drop the oldest frame
                try:
                    queue.get_nowait()
                except asyncio.QueueEmpty:
                    pass
            try:
                queue.put_nowait(message)
            except asyncio.QueueFull:
                pass

    # ---- events ----------------------------------------------------------
    def add_event(self, level: str, message: str, **extra: Any) -> dict:
        event = {
            "id": next(self._ids),
            "ts": time.time(),
            "level": level,
            "message": message,
            **extra,
        }
        self.events.appendleft(event)
        self.publish({"type": "event", "data": event})
        return event

    def event_list(self, limit: int = 200) -> list[dict]:
        return list(itertools.islice(self.events, limit))

    def set_snapshot(self, snapshot: dict) -> None:
        self.snapshot = snapshot
        self.publish({"type": "state", "data": snapshot})


class Poller:
    """Polls aria2 on an interval and drives the rule engine."""

    def __init__(
        self,
        rpc: Aria2RPC,
        store: Store,
        supervisor,
        rules,
        interval: float = 1.0,
        idle_interval: float = 5.0,
    ):
        self.rpc = rpc
        self.store = store
        self.supervisor = supervisor
        self.rules = rules
        self.interval = max(0.25, float(interval))
        #: Used when nothing is downloading *and* no UI is connected. Rules only
        #: ever act on live downloads, so slowing down here costs nothing.
        self.idle_interval = max(self.interval, float(idle_interval))
        #: gid -> recent (timestamp, completedLength) samples, used to derive a
        #: responsive speed without aria2's long smoothing window.
        self._progress: dict[str, deque[tuple[float, int]]] = {}
        #: name -> callable returning extra snapshot sections
        self.extras: dict[str, Any] = {}
        #: callables handed each finished snapshot (e.g. the history recorder)
        self.observers: list[Any] = []
        #: Other engines' downloads (qBittorrent): async callables returning
        #: (rows, {"dl_info_speed", "up_info_speed"}) or None while unavailable.
        self.sources: list[Any] = []
        #: Downloads running elsewhere (the remote Android agent): callables
        #: returning rows. Shown and counted, but outside the session pause and
        #: the speed totals, which are about this computer.
        self.remote_sources: list[Any] = []
        #: The session pause (session.Session), when there is one.
        self.session = None
        self._task: asyncio.Task | None = None
        self._wake = asyncio.Event()
        self._fail_streak = 0
        self._idle = False

    def start(self) -> None:
        if self._task is None:
            self._task = asyncio.create_task(self.run())

    async def stop(self) -> None:
        if self._task:
            self._task.cancel()
            try:
                await self._task
            except asyncio.CancelledError:
                pass
            self._task = None

    def poke(self) -> None:
        """Force an immediate refresh (after a mutating command)."""
        self._idle = False
        self._wake.set()

    @property
    def current_interval(self) -> float:
        return self.idle_interval if self._idle else self.interval

    def _is_idle(self, snapshot: dict) -> bool:
        """Nothing to watch and nobody watching: back off the tick.

        A connected UI always gets the full rate, and so does any download that
        is running, waiting or paused — those are what rules judge.
        """
        if self.store.has_subscribers:
            return False
        counts = snapshot.get("counts") or {}
        live = (counts.get("active", 0) + counts.get("waiting", 0) + counts.get("paused", 0))
        return live == 0

    async def run(self) -> None:
        last = time.monotonic()
        while True:
            try:
                now = time.monotonic()
                dt = now - last
                last = now
                snapshot = await self.poll_once()
                if snapshot is not None:
                    # Rules act through aria2's RPC, so they judge aria2's rows only.
                    # A paused session has every download at 0 B/s on purpose:
                    # nothing there for a stall rule to recover.
                    if not (self.session and self.session.paused):
                        await self.rules.evaluate(aria2_only(snapshot), dt)
                    snapshot["rules"] = self.rules.public_state()
                    for name, provider in self.extras.items():
                        try:
                            snapshot[name] = provider()
                        except Exception as exc:  # a bad extra must not stop polling
                            snapshot[name] = {"error": str(exc)}
                    for observer in self.observers:
                        try:
                            observer(snapshot)
                        except Exception as exc:  # bookkeeping must not stop polling
                            self.store.add_event("error", f"Observer failed: {exc}")
                    self.store.set_snapshot(snapshot)
                    self._idle = self._is_idle(snapshot)
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                self._fail_streak += 1
                if self._fail_streak in (1, 5) or self._fail_streak % 30 == 0:
                    self.store.add_event("error", f"Poll failed: {exc}")
                # The downloads cannot be refreshed, but whether aria2c is up
                # (and why not) can. Without this the last good snapshot kept
                # saying "running" for as long as aria2c stayed down.
                stale = dict(self.store.snapshot)
                stale["ts"] = time.time()
                stale["aria2"] = self.supervisor.status()
                self.store.set_snapshot(stale)
            try:
                await asyncio.wait_for(self._wake.wait(), timeout=self.current_interval)
            except asyncio.TimeoutError:
                pass
            else:
                self._wake.clear()

    def _measure_speed(self, row: dict, now: float) -> None:
        """Add `measuredSpeed`: bytes actually written, over a short window.

        aria2's own `downloadSpeed` is a long moving average, so it keeps
        reporting a healthy figure for several seconds after the bytes stop
        arriving, and ramps up slowly at the start. `completedLength` moves as
        soon as data lands, so its delta reflects reality.

        The window spans several samples rather than one tick: aria2 completes
        data in piece-sized chunks, so a single 1s delta can read zero for a
        download that is merely slow, and a stall detector must not be fooled by
        that. A ~3s window is still far more responsive than aria2's own.
        """
        gid = row["gid"]
        samples = self._progress.get(gid)
        if samples is None:
            samples = self._progress[gid] = deque(maxlen=SPEED_SAMPLES)
        row["measuredSpeed"] = None
        if samples:
            oldest_ts, oldest_done = samples[0]
            elapsed = now - oldest_ts
            delta = row["completed"] - oldest_done
            if delta < 0:
                # The file was restarted or truncated; the window is meaningless.
                samples.clear()
            elif elapsed >= MIN_SPEED_WINDOW:
                row["measuredSpeed"] = int(delta / elapsed)
        samples.append((now, row["completed"]))

    async def poll_once(self) -> dict | None:
        results = await self.rpc.multicall(
            [
                ("aria2.tellActive", [STATUS_KEYS]),
                ("aria2.tellWaiting", [0, 1000, STATUS_KEYS]),
                ("aria2.tellStopped", [0, 1000, STATUS_KEYS]),
                ("aria2.getGlobalStat", []),
            ]
        )
        self._fail_streak = 0
        active, waiting, stopped, stat = (results + [None] * 4)[:4]
        now = time.time()
        downloads: list[dict] = []
        for bucket, queued in ((active, False), (waiting, True), (stopped, False)):
            for offset, item in enumerate(bucket or []):
                row = normalize(item)
                if queued:
                    row["queuePosition"] = offset
                self._measure_speed(row, now)
                downloads.append(row)
        stat = stat or {}
        extra_up = 0
        others_seen = False
        for source in self.sources:
            result = await source()
            if not result:
                continue
            others_seen = True
            rows, transfer = result
            for row in rows:
                self._measure_speed(row, now)
                downloads.append(row)
            extra_up += _int((transfer or {}).get("up_info_speed"))
        # One speed per download, and the total as their sum, so the bar, the
        # speed strip and each row agree; time left comes from the same figure
        # (aria2's and qBittorrent's own estimates each average differently).
        down_total = 0
        for row in downloads:
            row["speed"] = shown_speed(row)
            left = row.get("total", 0) - row.get("completed", 0)
            if row.get("status") == "active":
                down_total += row["speed"]
                row["eta"] = round(left / row["speed"]) if row["speed"] > 0 and left > 0 else None
        if self.session is not None and self.session.paused:
            # Halted, but each download keeps the status it had (session.py).
            await self.session.enforce(downloads, others_seen)
            down_total = sum(row["speed"] for row in downloads if row.get("status") == "active")
            extra_up = 0
            stat = {**stat, "uploadSpeed": 0}
        for source in self.remote_sources:
            try:
                rows = source() or []
            except Exception:  # noqa: BLE001 - a remote source must not stop polling
                rows = []
            for row in rows:
                row["speed"] = int(row.get("downloadSpeed") or 0)
                downloads.append(row)
        others = [d for d in downloads if d.get("engine", "aria2") != "aria2"]
        # Forget downloads that have gone away, so the map cannot grow forever.
        live = {d["gid"] for d in downloads if d["gid"]}
        for gone in [gid for gid in self._progress if gid not in live]:
            del self._progress[gone]
        # A finished download's file can be moved or deleted behind our back, and
        # a row that still offers "open file" for something that is gone is worse
        # than no row at all. Only final states are checked: an active download's
        # file obviously exists, and this runs every tick.
        for row in downloads:
            path = row.get("path") or ""
            # A metadata fetch's "path" is its own name, never a file on disk:
            # checking it only ever produced a false "File missing".
            if path and not row.get("isMetadata") and row.get("status") in ("complete", "error"):
                row["fileExists"] = os.path.exists(path)
        def rows_in(*statuses: str) -> int:
            return len([d for d in downloads if d.get("status") in statuses])

        # From the rows rather than aria2's lists, so a paused session's held
        # downloads count as what they show.
        counts = {
            "active": rows_in("active"),
            "waiting": rows_in("waiting"),
            "paused": rows_in("paused"),
            "stopped": len(stopped or []) + len([d for d in others
                                                 if d.get("status") in ("complete", "error")]),
            "error": rows_in("error"),
            "complete": rows_in("complete"),
            #: Everything aria2 is still holding, which is what an "All" view
            #: shows. Note aria2 forgets stopped downloads when it restarts or
            #: is purged; the history is the durable record.
            "total": len(downloads),
        }
        return {
            "ts": time.time(),
            "downloads": downloads,
            "global": {
                "downloadSpeed": down_total,
                "uploadSpeed": _int(stat.get("uploadSpeed")) + extra_up,
                "numActive": _int(stat.get("numActive")),
                "numWaiting": _int(stat.get("numWaiting")),
                "numStopped": _int(stat.get("numStopped")),
                "numStoppedTotal": _int(stat.get("numStoppedTotal")),
            },
            "counts": counts,
            "aria2": self.supervisor.status(),
            "rules": {},
        }
