"""The session pause: halt every transfer without pausing the downloads.

Like qBittorrent's "pause session". Pause all changes each download — they
become paused, and resuming all also starts the ones the user had paused on
purpose. A paused session leaves each download as it was: one that was running
still reads as running (at 0 B/s), a queued one as queued, a paused one as
paused, and resuming the session carries on exactly from there.

Neither aria2 nor qBittorrent's WebAPI has such a switch, so underneath every
download that was running or queued is paused and *held*: remembered with the
status it had. While the session is paused:

* the snapshot shows held downloads with their held status and no speed;
* anything that would start a download is gated: a new add goes in paused and
  held, resuming one (by hand, by a rule, by folder sorting after a magnet's
  metadata) holds it instead, so it starts when the session does;
* pausing a held download lets go of it: it stays paused when the session
  resumes, as the user asked;
* the poller re-pauses anything that slipped past (a torrent its metadata
  turned into, another aria2 client on the same RPC) and holds it too.

The state is saved, so a paused session stays paused across a restart.
"""

from __future__ import annotations

import contextlib
import json
import os
import time
from pathlib import Path
from typing import Any

from . import qbittorrent as qbt

#: Statuses a download is running or about to run in: what a pause holds.
LIVE = ("active", "waiting")
#: Statuses a held download leaves the session in: done with, nothing to hold.
FINAL = ("complete", "error", "removed")

#: What "Pause all" / "Resume all" may be limited to.
KINDS = ("all", "torrent", "direct")


def is_qb(gid: str) -> bool:
    return qbt.is_gid(gid)


def kind_of(row: dict) -> str:
    """"torrent" for a torrent or magnet (either engine), else "direct"."""
    if row.get("engine", "aria2") != "aria2":
        return "torrent"
    if row.get("isTorrent") or row.get("isMetadata"):
        return "torrent"
    return "torrent" if str(row.get("firstUri", "")).lower().startswith("magnet:") else "direct"


def matches(row: dict, kind: str) -> bool:
    return kind in ("", "all") or kind_of(row) == kind


class Session:
    def __init__(self, path: Path | None = None, on_event=None):
        self.path = path
        self.on_event = on_event or (lambda *a, **k: None)
        self.paused = False
        self.since: float | None = None
        #: gid -> the status it had when it was held ("active" | "waiting").
        self.held: dict[str, str] = {}
        self.rpc = None
        self.qb = None
        self._load()

    # ---- wiring --------------------------------------------------------
    def bind(self, rpc, qb) -> None:
        """The engines it pauses through; they ask it before starting anything."""
        self.rpc, self.qb = rpc, qb
        rpc.session_pause = self
        qb.session_pause = self

    # ---- persistence ---------------------------------------------------
    def _load(self) -> None:
        if not self.path:
            return
        with contextlib.suppress(OSError, ValueError, TypeError, AttributeError):
            data = json.loads(self.path.read_text(encoding="utf-8"))
            self.paused = bool(data.get("paused"))
            self.since = data.get("since") if self.paused else None
            self.held = {str(g): str(s) for g, s in (data.get("held") or {}).items()
                         if s in LIVE} if self.paused else {}

    def _save(self) -> None:
        if not self.path:
            return
        try:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            tmp = self.path.with_suffix(".tmp")
            tmp.write_text(json.dumps({"paused": self.paused, "since": self.since,
                                       "held": self.held}), encoding="utf-8")
            os.replace(tmp, self.path)
        except OSError as exc:
            self.on_event("error", f"Could not save the session pause: {exc}")

    # ---- the gate: what the engines ask --------------------------------
    def hold(self, gid: str, status: str = "waiting") -> None:
        """Remember a download to start when the session resumes."""
        if gid and gid not in self.held:
            self.held[gid] = status if status in LIVE else "waiting"
            self._save()

    def release(self, gid: str) -> bool:
        """Let go of a held download (the user paused it); was it held?"""
        if self.held.pop(gid, None) is None:
            return False
        self._save()
        return True

    # ---- pausing and resuming the session ------------------------------
    async def pause(self, downloads: list[dict]) -> int:
        """Halt every running and queued download; how many were held."""
        if not self.paused:
            self.paused = True
            self.since = time.time()
        count = 0
        for row in downloads:
            gid = row.get("gid") or ""
            if not gid or row.get("status") not in LIVE or gid in self.held:
                continue
            if await self._halt(gid):
                self.held[gid] = row["status"]
                count += 1
        self._save()
        self.on_event("info", f"Transfers halted: {count} download(s) held where they are")
        return count

    async def resume(self) -> int:
        """Start everything the pause held, in their queue order; how many."""
        held, self.held = self.held, {}
        self.paused, self.since = False, None
        self._save()
        started = 0
        for gid in held:
            with contextlib.suppress(Exception):
                if is_qb(gid):
                    await self.qb.client.resume([qbt.hash_of(gid)])
                else:
                    await self.rpc.call("aria2.unpause", gid)
                started += 1
        self.on_event("info", f"Transfers resumed: {started} download(s) carry on")
        return started

    async def _halt(self, gid: str) -> bool:
        try:
            if is_qb(gid):
                await self.qb.client.stop([qbt.hash_of(gid)])
            else:
                await self.rpc.call("aria2.forcePause", gid)
            return True
        except Exception:  # noqa: BLE001 — it finished or went in the meantime
            return False

    # ---- every poll ----------------------------------------------------
    async def enforce(self, downloads: list[dict], qb_seen: bool) -> None:
        """Keep the session halted, then show held downloads as they were.

        ``qb_seen``: qBittorrent's rows are in ``downloads`` this tick. When
        it is not answering, its held torrents are kept, not forgotten.
        """
        if not self.paused:
            return
        rows = {row.get("gid"): row for row in downloads if row.get("gid")}
        changed = False
        for gid in list(self.held):
            row = rows.get(gid)
            if row is None:
                if is_qb(gid) and not qb_seen:
                    continue
                del self.held[gid]  # removed meanwhile
                changed = True
            elif row.get("status") == "error" or (row.get("status") in FINAL and not is_qb(gid)):
                # A stopped seeding torrent reads as complete in qBittorrent:
                # that one is held all the same, to share again on resume.
                del self.held[gid]
                changed = True
        for gid, row in rows.items():
            if row.get("status") not in LIVE:
                continue
            # Running although the session is paused: something started it
            # behind the gate's back. Halt it, and start it with the rest.
            if await self._halt(gid) and gid not in self.held:
                self.held[gid] = row["status"]
                changed = True
        if changed:
            self._save()
        for gid, status in self.held.items():
            row = rows.get(gid)
            if row is None:
                continue
            row["status"] = status
            row["sessionHeld"] = True
            row["downloadSpeed"] = row["uploadSpeed"] = 0
            row["speed"] = 0
            row["measuredSpeed"] = 0
            row["eta"] = None
            row["connections"] = 0

    def public_state(self) -> dict[str, Any]:
        return {"paused": self.paused, "since": self.since, "held": len(self.held)}
