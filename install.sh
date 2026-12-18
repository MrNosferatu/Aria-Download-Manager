#!/usr/bin/env bash
# Install Aria Download Manager for this user, from this checkout:
#   - aria2 (and, if wanted, qbittorrent-nox and ffmpeg) from the distro
#   - the manager itself, ./bin/aria-download-manager: built with Go when it is
#     installed, otherwise downloaded from the GitHub release of this version
#   - a systemd user service that starts the manager at login
#   - the browser extension's native-messaging bridge
#   - a desktop entry that opens .torrent files and magnet links in the manager
#   - the DankMaterialShell plugin, when DMS is installed
#   - the manager window as a desktop app, in the app menu
#     and in the system tray at login (not on DMS, where the bar has it; Settings changes it)
# Every question comes first; then it runs to the end on its own, what the
# commands print going to ~/.local/state/aria-download-manager/install.log.
# Safe to run again (after a git pull, or a move of the checkout).
#
#   ./install.sh               install
#   ./install.sh -y            install, answering yes
#   ./install.sh -v            show each step and what it prints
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
VERBOSE=0
UNINSTALL=0
AUTOSTART=1
for arg in "$@"; do
  case "$arg" in
    -y | --yes) YES=1 ;;
    -v | --verbose) VERBOSE=1 ;;
    --dry-run) DRY=1 ;;
    --uninstall) UNINSTALL=1 ;;
    --no-autostart) AUTOSTART=0 ;;
    -h | --help) sed -n '/^set -/q;2,$p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $arg (see --help)" >&2; exit 2 ;;
  esac
done

# Quiet by default: steps and their output go to the log, which is shown (its
# end) only when something fails. tell always prints.
LOG="${XDG_STATE_HOME:-$HOME/.local/state}/aria-download-manager/install.log"
if ((DRY || VERBOSE)); then
  LOG=/dev/stdout
else
  mkdir -p "$(dirname "$LOG")"
  : >"$LOG"
fi
# Colours on a terminal only (and not with NO_COLOR), symbols where the locale
# has them.
BOLD="" DIM="" RED="" GREEN="" YELLOW="" CYAN="" RESET=""
if [[ -t 1 && -z "${NO_COLOR:-}" && "${TERM:-dumb}" != dumb ]]; then
  BOLD=$'\033[1m' DIM=$'\033[2m' RED=$'\033[31m' GREEN=$'\033[32m'
  YELLOW=$'\033[33m' CYAN=$'\033[36m' RESET=$'\033[0m'
fi
if [[ "$(locale charmap 2>/dev/null)" == UTF-8 ]]; then
  OK=✓ BAD=✗ SPIN=(⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏)
