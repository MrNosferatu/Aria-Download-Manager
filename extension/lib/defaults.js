/* The extension's settings and their defaults, kept in this browser
   (storage.local). Its own file so the manager page, which cannot load
   lib/common.js, edits the same settings (Settings → Browser extension).
   Loaded as a classic script before lib/common.js. */
'use strict';

const DEFAULTS = {
  // Master switch. Off means the extension touches nothing: the browser keeps
  // its own downloads, no click is captured, no video button appears. It stays
  // installed and the popup still works, it just stops intervening.
  enabled: true,
  // Hand the browser's own downloads to aria2c instead of downloading them here.
  intercept: true,
  // Auto-capture left-clicks on links that look like downloads.
  capture: true,
  // Torrents: magnet: links and .torrent files. Independent of `capture` and
  // `intercept`, so torrents can go to aria2c (or stay with a torrent client)
  // whatever the other switches say. Key name kept for stored settings.
  captureMagnets: true,
  // Alt+click sends any link, even when capture is off.
  altClick: true,
  dir: '',
  paused: false,
  // Open a dialog for each caught download (name, folder, connections; a
  // torrent's files and priorities) instead of queueing it straight away.
  askBeforeDownload: false,
  // Say so when a download is sent to the manager…
  notify: true,
  // …and, separately, when something fails (on unless turned off).
  notifyErrors: true,
  // Let "sent to the manager" become a system notification when no page can
  // show it. Off: the toolbar icon's animation says it instead.
  notifySystem: false,
  // In-page toasts (as well as the OS notifications the browser shows).
  pageToasts: true,
  // Skip files smaller than this (MiB). 0 disables the check.
  minSizeMB: 0,
  // Watch tab traffic for video manifests and offer a download button over the
  // player. This is the only feature that looks at requests rather than clicks.
  videoSniffer: true,
  // Don't offer a button over a thumbnail-sized or decorative player.
  videoMinPx: 200,
  extensions: [
    '7z', 'apk', 'appimage', 'avi', 'bin', 'bz2', 'deb', 'dmg', 'epub', 'exe',
    'flac', 'flv', 'gz', 'img', 'iso', 'm4a', 'm4v', 'mkv', 'mobi', 'mov',
    'mp3', 'mp4', 'msi', 'ogg', 'pdf', 'pkg', 'rar', 'rpm', 'tar', 'tgz',
    'torrent', 'txz', 'wav', 'webm', 'whl', 'xz', 'zip', 'zst',
  ],
  blockedHosts: [],
};
