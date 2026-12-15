"""Slow mode: one switch that caps every download, and gives the speed back.

The normal download limit (``aria2.options.max-overall-download-limit``) stays
what Settings says. While slow mode is on, aria2 and qBittorrent run at the
slow limit instead; turning it off puts the normal limit back. Both values
live in the manager's config (``slow_mode``), so a restart keeps the state.

To the settings forms it is two more options, ``slow-mode`` and
``slow-mode-limit``, the same way ``download-only`` is one.
"""

from __future__ import annotations

import re
from typing import Any

KEY = "slow-mode"
LIMIT_KEY = "slow-mode-limit"
DEFAULT_LIMIT = "1M"
#: What aria2 takes for a speed: a whole number, optionally K or M.
_SPEED = re.compile(r"^[1-9]\d*[KkMm]?$")


def truthy(value: Any) -> bool:
    return str(value).strip().lower() in ("true", "1", "yes", "on")


def valid_limit(value: Any) -> str:
    """A usable slow limit, upper-cased, or ValueError. 0 would be no limit."""
    text = str(value or "").strip().upper()
    if not _SPEED.match(text):
        raise ValueError(f"{LIMIT_KEY}: a speed like 500K or 2M, above 0: {value!r}")
    return text


def enabled(cfg) -> bool:
    return bool(cfg.get("slow_mode.enabled", False))


def limit(cfg) -> str:
    try:
        return valid_limit(cfg.get("slow_mode.download_limit", DEFAULT_LIMIT))
    except ValueError:
        return DEFAULT_LIMIT


def configured_limit(cfg) -> str:
    return str((cfg.get("aria2.options", {}) or {}).get("max-overall-download-limit") or "0")


def live_limit(cfg) -> str:
    """The download limit that should be in force right now."""
    return limit(cfg) if enabled(cfg) else configured_limit(cfg)


class SlowMode:
    def __init__(self, cfg, rpc, qb, on_event):
        self.cfg = cfg
        self.rpc = rpc
        self.qb = qb
        self.on_event = on_event

    @property
    def enabled(self) -> bool:
        return enabled(self.cfg)

    @property
    def limit(self) -> str:
        return limit(self.cfg)

    def configured_limit(self) -> str:
        return configured_limit(self.cfg)

    async def apply(self) -> None:
        """Put the limit that should be in force on aria2 and qBittorrent."""
        await self.rpc.change_global_option({"max-overall-download-limit": live_limit(self.cfg)})
        await self.qb.apply_download_limit()

    async def set(self, on: bool | None = None, new_limit: str | None = None) -> None:
        changed_limit = new_limit is not None and valid_limit(new_limit) != self.limit
        was = self.enabled
        for holder in (self.cfg.data, self.cfg._user):
            if not isinstance(holder.get("slow_mode"), dict):
                holder["slow_mode"] = {}
            if on is not None:
                holder["slow_mode"]["enabled"] = bool(on)
            if new_limit is not None:
                holder["slow_mode"]["download_limit"] = valid_limit(new_limit)
        self.cfg.save()
        if self.enabled != was or (self.enabled and changed_limit):
            await self.apply()
        if self.enabled != was:
            self.on_event("info", f"Slow mode on: downloads capped at {self.limit}/s" if self.enabled
                          else "Slow mode off: normal speed")

    def public_state(self) -> dict:
        return {"enabled": self.enabled, "limit": self.limit}