else
  OK=+ BAD=x SPIN=('|' / - '\')
fi
TICKER=""
tell() {
  [[ -n "$TICKER" ]] && printf '\r\033[K'
  printf '  %s\n' "$*"
}
warn() { tell "$YELLOW!$RESET $*"; }
log() { if [[ "$LOG" == /dev/stdout ]]; then printf "$@"; else printf "$@" >>"$LOG"; fi; }
say() { log '==> %s\n' "$*"; }
note() { log '    %s\n' "$*"; }
run() {
  if ((DRY)); then printf '    [dry-run] %s\n' "$*"
  elif ((VERBOSE)); then "$@"
  else "$@" >>"$LOG" 2>&1
  fi
}
die() {
  trap - EXIT
  step_end bad
  printf '\n  %s\n' "$RED$BAD$RESET $1" >&2
  shift
  (($#)) && printf '    %s\n' "$@" >&2
  exit 1
}
# A line for each step: while it runs, a spinner, and for packages how many
# are done, so a slow step can be told from a stuck one.
STEP_TEXT=""
step() {
  step_end
  say "$1"
  [[ "$LOG" == /dev/stdout ]] && return
  STEP_TEXT=$1
  if [[ -t 1 ]]; then
    printf '\033[?25l' # no cursor at the end of a line that keeps changing
    tick &
    TICKER=$!
  fi
}
# How far the package manager is, from what it printed: dnf's "[3/23]",
# pacman's "(3/23)", and apt's "Setting up" lines out of its "23 newly installed".
progress() {
  local last total
  case "$pm" in
    apt)
      total=$(sed -n 's/.*[^0-9]\([0-9]*\) newly installed.*/\1/p' "$LOG" | tail -n 1)
      last=$(grep -c '^Setting up ' "$LOG")
      if [[ -n "$total" ]] && ((last)); then echo "$last of $total"
      elif grep -q '^Get:' "$LOG"; then echo "downloading"
      fi ;;
    *)
      last=$(tail -c 4000 "$LOG" | grep -oE '[[(] *[0-9]+/ *[0-9]+[])]' | tail -n 1 | tr -d '[]() ')
      [[ -n "$last" ]] && echo "${last%/*} of ${last#*/}" ;;
  esac
}
tick() {
  trap - EXIT
  local i=0 far=""
  while :; do
    [[ "$STEP_TEXT" == Packages ]] && ((i % 5 == 0)) && far=$(progress 2>/dev/null)
    printf '\r\033[K  %s %s  %s' "$CYAN${SPIN[i++ % ${#SPIN[@]}]}$RESET" "$STEP_TEXT" "$DIM$far$RESET"
    sleep 0.1
  done
}
step_end() { # bad: it failed
  [[ -n "$STEP_TEXT" ]] || return 0
  if [[ -n "$TICKER" ]]; then
    kill "$TICKER" 2>/dev/null
    wait "$TICKER" 2>/dev/null || true
    TICKER=""
    printf '\r\033[K\033[?25h'
  fi
  if [[ "${1:-}" == bad ]]; then tell "$RED$BAD$RESET $STEP_TEXT"; else tell "$GREEN$OK$RESET $STEP_TEXT"; fi
  STEP_TEXT=""
}
failed() {
  local status=$?
  ((status)) || return 0
  step_end bad
  if [[ "$LOG" != /dev/stdout && -s "$LOG" ]]; then
    printf '\n  %s\n' "${BOLD}What went wrong$RESET $DIM(all of it: $LOG)$RESET" >&2
    grep -v '^==>' "$LOG" | tail -n 12 | sed 's/^/    /' >&2
  fi
}
trap failed EXIT
ASKED=0
ask() { # the question, then what it is about
  ((YES || DRY)) && return 0
  local reply
  ((ASKED++)) || echo
  tell "$CYAN?$RESET $BOLD$1$RESET"
  read -r -p "    $DIM$2$RESET ${CYAN}[Y/n]$RESET " reply || { echo; return 1; }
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
  tell "Removed. Kept: your downloads, config.yaml and ~/.local/share/aria-download-manager (history)."
  exit 0
fi

VERSION=$(sed -n 's/^const Version = "\(.*\)"$/\1/p' internal/app/app.go)
echo
tell "${BOLD}Aria Download Manager$RESET $DIM$VERSION$RESET"

# ---------------------------------------------------------------- what is missing
pm=""
if have pacman; then pm=pacman
elif have apt-get; then pm=apt
elif have dnf; then pm=dnf
fi
pkg() { # the package names for apt, dnf and pacman, in that order
  case "$pm" in
    apt) echo "$1" ;;
    dnf) echo "$2" ;;
    pacman) echo "$3" ;;
  esac
}
install_pkgs() {
  case "$pm" in
    pacman) run sudo pacman -S --needed --noconfirm "$@" ;;
    apt) run sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y "$@" ;;
    dnf) run sudo dnf install -y "$@" ;;
  esac
}
gi_any() { # is one of these GObject libraries here: name version name version…
  python3 -c '
import sys, gi
for name, version in zip(sys.argv[1::2], sys.argv[2::2]):
    try:
        gi.require_version(name, version)
        break
    except ValueError:
        pass
else:
    raise SystemExit(1)' "$@" >/dev/null 2>&1
}
# The window is Quickshell's (the bar's own) where that is installed, otherwise
# the extension's manager page in a WebKitGTK window.
window_ok() { have quickshell || have qs || gi_any WebKit2 4.1 WebKit2 4.0; }
# A package apart even where WebKitGTK is there already (Ubuntu Desktop). Linux
# Mint has its own (XApp); DMS has the bar instead.
tray_ok() { ((HAS_DMS)) || gi_any XApp 1.0 AyatanaAppIndicator3 0.1 AppIndicator3 0.1; }

