"""Configuration loading / merging / persistence."""

from __future__ import annotations

import copy
import os
import secrets
import threading
from pathlib import Path
from typing import Any

import yaml

PKG_DIR = Path(__file__).resolve().parent
PROJECT_DIR = PKG_DIR.parent

DEFAULT_STATE_DIR = Path(
    os.environ.get("XDG_DATA_HOME", Path.home() / ".local" / "share")
) / "aria-download-manager"

# Every key under aria2.options must be a real aria2c long option name; they are
# passed straight to the process as --key=value and aria2c aborts on unknown ones.
DEFAULTS: dict[str, Any] = {
    "server": {
        # The only way into the manager: a Unix socket for the DMS widget and the
        # browser extension (through its native-messaging host). No auth by
        # design — it is mode 0600, this user only.
        # Blank = $XDG_RUNTIME_DIR/aria-download-manager.sock.
        "socket": "",
    },
    "poll_interval": 1.0,
    # Used when nothing is downloading and no UI is connected to the stream.
    "poll_interval_idle": 2.0,
    "aria2": {
        "managed": True,
        "binary": "aria2c",
        "restart_on_exit": True,
        # false = leave aria2c running when the manager exits (downloads carry on;
        # the next run adopts it). true = shut it down with the manager.
        "stop_on_exit": True,
        "startup_timeout": 20.0,
        "rpc": {
            "host": "127.0.0.1",
            "port": 6800,
            # Empty + managed => a random per-run secret is generated.
            "secret": "",
        },
        "session_file": str(DEFAULT_STATE_DIR / "aria2.session"),
        "log_file": str(DEFAULT_STATE_DIR / "aria2.log"),
        "extra_args": [],
        "options": {
            "dir": str(Path.home() / "Downloads"),
            # aria2 resumes its own unfinished downloads from their .aria2
            # control file whatever this says. "true" only adds resuming onto a
            # file it did not start, which also means a *different* file that
            # happens to have the same name: it is written on top of it.
            "continue": "false",
            "max-concurrent-downloads": "5",
            "max-connection-per-server": "16",
            "split": "16",
            "min-split-size": "1M",
            "max-tries": "10",
            "retry-wait": "5",
            "timeout": "60",
            "connect-timeout": "30",
            "max-overall-download-limit": "0",
            "max-download-limit": "0",
            "max-overall-upload-limit": "0",
            "max-upload-limit": "0",
            "file-allocation": "prealloc",
            "auto-file-renaming": "true",
            "allow-overwrite": "false",
            "disk-cache": "32M",
            "follow-torrent": "true",
            "bt-max-peers": "55",
            "seed-ratio": "1.0",
            "enable-dht": "true",
            "http-accept-gzip": "true",
            "remote-time": "true",
            "console-log-level": "warn",
            "log-level": "notice",
            "summary-interval": "0",
        },
    },
    # Finished-download history. aria2's session file only keeps *unfinished*
    # downloads, so completed ones would vanish on restart without this.
    "history": {
        "enabled": True,
        "file": str(DEFAULT_STATE_DIR / "history.json"),
        "max_entries": 2000,
    },
    # Slow mode: one switch that caps every download at download_limit and
    # gives the normal limit back when off (see slowmode.py).
    "slow_mode": {
        "enabled": False,
        "download_limit": "1M",
    },
    # Torrents: never seed, and upload as little as aria2 allows while
    # downloading. Managed by the manager (see seeding.py), not an aria2 option.
    "torrent": {
        "download_only": False,
        # Which engine downloads torrents: auto (qBittorrent when qbittorrent-nox
        # is installed, else aria2c), qbittorrent, or aria2.
        "engine": "auto",
        # qBittorrent only (aria2c's torrents follow max-concurrent-downloads):
        # how many torrents download, seed, and are active in total at once.
        # 0 = unlimited. The defaults are qBittorrent's own.
        "max_active_downloads": 3,
        "max_active_seeding": 3,
        "max_active": 5,
    },
    # Downloads sent to a paired Android phone (remote/, docs/use-cases/
    # remote-android-downloader.md). folder: where on the phone, relative to
    # its download folder ("" = the phone's default). auto_copy: on the same
    # network, copy what this computer sent there back here once it is done,
    # into copy_dir ("" = the download folder).
    "remote": {
        "enabled": True,
        "folder": "",
        "auto_copy": True,
        "copy_dir": "",
        "connections": 8,
    },
    # Desktop integration. float_windows: float the download dialog and the
    # DankBar detached window on niri / Hyprland (see compositor.py).
    "desktop": {
        "float_windows": True,
    },
    # The torrent engine, when it is qBittorrent (see qbittorrent.py).
    "qbittorrent": {
        "managed": True,
        "binary": "qbittorrent-nox",
        "host": "127.0.0.1",
        "port": 8089,
        # Only for an external (managed: false) qBittorrent that wants a login.
        "username": "",
        "password": "",
        "profile": str(DEFAULT_STATE_DIR / "qbittorrent"),
        "restart_on_exit": True,
        "stop_on_exit": True,
        "startup_timeout": 30.0,
    },
    # When downloads finish (finishing.py, afterall.py): the one-off shut down
    # or suspend waits countdown_seconds, showing it, before running these.
    "finish": {
        "countdown_seconds": 60,
        "shutdown_command": ["systemctl", "poweroff"],
        "suspend_command": ["systemctl", "suspend"],
    },
    # A VPN for downloads only (see vpn.py): wireproxy runs WireGuard in user
    # space as a local proxy, and only downloads that choose it (or whose site
    # is listed) use it. Torrents never do. folder holds the WireGuard .conf
    # files (Proton's, say); server is the one in use (blank: the first).
    "vpn": {
        "enabled": False,
        "folder": "~/.config/aria-download-manager/wireguard",
        "server": "",
        "sites": [],
        "port": 25345,
        "binary": "wireproxy",
    },
    # Sort finished-and-in-progress downloads into subfolders by file type.
    # Manager-side (see routing.py): aria2 has one download folder.
    "routing": {
        "enabled": False,
        "folders": {},
        "extensions": {},
    },
    "rules_enabled": True,
    # Which speed figure rules judge by. Per-rule override: when.speed_source.
    #   aria2    - aria2's own downloadSpeed (a moving average; lags a stall)
    #   measured - bytes actually written over the last few seconds (immediate,
    #              but unknown for the first couple of ticks, and a rule will not
    #              fire on an unknown speed)
    #   hybrid   - measured when available, else aria2's figure (default)
    "rules_speed_source": "hybrid",
    "rules": [
        {
            "name": "stall-recovery",
            "enabled": True,
            "description": "Pause+resume a download that drops below 50 KiB/s for 3s.",
            "when": {
                "statuses": ["active"],
                "speed_below": 51200,
                "for_seconds": 3,
                "min_age_seconds": 8,
                "max_progress": 99.0,
            },
            "action": "pause_resume",
            "resume_after_seconds": 1.5,
            "cooldown_seconds": 25,
            "max_triggers": 20,
        },
        {
            "name": "dead-download-restart",
            "enabled": False,
            "description": "Fully re-add a download stuck at 0 B/s for 60s.",
            "when": {
                "statuses": ["active"],
                "speed_below": 1,
                "for_seconds": 60,
                "min_age_seconds": 15,
            },
            "action": "restart",
            "cooldown_seconds": 120,
            "max_triggers": 5,
        },
    ],
}


