# Aria Download Manager

A download manager for Linux built on **aria2c** (and **qBittorrent** for
torrents), driven from a browser extension and a manager window that runs on
any Linux desktop, or as a [DankMaterialShell](https://danklinux.com) bar widget.

- Takes over the browser's downloads, cookies and all, so login-protected
  files and JavaScript-triggered downloads just land in the queue.
- Queueing, parallel downloads, split files, connections per server, speed
  limits, history that survives restarts.
- Torrents with real per-file priorities and file choice before downloading,
  through a qBittorrent the manager runs itself.
- A **Download** button over a page's video player (HLS/DASH through ffmpeg).
- A **VPN for downloads only** (WireGuard, e.g. Proton's configs, through
  wireproxy): per site or per download, side by side with direct ones; nothing
  else on the system changes, and torrents go direct.
- Automatic actions: on misbehaving downloads (*under 50 KiB/s for 3 seconds →
  pause and resume*), or when one finishes (**extract** the archive, run a
  command); and a one-off **shut down or suspend** when everything is done.

```
Extension ──native messaging──→ bridge ──┐
                                         ├─ Unix socket ─→ manager ─→ aria2c / qBittorrent
Manager window / DankBar widget ─────────┘
```

The manager opens no network port: it listens only on a user-only Unix socket
(`$XDG_RUNTIME_DIR/aria-download-manager.sock`), so no website can reach it and
an in-browser VPN cannot get in the way.

## Install

```bash
git clone https://github.com/MrNosferatu/Aria-Download-Manager.git
cd Aria-Download-Manager
./install.sh
```

The installer, safe to run again after a `git pull`:

1. installs **aria2** with pacman, apt or dnf (asking first), and offers
   **qbittorrent-nox** (torrent priorities) and **ffmpeg** (streamed video);
2. builds the manager (`bin/aria-download-manager`, one static binary) with Go,
   or, without Go, downloads the release build of this version;
3. starts the manager now and at every login: as a systemd user service, or
   through the desktop's autostart where there is no systemd (OpenRC, runit…);
4. registers the extension's native-messaging bridge;
5. registers a handler for `.torrent` files, magnet links and metalinks, and
   offers to make it the default for them;
6. links and enables the DankBar plugin if DankMaterialShell is installed;
7. adds the manager window to the app menu, opened at login (see below).

It asks everything first, then runs to the end quietly (the details are in
`~/.local/state/aria-download-manager/install.log`; `-v` shows them instead).
The optional packages and the default app are only asked about the first time.
`./install.sh --dry-run` shows what it would do; `-y` skips the questions;
`--no-autostart` keeps the window from opening at login.

### The browser extension

- **Firefox:** open the `.xpi` from
  [Releases](https://github.com/MrNosferatu/Aria-Download-Manager/releases). From 1.6.7 on it updates
  itself (about:addons → Check for Updates).
- **Chromium:** `chrome://extensions` → *Developer mode* → *Load unpacked* →
  this checkout's `extension/` folder, then run `./install.sh` again so the
  bridge registers that extension.

Restart the browser once. Flatpak and Snap browsers cannot start the bridge;
use a native package.

### The manager window

The manager as an app of its own on any desktop (Cinnamon, GNOME, KDE, Xfce,
Hyprland, Sway, niri…, Wayland or X11). Open *Aria Download Manager* from the
app menu. Which window it is depends on what is installed:

- With [Quickshell](https://quickshell.org/docs/guide/install-setup) (the
  `quickshell` package on Arch, NixOS, Fedora COPR, Gentoo GURU): the DankBar
  widget's own window, with a tray icon. The installer also fetches its icon font.
- Without it (Linux Mint, Ubuntu, Debian…): the browser extension's manager
  page in a window of its own, through WebKitGTK. The installer offers its
  packages: `python3-gi gir1.2-webkit2-4.1` (Debian, Ubuntu, Mint),
  `python3-gobject webkit2gtk4.1` (Fedora), `python-gobject webkit2gtk-4.1`
  (Arch). It talks to the manager over its socket, as the extension does, and
  has the same tray icon (Linux Mint's own, or an AppIndicator elsewhere).

From a terminal:

```sh
app/aria-download-manager-app               # open it, or raise the open one
app/aria-download-manager-app --quit        # quit the app and its tray icon (the manager keeps running)
app/aria-download-manager-app --manager-only  # start the manager if it is not running
```

It starts the manager first if it is not running. With DankMaterialShell
running and the widget on its bar, the menu entry and the launcher open the
bar's own window instead: there is one window either way.

Elsewhere, Quickshell's window puts an icon in the **system tray**, the bar widget's stand-in:
its tooltip shows the speeds and how many are active, a green dot marks
downloads that finished while the window was closed, a click opens or hides the
window, a middle click halts or resumes transfers, and its menu has *Halt
transfers*, *Slow mode* and *Quit*. Closing the window keeps it in the tray;
*Quit* ends the app, not the downloads. KDE, Xfce, Cinnamon, MATE, LXQt and
Waybar show tray icons; GNOME needs the
[AppIndicator extension](https://extensions.gnome.org/extension/615/appindicator-support/).
With no tray, closing the window quits the app.

**Settings → App → Start in the tray at login** (on by default; off where
DankMaterialShell is installed, since the bar has it) starts the app at login
with only its tray icon. Off, the manager still starts at login. It follows the
desktop's light or dark scheme; `"appTheme": "light"` or `"dark"` in
`~/.config/aria-download-manager/app.json` fixes one.

### The DankBar widget

After the installer, add it in DMS *Settings → DankBar*. Left-click opens the
panel, right-click gives quick actions, and the panel can be detached into a
window. Useful key bindings:

```sh
dms ipc call ariaDownloadManager toggle        # the bar panel
dms ipc call ariaDownloadManager toggleWindow  # the standalone window
dms ipc call ariaDownloadManager toggleSession # pause / resume the session
dms ipc call ariaDownloadManager pauseKind torrent  # or direct; resumeKind too
```

More in [dms-plugin/README.md](dms-plugin/README.md).

## Using it

- **Toolbar popup:** live speed, what is running, a box for a link or magnet,
  the *Send downloads to Aria* switch, and *open the full manager*.
- **Right-click** a link, image, video, page or selection to send it; Alt+click
  sends any link.
- **Open a `.torrent` or magnet anywhere:** double-click it in the file
  manager, or let the browser open it, and it is added to the manager (which is
  started if it is not running). The installer asks to make this the default;
  to do it later: `xdg-mime default aria-download-manager.desktop
  application/x-bittorrent x-scheme-handler/magnet`.
- **Halt transfers** (*Halt* in the manager's header and the popup, *Halt
  transfers* in the DankBar menu): like qBittorrent's "pause session", every
  transfer halts but each download keeps its state — a running one still shows
  as running — and resuming carries on from exactly there; anything added
  meanwhile waits. *Pause all* instead pauses each download.
- **Slow mode** (*Slow* in the manager's header, a switch in the popup and the
  DankBar menu): caps every download, aria2 and qBittorrent alike, at one speed
  (1 MiB/s unless changed in Settings → *Slow mode speed*); off, the normal
  download limit is back.
- **Rows:** right-click a download for its actions; Delete removes the one
  selected (asking first, as its button does).
  **Pause all / Resume all** can be limited to torrents or to direct links
  (the ▾ beside Pause all, or the popup's *All · Torrents · Direct*).
- **Manager page / DankBar panel:** downloads with details (files, peers,
  piece map, options), Add, the automatic Actions, and Settings (*Simple* or
  every aria2 option under *Advanced*).
- Removing an unfinished download deletes its partial file; a finished one asks
  whether to keep the file.
- **Download on your phone:** pair an Android phone running the downloader
  (*Settings → Phone → Pair with a QR code*, scan it with the phone; or paste
  the link the phone shows), then pick it under *Download on* in the download
  dialog. It fetches the file with this browser's cookies;
  you follow, pause, resume and remove it here. On the same network it is
  reached directly and finished files are copied back; away from it, through a
  small [relay](relay/README.md) on your own server, which also holds downloads
  for the phone while it is off. Torrents too: the dialog reads the file list
  here, the phone downloads the files you tick and stops at 100% (no seeding).
  See [the use case](docs/use-cases/remote-android-downloader.md).

## Configuration

Everything is editable in the UI; it is stored in `config.yaml` (created from
`config.example.yaml`). A few keys worth knowing:

| Key | Default | Meaning |
| --- | --- | --- |
| `torrent.engine` | `auto` | `auto` uses qbittorrent-nox when installed, `aria2` keeps torrents on aria2c |
| `torrent.piece_order` | `together` | qBittorrent: `in-order` fetches one file at a time, `first-last` each file's ends first |
| `torrent.stalled_to_back.minutes` | `0` | move a torrent stuck below `stalled_to_back.below` (1K) this long to the back of the queue while another waits; 0 = off |
| `qbittorrent.managed` | `true` | `false` to use a qBittorrent you already run |
| `aria2.stop_on_exit` | `true` | `false` keeps aria2c downloading after the manager stops |
| `desktop.float_windows` | `true` | float the download dialog and window on niri / Hyprland / sway |
| `vpn.folder` | `~/.config/aria-download-manager/wireguard` | the WireGuard `.conf` files the VPN picks its server from |
| `finish.countdown_seconds` | `60` | the minute shown before the one-off shut down / suspend |
| `rules` | stall recovery | the automatic actions (also on the *Actions* tab) |
| `remote.send_to` | `""` | send every download to this phone (its id, or `phone`); blank: this computer |
| `remote.auto_copy` | `true` | copy finished phone downloads back here (same network only) |
| `remote.delete_after_copy` | `false` | delete a phone download, files and all, once it is copied here and checked; for only some of them, use a *Copied from phone* action |
| `remote.pull_missing` | `false` | check every minute for finished phone downloads, or files of them, that are not on this computer, and copy them (also ones deleted here) |
| `remote.copy_dir` | `""` | where they are copied to; blank: where a normal download goes, sorted by type if that is on |

`bin/aria-download-manager --print-config` shows the effective config.

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| Extension: "the native host is not installed" | run `./install.sh` (or `bin/aria-download-manager --install-native-host`), restart the browser |
| "Aria Download Manager is not running" | `systemctl --user status aria-download-manager`; logs with `journalctl --user -u aria-download-manager` (without systemd: `~/.local/state/aria-download-manager/manager.log`) |
| The manager window does not open | run `app/aria-download-manager-app` from a terminal to see why: WebKitGTK missing (install the packages above), or `quickshell -p app` shows Quickshell's errors |
| The window shows no icons | the icon font is missing: run `./install.sh` again while online |
| `aria2c exited during startup` | usually a bad option in `aria2.options`; see `~/.local/share/aria-download-manager/aria2.log` |
| A download still lands in the browser | capture is off, the site is excluded in Settings, or it is a `blob:`/`data:` URL aria2 cannot fetch |
| Opening a .torrent starts another torrent client | it is still the default: `xdg-mime query default application/x-bittorrent`, then the `xdg-mime default` line under *Using it* |
| Torrents go to aria2c | qbittorrent-nox is missing or could not start; Settings says why |
| VPN says "not answering" | the server in the `.conf` is unreachable or the config is wrong; pick another in Settings → VPN (downloads through it wait meanwhile) |

## Uninstall

```bash
./install.sh --uninstall
```

Removes the service, the bridge, the .torrent / magnet handler, the plugin link and the app's menu and
login entries; your downloads, settings and history stay.

## Development

```bash
./run.sh                    # build if needed, run in the foreground instead of the service
go test ./...               # every suite: the manager against a fake aria2 (no aria2c needed),
                            # socket and bridge, phone link with a fake phone, relay, VPN,
                            # finishing; real qbittorrent-nox and 7z when installed
go test -run TestE2E -v ./internal/app/   # one suite, with its checklist
go run ./tools/render-ui --tab settings --out /tmp/ui.html   # the manager page, offline
```

`tests/android/run.sh` runs the phone link against the real Android agent in an
emulator ([docs/android-agent.md](docs/android-agent.md)).

The extension is released automatically: a push to `main` with a new version in
`extension/manifest.json` builds, signs and publishes it
(`.github/workflows/extension-release.yml`). A new version in
`internal/app/app.go` releases the manager and relay binaries the same way
(`.github/workflows/manager-release.yml`).

```
cmd/                    the manager and the relay (Go): main packages
internal/               the manager: API, socket, aria2 and qBittorrent, rules, history, phone link
tools/                  render-ui (the manager page, offline) and android-ui (emulator driver)
extension/              browser extension (Firefox + Chromium, MV3) and the manager page
dms-plugin/             DankMaterialShell widget, and the manager window's QML
app/                    the manager window as an app: Quickshell config with stand-ins for DMS,
                        and aria-download-manager-window (WebKitGTK, without Quickshell)
systemd/                user service template (install.sh fills in the paths)
tests/android/          end to end against the Android agent in an emulator
relay/                  the relay's service file and setup
```
