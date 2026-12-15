"""The manager's window as an app, and starting it at login.

The window is the DankBar widget's manager, run on its own by Quickshell
(app/ in this checkout, started by app/aria-download-manager-app). This module
writes its menu entry and the XDG autostart entry, which every desktop reads
(GNOME, KDE, Xfce, Cinnamon, MATE, LXQt, and niri, Hyprland, Sway with an
autostart runner).

"Start in the tray at login" is that autostart entry: the launcher's
--at-login starts the app with its tray icon and the window closed. Off, the entry stays with
``Hidden=true``, as the XDG spec has it, so a reinstall sees the choice and
keeps it. The manager itself also starts at login through its systemd user
service where there is one; the launcher starts it otherwise.

To the settings forms it is one more option, ``app-autostart``.
"""

from __future__ import annotations

import os
import shutil
import subprocess
from pathlib import Path

PROJECT_DIR = Path(__file__).resolve().parent.parent
LAUNCHER = PROJECT_DIR / "app" / "aria-download-manager-app"
APP_DESKTOP_ID = "aria-download-manager-app.desktop"
KEY = "app-autostart"
APP_NAME = "Aria Download Manager"


def _config_home() -> Path:
    return Path(os.environ.get("XDG_CONFIG_HOME") or os.path.expanduser("~/.config"))


def _data_home() -> Path:
    return Path(os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share"))


def autostart_file() -> Path:
    return _config_home() / "autostart" / APP_DESKTOP_ID


def menu_file() -> Path:
    return _data_home() / "applications" / APP_DESKTOP_ID


def _exec_quoted(path: Path) -> str:
    # Desktop Entry spec: inside double quotes, \ " ` $ take a backslash;
    # then the value's own escaping doubles every backslash, and % is %%.
    quoted = '"' + "".join("\\" + c if c in '\\"`$' else c for c in str(path)) + '"'
    return quoted.replace("\\", "\\\\").replace("%", "%%")


def _entry(at_login: bool, hidden: bool = False) -> str:
    lines = [
        "[Desktop Entry]",
        "Type=Application",
        f"Name={APP_NAME}",
        "GenericName=Download Manager",
        "Comment=Downloads, torrents and the automatic actions of Aria Download Manager",
        f"Exec={_exec_quoted(LAUNCHER)}{' --at-login' if at_login else ''}",
        "Icon=folder-download",
        "Terminal=false",
        "Categories=Network;FileTransfer;",
        "StartupNotify=false",
    ]
    if at_login:
        lines.append("X-GNOME-Autostart-enabled=" + ("false" if hidden else "true"))
        lines.append("Hidden=" + ("true" if hidden else "false"))
    return "\n".join(lines) + "\n"


def enabled() -> bool:
    """Is the app set to start (in the tray) at login?"""
    path = autostart_file()
    try:
        text = path.read_text(encoding="utf-8")
    except OSError:
        return False
    keys = dict(line.split("=", 1) for line in text.splitlines() if "=" in line and not line.startswith("#"))
    return keys.get("Hidden", "false").strip().lower() != "true" \
        and keys.get("X-GNOME-Autostart-enabled", "true").strip().lower() != "false"


def set_enabled(on: bool) -> None:
    path = autostart_file()
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(_entry(True, hidden=not on), encoding="utf-8")


def install(autostart: bool | None = True) -> list[str]:
    """The menu entry, and the login entry.

    ``autostart`` True or False writes the login entry on or off, but only
    where there is none yet: a choice made in Settings survives a reinstall.
    None leaves it alone.
    """
    report = []
    menu = menu_file()
    menu.parent.mkdir(parents=True, exist_ok=True)
    menu.write_text(_entry(False), encoding="utf-8")
    report.append(f"menu       {menu}")
    if shutil.which("update-desktop-database"):
        subprocess.run(["update-desktop-database", str(menu.parent)],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    login = autostart_file()
    if autostart is not None and not login.exists():
        set_enabled(autostart)
    else:
        # Rewritten with the same choice: the checkout may have moved.
        set_enabled(enabled())
    report.append(f"login      {login} ({'on' if enabled() else 'off'})")
    return report


def uninstall() -> None:
    for path in (menu_file(), autostart_file()):
        try:
            path.unlink()
        except FileNotFoundError:
            pass
