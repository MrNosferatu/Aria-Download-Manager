#!/usr/bin/env bash
# Install Aria Download Manager for this user, from this checkout:
#   - aria2 (and, if wanted, qbittorrent-nox and ffmpeg) from the distro
#   - the manager itself, ./bin/aria-download-manager: built with Go when it is
#     installed, otherwise downloaded from the GitHub release of this version
#   - a systemd user service that starts the manager at login
#   - the browser extension's native-messaging bridge
#   - a desktop entry that opens .torrent files and magnet links in the manager
#   - the DankMaterialShell plugin, when DMS is installed
#   - the manager window as a desktop app (needs Quickshell), in the app menu
#     and in the system tray at login (not on DMS, where the bar has it; Settings changes it)
# Safe to run again (after a git pull, or a move of the checkout).
#
#   ./install.sh               install, asking before anything that needs sudo
#   ./install.sh -y            install, answering yes
#   ./install.sh --dry-run     print what would be done, change nothing
#   ./install.sh --no-autostart  no tray icon at login
#   ./install.sh --uninstall   remove the service, bridge, file handler, plugin link, app entries
#                              (downloads, history and settings are kept)
set -euo pipefail

cd "$(dirname "$(readlink -f "$0")")"
ROOT=$PWD
UNIT_DIR="$HOME/.config/systemd/user"
UNIT="$UNIT_DIR/aria-download-manager.service"
DMS_PLUGIN="$HOME/.config/dms/plugins/ariaDownloadManager"
HOST=aria_download_manager
DESKTOP_ID=aria-download-manager.desktop
FONT_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/fonts/aria-download-manager"
FONT_CSS='https://fonts.googleapis.com/css2?family=Material+Symbols+Rounded:opsz,wght,FILL,GRAD@24,400,0..1,0'
OPEN_TYPES=(application/x-bittorrent x-scheme-handler/magnet application/metalink4+xml application/metalink+xml)
RELEASES=https://github.com/MrNosferatu/Aria-Download-Manager/releases

YES=0
DRY=0
UNINSTALL=0
AUTOSTART=1
for arg in "$@"; do
  case "$arg" in
    -y | --yes) YES=1 ;;
    --dry-run) DRY=1 ;;
    --uninstall) UNINSTALL=1 ;;
    --no-autostart) AUTOSTART=0 ;;
    -h | --help) sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $arg (see --help)" >&2; exit 2 ;;
  esac
done

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
note() { printf '    %s\n' "$*"; }
run() {
  if ((DRY)); then printf '    [dry-run] %s\n' "$*"; else "$@"; fi
}
ask() {
  ((YES)) && return 0
  local reply
  read -r -p "    $1 [Y/n] " reply
  [[ -z "$reply" || "$reply" =~ ^[Yy] ]]
}
have() { command -v "$1" >/dev/null 2>&1; }

# ---------------------------------------------------------------- uninstall
if ((UNINSTALL)); then
  say "Stopping and removing the service"
  run rm -f "${XDG_CONFIG_HOME:-$HOME/.config}/autostart/aria-download-manager-service.desktop"
  if [[ -f "$UNIT" ]]; then
    run systemctl --user disable --now aria-download-manager.service || true
    run rm -f "$UNIT"
    run systemctl --user daemon-reload
  fi
  # Without systemd the app's launcher started it, from this checkout.
  for pid in $(pgrep -f -- "^(\\./|$ROOT/)?bin/aria-download-manager( |\$)" || true); do
    [[ "$(readlink "/proc/$pid/exe" 2>/dev/null)" == "$ROOT/bin/aria-download-manager" ]] && run kill "$pid"
  done
  say "Removing the browser bridge"
  for f in "$HOME/.mozilla/native-messaging-hosts/$HOST.json" \
           "$HOME/.librewolf/native-messaging-hosts/$HOST.json" \
           "$HOME"/.config/*/NativeMessagingHosts/"$HOST".json \
           "$HOME"/.config/*/*/NativeMessagingHosts/"$HOST".json; do
    [[ -f "$f" ]] && run rm -f "$f"
  done
  run rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/aria-download-manager/native-host"
  say "Removing the .torrent / magnet handler"
  run rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/applications/$DESKTOP_ID" \
            "${XDG_DATA_HOME:-$HOME/.local/share}/aria-download-manager/open"
  have update-desktop-database && run update-desktop-database "${XDG_DATA_HOME:-$HOME/.local/share}/applications" || true
  say "Removing the app's menu and login entries"
  run rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/applications/aria-download-manager-app.desktop" \
            "${XDG_CONFIG_HOME:-$HOME/.config}/autostart/aria-download-manager-app.desktop"
  run rm -rf "$FONT_DIR"
  if [[ -L "$DMS_PLUGIN" && "$(readlink -f "$DMS_PLUGIN")" == "$ROOT/dms-plugin" ]]; then
    say "Removing the DankBar plugin link"
    run rm -f "$DMS_PLUGIN"
  fi
  say "Done. Kept: your downloads, config.yaml and ~/.local/share/aria-download-manager (history)."
  exit 0