def deep_merge(base: dict, over: dict) -> dict:
    """Recursively merge ``over`` into a copy of ``base``."""
    out = copy.deepcopy(base)
    for key, value in (over or {}).items():
        if isinstance(value, dict) and isinstance(out.get(key), dict):
            out[key] = deep_merge(out[key], value)
        else:
            out[key] = copy.deepcopy(value)
    return out


def expand(path_like: str | os.PathLike) -> Path:
    return Path(os.path.expandvars(str(path_like))).expanduser()


#: The settings UIs' keys for qBittorrent's queue limits -> their name under
#: "torrent:". Never aria2 options.
TORRENT_QUEUE_KEYS = {
    "torrent-max-active-downloads": "max_active_downloads",
    "torrent-max-active-seeding": "max_active_seeding",
    "torrent-max-active": "max_active",
}


class Config:
    """Mutable config backed by a YAML file.

    Only the keys that differ from :data:`DEFAULTS` are written back, so the
    file stays readable and future default changes still reach the user.
    """

    def __init__(self, path: str | os.PathLike | None = None):
        self.path = Path(path).expanduser() if path else PROJECT_DIR / "config.yaml"
        self._lock = threading.Lock()
        self._user: dict[str, Any] = {}
        self.data: dict[str, Any] = copy.deepcopy(DEFAULTS)
        self.runtime_secret: str = ""
        self.load()

    # ---- io -------------------------------------------------------------
    def load(self) -> None:
        user: dict[str, Any] = {}
        if self.path.is_file():
            loaded = yaml.safe_load(self.path.read_text(encoding="utf-8"))
            if loaded and not isinstance(loaded, dict):
                raise ValueError(f"{self.path}: top level must be a mapping")
            user = loaded or {}
        self._user = user
        self.data = deep_merge(DEFAULTS, user)
        self._post_load()

    def _post_load(self) -> None:
        aria2 = self.data["aria2"]
        secret = str(aria2["rpc"].get("secret") or "")
        if not secret and aria2.get("managed", True):
            # Kept in the state dir rather than in memory so that a *new* run can
            # still talk to an aria2c left behind by an old one (terminal closed,
            # crash) and adopt it instead of failing to bind the RPC port.
            secret = self._stored_secret()
        aria2["rpc"]["secret"] = secret
        for key in ("session_file", "log_file"):
            aria2[key] = str(expand(aria2[key]))
        qbt = self.data.setdefault("qbittorrent", {})
        if qbt.get("profile"):
            qbt["profile"] = str(expand(qbt["profile"]))
        history = self.data.setdefault("history", {})
        if history.get("file"):
            history["file"] = str(expand(history["file"]))
        options = aria2["options"]
        # "download-only" is the manager's own setting, never an aria2c flag:
        # aria2c aborts on an unknown option, so one saved in here (by a build
        # that did not know better, or by hand) would stop it from starting.
        # Move it where it belongs and clean the file.
        stray = options.pop("download-only", None)
        user_options = self._user.get("aria2", {}).get("options", {})
        if isinstance(user_options, dict) and "download-only" in user_options:
            if str(user_options.pop("download-only")).strip().lower() in ("true", "1", "yes", "on"):
                stray = True
            torrent = self.data.get("torrent")
            if not isinstance(torrent, dict):
                torrent = self.data["torrent"] = {}
            torrent["download_only"] = bool(stray) or bool(torrent.get("download_only"))
            self._user.setdefault("torrent", {})["download_only"] = torrent["download_only"]
            try:
                self.save()
            except OSError:
                pass  # running on a read-only config is not fatal
        self._move_queue_limits(options)
        self._settle_continue(options)
        if options.get("dir"):
            options["dir"] = str(expand(options["dir"]))
        # aria2 RPC and aria2c CLI both want plain strings.
        aria2["options"] = {k: stringify(v) for k, v in options.items() if v is not None}

    def _move_queue_limits(self, options: dict) -> None:
        """qBittorrent's queue limits saved among the aria2 options (by a
        manager older than the settings UI) would stop aria2c from starting:
        move them under "torrent:"."""
        user_options = self._user.get("aria2", {}).get("options", {})
        if not isinstance(user_options, dict):
            user_options = {}
        moved = {}
        for key, name in TORRENT_QUEUE_KEYS.items():
            options.pop(key, None)
            if key in user_options:
                moved[name] = user_options.pop(key)
        if not moved:
            return
        for holder in (self.data, self._user):
            if not isinstance(holder.get("torrent"), dict):
                holder["torrent"] = {}
            for name, value in moved.items():
                try:
                    holder["torrent"][name] = max(0, int(str(value).strip()))
                except ValueError:
                    pass
        try:
            self.save()
        except OSError:
            pass

    def _settle_continue(self, options: dict) -> None:
        """Once: turn off `continue`, which config.example.yaml used to set.

        With it on, aria2 takes any file already at a download's path for a
        partial copy of it and writes the rest on top, so a different file
        with the same name was ruined and reported complete. Its own downloads
        resume without it. A user who turns it back on afterwards keeps it.
        """
        done = self._user.get("migrated")
        if not isinstance(done, list):
            done = []
        if "continue-off" in done:
            return
        user_options = self._user.get("aria2", {}).get("options", {})
        if isinstance(user_options, dict) and "continue" in user_options:
            user_options.pop("continue")
            options["continue"] = DEFAULTS["aria2"]["options"]["continue"]
        self._user["migrated"] = [*done, "continue-off"]
        self.data["migrated"] = list(self._user["migrated"])
        if not self.path.is_file():
            return  # nothing written yet; the next save records it
        try:
            self.save()
        except OSError:
            pass

    def _stored_secret(self) -> str:
        """Read (or create) the auto-generated RPC secret, mode 0600."""
        if self.runtime_secret:
            return self.runtime_secret
        path = DEFAULT_STATE_DIR / "rpc-secret"
        try:
            if path.is_file():
                existing = path.read_text(encoding="utf-8").strip()
                if existing:
                    self.runtime_secret = existing
                    return existing
        except OSError:
            pass
        self.runtime_secret = secrets.token_urlsafe(24)
        try:
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(self.runtime_secret, encoding="utf-8")
            path.chmod(0o600)
        except OSError:
            pass  # in-memory only; adoption just will not work
        return self.runtime_secret

    def save(self) -> None:
        """Persist the user-visible subset of the current config."""
        with self._lock:
            payload = copy.deepcopy(self._user)
            payload["rules"] = copy.deepcopy(self.data.get("rules", []))
            payload["rules_enabled"] = bool(self.data.get("rules_enabled", True))
            self.path.parent.mkdir(parents=True, exist_ok=True)
            tmp = self.path.with_suffix(self.path.suffix + ".tmp")
            tmp.write_text(
                yaml.safe_dump(payload, sort_keys=False, allow_unicode=True),
                encoding="utf-8",
            )
            tmp.replace(self.path)
            self._user = payload

    # ---- access ---------------------------------------------------------
    def get(self, dotted: str, default: Any = None) -> Any:
        node: Any = self.data
        for part in dotted.split("."):
            if not isinstance(node, dict) or part not in node:
                return default
            node = node[part]
        return node

    @property
    def rules(self) -> list[dict]:
        return list(self.data.get("rules", []))

    @rules.setter
    def rules(self, value: list[dict]) -> None:
        self.data["rules"] = list(value)

    def public(self) -> dict:
        """Config for the UI. Drops the RPC secret."""
        data = copy.deepcopy(self.data)
        data["aria2"]["rpc"]["secret"] = "***" if data["aria2"]["rpc"]["secret"] else ""
        qbt = data.get("qbittorrent") or {}
        if qbt.get("password"):
            qbt["password"] = "***"
        data["config_path"] = str(self.path)
        return data


def stringify(value: Any) -> Any:
    """aria2 wants strings (or lists of strings, e.g. for ``header``)."""
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (list, tuple)):
        return [stringify(v) for v in value]
    return str(value)
