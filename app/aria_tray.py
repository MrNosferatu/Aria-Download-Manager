"""The WebKitGTK window's icon in the system tray: Quickshell's tray (Tray.qml)
for the window without Quickshell, the same states, tooltip and menu.

XApp's status icon where there is one (Linux Mint: a click opens the window, a
middle click halts transfers), otherwise an AppIndicator (Ubuntu, KDE, most
others: a click opens the menu). Neither installed: no tray, and closing the
window ends the app as before.

Run as a program it is the tray of Quickshell's window where Qt.labs.platform
is missing (shell.qml starts it): it prints "ready", then "show", "hide" and
"quit" as they are chosen, reads "visible" or "hidden" as the window changes,
and ends when its input closes. Exits with 3 when there is no tray library.
"""
import json
import os
import socket
import subprocess
import sys
import threading

import gi

gi.require_version("Gtk", "3.0")
from gi.repository import GLib, Gtk  # noqa: E402

HERE = os.path.dirname(os.path.realpath(__file__))
ICONS = os.path.join(HERE, "icons")
LAUNCHER = os.path.join(HERE, "aria-download-manager-app")
POLL_SECONDS = 2


def _backend():
    for name, version in (("XApp", "1.0"), ("AyatanaAppIndicator3", "0.1"), ("AppIndicator3", "0.1")):
        try:
            gi.require_version(name, version)
            module = __import__("gi.repository", fromlist=[name])
            return name, getattr(module, name)
        except (ValueError, ImportError, AttributeError):
            continue
    return None, None


def speed(n):
    n = float(n or 0)
    for unit in ("B/s", "KB/s", "MB/s", "GB/s"):
        if n < 1024 or unit == "GB/s":
            return f"{n:.0f} {unit}" if unit == "B/s" else f"{n:.1f} {unit}"
        n /= 1024


def size_text(limit):
    """The slow-mode limit ("1M", "512K") as the menu says it."""
    text = str(limit or "1M").strip().upper()
    scale = {"K": 1024, "M": 1024 ** 2, "G": 1024 ** 3}.get(text[-1:], 1)
    try:
        return speed(float(text.rstrip("KMG")) * scale)
    except ValueError:
        return text