fi

# ---------------------------------------------------------------- packages
pm=""
if have pacman; then pm=pacman
elif have apt-get; then pm=apt
elif have dnf; then pm=dnf
fi

install_pkgs() {
  case "$pm" in
    pacman) run sudo pacman -S --needed --noconfirm "$@" ;;
    apt) run sudo apt-get install -y "$@" ;;
    dnf) run sudo dnf install -y "$@" ;;
  esac
}

say "Checking packages"
if have aria2c; then
  note "aria2c         found"
elif [[ -n "$pm" ]] && ask "aria2 is required. Install it with $pm?"; then
  install_pkgs aria2
else
  echo "aria2 is required: install it with your package manager, then run this again." >&2
  exit 1
fi

optional=()
have qbittorrent-nox && note "qbittorrent-nox found" || optional+=(qbittorrent-nox)
have ffmpeg && note "ffmpeg         found" || optional+=(ffmpeg)
# The download-only VPN's WireGuard client; packaged on Arch.
if have wireproxy; then
  note "wireproxy      found"
elif [[ "$pm" == pacman ]]; then
  optional+=(wireproxy)
fi
if ((${#optional[@]})); then
  note "Optional: qbittorrent-nox gives torrents real per-file priorities;"
  note "ffmpeg saves streamed video (HLS/DASH) from the page's Download button;"
  note "wireproxy runs the VPN for downloads only (Settings → VPN)."
  if [[ -n "$pm" ]] && ask "Install ${optional[*]} too?"; then
    install_pkgs "${optional[@]}"
  fi
fi

# ---------------------------------------------------------------- the manager
# One static binary. Built from this checkout when Go is there (Go fetches the
# toolchain go.mod asks for if the installed one is older); otherwise the
# release build of this checkout's version.
BIN="$ROOT/bin/aria-download-manager"
VERSION=$(sed -n 's/^const Version = "\(.*\)"$/\1/p' internal/app/app.go)
say "Installing the manager ($VERSION)"
build() {
  run mkdir -p "$ROOT/bin"
  run env CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$BIN" ./cmd/aria-download-manager
}
download() {
  local arch
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) return 1 ;;
  esac
  local url="$RELEASES/download/manager-v$VERSION/aria-download-manager-linux-$arch"
  note "downloading $url"
  ((DRY)) && return 0
  have curl || return 1
  mkdir -p "$ROOT/bin"
  curl -fL --progress-bar "$url" -o "$BIN.part" && chmod +x "$BIN.part" && mv "$BIN.part" "$BIN" && return 0
  rm -f "$BIN.part"
  return 1
}
if have go; then
  note "building with $(go version | cut -d' ' -f3)"
  build
elif [[ -n "$pm" ]] && ask "Go builds the manager here. Install it with $pm? (No: download the release build)"; then
  case "$pm" in
    pacman) install_pkgs go ;;
    apt) install_pkgs golang-go ;;
    dnf) install_pkgs golang ;;
  esac
  if have go || ((DRY)); then build; else download; fi
elif ! download; then
  echo "Could not get the manager: install Go (https://go.dev/dl) and run this again," >&2
  echo "or put the release build from $RELEASES at $BIN." >&2
  exit 1
fi
if ((!DRY)) && ! "$BIN" -V >/dev/null 2>&1; then
  echo "$BIN does not run on this machine." >&2
  exit 1
fi

if [[ ! -f config.yaml ]]; then
  say "Creating config.yaml from config.example.yaml"
  run cp config.example.yaml config.yaml
fi