SERVICE_AUTOSTART="${XDG_CONFIG_HOME:-$HOME/.config}/autostart/aria-download-manager-service.desktop"
HAS_DMS=0
have dms && [[ -d "$HOME/.config/dms" ]] && HAS_DMS=1
FIRST=1
[[ -f "$UNIT" || -f "$SERVICE_AUTOSTART" ]] && FIRST=0

needed=()
have aria2c || needed+=($(pkg aria2 aria2 aria2))
# Builds the manager from this checkout; without it the release build is used.
have go || needed+=($(pkg golang-go golang go))
window_ok || needed+=($(pkg "python3-gi gir1.2-webkit2-4.1" "python3-gobject webkit2gtk4.1" "python-gobject webkit2gtk-4.1"))
tray_ok || needed+=($(pkg gir1.2-ayatanaappindicator3-0.1 "python3-gobject libayatana-appindicator-gtk3" "python-gobject libayatana-appindicator"))

optional=()
if ((FIRST)) && [[ -n "$pm" ]]; then
  have qbittorrent-nox || optional+=(qbittorrent-nox)
  have ffmpeg || optional+=(ffmpeg)
  # The download-only VPN's WireGuard client; packaged on Arch.
  [[ "$pm" == pacman ]] && ! have wireproxy && optional+=(wireproxy)
fi