class Tray:
    """show/hide: the window's; quit: closes the app (the manager keeps going)."""

    def __init__(self, socket_path, show, hide, visible, quit):
        self.socket_path = socket_path
        self.show, self.hide, self.visible, self.quit = show, hide, visible, quit
        self.state = None
        self.unseen = 0
        self.last_complete = -1
        self.kind, lib = _backend()
        self.icon = None
        if lib is None:
            return
        self.menu = Gtk.Menu()
        self.item_window = self._item("", self.toggle)
        self.menu.append(Gtk.SeparatorMenuItem())
        self.item_session = self._item("Halt transfers", self.toggle_session)
        self.item_slow = Gtk.CheckMenuItem(label="Slow mode")
        self.slow_handler = self.item_slow.connect("toggled", self.toggle_slow)
        self.menu.append(self.item_slow)
        self.menu.append(Gtk.SeparatorMenuItem())
        self._item("Close the app (downloads keep going)", lambda *_: self.quit())
        self._item("Quit and stop downloads", self.exit_all)
        self.menu.show_all()
        if self.kind == "XApp":
            self.icon = lib.StatusIcon()
            self.icon.set_name("aria-download-manager")
            self.icon.set_secondary_menu(self.menu)
            self.icon.connect("activate", self.on_activate)
        else:
            self.icon = lib.Indicator.new("aria-download-manager", "tray",
                                          lib.IndicatorCategory.APPLICATION_STATUS)
            self.icon.set_icon_theme_path(ICONS)
            self.icon.set_title("Aria Download Manager")
            self.icon.set_status(lib.IndicatorStatus.ACTIVE)
            self.icon.set_menu(self.menu)
            # Its one click is the menu; a middle click is the first item.
            self.icon.set_secondary_activate_target(self.item_window)
        self.refresh()
        GLib.timeout_add_seconds(POLL_SECONDS, self.poll)
        self.poll()

    @property
    def available(self):
        return self.icon is not None

    def _item(self, label, handler):
        item = Gtk.MenuItem(label=label)
        item.connect("activate", handler)
        self.menu.append(item)
        return item

    # ---- the manager -------------------------------------------------------
    def request(self, method, path, body=None, done=None):
        def run():
            reply = None
            try:
                with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
                    s.settimeout(10)
                    s.connect(self.socket_path)
                    s.sendall(json.dumps({"id": 1, "method": method, "path": path, "body": body}).encode() + b"\n")
                    reply = json.loads(s.makefile("rb").readline() or b"null")
            except (OSError, ValueError):
                reply = None
            if done:
                GLib.idle_add(lambda: done(reply) and False)
        threading.Thread(target=run, daemon=True).start()

    def poll(self):
        def took(reply):
            ok = bool(reply) and reply.get("status") == 200 and isinstance(reply.get("body"), dict)
            self.state = reply["body"] if ok else None
            self.refresh()
        self.request("GET", "/api/state", done=took)
        return True

    # ---- what it shows -----------------------------------------------------
    def refresh(self):
        if not self.available:
            return
        st = self.state
        counts = (st or {}).get("counts") or {}
        stat = (st or {}).get("global") or {}
        down, up = stat.get("downloadSpeed") or 0, stat.get("uploadSpeed") or 0
        complete = counts.get("complete") or 0
        if st is not None:
            if self.last_complete >= 0 and complete > self.last_complete and not self.visible():
                self.unseen += complete - self.last_complete
            self.last_complete = complete
        if self.visible():
            self.unseen = 0
        paused = bool(((st or {}).get("session") or {}).get("paused"))
        slow = (st or {}).get("slowMode") or {}
        active = counts.get("active") or 0
        if st is None:
            words = "Manager offline"
        elif paused:
            words = "Transfers halted"
        else:
            words = f"{active} active" if active else "Idle"
        tip = "Aria Download Manager · " + words
        if st is not None:
            tip += f" · ↓ {speed(down)}  ↑ {speed(up)}"
        if self.unseen:
            tip += f" · {self.unseen} finished"
        if slow.get("enabled"):
            tip += " · slow mode"
        name = "tray-active" if st is not None and down > 0 else ("tray-done" if self.unseen else "tray")
        if self.kind == "XApp":
            self.icon.set_icon_name(os.path.join(ICONS, name + ".svg"))
            self.icon.set_tooltip_text(tip)
        else:
            self.icon.set_icon_full(name, tip)
            self.icon.set_title(tip)
        self.item_window.set_label("Hide the window" if self.visible() else "Open Aria Download Manager")
        self.item_session.set_label("Resume transfers" if paused else "Halt transfers")
        self.item_session.set_sensitive(st is not None)
        self.item_slow.handler_block(self.slow_handler)
        self.item_slow.set_label(f"Slow mode ({size_text(slow.get('limit'))})")
        self.item_slow.set_active(bool(slow.get("enabled")))
        self.item_slow.set_sensitive(st is not None)
        self.item_slow.handler_unblock(self.slow_handler)

    # ---- what it does ------------------------------------------------------
    def toggle(self, *_):
        if self.visible():
            self.hide()
        else:
            self.show()
        self.refresh()

    def on_activate(self, _icon, button, _time):
        if button == 2:
            self.toggle_session()
        else:
            self.toggle()

    def toggle_session(self, *_):
        paused = bool(((self.state or {}).get("session") or {}).get("paused"))
        self.request("POST", "/api/session/resume" if paused else "/api/session/pause", done=lambda _r: self.poll())

    def toggle_slow(self, item):
        on = item.get_active()
        self.request("POST", "/api/global/options", {"options": {"slow-mode": "true" if on else "false"}},
                     done=lambda _r: self.poll())

    def exit_all(self, *_):
        # The launcher stops the manager as the service, so it stays stopped.
        subprocess.Popen([LAUNCHER, "--exit"], start_new_session=True)
        self.quit()


def main():
    if not Gtk.init_check(None)[0]:
        return 3
    socket_path = os.environ.get("ARIA_DOWNLOAD_MANAGER_SOCKET") or os.path.join(
        os.environ.get("XDG_RUNTIME_DIR") or f"/run/user/{os.getuid()}", "aria-download-manager.sock")
    shown = [False]

    def tell(word):
        try:
            print(word, flush=True)
        except OSError:
            Gtk.main_quit()

    tray = Tray(socket_path, show=lambda: tell("show"), hide=lambda: tell("hide"),
                visible=lambda: shown[0], quit=lambda: tell("quit"))
    if not tray.available:
        return 3

    def took(word):
        shown[0] = word == "visible"
        tray.refresh()
        return False

    def listen():
        for line in sys.stdin:
            GLib.idle_add(took, line.strip())
        GLib.idle_add(Gtk.main_quit)

    tell("ready")
    threading.Thread(target=listen, daemon=True).start()
    Gtk.main()
    return 0


if __name__ == "__main__":
    GLib.set_prgname("aria-download-manager-app")
    sys.exit(main())