# ---------------------------------------------------------------- service
SERVICE_AUTOSTART="${XDG_CONFIG_HOME:-$HOME/.config}/autostart/aria-download-manager-service.desktop"
HAS_SYSTEMD=0
have systemctl && systemctl --user show-environment >/dev/null 2>&1 && HAS_SYSTEMD=1
if ((HAS_SYSTEMD)); then
  say "Installing the systemd user service"
  unit_text=$(sed -e "s|^Documentation=.*|Documentation=file:$ROOT/README.md|" \
                  -e "s|^WorkingDirectory=.*|WorkingDirectory=$ROOT|" \
                  -e "s|^ExecStart=.*|ExecStart=$BIN|" \
                  systemd/aria-download-manager.service)
  if ((DRY)); then
    note "[dry-run] write $UNIT:"
    printf '%s\n' "$unit_text" | sed 's/^/      /'
  else
    mkdir -p "$UNIT_DIR"
    printf '%s\n' "$unit_text" > "$UNIT"
  fi
  run systemctl --user daemon-reload
  run systemctl --user enable aria-download-manager.service
  # restart rather than start, so a re-run picks up a pull or a moved checkout
  run systemctl --user restart aria-download-manager.service
  [[ -f "$SERVICE_AUTOSTART" ]] && run rm -f "$SERVICE_AUTOSTART"
else
  # No systemd user session (OpenRC, runit, s6…): the desktop's autostart
  # starts the manager at login instead, and the app's launcher starts it now.
  say "Starting the manager at login (no systemd user session)"
  if ((DRY)); then
    note "[dry-run] write $SERVICE_AUTOSTART"
  else
    mkdir -p "$(dirname "$SERVICE_AUTOSTART")"
    cat > "$SERVICE_AUTOSTART" <<ENTRY
[Desktop Entry]
Type=Application
Name=Aria Download Manager (background)
Comment=Starts the download manager the browser extension and the window talk to
Exec="$ROOT/app/aria-download-manager-app" --manager-only
Terminal=false
NoDisplay=true
ENTRY
  fi
  run "$ROOT/app/aria-download-manager-app" --manager-only
fi

# ---------------------------------------------------------------- browser bridge
say "Registering the browser extension's bridge"
run "$BIN" --install-native-host

# ---------------------------------------------------------------- open handler
say "Registering the .torrent / magnet handler"
run "$BIN" --install-desktop-entry | sed -n -e '/^\(launcher\|desktop\) /s/^/    /p' -e '/\[dry-run\]/p'
if have xdg-mime; then
  current=$(xdg-mime query default application/x-bittorrent 2>/dev/null || true)
  if [[ "$current" == "$DESKTOP_ID" && "$(xdg-mime query default x-scheme-handler/magnet 2>/dev/null)" == "$DESKTOP_ID" ]]; then
    note "already the default for .torrent files and magnet links"
  elif ask "Make it the default for .torrent files and magnet links${current:+ (now: $current)}?"; then
    run xdg-mime default "$DESKTOP_ID" "${OPEN_TYPES[@]}"
  fi
fi

# ---------------------------------------------------------------- DankBar
if have dms && [[ -d "$HOME/.config/dms" ]]; then
  say "Installing the DankBar plugin"
  if [[ "$(readlink -f "$DMS_PLUGIN" 2>/dev/null)" == "$ROOT/dms-plugin" ]]; then
    note "already linked"
  elif [[ -e "$DMS_PLUGIN" ]]; then
    note "$DMS_PLUGIN exists and is not this checkout's; left alone"
  else
    run mkdir -p "$(dirname "$DMS_PLUGIN")"
    run ln -s "$ROOT/dms-plugin" "$DMS_PLUGIN"
  fi
  if ((DRY)); then
    note "[dry-run] dms ipc call plugins enable ariaDownloadManager"
  else
    dms ipc call plugins enable ariaDownloadManager >/dev/null 2>&1 || true
  fi
  note "Add it to the bar in DMS Settings → DankBar."
fi

# ---------------------------------------------------------------- the app
# The manager window, on any desktop: the bar's own, run by Quickshell, where
# that is installed; otherwise the extension's manager page in a WebKitGTK
# window (app/aria-download-manager-window), from the distribution's packages.
say "Installing the manager window as an app"
webkit_ok() { python3 -c 'import gi; gi.require_version("WebKit2", "4.1")' >/dev/null 2>&1 ||
  python3 -c 'import gi; gi.require_version("WebKit2", "4.0")' >/dev/null 2>&1; }
if have quickshell || have qs; then
  note "quickshell     found"
