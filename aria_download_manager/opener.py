#!/usr/bin/env python3
"""Open handler: what the desktop runs for a .torrent file or a magnet link.

The file manager's "Open", the browser's "open the downloaded file" and a
magnet link the browser passes to the system all end up here, through the
desktop entry `install()` writes. Each argument is added to the manager over
its socket, and the result is said with a desktop notification.

    opener.py ~/Downloads/thing.torrent
    opener.py 'magnet:?xt=urn:btih:…'
    opener.py file:///home/me/Downloads/thing.torrent

Standard library only, like native_host.py, and for the same reason: it is
started for one request and should be done before FastAPI could import.
"""

from __future__ import annotations

import base64
import json
import os
import shutil
import socket
import subprocess
import sys
import time
from pathlib import Path
from urllib.parse import unquote, urlsplit

try:
    from .native_host import SOCKET_ENV, default_socket_path
except ImportError:  # run as a script, which is how the desktop entry runs it
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    from native_host import SOCKET_ENV, default_socket_path

APP_NAME = "Aria Download Manager"
DESKTOP_ID = "aria-download-manager.desktop"
SERVICE = "aria-download-manager.service"
MIME_TYPES = (
    "application/x-bittorrent",
    "x-scheme-handler/magnet",
    "application/metalink4+xml",
    "application/metalink+xml",
)
#: A .torrent for a huge multi-file release is a few MiB; anything past this
#: is not one.
MAX_FILE = 32 * 1024 * 1024
#: How long a manager the opener had to start gets to open its socket.
START_WAIT_S = 20
REPLY_TIMEOUT_S = 60

LINK_SCHEMES = ("magnet:", "http://", "https://", "ftp://", "ftps://", "sftp://")


class OpenError(Exception):
    pass


# --------------------------------------------------------------------------
# talking to the manager
# --------------------------------------------------------------------------
def _connect(socket_path: str) -> socket.socket:
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        sock.connect(socket_path)
    except OSError:
        sock.close()
        raise
    return sock


def connect(socket_path: str, start: bool = True) -> socket.socket:
    """The manager's socket; the user service is started if it is not up."""
    try:
        return _connect(socket_path)
    except OSError:
        if not start:
            raise OpenError(f"{APP_NAME} is not running (no socket at {socket_path})")
    started = False
    if shutil.which("systemctl"):
        started = subprocess.run(["systemctl", "--user", "start", SERVICE],
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                 check=False).returncode == 0
    if not started:
        # No systemd user service (another init system): the app's launcher
        # starts the manager from the checkout.
        launcher = Path(__file__).resolve().parent.parent / "app" / "aria-download-manager-app"
        if not launcher.is_file():
            raise OpenError(f"{APP_NAME} is not running (no socket at {socket_path})")
        subprocess.Popen([str(launcher), "--manager-only"], stdout=subprocess.DEVNULL,
                         stderr=subprocess.DEVNULL, start_new_session=True)
    deadline = time.monotonic() + START_WAIT_S
    while time.monotonic() < deadline:
        try:
            return _connect(socket_path)
        except OSError:
            time.sleep(0.25)
    raise OpenError(f"{APP_NAME} is not running and did not start "
                    f"(systemctl --user status {SERVICE})")


def call(sock: socket.socket, reader, request_id: int, method: str, path: str, body=None):
    """One request over the IPC protocol (see ipc.py); returns the reply body.

    ``reader`` is the socket's one text reader, shared by every call: a second
    one could lose a reply the first had already buffered."""
    message = {"id": request_id, "method": method, "path": path}
    if body is not None:
        message["body"] = body
    sock.sendall((json.dumps(message) + "\n").encode("utf-8"))
    try:
        for line in reader:
            try:
                reply = json.loads(line)
            except ValueError:
                continue
            if reply.get("id") != request_id:
                continue
            status, payload = reply.get("status", 0), reply.get("body")
            if 200 <= status < 300:
                return payload
            raise OpenError(_error_text(payload) or f"the manager answered {status}")
    except socket.timeout as exc:
        raise OpenError("the manager did not answer in time") from exc
    raise OpenError(f"{APP_NAME} closed the connection")


def _error_text(body) -> str:
    if not isinstance(body, dict):
        return str(body or "")
    detail = body.get("detail", body.get("error"))
    if isinstance(detail, list):  # a validation error
        return "; ".join(str(d.get("msg", d)) if isinstance(d, dict) else str(d) for d in detail)
    return str(detail or "")


# --------------------------------------------------------------------------
# what was opened
# --------------------------------------------------------------------------
def classify(arg: str) -> tuple[str, str]:
    """("file", path) for a local file, ("link", uri) for something to fetch."""
    if arg.lower().startswith("file://"):
        return "file", unquote(urlsplit(arg).path)
    if arg.lower().startswith(LINK_SCHEMES):
        return "link", arg
    return "file", os.path.expanduser(arg)