# ---------------------------------------------------------------- the questions
# All of them, before anything is done. The optional packages and the default
# app are asked about on the first install only.
install=()
if ((${#needed[@]})) && ask "Install the packages it needs?" "${needed[*]}"; then
  install+=("${needed[@]}")
fi
if ! have aria2c && ((!${#install[@]})); then
  die "aria2 is required: install it with your package manager, then run this again."
fi
if ((${#optional[@]})); then
  what=()
  for p in "${optional[@]}"; do
    case "$p" in
      qbittorrent-nox) what+=("qbittorrent-nox (torrents)") ;;
      ffmpeg) what+=("ffmpeg (streamed video)") ;;
      wireproxy) what+=("wireproxy (VPN for downloads)") ;;
    esac
  done
  list=$(printf ', %s' "${what[@]}")
  ask "Install the optional extras?" "${list:2}" && install+=("${optional[@]}")
fi
MAKE_DEFAULT=0
if ((FIRST)) && have xdg-mime; then
  current=$(xdg-mime query default application/x-bittorrent 2>/dev/null || true)
  if [[ "$current" != "$DESKTOP_ID" || "$(xdg-mime query default x-scheme-handler/magnet 2>/dev/null)" != "$DESKTOP_ID" ]]; then
    now=${current:-no app}
    ask "Open .torrent files and magnet links with it?" "now: ${now%.desktop}" && MAKE_DEFAULT=1
  fi
fi
# The password too, so nothing stops halfway.
if ((${#install[@]} && !DRY)); then
  sudo -v || die "Could not get sudo for the packages; nothing was changed."
fi

echo

# ---------------------------------------------------------------- packages
if ((${#install[@]})); then
  step "Packages"
  # One that the distribution lacks must not keep the others out.
  install_pkgs "${install[@]}" || for p in "${install[@]}"; do
    install_pkgs "$p" || warn "Could not install $p"
  done
  ((DRY)) || have aria2c || die "aria2 is required and could not be installed; see $LOG"
fi

# ---------------------------------------------------------------- the manager
# One static binary. Built from this checkout when Go is there (Go fetches the
# toolchain go.mod asks for if the installed one is older); otherwise the
# release build of this checkout's version.
BIN="$ROOT/bin/aria-download-manager"
if have go; then step "Manager"; else step "Manager (release build)"; fi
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
  run curl -fsSL "$url" -o "$BIN.part" && chmod +x "$BIN.part" && mv "$BIN.part" "$BIN" && return 0
  rm -f "$BIN.part"
  return 1
}
if have go; then
  build
elif ! download; then
  die "Could not get the manager: install Go (https://go.dev/dl) and run this again," \
      "or put the release build from $RELEASES at $BIN."
fi
if ((!DRY)) && ! "$BIN" -V >/dev/null 2>&1; then
  die "$BIN does not run on this machine."
fi

if [[ ! -f config.yaml ]]; then
  say "Creating config.yaml from config.example.yaml"
  run cp config.example.yaml config.yaml
fi

# ---------------------------------------------------------------- service
HAS_SYSTEMD=0
have systemctl && systemctl --user show-environment >/dev/null 2>&1 && HAS_SYSTEMD=1
if ((HAS_SYSTEMD)); then
  step "Background service"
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
  step "Background service"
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
step "Browser and file links"
run "$BIN" --install-native-host

# ---------------------------------------------------------------- open handler
say "Registering the .torrent / magnet handler"
run "$BIN" --install-desktop-entry
((MAKE_DEFAULT)) && run xdg-mime default "$DESKTOP_ID" "${OPEN_TYPES[@]}"

# ---------------------------------------------------------------- DankBar
if ((HAS_DMS)); then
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
fi

# ---------------------------------------------------------------- the app
step "App window"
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
    warn "Could not download the icon font; run this again when online, or the window has no icons."
  fi
fi
app_args=(--install-app)
# DMS users already have the manager on the bar: no tray icon at login unless
# they turn it on (Settings → App).
if ((!AUTOSTART)) || [[ -L "$DMS_PLUGIN" ]]; then
  app_args+=(--no-autostart)
fi
run "$BIN" "${app_args[@]}"

# The tray icon now, not only from the next login on; one that runs already is
# started again, so it is this version's. Only when it is set to start at login
# and there is a desktop to show it on.
LOGIN_ENTRY="${XDG_CONFIG_HOME:-$HOME/.config}/autostart/aria-download-manager-app.desktop"
if ((!HAS_DMS)) && [[ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]] && window_ok && tray_ok &&
  { ((DRY)) || ! grep -qsE '^(Hidden=true|X-GNOME-Autostart-enabled=false)' "$LOGIN_ENTRY"; }; then
  step "Tray icon"
  run "$ROOT/app/aria-download-manager-app" --quit
  if ((DRY)); then
    note "[dry-run] $ROOT/app/aria-download-manager-app --at-login"
  else
    setsid "$ROOT/app/aria-download-manager-app" --at-login </dev/null >/dev/null 2>&1 &
    tray_pid=$!
    sleep 3
    if ! kill -0 "$tray_pid" 2>/dev/null && ! wait "$tray_pid"; then
      warn "The tray icon did not start; try $ROOT/app/aria-download-manager-app"
    fi
  fi
fi

# ---------------------------------------------------------------- done
((DRY)) && exit 0
step_end
tray_ok || warn "No tray icon without an AppIndicator library; closing the window quits the app."
if window_ok; then
  printf '\n  %s\n' "$GREEN${BOLD}Ready.$RESET Open ${BOLD}Aria Download Manager$RESET from the app menu."
else
  printf '\n  %s\n' "$YELLOW${BOLD}Ready, but without a window.$RESET It needs WebKitGTK with Python's GObject bindings, or Quickshell."
fi
if ((FIRST)); then
  ((HAS_DMS)) && tell "Add its bar widget in DMS Settings → DankBar."
  echo
  tell "${BOLD}Next: the browser extension$RESET"
  tell "${CYAN}Firefox$RESET   open the .xpi from"
  tell "          $RELEASES"
  tell "${CYAN}Chromium$RESET  chrome://extensions → Developer mode → Load unpacked →"
  tell "          $ROOT/extension"
  tell "          then run ./install.sh again"
  tell "${DIM}Restart the browser afterwards.$RESET"
fi
echo
exit 0