elif webkit_ok; then
  note "WebKitGTK      found"
else
  case "$pm" in
    apt) webkit_pkgs=(python3-gi gir1.2-webkit2-4.1) ;;
    dnf) webkit_pkgs=(python3-gobject webkit2gtk4.1) ;;
    pacman) webkit_pkgs=(python-gobject webkit2gtk-4.1) ;;
    *) webkit_pkgs=() ;;
  esac
  note "The window needs WebKitGTK and Python's GObject bindings (or Quickshell)."
  if ((${#webkit_pkgs[@]})) && ask "Install ${webkit_pkgs[*]} with $pm?"; then
    install_pkgs "${webkit_pkgs[@]}"
  else
    note "Without them the window cannot open; the manager and the browser"
    note "extension work all the same."
  fi
fi
# Its tray icon's library, a package apart even where WebKitGTK is there already
# (Ubuntu Desktop). Linux Mint has its own (XApp); DMS has the bar instead.
tray_ok() { python3 -c '
import gi
for name, version in (("XApp", "1.0"), ("AyatanaAppIndicator3", "0.1"), ("AppIndicator3", "0.1")):
    try:
        gi.require_version(name, version)
        break
    except ValueError:
        pass
else:
    raise SystemExit(1)' >/dev/null 2>&1; }
if [[ -L "$DMS_PLUGIN" ]]; then
  :
elif tray_ok; then
  note "tray icon      found"
else
  case "$pm" in
    apt) tray_pkgs=(python3-gi gir1.2-ayatanaappindicator3-0.1) ;;
    dnf) tray_pkgs=(python3-gobject libayatana-appindicator-gtk3) ;;
    pacman) tray_pkgs=(python-gobject libayatana-appindicator) ;;
    *) tray_pkgs=() ;;
  esac
  if ((${#tray_pkgs[@]})) && ask "Install ${tray_pkgs[*]} with $pm, for the tray icon?"; then
    install_pkgs "${tray_pkgs[@]}" || note "Could not install them; there is no tray icon until they are."
  else
    note "No tray icon without an AppIndicator library; closing the window quits the app."
  fi
fi
if [[ -s "$FONT_DIR/MaterialSymbolsRounded.ttf" ]] || fc-list 2>/dev/null | grep -q "Material Symbols Rounded"; then
  note "icon font      found"
elif ((DRY)); then
  note "[dry-run] download Material Symbols Rounded to $FONT_DIR"
else
  # Its icons are this font's ligatures; Google Fonts serves it under the
  # Apache License 2.0.
  url=$(curl -fsSL -A "curl" "$FONT_CSS" 2>/dev/null | grep -o 'https://[^)]*\.ttf' | head -n1 || true)
  if [[ -n "$url" ]] && mkdir -p "$FONT_DIR" && curl -fsSL "$url" -o "$FONT_DIR/MaterialSymbolsRounded.ttf"; then
    have fc-cache && fc-cache -f "$FONT_DIR" >/dev/null 2>&1 || true
    note "icon font      installed to $FONT_DIR"
  else
    note "Could not download the icon font (Material Symbols Rounded); the window"
    note "shows no icons until it is installed. Run this again when online."
  fi
fi
app_args=(--install-app)
# DMS users already have the manager on the bar: no tray icon at login unless
# they turn it on (Settings → App).
if ((!AUTOSTART)) || [[ -L "$DMS_PLUGIN" ]]; then
  app_args+=(--no-autostart)
fi
if ((DRY)); then
  run "$BIN" "${app_args[@]}"
else
  "$BIN" "${app_args[@]}" | sed 's/^/    /'
fi

# ---------------------------------------------------------------- done
say "Done. The manager runs now and at every login."
note "Its window: \"Aria Download Manager\" in the app menu, or $ROOT/app/aria-download-manager-app"
note "Last step, the browser extension:"
note "  Firefox:  open the .xpi from $RELEASES"
note "  Chromium: chrome://extensions → Developer mode → Load unpacked →"
note "            $ROOT/extension, then run ./install.sh again (it registers"
note "            the bridge for the extension it finds there)."
note "  Restart the browser once afterwards."
if ((HAS_SYSTEMD)); then
  note "Status: systemctl --user status aria-download-manager"
else
  note "Its log: ${XDG_STATE_HOME:-$HOME/.local/state}/aria-download-manager/manager.log"
fi