def file_request(path: str) -> dict:
    """The /api/downloads/file body for a .torrent or metalink on disk."""
    file = Path(path)
    try:
        if file.stat().st_size > MAX_FILE:
            raise OpenError(f"{file.name} is too big to be a torrent")
        data = file.read_bytes()
    except FileNotFoundError as exc:
        raise OpenError(f"{path}: no such file") from exc
    except OSError as exc:
        raise OpenError(f"{file.name}: {exc.strerror or exc}") from exc
    name = file.name.lower()
    if name.endswith((".meta4", ".metalink")) or data.lstrip()[:5] == b"<?xml":
        kind = "metalink"
    elif data[:1] == b"d":  # a bencoded dictionary
        kind = "torrent"
    else:
        raise OpenError(f"{file.name} is not a torrent or metalink file")
    return {"data": base64.b64encode(data).decode("ascii"), "kind": kind, "filename": file.name}


def open_all(args: list[str], socket_path: str) -> list[tuple[bool, str]]:
    """Add each argument; one (ok, message) per argument."""
    results: list[tuple[bool, str]] = []
    jobs: list[tuple[str, str, dict, str]] = []
    for arg in args:
        kind, value = classify(arg)
        try:
            if kind == "file":
                body = file_request(value)
                jobs.append(("/api/downloads/file", arg, body, body["filename"]))
            else:
                label = "magnet link" if value.lower().startswith("magnet:") else value
                jobs.append(("/api/downloads", arg, {"uris": [value]}, label))
        except OpenError as exc:
            results.append((False, str(exc)))
    if not jobs:
        return results
    try:
        sock = connect(socket_path)
    except OpenError as exc:
        return results + [(False, str(exc))]
    sock.settimeout(REPLY_TIMEOUT_S)
    with sock, sock.makefile("r", encoding="utf-8", newline="\n") as reader:
        for request_id, (path, _arg, body, label) in enumerate(jobs, start=1):
            try:
                call(sock, reader, request_id, "POST", path, body)
                results.append((True, f"Added {label}"))
            except (OpenError, OSError) as exc:
                results.append((False, f"{label}: {exc}"))
    return results


def notify(title: str, message: str, error: bool) -> None:
    print(f"{title}: {message}", file=sys.stderr if error else sys.stdout)
    if not shutil.which("notify-send"):
        return
    subprocess.run(["notify-send", "--app-name", APP_NAME, "--icon",
                    "dialog-error" if error else "folder-download",
                    *(["--urgency", "critical"] if error else []), title, message],
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)


# --------------------------------------------------------------------------
# installing the desktop entry
# --------------------------------------------------------------------------
def applications_dir() -> Path:
    data_home = os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share")
    return Path(data_home) / "applications"


def install(socket_path: str, state_dir: Path, python: str | None = None) -> list[str]:
    """Write the launcher and the desktop entry. Returns a report."""
    report: list[str] = []
    state_dir.mkdir(parents=True, exist_ok=True)
    launcher = state_dir / "open"
    launcher.write_text(
        "#!/bin/sh\n"
        "# Generated by `aria-download-manager --install-desktop-entry`. Re-run that after\n"
        "# moving the checkout or changing server.socket.\n"
        f"{SOCKET_ENV}='{socket_path}' exec '{python or sys.executable}' "
        f"'{Path(__file__).resolve()}' \"$@\"\n",
        encoding="utf-8",
    )
    launcher.chmod(0o755)
    report.append(f"launcher   {launcher}")

    # Exec quoting per the Desktop Entry spec: inside double quotes, \ " ` $
    # are escaped with a backslash.
    exec_path = "".join("\\" + c if c in '\\"`$' else c for c in str(launcher))
    entry = applications_dir() / DESKTOP_ID
    entry.parent.mkdir(parents=True, exist_ok=True)
    entry.write_text(
        "[Desktop Entry]\n"
        "Type=Application\n"
        f"Name={APP_NAME}\n"
        "GenericName=Download Manager\n"
        "Comment=Add torrents, magnet links and metalinks to Aria Download Manager\n"
        f'Exec="{exec_path}" %U\n'
        "Icon=folder-download\n"
        "Terminal=false\n"
        "NoDisplay=true\n"
        "Categories=Network;FileTransfer;P2P;\n"
        f"MimeType={';'.join(MIME_TYPES)};\n",
        encoding="utf-8",
    )
    report.append(f"desktop    {entry}")
    if shutil.which("update-desktop-database"):
        subprocess.run(["update-desktop-database", str(entry.parent)],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    return report


def main(argv: list[str] | None = None) -> int:
    args = [a for a in (sys.argv[1:] if argv is None else argv) if a.strip()]
    if not args:
        notify(APP_NAME, "Open a .torrent file or a magnet link with it to add the download.", True)
        return 2
    socket_path = os.environ.get(SOCKET_ENV) or default_socket_path()
    results = open_all(args, socket_path)
    failed = [m for ok, m in results if not ok]
    added = [m for ok, m in results if ok]
    if added:
        notify(APP_NAME, "\n".join(added), False)
    if failed:
        notify(f"{APP_NAME}: not added", "\n".join(failed), True)
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
