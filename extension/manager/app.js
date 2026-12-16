/* Aria Download Manager — the extension's manager page, driven by the manager's
   live state stream. */
'use strict';

const S = {
  state: null,
  filter: 'all',
  search: '',
  expanded: new Set(),
  rows: new Map(),        // gid -> row element
  events: [],
  globalOptions: {},
  pendingOptions: {},     // key -> value saved to config.yaml but not live in aria2
  optInputs: new Map(),   // key -> {read, original, wrap}
  // gid -> {options: element, files: {index: checked}} — edits in an open
  // detail panel, kept across its two-second refresh.
  detailDrafts: new Map(),
  // The add dialog's number-and-unit fields.
  addUnits: null,
  // The add dialog's folders (GET /api/folders), the chip picked ('' until
  // one is: then the links decide), each link's own folder, and what the
  // server said each link is.
  addFolders: null,
  addChoice: '',
  addOverrides: {},
  addProbe: {},
  rules: [],
  // The rules as last saved (JSON), what Discard goes back to.
  rulesSaved: '[]',
  // Each edited action's name on the manager, '' for one not saved yet.
  ruleOrigins: [],
  rulesEnabled: true,
  speedSource: 'hybrid',
  // Which action card is open (-1: none), and whether as JSON.
  openRule: -1,
  // The finished entry opened under its row ('' for none).
  historyOpen: '',
  ruleJson: false,
  config: null,
  history: null,
  // The "sort into folders" card: what the manager holds, and the edits made
  // here that the page's Save changes will send.
  routing: null,
  // What the manager has, to tell a real change from one put back.
  routingSaved: null,
  routingDirty: false,
  // Settings → VPN: what the manager has, and the card's unsaved copy.
  vpn: null,
  vpnDraft: null,
  vpnDirty: false,
  // gid -> true, for the bulk selection mode.
  selection: new Set(),
  selecting: false,
  // gids added with "choose files first": their row (or the row they turn
  // into once a magnet has its metadata) opens by itself.
  openWhenListed: new Set(),
  // Simple shows the few options most people tune; Advanced shows everything.
  // Remembered per surface so each opens the way it was left.
  settingsMode: localStorage.getItem('aria.settingsMode') || 'simple',
  addMode: localStorage.getItem('aria.addMode') || 'simple',
  // How the download list is ordered: 'queue', 'added' or 'finished', and
  // whether that runs forwards. Remembered like the modes above.
  sort: localStorage.getItem('aria.sort') || 'queue',
  sortDesc: localStorage.getItem('aria.sortDesc') === 'true',
  // The last minute of total download speed, one sample per frame, for the
  // header's sparkline.
  speeds: [],
  // The download shown in the side pane on a wide window ('' for none).
  paneGid: '',
};

//: Wide enough for rail, list and side pane; narrower falls back to tabs,
//: chips and details that open under their row.
const WIDE = window.matchMedia('(min-width: 1100px)');

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

/* ------------------------------------------------------------------ utils */
function fmtBytes(n, digits = 1) {
  n = Number(n) || 0;
  if (n < 1024) return `${n} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
  return `${n.toFixed(n < 10 ? digits : 0)} ${units[i]}`;
}
const fmtSpeed = (n) => (Number(n) > 0 ? `${fmtBytes(n)}/s` : '0 B/s');

function fmtEta(seconds) {
  if (seconds == null || seconds < 0) return '—';
  const s = Math.round(seconds);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${s % 60}s`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
  return `${Math.floor(s / 86400)}d ${Math.floor((s % 86400) / 3600)}h`;
}
const fmtTime = (ts) => new Date(ts * 1000).toLocaleTimeString();
const fmtDate = (ts) => new Date(ts * 1000).toLocaleString();

function parseSize(value) {
  const text = String(value ?? '').trim();
  if (!text) return null;
  const m = text.match(/^([\d.]+)\s*([kmgt])?i?b?\/?s?$/i);
  if (!m) return Number(text) || null;
  const mult = { k: 1024, m: 1024 ** 2, g: 1024 ** 3, t: 1024 ** 4 }[(m[2] || '').toLowerCase()] || 1;
  return Math.round(parseFloat(m[1]) * mult);
}

/* config.yaml keeps sizes the way you wrote them and aria2 reports them in
   bytes, so `32M` and `33554432` are the same setting spelled two ways. */
function sameOptionValue(live, saved) {
  const a = String(live ?? '').trim();
  const b = String(saved ?? '').trim();
  if (a === b) return true;
  const na = parseSize(a);
  const nb = parseSize(b);
  return na !== null && nb !== null && na === nb;
}

/* ------------------------------------------------------------------ units */
/* aria2 takes speeds and sizes in bytes. These fields are a number and a unit;
   the value stays bytes underneath, and shorthand like 12M still works. */
const UNITS = {
  speed: [['B/s', 1], ['KiB/s', 1024], ['MiB/s', 1024 ** 2], ['GiB/s', 1024 ** 3]],
  size: [['B', 1], ['KiB', 1024], ['MiB', 1024 ** 2], ['GiB', 1024 ** 3]],
};
const DEFAULT_UNIT = 2;

// qBittorrent's piece order for new torrents (internal/config: torrent.piece_order).
const PIECE_ORDER = 'select:together=All files at once,in-order=One file at a time,first-last=First and last pieces first';
const UNIT_OPTIONS = {
  'torrent-stalled-below': 'speed',
  'max-overall-download-limit': 'speed',
  'slow-mode-limit': 'speed',
  'max-download-limit': 'speed',
  'max-overall-upload-limit': 'speed',
  'max-upload-limit': 'speed',
  'lowest-speed-limit': 'speed',
  'bt-request-peer-speed-limit': 'speed',
  'min-split-size': 'size',
  'disk-cache': 'size',
  'piece-length': 'size',
  'max-mmap-limit': 'size',
  'no-file-allocation-limit': 'size',
  'rpc-max-request-size': 'size',
  'socket-recv-buffer-size': 'size',
};

function splitUnits(bytes, kind) {
  if (bytes == null) return ['', DEFAULT_UNIT];
  if (bytes === 0) return [kind === 'speed' ? '' : '0', DEFAULT_UNIT];
  const units = UNITS[kind];
  let index = 0;
  while (index < units.length - 1 && bytes >= units[index + 1][1]) index += 1;
  return [String(+(bytes / units[index][1]).toFixed(2)), index];
}

/* One number-and-unit control. read() gives bytes as a string ('' when empty).
   Changing the unit reinterprets the number rather than converting it. An
   untouched field reads back exactly what it was given. */
function unitInput(kind, raw, onEdit, placeholder) {
  const initialBytes = parseSize(raw);
  const [amount, unit] = splitUnits(initialBytes, kind);
  const wrap = document.createElement('span');
  wrap.className = 'unit-input';
  const input = document.createElement('input');
  input.inputMode = 'decimal';
  input.value = amount;
  input.placeholder = placeholder || (kind === 'speed' ? 'No limit' : '0');
  const select = document.createElement('select');
  select.innerHTML = UNITS[kind].map(([label], i) => `<option value="${i}">${label}</option>`).join('');
  select.value = String(unit);
  select.setAttribute('aria-label', 'Unit');
  wrap.append(input, select);

  const read = () => {
    const text = input.value.trim();
    if (text === amount && Number(select.value) === unit) return raw == null ? '' : String(raw);
    if (!text) return kind === 'speed' && raw != null ? '0' : '';
    if (/[a-z]/i.test(text)) {
      const bytes = parseSize(text);
      return bytes == null ? text : String(bytes);
    }
    const number = Number(text);
    if (!Number.isFinite(number) || number < 0) return text;
    return String(Math.round(number * UNITS[kind][Number(select.value)][1]));
  };
  const changed = () => { if (onEdit) onEdit(); };
  input.addEventListener('input', changed);
  select.addEventListener('change', changed);
  input.addEventListener('change', () => {
    if (!/[a-z]/i.test(input.value)) return;
    const bytes = parseSize(input.value);
    if (bytes == null) return;
    const [a, u] = splitUnits(bytes, kind);
    input.value = a;
    select.value = String(u);
    changed();
  });
  const reset = () => { input.value = amount; select.value = String(unit); };
  return { el: wrap, read, reset };
}

function toast(message, kind = '') {
  const el = document.createElement('div');
  el.className = `toast ${kind}`;
  el.textContent = message;
  $('#toasts').append(el);
  setTimeout(() => el.remove(), kind === 'error' ? 7000 : 3200);
}

/* Requests go through lib/link.js: native messaging to the manager's socket. */
async function api(path, { method = 'GET', body } = {}) {
  const reply = await ManagerLink.call(method, path, body);
  if (reply.status < 200 || reply.status >= 300) throw new Error(ManagerLink.errorText(reply));
  return reply.body;
}

async function act(path, opts, okMessage) {
  try {
    const out = await api(path, opts);
    if (okMessage) toast(okMessage, 'ok');
    return out;
  } catch (err) {
    toast(err.message, 'error');
    throw err;
  }
}

/* ------------------------------------------------------------ live stream */
function connect() {
  ManagerLink.subscribe({
    onFrame(kind, data) {
      if (kind === 'state') applyState(data);
      else if (kind === 'event') pushEvents([data]);
      else if (kind === 'backlog') pushEvents(data, true);
    },
    onError(reason) {
      setPill('Manager offline', 'err', reason);
      showTrouble(/native host/i.test(reason || '') ? 'host' : 'manager');
    },
  });
}

/* A broken link between the browser and aria2c, said plainly with the fix:
   the native-messaging helper not registered, or the manager not running. */
const TROUBLE = {
  host: {
    title: "The browser can't reach the helper",
    text: 'Register the native-messaging helper once, then restart the browser:',
    cmd: 'bin/aria-download-manager --install-native-host',
  },
  manager: {
    title: "The manager isn't running",
    text: 'The helper answered, but nothing is listening on the manager\'s socket. Start it with ./run.sh, or its systemd user unit:',
    cmd: 'systemctl --user start aria-download-manager',
  },
};

function showTrouble(kind) {
  const t = TROUBLE[kind];
  const wasOffline = document.body.classList.contains('offline');
  document.body.classList.toggle('offline', !!t);
  // Back online on Settings: what it skipped while offline loads now.
  if (!t && wasOffline && document.body.dataset.tab === 'settings') queueMicrotask(() => showTab('settings'));
  // Offline, Settings shows only the browser extension's card, on request.
  if (!t) document.body.classList.remove('ext-only');
  else if (location.hash === '#extension') document.body.classList.add('ext-only');
  $('#trouble').hidden = !t;
  if (!t) return;
  // Last known figures would read as live ones; blank them until state returns.
  setRate('#stat-down', 0);
  $('#stat-down').textContent = '–';
  for (const id of ['#sb-down', '#sb-up', '#sb-left']) $(id).textContent = '';
  $('#trouble-title').textContent = t.title;
  $('#trouble-text').textContent = t.text;
  $('#trouble-cmd').textContent = t.cmd;
}

function setPill(text, cls, title = '') {
  const pill = $('#aria2-pill');
  pill.textContent = text;
  pill.className = `status ${cls}`;
  pill.title = title;
}

function pushEvents(events, replace = false) {
  if (!events || !events.length) return;
  S.events = replace ? events.slice() : events.concat(S.events);
  S.events.length = Math.min(S.events.length, 400);
  renderLog();
}

/* --------------------------------------------------------------- topbar */
function applyState(state) {
  S.state = state;
  showTrouble('');
  const aria2 = state.aria2 || {};
  const counts = state.counts || {};
  const busy = (counts.active ?? 0) > 0;
  if (aria2.running) {
    setPill(`aria2c ${aria2.version || ''}`.trim(), busy ? 'busy' : 'ok',
      `pid ${aria2.pid ?? 'external'} · ${aria2.rpc_url || ''} · up ${fmtEta(aria2.uptime)}`);
  } else {
    setPill('aria2c stopped', 'err',
      aria2.last_error || 'No aria2c reachable. See the event log under Settings.');
  }
  // aria2c down: the error and the fix above the list, which stays as it was.
  $('#aria2-banner').hidden = !!aria2.running;
  $('#aria2-why').textContent = aria2.last_error
    || 'Downloads resume where they were once it is back.';

  const g = state.global || {};
  setRate('#stat-down', g.downloadSpeed);
  setRate('#stat-up', g.uploadSpeed);
  S.speeds.push(Number(g.downloadSpeed) || 0);
  if (S.speeds.length > 60) S.speeds.shift();
  drawSpark();

  const totals = activeTotals(state);
  const eta = humanEta(totals.eta);
  $('#left-cell').hidden = !(totals.left > 0);
  $('#stat-left').textContent = `${fmtBytes(totals.left)}${eta ? ` · ${eta}` : ''}`;
  $('#sb-down').textContent = `↓ ${fmtSpeed(g.downloadSpeed)}`;
  $('#sb-up').textContent = `↑ ${fmtSpeed(g.uploadSpeed)}`;
  $('#sb-left').textContent = totals.left > 0 ? `${fmtBytes(totals.left)} left${eta ? ` · ${eta}` : ''}` : '';

  // One button for Pause all and Resume all: pause while anything runs,
  // resume once nothing does.
  const flip = $('#btn-flip');
  const waiting = (counts.waiting ?? 0) + (counts.paused ?? 0);
  flip.dataset.mode = busy ? 'pause' : 'resume';
  flip.innerHTML = `${icon(busy ? 'pause' : 'play')}<span>${busy ? 'Pause all' : 'Resume all'}</span>`;
  flip.disabled = !aria2.running || (!busy && !waiting);
  $('#btn-flip-kind').disabled = !aria2.running;
  renderSession();
  renderSlow();
  $('#btn-purge').disabled = !((counts.stopped || 0) + pastEntries().length > 0);
  renderVpnStatus();
  renderPhones();
  renderAfterAll();

  // Finished downloads aria2 forgot are listed with the live ones.
  const past = pastEntries();
  const pastFailed = past.filter((e) => e.status === 'error').length;
  setCount('all', (counts.total ?? (state.downloads || []).length) + past.length);
  setCount('active', counts.active ?? 0);
  setCount('waiting', counts.waiting ?? 0);
  setCount('paused', counts.paused ?? 0);
  setCount('complete', (counts.complete ?? 0) + past.length - pastFailed);
  setCount('error', (counts.error ?? 0) + pastFailed);
  // A download that finishes (or fails) is recorded: read the history again,
  // so it stays listed once aria2 forgets it.
  const finished = (counts.complete ?? 0) + (counts.error ?? 0);
  if (finished !== S.finishedSeen) {
    S.finishedSeen = finished;
    loadHistory();
  }

  const rules = state.rules || {};
  $('#rules-master').checked = !!rules.enabled;
  const masterChanged = S.rulesEnabled !== !!rules.enabled;
  S.rulesEnabled = !!rules.enabled;
  if (masterChanged) paintRuleCount();
  // How many actions are on, or "off" while automatic actions are.
  // The saved actions: an unsaved one in the editor does not run yet.
  const actionsOn = JSON.parse(S.rulesSaved || '[]').filter((r) => r.enabled !== false).length;
  $('#rail-actions').textContent = rules.enabled ? (actionsOn ? String(actionsOn) : '') : 'off';
  $('#sb-actions').textContent = `Automatic actions ${rules.enabled ? 'on' : 'off'}`;
  $('#master-hint').textContent = rules.enabled
    ? 'Act on downloads automatically when they stall or finish.'
    : 'Off — nothing below runs. You can still edit and switch them.';

  renderDownloads();
  renderPane();
  renderProcInfo();
}

//: The header's sparkline: the last minute of download speed, newest right.
function drawSpark() {
  const values = S.speeds;
  const svg = $('#spark');
  if (!svg) return;
  if (values.length < 2) {
    $('.line', svg).setAttribute('d', '');
    $('.area', svg).setAttribute('d', '');
    return;
  }
  const peak = Math.max(1, ...values);
  const step = 200 / 59;
  const x0 = 200 - (values.length - 1) * step;
  const pts = values.map((v, i) => `${(x0 + i * step).toFixed(1)} ${(34 - 32 * (v / peak)).toFixed(1)}`);
  $('.line', svg).setAttribute('d', `M${pts.join(' L')}`);
  $('.area', svg).setAttribute('d', `M${x0.toFixed(1)} 36 L${pts.join(' L')} L200 36 Z`);
}

function setRate(sel, value) {
  const node = $(sel);
  node.textContent = fmtSpeed(value);
  node.classList.toggle('quiet', !(Number(value) > 0));
}

function setStat(sel, value) {
  const node = $(sel);
  if (!node) return;
  node.textContent = value;
  node.parentElement.classList.toggle('is-zero', !value);
}

//: Counts sit on the rail and on the narrow-window chips alike. A filter with
//: nothing in it is dimmed rather than hidden, so the list never reflows.
function setCount(filter, value) {
  for (const node of $$(`[data-count="${filter}"]`)) {
    node.textContent = value ? String(value) : '';
    const host = node.closest('[data-filter]');
    if (host) host.classList.toggle('is-zero', !value && filter !== 'all');
  }
}

/* -------------------------------------------------------------- icons */
/* Inline Material Symbols paths: they inherit currentColor and the button's
   size like any other icon, with nothing to download. */
const ICONS = {
  pause: 'M6 19h4V5H6v14zm8-14v14h4V5h-4z',
  play: 'M8 5v14l11-7z',
  pausecircle: 'M9 16h2V8H9v8zm3-14C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 18c-4.41 0-8-3.59-8-8s3.59-8 8-8 8 3.59 8 8-3.59 8-8 8zm1-4h2V8h-2v8z',
  playcircle: 'M10 16.5l6-4.5-6-4.5v9zM12 2C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 18c-4.41 0-8-3.59-8-8s3.59-8 8-8 8 3.59 8 8-3.59 8-8 8z',
  drop: 'M7 10l5 5 5-5z',
  edit: 'M3 17.25V21h3.75L17.81 9.94l-3.75-3.75L3 17.25zM20.71 7.04a1 1 0 0 0 0-1.41l-2.34-2.34a1 1 0 0 0-1.41 0l-1.83 1.83 3.75 3.75 1.83-1.83z',
  copy: 'M16 1H4c-1.1 0-2 .9-2 2v14h2V3h12V1zm3 4H8c-1.1 0-2 .9-2 2v14c0 1.1.9 2 2 2h11c1.1 0 2-.9 2-2V7c0-1.1-.9-2-2-2zm0 16H8V7h11v14z',
  trash: 'M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V7H6v12zM19 4h-3.5l-1-1h-5l-1 1H5v2h14V4z',
  close: 'M19 6.41 17.59 5 12 10.59 6.41 5 5 6.41 10.59 12 5 17.59 6.41 19 12 13.41 17.59 19 19 17.59 13.41 12z',
  retry: 'M17.65 6.35A7.96 7.96 0 0 0 12 4a8 8 0 1 0 7.73 10h-2.08A6 6 0 1 1 12 6c1.66 0 3.14.69 4.22 1.78L13 11h7V4l-2.35 2.35z',
  top: 'M8 11h3v10h2V11h3l-4-4-4 4zM4 3v2h16V3H4z',
  up: 'M4 12l1.41 1.41L11 7.83V20h2V7.83l5.58 5.59L20 12l-8-8-8 8z',
  down: 'M20 12l-1.41-1.41L13 16.17V4h-2v12.17l-5.58-5.59L4 12l8 8 8-8z',
  open: 'M19 19H5V5h7V3H5a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14c1.1 0 2-.9 2-2v-7h-2v7zM14 3v2h3.59l-9.83 9.83 1.41 1.41L19 6.41V10h2V3h-7z',
  chevron: 'M10 6 8.59 7.41 13.17 12l-4.58 4.59L10 18l6-6z',
  // An empty icon: keeps a menu's labels in line beside a ticked one.
  none: '',
  power: 'M13 3h-2v10h2V3zm4.83 2.17-1.42 1.42A6.92 6.92 0 0 1 19 12c0 3.87-3.13 7-7 7a6.995 6.995 0 0 1-4.42-12.42L6.17 5.17A8.932 8.932 0 0 0 3 12a9 9 0 0 0 18 0c0-2.74-1.23-5.18-3.17-6.83z',
  downloadDone: 'M5 18h14v2H5v-2zm4.6-2.7L5 10.7l2-1.9 2.6 2.6L17 4l2 2-9.4 9.3z',
  bedtime: 'M12.34 2.02C6.59 1.82 2 6.42 2 12c0 5.52 4.48 10 10 10 3.71 0 6.93-2.02 8.66-5.02-7.51-.25-12.09-8.43-8.32-14.96z',
  shield: 'M12 1 3 5v6c0 5.55 3.84 10.74 9 12 5.16-1.26 9-6.45 9-12V5l-9-4z',
  check: 'M9 16.17 4.83 12l-1.42 1.41L9 19 21 7l-1.41-1.41z',
  folder: 'M20 6h-8l-2-2H4a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2zm0 12H4V8h16v10z',
  home: 'M10 20v-6h4v6h5v-8h3L12 3 2 12h3v8z',
  auto: 'M19 9l1.25-2.75L23 5l-2.75-1.25L19 1l-1.25 2.75L15 5l2.75 1.25L19 9zm-7.5.5L9 4 6.5 9.5 1 12l5.5 2.5L9 20l2.5-5.5L17 12l-5.5-2.5zM19 15l-1.25 2.75L15 19l2.75 1.25L19 23l1.25-2.75L23 19l-2.75-1.25L19 15z',
  newfolder: 'M20 6h-8l-2-2H4c-1.11 0-1.99.89-1.99 2L2 18c0 1.11.89 2 2 2h16c1.11 0 2-.89 2-2V8c0-1.11-.89-2-2-2zm-1 8h-3v3h-2v-3h-3v-2h3V9h2v3h3v2z',
  movie: 'M18 4l2 4h-3l-2-4h-2l2 4h-3l-2-4H8l2 4H7L5 4H4c-1.1 0-1.99.9-1.99 2L2 18c0 1.1.9 2 2 2h16c1.1 0 2-.9 2-2V4h-4z',
  music: 'M12 3v10.55c-.59-.34-1.27-.55-2-.55-2.21 0-4 1.79-4 4s1.79 4 4 4 4-1.79 4-4V7h4V3h-6z',
  image: 'M21 19V5c0-1.1-.9-2-2-2H5c-1.1 0-2 .9-2 2v14c0 1.1.9 2 2 2h14c1.1 0 2-.9 2-2zM8.5 13.5l2.5 3.01L14.5 12l4.5 6H5l3.5-4.5z',
  zip: 'M20 6h-8l-2-2H4c-1.1 0-1.99.9-1.99 2L2 18c0 1.1.9 2 2 2h16c1.1 0 2-.9 2-2V8c0-1.1-.9-2-2-2zm-2 6h-2v2h2v2h-2v2h-2v-2h2v-2h-2v-2h2v-2h-2V8h2v2h2v2z',
  unknown: 'M11 18h2v-2h-2v2zm1-16C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 18c-4.41 0-8-3.59-8-8s3.59-8 8-8 8 3.59 8 8-3.59 8-8 8zm0-14c-2.21 0-4 1.79-4 4h2c0-1.1.9-2 2-2s2 .9 2 2c0 2-3 1.75-3 5h2c0-2.25 3-2.5 3-5 0-2.21-1.79-4-4-4z',
  more: 'M12 8a2 2 0 1 0 0-4 2 2 0 0 0 0 4zm0 2a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm0 6a2 2 0 1 0 0 4 2 2 0 0 0 0-4z',
  info: 'M11 7h2v2h-2zm0 4h2v6h-2zm1-9a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm0 18a8 8 0 1 1 0-16 8 8 0 0 1 0 16z',
  link: 'M3.9 12c0-1.71 1.39-3.1 3.1-3.1h4V7H7a5 5 0 0 0 0 10h4v-1.9H7c-1.71 0-3.1-1.39-3.1-3.1zM8 13h8v-2H8v2zm9-6h-4v1.9h4c1.71 0 3.1 1.39 3.1 3.1s-1.39 3.1-3.1 3.1h-4V17h4a5 5 0 0 0 0-10z',
  download: 'M5 20h14v-2H5v2zM19 9h-4V3H9v6H5l7 7 7-7z',
  search: 'M15.5 14h-.79l-.28-.27A6.47 6.47 0 0 0 16 9.5 6.5 6.5 0 1 0 9.5 16c1.61 0 3.09-.59 4.23-1.57l.27.28v.79l5 4.99L20.49 19l-4.99-5zm-6 0C7.01 14 5 11.99 5 9.5S7.01 5 9.5 5 14 7.01 14 9.5 11.99 14 9.5 14z',
  speed: 'M20.38 8.57l-1.23 1.85a8 8 0 0 1-.22 7.58H5.07A8 8 0 0 1 15.58 6.85l1.85-1.23A10 10 0 0 0 3.35 19a2 2 0 0 0 1.72 1h13.85a2 2 0 0 0 1.74-1 10 10 0 0 0-.27-10.44zm-9.79 6.84a2 2 0 0 0 2.83 0l5.66-8.49-8.49 5.66a2 2 0 0 0 0 2.83z',
  add: 'M19 13h-6v6h-2v-6H5v-2h6V5h2v6h6v2z',
  remove: 'M19 13H5v-2h14v2z',
  undo: 'M12.5 8c-2.65 0-5.05.99-6.9 2.6L2 7v9h9l-3.62-3.62A7.95 7.95 0 0 1 12.5 10.5c3.54 0 6.55 2.31 7.6 5.5l2.37-.78A10.51 10.51 0 0 0 12.5 8z',
  code: 'M9.4 16.6 4.8 12l4.6-4.6L8 6l-6 6 6 6 1.4-1.4zm5.2 0 4.6-4.6-4.6-4.6L16 6l6 6-6 6-1.4-1.4z',
  phone: 'M17 1.01 7 1c-1.1 0-2 .9-2 2v18c0 1.1.9 2 2 2h10c1.1 0 2-.9 2-2V3c0-1.1-.9-1.99-2-1.99zM17 19H7V5h10v14z',
  wand: 'M7.5 5.6 10 7 8.6 4.5 10 2 7.5 3.4 5 2l1.4 2.5L5 7zm12 9.8L17 14l1.4 2.5L17 19l2.5-1.4L22 19l-1.4-2.5L22 14zM22 2l-2.5 1.4L17 2l1.4 2.5L17 7l2.5-1.4L22 7l-1.4-2.5zm-7.63 5.29a.996.996 0 0 0-1.41 0L1.29 18.96a.996.996 0 0 0 0 1.41l2.34 2.34c.39.39 1.02.39 1.41 0L16.7 11.05a.996.996 0 0 0 0-1.41l-2.33-2.35zm-1.03 5.49-2.12-2.12 2.44-2.44 2.12 2.12-2.44 2.44z',
};

function icon(name) {
  return `<svg class="ico" viewBox="0 0 24 24" aria-hidden="true"><path d="${ICONS[name]}"/></svg>`;
}

/* ----------------------------------------------------------- downloads */
const STATUS_TAG = {
  active: 'tag-active', complete: 'tag-complete', error: 'tag-error',
  paused: 'tag-paused', waiting: '', removed: '',
};
// aria2's vocabulary on the wire; what a person reads on the screen.
const STATUS_LABEL = {
  active: 'Active', waiting: 'Queued', paused: 'Paused',
  complete: 'Done', error: 'Failed', removed: 'Removed',
};
const statusLabel = (s) => STATUS_LABEL[s] || capitalise(s);

const isFinished = (d) => ['complete', 'error', 'removed'].includes(d.status);

function visibleDownloads() {
  const all = (S.state?.downloads || []).slice();
  // 'paused' sits with the running downloads rather than below the queue: a
  // rule's brief pause+resume would otherwise make the row dive and jump back.
  const rank = { active: 0, paused: 0, waiting: 1, error: 2, complete: 3, removed: 4 };
  const acting = new Set(
    Object.entries(S.state?.rules?.downloads || {})
      .filter(([, rules]) => Object.values(rules).some((r) => r.acting))
      .map(([gid]) => gid)
  );
  const rankOf = (d) => (acting.has(d.gid) ? 0 : (rank[d.status] ?? 9));
  const byQueue = (a, b) => (rankOf(a) - rankOf(b)) || ((a.queuePosition ?? 0) - (b.queuePosition ?? 0));
  const dir = S.sortDesc ? -1 : 1;
  if (S.sort === 'queue') {
    // A finished download has no place in the queue: those follow it, by when
    // they finished, whichever way the queue itself is turned.
    all.sort((a, b) => (isFinished(a) - isFinished(b))
      || (isFinished(a) ? (b.finishedAt ?? 0) - (a.finishedAt ?? 0) : dir * byQueue(a, b)));
  } else if (S.sort === 'name') {
    all.sort((a, b) => dir * naturalName.compare(a.name || '', b.name || '') || byQueue(a, b));
  } else {
    all.sort((a, b) => {
      // Nothing to order by (not finished yet) sinks to the end either way,
      // in queue order, rather than flipping to the top when reversed.
      const x = liveValue(a, S.sort), y = liveValue(b, S.sort);
      if (x == null || y == null) return (x == null) - (y == null) || byQueue(a, b);
      return dir * (x - y) || byQueue(a, b);
    });
  }
  const needle = S.search.toLowerCase();
  return all.filter((d) => {
    if (S.filter !== 'all' && d.status !== S.filter) return false;
    if (needle && !d.name.toLowerCase().includes(needle)) return false;
    return true;
  });
}

function setEmpty(title, text) {
  const host = $('#empty');
  host.innerHTML = `${icon('download')}<b>${escapeHtml(title)}</b><span>${escapeHtml(text)}</span>`;
}

/* Finished downloads aria2 no longer holds: the history, less what the live
   list still shows. They sit under Done (Failed for one that stopped with an
   error), after the live rows, so All has them too. */
function pastEntries() {
  const live = new Set();
  for (const d of S.state?.downloads || []) {
    live.add(d.gid);
    if (d.path) live.add(d.path);
  }
  return (S.history?.entries || []).filter((e) => !live.has(e.key) && !live.has(e.path) && !live.has(e.gid));
}

function visiblePast() {
  const needle = S.search.toLowerCase();
  return sortHistory(pastEntries().filter((e) => {
    const status = e.status === 'error' ? 'error' : 'complete';
    if (S.filter !== 'all' && status !== S.filter) return false;
    return !needle || String(e.name || e.key).toLowerCase().includes(needle);
  }));
}

/* Each row's place in the list. Live rows and finished ones from the history
   are drawn apart (an open detail must survive a redraw), so they are put in
   one order with CSS: everything finished by date, newest first, after the
   queue; or, sorted by a date, everything by that date. */
function listOrder(list, past) {
  const queue = S.sort === 'queue';
  const rows = [
    ...list.map((d) => ({ id: d.gid, name: d.name || d.gid, at: liveValue(d, queue ? 'finished' : S.sort), done: isFinished(d) })),
    ...past.map((e) => ({ id: `h:${e.key}`, name: e.name || e.key, at: pastValue(e, queue ? 'finished' : S.sort), done: true })),
  ];
  if (queue) {
    return [...rows.filter((r) => !r.done), ...rows.filter((r) => r.done).sort((a, b) => (b.at ?? 0) - (a.at ?? 0))];
  }
  const dir = S.sortDesc ? -1 : 1;
  if (S.sort === 'name') return rows.sort((a, b) => dir * naturalName.compare(a.name, b.name));
  return rows.sort((a, b) => (a.at == null || b.at == null ? (a.at == null) - (b.at == null) : dir * (a.at - b.at)));
}

function renderDownloads() {
  const list = visibleDownloads();
  const past = visiblePast();
  const container = $('#downloads');
  $('#empty').hidden = list.length + past.length > 0;
  if (!list.length && !past.length) {
    // Every empty list says why it is empty and what to do next.
    const EMPTY = {
      all: ['No downloads yet', 'Click a download link on any site, paste one with Add, or right-click a link → Download link.'],
      active: ['Nothing is downloading right now', 'Paused and queued downloads are under their own filters.'],
      waiting: ['The queue is empty', 'Downloads wait here when more are added than run at once.'],
      paused: ['Nothing is paused', ''],
      complete: ['Nothing finished yet', 'Finished downloads stay here, even after aria2 forgets them.'],
      error: ['Nothing has failed', 'Downloads that stop with an error land here, with the reason and a Retry button.'],
    };
    if (S.search) setEmpty(`Nothing matches “${S.search}”`, '');
    else setEmpty(...(EMPTY[S.filter] || EMPTY.all));
  }

  const seen = new Set();
  list.forEach((dl, index) => {
    seen.add(dl.gid);
    let row = S.rows.get(dl.gid);
    if (!row) {
      row = buildRow(dl.gid);
      S.rows.set(dl.gid, row);
    }
    updateRow(row, dl);
    if (container.children[index] !== row) {
      container.insertBefore(row, container.children[index] || null);
    }
  });
  for (const [gid, row] of S.rows) {
    if (!seen.has(gid)) { row.remove(); S.rows.delete(gid); S.expanded.delete(gid); }
  }
  renderPast(container, past);
  const place = new Map(listOrder(list, past).map((row, index) => [row.id, index]));
  for (const dl of list) S.rows.get(dl.gid).style.order = place.get(dl.gid);
  past.forEach((e, i) => { S.pastBox.children[i].style.order = place.get(`h:${e.key}`); });
  for (const dl of list) {
    const origin = S.openWhenListed.has(dl.gid) ? dl.gid : dl.following;
    if (!origin || !S.openWhenListed.has(origin) || dl.numFiles < 2) continue;
    S.openWhenListed.delete(origin);
    if (!S.expanded.has(dl.gid)) toggleDetail(dl.gid);
  }
}

function buildRow(gid) {
  const row = $('#row-template').content.firstElementChild.cloneNode(true);
  row.dataset.gid = gid;
  row._refs = {
    name: $('.dl-name', row),
    badges: $('.dl-badges', row),
    figure: $('.dl-figure', row),
    fill: $('.bar-fill', row),
    meta: $('.dl-meta', row),
    actions: $('.dl-actions', row),
    more: $('.dl-more', row),
    detail: $('.dl-detail', row),
    confirm: $('.dl-confirm', row),
    tile: $('.dl-tile', row),
    pick: $('.dl-pick', row),
  };
  row._refs.pick.addEventListener('change', () => {
    if (row._refs.pick.checked) S.selection.add(gid);
    else S.selection.delete(gid);
    renderBulkBar();
    row.classList.toggle('is-selected', row._refs.pick.checked);
  });
  // Selecting, a click anywhere on the row ticks it and nothing else
  // happens; otherwise a click anywhere on it opens or folds the detail, as a
  // finished row's does. Its buttons do their own thing, bar the tile, which
  // is the detail's own button.
  // Right-click: the row's actions as a menu at the pointer, the same ones
  // its button and More strip offer.
  $('.dl-main', row).addEventListener('contextmenu', (e) => {
    if (S.selecting || e.target.closest('input, a')) return;
    const dl = (S.state?.downloads || []).find((d) => d.gid === gid);
    if (!dl) return;
    e.preventDefault();
    S.lastRowGid = gid;
    const primary = primaryFor(dl);
    popMenu(e.clientX, e.clientY, [
      ...(primary ? [mkAction(primary[0], primary[1], primary[2])] : []),
      ...moreFor(dl),
    ]);
  });
  $('.dl-main', row).addEventListener('click', (e) => {
    S.lastRowGid = gid;
    const control = e.target.closest('button, input, select, a');
    if (control && control !== row._refs.tile) return;
    if (!S.selecting) {
      toggleDetail(gid);
      return;
    }
    row._refs.pick.checked = !row._refs.pick.checked;
    row._refs.pick.dispatchEvent(new Event('change'));
  });
  row._actionKey = '';
  return row;
}

//: The one badge worth a glance: a missing file, a rule about to act, a torrent.
//: The status itself is the tile's colour and the meta line, not a badge.
//: How a phone is reached, in words.
const LINK_WORDS = {
  lan: 'on this network', relay: 'through the relay', mailbox: 'offline, messages wait on the relay',
  offline: 'unreachable',
};

function badgesFor(dl) {
  const tags = [];
  if (dl.engine === 'remote') {
    const d = dl.device || {};
    const away = d.link === 'mailbox' || d.link === 'offline';
    tags.push(`<span class="tag tag-phone${away ? ' is-away' : ''}" title="On ${escapeHtml(d.name || 'the phone')}, `
      + `${escapeHtml(LINK_WORDS[d.link] || '')}">${escapeHtml(d.name || 'Phone')}</span>`);
  }
  if (dl.fileExists === false) tags.push('<span class="tag tag-missing">File missing</span>');
  const ruleState = S.state?.rules?.downloads?.[dl.gid] || {};
  for (const [name, info] of Object.entries(ruleState)) {
    if (info.acting) tags.push(`<span class="tag tag-rule">${escapeHtml(name)} acting</span>`);
    else if (info.elapsed > 0 && info.threshold) {
      const left = Math.max(0, info.threshold - info.elapsed);
      tags.push(`<span class="tag tag-rule">${escapeHtml(name)} ${left > 0 ? `in ${left.toFixed(1)} s` : 'waiting'}</span>`);
    }
  }
  if ((S.state?.vpn?.routed || []).includes(dl.gid)) tags.push('<span class="tag tag-vpn" title="Uses the VPN">VPN</span>');
  if (dl.seeder) tags.push('<span class="tag tag-complete">Seeding</span>');
  else if (dl.isTorrent && !dl.isMetadata) tags.push(`<span class="tag">${dl.engine === 'qbittorrent' ? 'qBittorrent' : 'Torrent'}</span>`);
  return tags.length > 2 ? [...tags.slice(0, 1), `<span class="tag">+${tags.length - 1}</span>`] : tags.slice(0, 2);
}

//: Three facts at most — size, speed, time left — or the one sentence that
//: matters: why it failed, that it is connecting, that peers are being asked.
function metaFor(dl) {
  if (dl.engine === 'remote') return remoteMeta(dl);
  if (dl.status === 'error') return `<span class="err">${escapeHtml(dl.errorMessage || 'Failed')}</span>`;
  // A finish action at work on it (the manager's internal/finishing).
  const job = (S.state?.finishing || []).find((j) => j.gid === dl.gid && j.status === 'running');
  if (job) return `${job.action === 'extract' ? 'Extracting' : 'Running command'} · ${escapeHtml(job.what)}`;
  // Held by the session pause: shown as it was, said plainly that it waits.
  if (dl.sessionHeld) {
    const where = dl.total ? `${fmtBytes(dl.completed)} of ${fmtBytes(dl.total)}` : fmtBytes(dl.completed);
    return `${where} · ${dl.status === 'waiting' ? 'Queued' : 'Halted'} · transfers halted`;
  }
  if (dl.isMetadata && dl.status === 'paused') return 'Paused · before the file list';
  if (dl.isMetadata) return `Asking peers for the file list · ${dl.connections || 0} connected`;
  if (dl.status === 'active' && !(dl.completed > 0) && !(dl.downloadSpeed > 0)) return 'Connecting…';
  if (dl.verifyPending || (dl.verifiedLength > 0 && dl.status === 'active' && dl.completed >= dl.total)) {
    const pct = dl.total ? Math.floor((dl.verifiedLength / dl.total) * 100) : 0;
    return `Verifying the file · ${pct}%`;
  }
  const bits = [dl.total ? `${fmtBytes(dl.completed)} of ${fmtBytes(dl.total)}` : fmtBytes(dl.completed)];
  if (dl.status === 'active') {
    // The manager's one speed for it (the measured one when aria2's average
    // lags), the same figure the header adds up.
    bits.push(fmtSpeed(dl.speed ?? dl.downloadSpeed));
    if (dl.eta != null && dl.eta >= 0) bits.push(`${humanEta(dl.eta)} left`);
  }
  if (dl.status === 'waiting') bits.push(dl.queuePosition != null ? `#${dl.queuePosition + 1} in queue` : 'Waiting for a free slot');
  if (dl.status === 'paused') bits.unshift('Paused');
  if (dl.status === 'complete' && dl.finishedAt) bits.push(`finished ${new Date(dl.finishedAt * 1000).toLocaleString()}`);
  if (dl.fileExists === false && dl.path) bits.push(`no longer at ${escapeHtml(dl.path)}`);
  return bits.join(' · ');
}

//: A download on the phone: where it stands there, and whether it is here yet.
function remoteMeta(dl) {
  const r = dl.remote || {};
  if (dl.status === 'error') {
    const refused = /^http_40[13]$/.test(dl.errorCode || '');
    return `<span class="err">${escapeHtml(dl.errorMessage || 'Failed on the phone')}</span>`
      + (refused ? ' · the site may want this browser’s session: send a fresh link' : '');
  }
  const size = dl.total ? `${fmtBytes(dl.completed)} of ${fmtBytes(dl.total)}` : fmtBytes(dl.completed);
  if (r.stage === 'queued') return 'Waiting for the phone · held on the relay until it is back';
  if (r.stage === 'sent') return 'Sent to the phone…';
  const bits = [size];
  if (dl.status === 'active') {
    bits.push(fmtSpeed(dl.downloadSpeed));
    if (dl.eta != null && dl.eta >= 0) bits.push(`${humanEta(dl.eta)} left`);
  }
  if (dl.status === 'paused') bits.unshift('Paused');
  if (dl.status === 'waiting') bits.push('queued on the phone');
  if (dl.status === 'complete') {
    bits.push(r.copying ? 'copying here…' : r.copied ? 'copied here' : 'on the phone');
  }
  if (r.mine === false) bits.push('sent from another computer');
  return bits.join(' · ');
}

function updateRow(row, dl) {
  const r = row._refs;
  row.className = `dl is-${dl.status}${dl.fileExists === false ? ' is-missing' : ''}`;
  row.classList.toggle('is-current', S.paneGid === dl.gid && WIDE.matches);
  const shownName = dl.isMetadata ? `Magnet · ${dl.name}` : dl.name;
  if (r.name.textContent !== shownName) {
    r.name.textContent = shownName;
    r.name.title = dl.path || dl.firstUri || dl.name;
  }
  const kind = dl.isMetadata || (dl.isTorrent && !dl.name) ? fileKind('x.torrent') : fileKind(dl.name);
  const tilePath = $('path', r.tile);
  if (tilePath.getAttribute('d') !== kind.path) tilePath.setAttribute('d', kind.path);
  r.tile.title = `${statusLabel(dl.status)} · ${kind.label} — details`;

  const tagHtml = badgesFor(dl).join('');
  if (r.badges._html !== tagHtml) { r.badges.innerHTML = tagHtml; r.badges._html = tagHtml; }
  r.figure.textContent = dl.status === 'complete' ? '' : dl.status === 'waiting' ? '' : `${Math.floor(dl.progress || 0)}%`;

  // A row's first width is where it is, not a slide from 0 (the transition is
  // for progress the row shows happening).
  const sweeping = Boolean(dl.isMetadata) && dl.status === 'active';
  if (sweeping !== r.fill.classList.contains('sweep')) {
    r.fill.classList.toggle('sweep', sweeping);
    // In step with every other row's sweep (and the widget's): by the clock.
    r.fill.style.animationDelay = sweeping ? `-${Date.now() % 1400}ms` : '';
  }
  const width = `${dl.isMetadata ? (sweeping ? 30 : 0) : dl.progress}%`;
  if (!r.drawn) {
    r.fill.style.transition = 'none';
    r.fill.style.width = width;
    void r.fill.offsetWidth;
    r.fill.style.transition = '';
    r.drawn = true;
  } else {
    r.fill.style.width = width;
  }
  r.pick.hidden = !S.selecting;
  r.pick.checked = S.selection.has(dl.gid);
  // Selecting, the row's own buttons step aside: a click is a tick.
  r.actions.hidden = S.selecting;
  if (S.selecting) r.more.hidden = true;
  row.classList.toggle('is-selected', S.selecting && r.pick.checked);

  const metaHtml = metaFor(dl);
  if (r.meta._html !== metaHtml) { r.meta.innerHTML = metaHtml; r.meta._html = metaHtml; }

  const key = `${dl.status}|${dl.fileExists}|${dl.isMetadata}|${dl.remote ? `${dl.remote.canCopy}${dl.remote.copied}${dl.remote.copying}` : ''}`;
  if (row._actionKey !== key) {
    row._actionKey = key;
    r.actions.replaceChildren(...actionsFor(dl));
    if (!r.more.hidden) r.more.replaceChildren(...moreFor(dl));
  }
}

async function removeDownload(gid, deleteFiles, okMessage) {
  const query = `?force=true&purge=true${deleteFiles ? '&delete_files=true' : ''}`;
  await act(`/api/download/${gid}${query}`, { method: 'DELETE' }, okMessage);
  // The manager forgets its record too; a history fetched before would bring it back.
  loadHistory();
}

/* A finished download asks: its file is the point, so removing the row and
   deleting the file are two different intentions. One still running asks too
   once part of it is here, since cancelling deletes that part. */
function askRemove(dl) {
  const row = S.rows.get(dl.gid);
  if (!row) return;
  const host = $('.dl-confirm', row);
  const live = ['active', 'waiting', 'paused'].includes(dl.status);
  if (live) {
    if (!(dl.completed > 0) || dl.engine === 'remote') {
      removeDownload(dl.gid, true, 'Cancelled and cleaned up');
      return;
    }
    host.innerHTML = `<span class="question">Cancel it? The ${escapeHtml(fmtBytes(dl.completed))} downloaded so far is deleted.</span>`;
    host.append(
      mkBtn2('Keep downloading', 'btn btn-sm btn-text', () => { host.hidden = true; }),
      mkBtn2('Cancel and delete', 'btn btn-sm btn-danger btn-primary',
        () => { host.hidden = true; removeDownload(dl.gid, true, 'Cancelled and cleaned up'); }),
    );
    host.hidden = false;
    row.scrollIntoView({ block: 'nearest' });
    return;
  }
  const gone = dl.fileExists === false;
  host.innerHTML = `<span class="question">${gone
    ? 'The file is already gone. Remove this entry?'
    : dl.engine === 'remote' ? 'Remove it from the phone’s list. Keep the file on the phone?'
      : 'Remove this download. Keep the file on disk?'}</span>`;
  const cancel = mkBtn2('Cancel', 'btn btn-sm btn-text', () => { host.hidden = true; });
  if (gone) {
    host.append(cancel, mkBtn2('Remove entry', 'btn btn-sm btn-primary',
      () => { host.hidden = true; removeDownload(dl.gid, false, 'Removed'); }));
  } else {
    const keep = mkBtn2('Keep file', 'btn btn-sm btn-primary',
      () => { host.hidden = true; removeDownload(dl.gid, false, 'Removed, file kept'); });
    const del = mkBtn2('Delete file', 'btn btn-sm btn-danger',
      () => { host.hidden = true; removeDownload(dl.gid, true, 'Removed with its file'); });
    host.append(cancel, del, keep);
  }
  host.hidden = false;
  row.scrollIntoView({ block: 'nearest' });
}

function mkBtn2(label, cls, handler) {
  const btn = document.createElement('button');
  btn.className = cls;
  btn.textContent = label;
  btn.addEventListener('click', handler);
  return btn;
}

function mkBtn(iconName, title, handler, cls = 'btn btn-icon btn-sm') {
  const btn = document.createElement('button');
  btn.className = cls;
  btn.innerHTML = icon(iconName);
  btn.title = title;
  btn.setAttribute('aria-label', title);
  btn.addEventListener('click', handler);
  return btn;
}

function mkAction(iconName, label, handler, cls = 'btn btn-sm') {
  const btn = document.createElement('button');
  btn.className = cls;
  btn.innerHTML = `${icon(iconName)}<span>${escapeHtml(label)}</span>`;
  btn.title = label;
  btn.addEventListener('click', handler);
  return btn;
}

const post = (path, body, ok) => act(path, { method: 'POST', body }, ok).catch(() => {});

//: The one action that fits the state, labelled — the rest are in ⋮.
function primaryFor(dl) {
  const gid = dl.gid;
  // Still asking peers for the file list: it can be paused, nothing else.
  if (dl.isMetadata && dl.status !== 'active' && dl.status !== 'paused') return null;
  if (dl.engine === 'remote') return remotePrimary(dl);
  if (dl.status === 'active') return ['pause', 'Pause', () => post(`/api/download/${gid}/pause`)];
  if (dl.status === 'paused') {
    // A torrent held before its first byte (for its file choice) has not
    // started yet: one button that says so, not Resume and Start side by side.
    const fresh = (dl.isTorrent || dl.engine === 'qbittorrent') && !(Number(dl.completed) > 0);
    return ['play', fresh ? 'Start download' : 'Resume', () => post(`/api/download/${gid}/resume`, null, fresh ? 'Started' : '')];
  }
  if (dl.status === 'waiting') {
    return ['top', 'Start next', () => post(`/api/download/${gid}/position`, { pos: 0, how: 'POS_SET' })];
  }
  if (dl.status === 'complete' && dl.fileExists !== false && dl.path) {
    return ['open', 'Open', () => post(`/api/download/${gid}/open`, { folder: false })];
  }
  if (dl.status === 'error') return ['retry', 'Retry', () => post(`/api/download/${gid}/retry`, null, 'Added again')];
  if (dl.status === 'complete' || dl.status === 'removed') {
    return ['retry', 'Again', () => post(`/api/download/${gid}/retry`, null, 'Added again')];
  }
  return null;
}

function remotePrimary(dl) {
  const gid = dl.gid;
  const r = dl.remote || {};
  if (dl.status === 'active') return ['pause', 'Pause', () => post(`/api/download/${gid}/pause`)];
  if (dl.status === 'paused') return ['play', 'Resume', () => post(`/api/download/${gid}/resume`)];
  if (dl.status === 'error') return ['retry', 'Retry', () => post(`/api/download/${gid}/retry`, null, 'Asked the phone to retry')];
  if (dl.status === 'complete' && dl.path) return ['open', 'Open', () => post(`/api/download/${gid}/open`, { folder: false })];
  if (dl.status === 'complete' && r.canCopy && !r.copying) {
    return ['download', 'Copy here', () => post(`/api/download/${gid}/copy`, null, 'Copying from the phone')];
  }
  return null;
}

//: A fresh link for a phone download the site refused: the same link, with
//: whatever cookies this browser holds for it now.
async function sendFreshLink(dl) {
  let cookie = '';
  try {
    const browser = globalThis.browser || globalThis.chrome;
    const cookies = await browser.cookies.getAll({ url: dl.firstUri });
    cookie = cookies.map((c) => `${c.name}=${c.value}`).join('; ');
  } catch { /* no cookie access: the link alone */ }
  await post(`/api/download/${dl.gid}/refresh`, { url: dl.firstUri, cookie: cookie || null,
    userAgent: navigator.userAgent }, 'Sent a fresh link to the phone');
}

function actionsFor(dl) {
  const out = [];
  const primary = primaryFor(dl);
  if (primary) out.push(mkAction(primary[0], primary[1], primary[2]));
  out.push(mkBtn('more', 'More actions', () => toggleMore(dl.gid)));
  return out;
}

//: Everything else this row can do, with words. What does not apply to the
//: state is left out rather than greyed.
function moreFor(dl) {
  const gid = dl.gid;
  const out = [];
  const queued = dl.status === 'waiting' || dl.status === 'paused';
  const live = queued || dl.status === 'active';
  const onPhone = dl.engine === 'remote';
  if (dl.status === 'waiting') out.push(mkAction('pause', 'Pause', () => post(`/api/download/${gid}/pause`)));
  if (onPhone) {
    const r = dl.remote || {};
    if (dl.status === 'complete' && r.canCopy && !r.copying) {
      out.push(mkAction('download', r.copied ? 'Copy here again' : 'Copy to this computer',
        () => post(`/api/download/${gid}/copy`, null, 'Copying from the phone')));
    }
    if (dl.status === 'error' && dl.firstUri) out.push(mkAction('retry', 'Send a fresh link', () => sendFreshLink(dl)));
  } else if (dl.status === 'paused') {
    out.push(mkAction('top', 'Move to front',
      () => post(`/api/download/${gid}/position`, { pos: 0, how: 'POS_SET' })));
  }
  if (queued && !onPhone) {
    out.push(mkAction('up', 'Move up', () => post(`/api/download/${gid}/position`, { pos: -1, how: 'POS_CUR' })));
    out.push(mkAction('down', 'Move down', () => post(`/api/download/${gid}/position`, { pos: 1, how: 'POS_CUR' })));
  }
  if ((dl.dir || dl.path) && dl.fileExists !== false) {
    out.push(mkAction('folder', 'Show in folder', () => post(`/api/download/${gid}/open`, { folder: true })));
  }
  if (dl.firstUri) {
    out.push(mkAction('link', 'Copy link', () => navigator.clipboard.writeText(dl.firstUri)
      .then(() => toast('Link copied', 'ok'), () => {})));
  }
  if (dl.status === 'complete' && dl.fileExists !== false && !onPhone) {
    out.push(mkAction('retry', 'Download again', () => post(`/api/download/${gid}/retry`, null, 'Added again')));
  }
  out.push(mkAction('info', S.expanded.has(gid) || S.paneGid === gid ? 'Hide details' : 'Details', () => {
    foldMore(gid);
    toggleDetail(gid);
  }));
  // A download still in flight is being cancelled (a cross); one that has
  // stopped is being thrown away (the bin). A half-written part file is never
  // worth keeping, so cancelling takes it along.
  out.push(mkAction(live ? 'close' : 'trash', live ? 'Cancel and remove' : 'Remove…', () => {
    foldMore(gid);
    askRemove(S.state?.downloads?.find((d) => d.gid === gid) || dl);
  }, 'btn btn-sm btn-danger'));
  return out;
}

/* A menu at the pointer, for a right-click: [icon, label, run, danger] rows,
   null for a rule between groups. Any press elsewhere, Escape or a scroll
   closes it. */
function popMenu(x, y, items) {
  document.querySelector('.popmenu')?.remove();
  const menu = document.createElement('div');
  menu.className = 'popmenu';
  menu.setAttribute('role', 'menu');
  for (const item of items) {
    if (!item) {
      menu.append(Object.assign(document.createElement('hr'), {}));
      continue;
    }
    // A ready button (a row's action): restyled as a menu item.
    if (item instanceof HTMLElement) {
      const danger = item.classList.contains('btn-danger');
      item.className = danger ? 'danger' : '';
      item.type = 'button';
      item.setAttribute('role', 'menuitem');
      item.removeAttribute('title');
      item.addEventListener('click', () => close(), { capture: true });
      menu.append(item);
      continue;
    }
    // A string is a small heading over the items after it.
    if (typeof item === 'string') {
      menu.append(Object.assign(document.createElement('div'), { className: 'popmenu-head', textContent: item }));
      continue;
    }
    const [ico, label, run, danger] = item;
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.setAttribute('role', 'menuitem');
    btn.className = danger ? 'danger' : '';
    btn.innerHTML = `${icon(ico)}<span>${escapeHtml(label)}</span>`;
    btn.addEventListener('click', () => { close(); run(); });
    menu.append(btn);
  }
  document.body.append(menu);
  const r = menu.getBoundingClientRect();
  menu.style.left = `${Math.min(x, innerWidth - r.width - 8)}px`;
  menu.style.top = `${y + r.height > innerHeight - 8 ? Math.max(8, y - r.height) : y}px`;
  menu.querySelector('button')?.focus();
  const away = (e) => { if (!menu.contains(e.target)) close(); };
  const key = (e) => { if (e.key === 'Escape') close(); };
  function close() {
    menu.remove();
    document.removeEventListener('pointerdown', away, true);
    document.removeEventListener('keydown', key, true);
    document.removeEventListener('scroll', close, true);
  }
  document.addEventListener('pointerdown', away, true);
  document.addEventListener('keydown', key, true);
  document.addEventListener('scroll', close, true);
}

//: Folds a row's More strip if it is open (a menu item may run from elsewhere).
function foldMore(gid) {
  const row = S.rows.get(gid);
  if (row && !row._refs.more.hidden) toggleMore(gid);
}

//: Delete: remove the download in the pane, or the row last clicked, asking
//: first as its own button does. With rows ticked, the bulk Remove.
function deleteKey(e) {
  if (e.key !== 'Delete' || e.ctrlKey || e.altKey || e.metaKey) return;
  if (e.target.closest?.('input, textarea, select, [contenteditable="true"]')) return;
  if (document.querySelector('dialog[open], .popmenu') || !$('#tab-downloads').classList.contains('active')) return;
  if (S.selecting) {
    if (S.selection.size && !$('#bulk-bar').hidden) { e.preventDefault(); $('#bulk-remove').click(); }
    return;
  }
  const gid = S.paneGid && !S.paneGid.startsWith('h:') ? S.paneGid
    : e.target.closest?.('.dl')?.dataset.gid || S.lastRowGid;
  const dl = gid && (S.state?.downloads || []).find((d) => d.gid === gid);
  if (!dl) return;
  e.preventDefault();
  askRemove(dl);
}

function toggleMore(gid) {
  const row = S.rows.get(gid);
  if (!row) return;
  const more = row._refs.more;
  // One menu open at a time; opening a second closes the first.
  for (const [other, r] of S.rows) if (other !== gid) r._refs.more.hidden = true;
  if (more.hidden) {
    const dl = (S.state?.downloads || []).find((d) => d.gid === gid);
    if (!dl) return;
    more.replaceChildren(...moreFor(dl));
  }
  more.hidden = !more.hidden;
  S.moreAway?.();
  if (more.hidden) return;
  // Like a menu: Escape or a press outside the row folds it again.
  const away = (e) => { if (!row.contains(e.target)) fold(); };
  const key = (e) => { if (e.key === 'Escape') fold(); };
  function fold() {
    more.hidden = true;
    S.moreAway?.();
  }
  S.moreAway = () => {
    document.removeEventListener('pointerdown', away, true);
    document.removeEventListener('keydown', key, true);
    S.moreAway = null;
  };
  document.addEventListener('pointerdown', away, true);
  document.addEventListener('keydown', key, true);
}

const capitalise = (text) => {
  const s = String(text ?? '');
  return s ? s.charAt(0).toUpperCase() + s.slice(1) : s;
};

const escapeHtml = (text) => String(text ?? '').replace(/[&<>"']/g,
  (ch) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[ch]));

/* ------------------------------------------------------------- detail */
function toggleDetail(gid) {
  if (WIDE.matches) {
    // A wide window shows the details beside the list instead of under the row.
    S.paneGid = S.paneGid === gid ? '' : gid;
    S.detailDrafts.delete(gid);
    $('#pane-body').innerHTML = S.paneGid ? '<p class="hint">Loading…</p>' : '';
    renderPane();
    for (const [g, r] of S.rows) r.classList.toggle('is-current', g === S.paneGid);
    if (S.paneGid) refreshPane();
    return;
  }
  const row = S.rows.get(gid);
  if (!row) return;
  const open = S.expanded.has(gid);
  if (open) {
    S.expanded.delete(gid);
    S.detailDrafts.delete(gid);
    row._refs.detail.hidden = true;
    row._refs.tile.classList.remove('open');
  } else {
    S.expanded.add(gid);
    row._refs.detail.hidden = false;
    row._refs.tile.classList.add('open');
    row._refs.detail.innerHTML = '<p class="hint">Loading…</p>';
    refreshDetail(gid);
  }
}

//: The side pane's head: the selected download's tile, name, state and its
//: actions with words. Repainted on every frame; the body refreshes on a timer.
function renderPane() {
  // A finished download aria2 forgot ("h:" + its key): its record instead.
  if (S.paneGid.startsWith('h:')) {
    const entry = pastEntries().find((e) => `h:${e.key}` === S.paneGid);
    if (entry) { renderPastPane(entry); return; }
    S.paneGid = '';
  }
  $('#pane-body')._past = '';
  const dl = S.paneGid && (S.state?.downloads || []).find((d) => d.gid === S.paneGid);
  if (S.paneGid && !dl) S.paneGid = '';
  $('#pane-empty').hidden = !!dl;
  $('#pane-head').hidden = !dl;
  $('#pane-body').hidden = !dl;
  if (!dl) return;
  const kind = dl.isMetadata ? fileKind('x.torrent') : fileKind(dl.name);
  $('#pane-tile').className = `dl-tile is-${dl.status}`;
  $('path', $('#pane-tile')).setAttribute('d', kind.path);
  $('#pane-name').textContent = dl.isMetadata ? `Magnet · ${dl.name}` : dl.name;
  $('#pane-name').title = dl.path || dl.name;
  $('#pane-status').innerHTML = `${statusLabel(dl.status)}${dl.status === 'complete' ? '' : ` · ${Math.floor(dl.progress || 0)}%`}`;
  const key = `${dl.gid}|${dl.status}|${dl.fileExists}`;
  if ($('#pane-actions')._key !== key) {
    $('#pane-actions')._key = key;
    const primary = primaryFor(dl);
    const live = ['active', 'waiting', 'paused'].includes(dl.status);
    const buttons = [];
    if (primary) buttons.push(mkAction(primary[0], primary[1], primary[2], 'btn btn-sm btn-tonal'));
    if ((dl.dir || dl.path) && dl.fileExists !== false) {
      buttons.push(mkAction('folder', 'Folder', () => post(`/api/download/${dl.gid}/open`, { folder: true }), 'btn btn-sm btn-outline'));
    }
    buttons.push(mkBtn(live ? 'close' : 'trash', live ? 'Cancel and remove' : 'Remove…', () => {
      askRemove(S.state?.downloads?.find((d) => d.gid === dl.gid) || dl);
    }, 'btn btn-icon btn-sm btn-danger'));
    $('#pane-actions').replaceChildren(...buttons);
  }
}

// A finished entry in the pane: its name and how it ended on top, then the
// same record its row opens in a narrow window (fillHistoryDetail).
function renderPastPane(entry) {
  $('#pane-empty').hidden = true;
  $('#pane-head').hidden = false;
  $('#pane-body').hidden = false;
  const kind = fileKind(entry.name || entry.key);
  const failed = entry.status === 'error';
  $('#pane-tile').className = `dl-tile is-${failed ? 'error' : entry.file_exists === false ? 'missing' : 'complete'}`;
  $('path', $('#pane-tile')).setAttribute('d', kind.path);
  $('#pane-name').textContent = entry.name || entry.key;
  $('#pane-name').title = entry.path || entry.name || '';
  const how = failed ? 'Failed' : entry.status === 'removed' ? 'Stopped' : 'Finished';
  $('#pane-status').textContent = [how, fmtBytes(entry.total || entry.completed || 0),
    entry.finished_at ? new Date(entry.finished_at * 1000).toLocaleString() : '',
    entry.file_exists === false ? 'no longer on disk' : ''].filter(Boolean).join(' · ');
  $('#pane-actions')._key = '';
  $('#pane-actions').replaceChildren();
  const body = $('#pane-body');
  if (body._past !== entry.key) {
    body._past = entry.key;
    body.innerHTML = '<div class="hdetail"><p class="hint">Loading…</p></div>';
    fillHistoryDetail(body.firstElementChild, entry);
  }
}

async function refreshPane() {
  const gid = S.paneGid;
  if (!gid || gid.startsWith('h:')) return;
  let data;
  try {
    data = await api(`/api/download/${gid}`);
  } catch (err) {
    $('#pane-body').innerHTML = `<p class="hint err">${escapeHtml(err.message)}</p>`;
    return;
  }
  if (S.paneGid === gid) renderDetail($('#pane-body'), gid, data);
}

async function refreshDetail(gid) {
  const row = S.rows.get(gid);
  if (!row || !S.expanded.has(gid)) return;
  let data;
  try {
    data = await api(`/api/download/${gid}`);
  } catch (err) {
    row._refs.detail.innerHTML = `<p class="hint err">${escapeHtml(err.message)}</p>`;
    return;
  }
  renderDetail(row._refs.detail, gid, data);
}

/* A download's details, in the order people look for things: what is wrong
   (if anything), its files, its options, and only then the technical record.
   Built once per expansion and refreshed in place every two seconds, so what
   is being edited — a priority menu, a limit being typed — survives. Every
   change saves as it is made; there is no Apply. */
function renderDetail(host, gid, data) {
  if (!S.detailDrafts.has(gid)) S.detailDrafts.set(gid, {});
  const draft = S.detailDrafts.get(gid);
  const st = data.status || {};
  const files = data.files || [];
  const qb = data.engine === 'qbittorrent';
  const isTorrent = Boolean(st.bittorrent);

  if (!host.querySelector('[data-role="d-files"]')) {
    host.innerHTML = `
      <p class="dbanner err" data-role="d-error" hidden></p>
      <section class="dsec" data-role="d-files" hidden>
        <div class="dsec-head">
          <h3>Files</h3>
          <span class="hint" data-role="d-saved"></span>
        </div>
        <div data-role="d-tree"></div>
      </section>
      <section class="dsec">
        <div class="dsec-head"><h3>Options</h3><span class="hint" data-role="d-opts-saved"></span></div>
        <div data-role="d-opts"></div>
      </section>
      <details class="dsec dmore" data-role="d-more">
        <summary>Details</summary>
        <div data-role="d-info"></div>
      </details>
      <section class="dsec dactions" data-role="d-actions" hidden></section>`;
    draft.tree = null;
    draft.options = null;
    const more = host.querySelector('[data-role="d-more"]');
    more.open = Boolean(draft.moreOpen);
    more.addEventListener('toggle', () => { draft.moreOpen = more.open; });
  }
  const $d = (role) => host.querySelector(`[data-role="${role}"]`);

  // ---- what is wrong, where it cannot be missed
  const error = st.errorMessage ? `${st.errorMessage}${st.errorCode && st.errorCode !== 'qbittorrent' ? ` (${st.errorCode})` : ''}` : '';
  $d('d-error').hidden = !error;
  $d('d-error').textContent = error;

  // ---- files: a tree, like qBittorrent's; saved as it changes
  const many = files.length > 1;
  $d('d-files').hidden = !many;
  if (many) {
    const levels = Object.fromEntries(files.map((f) => [String(f.index), f.priority ?? (f.selected === 'true' ? 1 : 0)]));
    if (!draft.tree) {
      draft.tree = mountFileTree($d('d-tree'), {
        files, base: st.dir || '', levels, progress: true,
        onOpen: (path, folder) => act(`/api/download/${gid}/open`, { method: 'POST', body: { file: path, folder: !!folder } }).catch(() => {}),
        menu: popMenu,
        onChange: (next) => saveLevels(gid, draft, next, $d('d-saved')),
      });
    } else {
      draft.tree.update(files, levels);
    }
  }

  // ---- options, built once
  if (!draft.options) {
    draft.options = buildDownloadOptions(gid, data.options || {}, isTorrent, qb, $d('d-opts-saved'));
    $d('d-opts').replaceChildren(draft.options);
  }

  // ---- the technical record, folded away
  if ($d('d-more').open) $d('d-info').innerHTML = detailInfo(gid, data);

  // ---- what the automatic actions did to it; the full record is the log
  const lines = actionLines(data.triggers);
  const times = (data.triggers || []).length;
  $d('d-actions').hidden = !lines.length;
  $d('d-actions').innerHTML = lines.length ? `<div class="dsec-head">${icon('wand')}<h3>Actions on this download</h3>
      <span class="spacer"></span><span class="hint">${lines.length === 1 ? '1 action' : `${lines.length} actions`} · ${
        times === 1 ? 'once' : `${times} times`}</span></div>
    <div class="dactions-grid">${lines.map((l) => `<span>${escapeHtml(l.rule)}</span><span class="what">${
      escapeHtml(l.what)}</span><span class="when">${escapeHtml(l.when)}</span>`).join('')}</div>` : '';
}

// Priorities save half a second after the last change, so a burst of clicks
// is one request.
// aria2 needs a file chosen; qBittorrent takes a torrent with every file
// skipped.
function saveLevels(gid, draft, levels, status) {
  clearTimeout(draft.saveTimer);
  if (!gid.startsWith('qb-') && !Object.values(levels).some((v) => Number(v) > 0)) {
    status.textContent = 'Pick at least one file';
    return;
  }
  status.textContent = 'Saving…';
  draft.saveTimer = setTimeout(async () => {
    try {
      await api(`/api/download/${gid}/files`, { method: 'POST', body: { levels } });
      status.textContent = 'Saved';
    } catch (err) {
      status.textContent = '';
      toast(err.message, 'error');
    }
  }, 500);
}

function detailInfo(gid, data) {
  const st = data.status || {};
  const files = data.files || [];
  const live = (S.state?.downloads || []).find((d) => d.gid === gid);
  const active = (data.servers || []).flatMap((s) => (s.servers || []).map((x) => ({ index: s.index, ...x })));
  const pieces = data.pieceMap || [];
  const kv = [
    ['Folder', st.dir],
    ['File', files.length === 1 ? files[0].path : ''],
    ['Size', `${fmtBytes(st.completedLength)} of ${fmtBytes(st.totalLength)}`],
    ['Connections', String(st.connections || 0)],
    ['Added', live?.addedAt ? fmtDate(live.addedAt) : ''],
    ['Finished', live?.finishedAt ? fmtDate(live.finishedAt) : ''],
    ['Info hash', st.infoHash],
    ['ID', gid],
  ].filter(([, v]) => v);
  return `
    <div class="kv">${kv.map(([k, v]) => `<label>${k}</label><code>${escapeHtml(v)}</code>`).join('')}</div>
    ${pieces.length ? `<h4>Pieces · ${st.numPieces || 0} × ${fmtBytes(st.pieceLength || 0)}</h4>
      <div class="piecemap">${pieces.map((p) => `<i class="${p >= 100 ? 'done' : p > 0 ? 'part' : ''}"></i>`).join('')}</div>` : ''}
    ${active.length ? `<h4>Connections · ${active.length}</h4><div class="filelist">${active.map((x) => `
      <div class="filerow"><span class="fname" title="${escapeHtml(x.currentUri || x.uri)}">${escapeHtml((x.currentUri || x.uri || '').slice(0, 90))}</span>
      <span class="fsize">${fmtSpeed(x.downloadSpeed)}</span></div>`).join('')}</div>` : ''}
    ${(data.uris || []).length ? `<h4>${data.engine === 'qbittorrent' ? 'Trackers' : 'Links'}</h4><div class="filelist">${
      data.uris.map((u) => `<div class="filerow"><span class="fname" title="${escapeHtml(u.uri)}">${escapeHtml(u.uri)}</span><span class="fsize">${escapeHtml(u.status)}</span></div>`).join('')}</div>` : ''}
    ${(data.peers || []).length ? `<h4>Peers · ${data.peers.length}</h4><div class="filelist">${
      data.peers.slice(0, 25).map((x) => `<div class="filerow"><span class="fname">${escapeHtml(x.ip)}:${x.port}${x.client ? ` · ${escapeHtml(x.client)}` : ''}</span><span class="fsize">↓ ${fmtSpeed(x.downloadSpeed)} ↑ ${fmtSpeed(x.uploadSpeed)}</span></div>`).join('')}</div>` : ''}`;
}

/* Options in plain words, each saved the moment it changes. The everyday
   ones show; what only matters to someone tuning goes under Advanced. */
function buildDownloadOptions(gid, opts, isTorrent, qb, status) {
  const block = document.createElement('div');
  block.className = 'dopts';
  const save = async (options) => {
    status.textContent = 'Saving…';
    try {
      await api(`/api/download/${gid}/options`, { method: 'POST', body: { options } });
      status.textContent = 'Saved';
    } catch (err) {
      status.textContent = '';
      toast(err.message, 'error');
    }
  };
  const row = (parent, label, hint, control) => {
    const line = document.createElement('div');
    line.className = 'optrow';
    const text = document.createElement('div');
    text.className = 'optlabel';
    text.innerHTML = `<span></span>${hint ? '<small class="hint"></small>' : ''}`;
    text.firstElementChild.textContent = label;
    if (hint) text.lastElementChild.textContent = hint;
    line.append(text, control);
    parent.append(line);
    return line;
  };
  const limit = (parent, key, label) => {
    const field = unitInput('speed', opts[key] ?? null);
    let last = opts[key] || '0';
    field.el.addEventListener('change', () => {
      const value = field.read() || '0';
      if (sameOptionValue(value, last)) return;
      last = value;
      save({ [key]: value });
    });
    return row(parent, label, '', field.el);
  };
  const toggle = (parent, key, label, hint, onChange) => {
    const { box, input } = boolSwitch(opts[key] === 'true', false);
    input.addEventListener('change', () => {
      save({ [key]: String(input.checked) });
      if (onChange) onChange(input.checked);
    });
    return row(parent, label, hint, box);
  };

  limit(block, 'max-download-limit', 'Download speed limit');
  // Its route, whatever its site says: shown while the VPN is on, or while
  // this one still uses it. aria2 reconnects the new way and keeps what it has.
  const vpn = S.state?.vpn || {};
  const carried = String(opts['all-proxy'] || '').replace(/\/$/, '') === vpn.proxy;
  // A stopped download keeps its route: aria2 will not change it any more.
  const live = ['active', 'waiting', 'paused'].includes((S.state?.downloads || []).find((d) => d.gid === gid)?.status);
  if (!isTorrent && live && (vpn.enabled || carried)) {
    const { box, input } = boolSwitch(carried, false);
    input.addEventListener('change', async () => {
      status.textContent = 'Saving…';
      try {
        await api(`/api/download/${gid}/vpn`, { method: 'POST', body: { on: input.checked } });
        status.textContent = input.checked ? 'Now using the VPN' : 'Now connecting directly';
      } catch (err) {
        input.checked = !input.checked;
        status.textContent = '';
        toast(err.message, 'error');
      }
    });
    row(block, 'Use the VPN', vpn.connected ? `Via ${vpnServerName(vpn.server)}. Overrides the site list.` : 'Overrides the site list. The tunnel isn’t responding.', box);
  }
  if (isTorrent) {
    const upload = limit(block, 'max-upload-limit', 'Upload speed limit');
    if (S.state?.torrent?.downloadOnly) {
      const note = document.createElement('p');
      note.className = 'hint';
      note.textContent = 'Sharing stops when a download finishes, for every torrent (Settings).';
      block.append(note);
      upload.hidden = true;
    } else {
      const on = opts['download-only'] === 'true';
      upload.hidden = on;
      toggle(block, 'download-only', 'Stop sharing when done',
        'Uploads as little as possible and stops the moment the download finishes.',
        (checked) => { upload.hidden = checked; });
    }
  }

  const advanced = document.createElement('details');
  advanced.className = 'dadvanced';
  advanced.innerHTML = '<summary>Advanced</summary>';
  if (qb) {
    toggle(advanced, 'sequential-download', 'Download in order',
      'Fetches each file from start to end, so its first parts can be used before it finishes. Usually slower.');
    toggle(advanced, 'first-last-piece-first', 'First and last pieces first',
      "Gets each file's start and end early, so it can be opened or previewed sooner.");
  } else {
    for (const [key, label, hint] of [
      ['max-connection-per-server', 'Connections per server', 'Up to 16. More can be faster; some servers allow only a few.'],
      ['split', 'Parts', 'How many pieces are fetched at the same time.'],
    ]) {
      const input = document.createElement('input');
      input.type = 'number';
      input.min = '1';
      input.value = opts[key] || '';
      let last = input.value;
      input.addEventListener('change', () => {
        const value = input.value.trim();
        if (!value || value === last) return;
        last = value;
        save({ [key]: value });
      });
      row(advanced, label, hint, input);
    }
  }
  if (advanced.children.length > 1) block.append(advanced);
  return block;
}

setInterval(() => {
  for (const gid of S.expanded) refreshDetail(gid);
  if (S.paneGid) refreshPane();
}, 2000);

/* ------------------------------------------------------------ add dialog */
function setAddMode(mode) {
  S.addMode = mode;
  localStorage.setItem('aria.addMode', mode);
  $('#add-form').classList.toggle('mode-advanced', mode === 'advanced');
  for (const btn of $$('#add-mode [data-mode]')) btn.setAttribute('aria-pressed', String(btn.dataset.mode === mode));
}

function openAdd() {
  $('#add-download-only').checked = Boolean(S.state?.torrent?.downloadOnly);
  $('#add-piece-order').value = '';
  S.addTarget = '';
  renderAddTarget();
  // Starts where downloads go: the manager's "Send downloads to".
  api('/api/remote/settings').then((set) => {
    const phones = pairedPhones();
    const to = set.send_to === 'phone' && phones.length === 1 ? phones[0].id : set.send_to || '';
    if (phones.some((d) => d.id === to)) { S.addTarget = to; renderAddTarget(); }
  }).catch(() => {});
  S.addChoice = '';
  S.addPickTouched = false;
  S.addOverrides = {};
  S.addVpn = 'auto';
  $('#add-dialog').showModal();
  $('#add-uris').focus();
  api('/api/folders').then((info) => { S.addFolders = info; renderAddFolders(); }).catch(() => {});
  renderAddFolders();
}

/* ---- here or on the phone ---- */
function pairedPhones() {
  return (S.state?.remote?.devices || []).filter((d) => d.paired);
}

function renderAddTarget() {
  const phones = pairedPhones();
  $('#add-target-field').hidden = !phones.length;
  if (!phones.length) { S.addTarget = ''; return; }
  const choices = [['', 'This computer'], ...phones.map((d) => [d.id, d.name])];
  $('#add-target').replaceChildren(...choices.map(([id, label]) => {
    const chip = document.createElement('button');
    chip.type = 'button';
    chip.className = `chip${S.addTarget === id ? ' active' : ''}`;
    chip.setAttribute('aria-pressed', String(S.addTarget === id));
    chip.innerHTML = `${icon(id ? 'phone' : 'home')}<span>${escapeHtml(label)}</span>`;
    chip.addEventListener('click', () => { S.addTarget = id; renderAddTarget(); });
    return chip;
  }));
  const phone = phones.find((d) => d.id === S.addTarget);
  $('#add-target-hint').textContent = !phone ? ''
    : `${phone.name} is ${LINK_WORDS[phone.link] || phone.link}. Links and magnets; torrent files stay here.`;
  // Folders, the VPN and aria2's own options are this computer's.
  for (const sel of ['.add-saveto:not(#add-target-field)', '#add-where', '.grid2']) {
    document.querySelectorAll(`#add-dialog ${sel}`).forEach((el) => { el.classList.toggle('phone-hidden', Boolean(phone)); });
  }
}

/* ---- where added links go (board 5) ---- */
const ADD_ICONS = { archive: 'zip', music: 'music', video: 'movie', image: 'image', unknown: 'unknown' };
const ADD_KINDS = { video: 'Video', music: 'Audio', archive: 'Archive', image: 'Image', other: 'File' };
const addLinks = () => $('#add-uris').value.split('\n').map((l) => l.trim()).filter(Boolean);
const isTorrentUri = (u) => /^magnet:/i.test(u) || /\.torrent([?#]|$)/i.test(u);
// What aria2 can fetch; anything else is refused before a line is added.
const isAddLink = (u) => /^(?:(?:https?|ftps?|sftp):\/\/[^\s/?#]+|magnet:\?\S)/i.test(u);
const addBadLines = () => addLinks().filter((u) => !isAddLink(u));

function addNameOf(url) {
  const last = String(url).split(/[?#]/)[0].replace(/\/+$/, '').split('/').pop() || '';
  try { return decodeURIComponent(last); } catch { return last; }
}

// archive | music | video | image | other, or unknown for a name that says
// nothing (download?id=…), which the server decides on start.
function addCategoryOf(name) {
  const ext = (/\.([a-z0-9]+)$/i.exec(String(name || '')) || [])[1];
  if (!ext) return 'unknown';
  for (const [category, list] of Object.entries(S.addFolders?.extensions || {})) {
    if (list.includes(ext.toLowerCase())) return category;
  }
  return 'other';
}

function addFolderFor(category) {
  const preset = (S.addFolders?.presets || []).find((p) => p.category === category);
  return preset ? preset.path : (S.addFolders?.base || '');
}

const addLabel = (path) => (!path || path === S.addFolders?.base
  ? String(S.addFolders?.base || 'Download folder').replace(/^\/home\/[^/]+/, '~')
  : `${String(path).replace(/\/+$/, '').split('/').pop()}/`);

// The plain links (torrents are sorted by their largest file on their own).
const addPlain = () => addLinks().filter((u) => !isTorrentUri(u));
const addMixed = () => new Set(addPlain().map((u) => addCategoryOf(addNameOf(u)))).size >= 2;

// Two or more types go Auto · by type, unless sorting is off in Settings (then
// it is offered, not picked); one type goes to its folder.
function addChoice() {
  if (S.addChoice) return S.addChoice;
  const kinds = [...new Set(addPlain().map((u) => addCategoryOf(addNameOf(u))))];
  if (kinds.length >= 2) return S.addFolders?.sorting ? 'auto' : (S.addFolders?.base || '');
  return addFolderFor(kinds[0] || 'other');
}

function addDestOf(url) {
  if (S.addOverrides[url]) return S.addOverrides[url];
  const choice = addChoice();
  return choice === 'auto' ? addFolderFor(addCategoryOf(addNameOf(url))) : choice;
}

async function pickAddFolder(start) {
  try {
    const out = await api('/api/pick-folder', { method: 'POST', body: { start: start || S.addFolders?.base || '' } });
    return out.path || '';
  } catch (err) {
    toast(err.message, 'error');
    return '';
  }
}

function renderAddFolders() {
  const info = S.addFolders || {};
  const links = addLinks();
  const choice = addChoice();
  const presets = (info.presets || []).filter((p) => p.path !== info.base);
  const custom = choice && choice !== 'auto' && choice !== info.base && !presets.some((p) => p.path === choice);
  const chips = [];
  if (addMixed()) chips.push(['auto', 'auto', 'Auto · by type']);
  chips.push([info.base || '', 'home', addLabel(info.base)]);
  for (const p of presets) chips.push([p.path, ADD_ICONS[p.category] || 'folder', p.label]);
  chips.push(['__pick', 'newfolder', custom ? addLabel(choice) : 'Other folder…']);
  const host = $('#add-folders');
  host.innerHTML = chips.map(([value, ico, label]) => {
    const on = value === '__pick' ? custom : value === choice;
    return `<button type="button" class="chip add-chip${on ? ' on' : ''}" data-folder="${escapeHtml(value)}" aria-pressed="${on}">${icon(ico)}<span>${escapeHtml(label)}</span></button>`;
  }).join('');
  for (const btn of host.querySelectorAll('[data-folder]')) {
    btn.addEventListener('click', async () => {
      let value = btn.dataset.folder;
      if (value === '__pick') value = await pickAddFolder(custom ? choice : '');
      if (!value && btn.dataset.folder === '__pick') return;
      S.addChoice = value;
      S.addOverrides = {};
      renderAddFolders();
    });
  }
  const plain = addPlain();
  $('#add-folder-hint').textContent = choice === 'auto'
    ? `Each link goes to its type’s folder inside ${addLabel(info.base)}`
    : plain.length > 1 ? `All ${plain.length} go to ${String(choice || info.base || '').replace(/^\/home\/[^/]+/, '~')}${addMixed() ? '; Auto puts them back by type' : ''}` : '';
  // A name belongs to one file: with more links it waits.
  $('#add-out').disabled = links.length > 1;
  $('#add-submit').textContent = links.length > 1 ? `Add ${links.length} downloads` : 'Add';
  $('#add-out').placeholder = links.length > 1 ? 'Save as — only with one link' : 'Name from the server';
  renderAddWhere();
  renderAddVpn();
}

// Whether this link would go through the VPN with the dialog's choice.
function addThroughVpn(url) {
  const vpn = S.state?.vpn || {};
  if (!vpn.enabled || isTorrentUri(url)) return false;
  const choice = S.addVpn || 'auto';
  return choice === 'on' || (choice === 'auto' && vpnOnList(url, vpn.sites || []));
}

// The VPN for these links: By site (each by its own), all through it, or all
// direct. Shown while it is on in Settings and there are links it could carry.
function renderAddVpn() {
  const vpn = S.state?.vpn || {};
  const links = addPlain();
  const field = $('#add-vpn-field');
  field.hidden = !vpn.enabled || !links.length;
  if (field.hidden) return;
  const choice = S.addVpn || 'auto';
  const host = $('#add-vpn');
  host.innerHTML = [['auto', 'auto', 'By site'], ['on', 'shield', 'VPN'], ['off', 'link', 'Direct']]
    .map(([value, ico, label]) => `<button type="button" class="chip add-chip${value === choice ? ' on' : ''}" data-vpn="${value}" aria-pressed="${value === choice}">${icon(ico)}<span>${label}</span></button>`)
    .join('');
  for (const btn of host.querySelectorAll('[data-vpn]')) {
    btn.addEventListener('click', () => { S.addVpn = btn.dataset.vpn; renderAddVpn(); renderAddWhere(); });
  }
  const caught = vpnCountOnList(links, vpn.sites || []);
  const one = links.length === 1;
  const torrents = addLinks().length > links.length ? ' Torrents always connect directly.' : '';
  let hint;
  if (choice === 'on') hint = one ? 'Uses the VPN, regardless of the site list.' : `All ${links.length} use the VPN, regardless of the site list.`;
  else if (choice === 'off') hint = one ? 'Connects directly, regardless of the site list.' : `All ${links.length} connect directly, regardless of the site list.`;
  else if (one) hint = caught ? `${vpnHostOf(links[0])} is on the VPN site list, so it will use the VPN.` : `${vpnHostOf(links[0])} isn’t on the VPN site list, so it will connect directly.`;
  else hint = `${caught} of ${links.length} will use the VPN, based on the site list.`;
  $('#add-vpn-hint').textContent = hint + torrents;
}

function renderAddWhere() {
  const plain = addPlain();
  const box = $('#add-where');
  box.hidden = plain.length < 2;
  if (box.hidden) return;
  const tally = new Map();
  for (const url of plain) {
    const label = addLabel(addDestOf(url));
    tally.set(label, (tally.get(label) || 0) + 1);
  }
  $('#add-where-count').textContent = [...tally].map(([label, n]) => `${n} → ${label}`).join(' · ');
  const list = $('#add-where-list');
  list.innerHTML = plain.map((url) => {
    const probe = S.addProbe?.[url] || {};
    const bad = !isAddLink(url);
    const name = bad ? url : probe.name || addNameOf(url);
    const category = addCategoryOf(probe.name && addCategoryOf(addNameOf(url)) === 'unknown' ? probe.name : addNameOf(url));
    const unknown = category === 'unknown';
    const problem = bad ? 'Not a link: http, ftp or magnet only'
      : probe.error ? `Can’t be fetched now: ${probe.error}` : '';
    const kind = problem || (unknown ? 'Unknown · decided on start' : `${ADD_KINDS[category] || 'File'}${probe.size ? ` · ${fmtBytes(probe.size)}` : ''}`)
      + (addThroughVpn(url) ? ' · VPN' : '');
    const dest = addDestOf(url);
    const own = Boolean(S.addOverrides[url]);
    return `<div class="add-where-row">${icon(ADD_ICONS[category] || 'download')}
      <span class="text"><span class="name">${escapeHtml(name)}</span><span class="hint${problem ? ' err' : ''}">${escapeHtml(kind)}</span></span>
      <button type="button" class="add-dest${own ? ' own' : ''}" data-url="${escapeHtml(url)}" aria-label="Folder for ${escapeHtml(name)}: ${escapeHtml(addLabel(dest))}">${
        icon(dest === S.addFolders?.base ? 'home'
          : ADD_ICONS[((S.addFolders?.presets || []).find((p) => p.path === dest) || {}).category] || 'folder')}<span>${
        escapeHtml(addLabel(dest))}</span>${icon('drop')}</button></div>`;
  }).join('');
  for (const btn of list.querySelectorAll('.add-dest')) {
    btn.addEventListener('click', () => {
      const url = btn.dataset.url;
      const info = S.addFolders || {};
      const folders = [info.base || '', ...(info.presets || []).filter((p) => p.path !== info.base).map((p) => p.path)];
      const r = btn.getBoundingClientRect();
      const setOwn = (path) => { S.addOverrides = { ...S.addOverrides, [url]: path }; renderAddWhere(); };
      popMenu(r.left, r.bottom + 4, [
        ...folders.map((f) => [f === info.base ? 'home' : 'folder', addLabel(f), () => setOwn(f)]),
        null,
        ['newfolder', 'Other folder…', async () => { const p = await pickAddFolder(addDestOf(url)); if (p) setOwn(p); }],
      ]);
    });
  }
}

// Sizes and real names for the list, asked once per link while typing.
let addProbeTimer = 0;
function probeAddLinks() {
  clearTimeout(addProbeTimer);
  addProbeTimer = setTimeout(() => {
    S.addProbe ??= {};
    for (const url of addPlain().filter(isAddLink).slice(0, 40)) {
      if (S.addProbe[url]) continue;
      S.addProbe[url] = {};
      api('/api/intake/probe', { method: 'POST', body: { url } })
        .then((info) => { S.addProbe[url] = info || {}; renderAddWhere(); })
        .catch(() => {});
    }
  }, 500);
}

function collectAddOptions() {
  const options = {};
  const put = (key, value) => { if (value != null && String(value).trim()) options[key] = String(value).trim(); };
  if (!$('#add-out').disabled) put('out', $('#add-out').value);
  put('max-connection-per-server', $('#add-conn').value);
  put('split', $('#add-split').value);
  put('min-split-size', S.addUnits.minSplit.read());
  put('max-download-limit', S.addUnits.limit.read());
  // Only sent when it differs from the global setting, which applies anyway.
  if ($('#add-download-only').checked !== Boolean(S.state?.torrent?.downloadOnly)) {
    options['download-only'] = String($('#add-download-only').checked);
  }
  put('torrent-piece-order', $('#add-piece-order').value);
  put('referer', $('#add-referer').value);
  put('user-agent', $('#add-ua').value);
  put('all-proxy', $('#add-proxy').value);
  // The manager takes "vpn" out; By site is what it does anyway.
  if (S.addVpn && S.addVpn !== 'auto') options.vpn = S.addVpn;
  put('checksum', $('#add-checksum').value);

  const headers = $('#add-headers').value.split('\n').map((l) => l.trim()).filter(Boolean);
  const cookie = $('#add-cookie').value.trim();
  if (cookie) headers.push(`Cookie: ${cookie}`);
  if (headers.length) options.header = headers;
  return options;
}

async function submitAdd() {
  const file = $('#add-file').files[0];
  const uris = $('#add-uris').value.split('\n').map((l) => l.trim()).filter(Boolean);
  if (!file && !uris.length) { toast('Paste a link or pick a torrent file', 'error'); return; }
  const bad = uris.filter((u) => !isAddLink(u));
  if (bad.length) {
    toast(`Not a link: “${bad[0].slice(0, 60)}”${bad.length > 1 ? ` and ${bad.length - 1} more` : ''}. Fix or remove ${bad.length > 1 ? 'them' : 'it'} to add.`, 'error');
    $('#add-uris').focus();
    return;
  }

  const options = collectAddOptions();
  const positionRaw = $('#add-position').value.trim();
  const position = positionRaw === '' ? null : Number(positionRaw);
  // Choosing files: a .torrent is added paused; a magnet (or a .torrent
  // link) fetches its file list first and its real download waits paused.
  const pickFiles = $('#add-pick-files').checked;
  if (pickFiles) options['pause-metadata'] = 'true';
  const paused = $('#add-paused').checked || (pickFiles && Boolean(file));

  let added = null;
  try {
    if (S.addTarget) {
      if (file) throw new Error('Torrent and metalink files stay on this computer');
      added = await api('/api/downloads', {
        method: 'POST',
        body: { uris, paused, target: S.addTarget, options: { referer: $('#add-referer').value.trim(),
          'user-agent': $('#add-ua').value.trim(),
          header: $('#add-cookie').value.trim() ? [`Cookie: ${$('#add-cookie').value.trim()}`] : [] } },
      });
      toast('Sent to the phone', 'ok');
      $('#add-dialog').close();
      $('#add-uris').value = '';
      return;
    }
    if (file) {
      const data = await new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(String(reader.result).split(',')[1]);
        reader.onerror = () => reject(new Error('could not read the file'));
        reader.readAsDataURL(file);
      });
      const kind = /\.meta(4|link)$/i.test(file.name) ? 'metalink' : 'torrent';
      added = await api('/api/downloads/file', {
        method: 'POST',
        body: { data, kind, filename: file.name, uris, options, position, paused },
      });
    } else if ($('#add-mirrors').checked) {
      const choice = addChoice();
      if (choice === 'auto') options['auto-route'] = 'true';
      else if (choice) options.dir = choice;
      added = await api('/api/downloads', {
        method: 'POST',
        body: { uris, options, position, paused, mirrors: true, target: 'local' },
      });
    } else {
      // One request per destination: a link's own folder, its type's under
      // Auto (the manager places it, asking the server for the name of one
      // whose link says nothing), or the folder picked for all.
      const groups = new Map();
      for (const url of uris) {
        const own = S.addOverrides[url];
        const choice = addChoice();
        const key = own ? `dir:${own}` : choice === 'auto' && !isTorrentUri(url) ? 'auto' : choice === 'auto' ? 'torrent' : `dir:${choice}`;
        if (!groups.has(key)) groups.set(key, []);
        groups.get(key).push(url);
      }
      const gids = [];
      const done = [];
      for (const [key, list] of groups) {
        const own = { ...options };
        if (key === 'auto' || key === 'torrent') own['auto-route'] = 'true';
        else if (key.slice(4)) own.dir = key.slice(4);
        // "This computer", said outright: the default may be the phone.
        try {
          const out = await api('/api/downloads', { method: 'POST', body: { uris: list, options: own, position, paused, target: 'local' } });
          gids.push(...(out?.gids || []));
          done.push(...list);
        } catch (err) {
          if (!done.length) throw err;
          // Some went in: take those off the box, so adding again does not
          // add them twice, and say what is left.
          const left = uris.filter((u) => !done.includes(u));
          $('#add-uris').value = left.join('\n');
          renderAddFolders();
          throw new Error(`Added ${done.length}; the ${left.length} left in the box were not: ${err.message}`);
        }
      }
      added = { gids };
    }
    if (pickFiles) {
      // Open the new row's files as soon as it (or, for a magnet, the
      // download its metadata turns into) shows up.
      for (const gid of added?.gids || []) S.openWhenListed.add(gid);
      toast(file ? 'Added paused. Choose its files, then press Start download.'
        : 'Fetching the file list. The torrent will wait paused for your choice.', 'ok');
    } else {
      toast('Added', 'ok');
    }
    $('#add-dialog').close();
    $('#add-uris').value = '';
    $('#add-file').value = '';
  } catch (err) {
    toast(err.message, 'error');
  }
}

/* ----------------------------------------------------------------- phone */
const AGO = (t) => {
  if (!t) return 'never';
  const s = Math.max(0, Date.now() / 1000 - t);
  return s < 90 ? 'just now' : s < 5400 ? `${Math.round(s / 60)} min ago` : s < 129600 ? `${Math.round(s / 3600)} h ago` : new Date(t * 1000).toLocaleDateString();
};

//: The pairing link is for the first phone; with one paired it folds behind
//: "Pair another phone".
function foldPairing() {
  const paired = pairedPhones().length > 0;
  const open = !paired || S.pairOpen;
  $('#phone-pairing').hidden = !open;
  $('#phone-pair-more').hidden = open;
}

function renderPhones() {
  const host = $('#phone-devices');
  if (!host) return;
  const remote = S.state?.remote || {};
  foldPairing();
  if (remote.error || remote.enabled === false) {
    host.innerHTML = `<p class="hint">${escapeHtml(remote.error || 'Remote downloads are off (remote.enabled in the config).')}</p>`;
    return;
  }
  const devices = remote.devices || [];
  const key = JSON.stringify(devices.map((d) => [d.id, d.name, d.link, d.paired, d.jobs, Math.round((d.lastSeen || 0) / 60), d.error]));
  if (host._key === key) return;
  host._key = key;
  if (!devices.length) {
    host.innerHTML = '<p class="hint">No phone paired yet.</p>';
    return;
  }
  host.replaceChildren(...devices.map((d) => {
    const row = document.createElement('div');
    row.className = `phone-device link-${d.link}`;
    const state = !d.paired ? 'Waiting for the phone to confirm…'
      : `${capitalise(LINK_WORDS[d.link] || d.link)} · last seen ${AGO(d.lastSeen)} · ${d.jobs} download${d.jobs === 1 ? '' : 's'}`;
    row.innerHTML = `<span class="phone-ico">${icon('phone')}</span>
      <span class="phone-text"><b>${escapeHtml(d.name)}</b><span class="hint">${escapeHtml(state)}${d.error ? ` · ${escapeHtml(d.error)}` : ''}</span></span>`;
    if (d.paired) {
      row.append(mkBtn2('Unpair', 'btn btn-sm btn-text', async () => {
        if (!confirm(`Unpair ${d.name}? Its downloads stay on the phone.`)) return;
        await act(`/api/remote/device/${d.id}`, { method: 'DELETE' }, 'Unpaired').catch(() => {});
      }));
    }
    return row;
  }));
}

async function loadPhoneSettings() {
  try {
    const set = await api('/api/remote/settings');
    $('#phone-autocopy').checked = Boolean(set.auto_copy);
    $('#phone-deletecopied').checked = Boolean(set.delete_after_copy);
    $('#phone-copydir').value = set.copy_dir || '';
    $('#phone-folder').value = set.folder || '';
    // The same setting the extension's Settings page shows (remote.send_to).
    const phones = pairedPhones();
    const select = $('#phone-sendto');
    const current = set.send_to || '';
    select.replaceChildren(new Option('This computer', ''),
      ...phones.map((d) => new Option(`${d.name || d.id} (phone)`, d.id)));
    if (current && !phones.some((d) => d.id === current)) select.add(new Option('A phone no longer paired', current));
    select.value = current;
    $('#phone-sendto-row').hidden = !phones.length && !current;
  } catch { /* an older manager: the section just shows the devices */ }
}

//: Pairing from a QR code this computer shows (internal/remote/join.go): shown,
//: then watched each second until the phone has paired, or it ran out.
let qrTimer = null;

function stopQrWatch() {
  clearInterval(qrTimer);
  qrTimer = null;
}

function renderQr(j) {
  const box = $('#phone-qr');
  const state = $('#phone-qr-state');
  if (j.state === 'waiting' || j.state === 'pairing') {
    box.hidden = false;
    const img = $('#phone-qr-img');
    if (j.svg && img._svg !== j.svg) { img.innerHTML = j.svg; img._svg = j.svg; }
    if (j.state === 'pairing') {
      state.textContent = 'The phone answered · pairing…';
    } else {
      const left = Math.max(0, Math.round(j.expires - Date.now() / 1000));
      const ways = [j.lan?.length ? 'on this Wi-Fi' : '', j.relay ? 'through the relay' : ''].filter(Boolean).join(' or ');
      state.textContent = `Waiting for the phone${ways ? ` (${ways})` : ''} · ${Math.floor(left / 60)}:${String(left % 60).padStart(2, '0')} left`;
    }
    return;
  }
  stopQrWatch();
  box.hidden = true;
  $('#phone-qr-img')._svg = '';
  if (j.state === 'paired') {
    $('#phone-pair-status').textContent = '';
    S.pairOpen = false;
    toast(`Paired with ${j.device?.name || 'the phone'}`, 'ok');
    loadPhoneSettings();
  } else if (j.state === 'failed') {
    $('#phone-pair-status').textContent = j.error || 'Pairing failed';
  } else if (j.state === 'expired') {
    $('#phone-pair-status').textContent = 'The QR code expired. Show a new one to try again.';
  }
}

async function showQr() {
  $('#phone-pair-status').textContent = '';
  try {
    renderQr(await api('/api/remote/join', { method: 'POST' }));
  } catch (err) {
    toast(err.message, 'error');
    return;
  }
  stopQrWatch();
  qrTimer = setInterval(async () => {
    try { renderQr(await api('/api/remote/join')); } catch { /* next second */ }
  }, 1000);
}

function wirePhone() {
  $('#phone-qr-btn').addEventListener('click', showQr);
  $('#phone-qr-cancel').addEventListener('click', async () => {
    stopQrWatch();
    $('#phone-qr').hidden = true;
    await api('/api/remote/join', { method: 'DELETE' }).catch(() => {});
  });
  $('#phone-pair-more').addEventListener('click', () => {
    S.pairOpen = true;
    foldPairing();
    $('#phone-link').focus();
  });
  $('#phone-pair-btn').addEventListener('click', async () => {
    const link = $('#phone-link').value.trim();
    if (!link) { toast('Paste the link the phone shows', 'error'); return; }
    const btn = $('#phone-pair-btn');
    btn.disabled = true;
    $('#phone-pair-status').textContent = 'Waiting for the phone to confirm… (up to two minutes)';
    try {
      const out = await api('/api/remote/pair', { method: 'POST', body: { link } });
      $('#phone-link').value = '';
      $('#phone-pair-status').textContent = '';
      S.pairOpen = false;
      toast(`Paired with ${out.device?.name || 'the phone'}`, 'ok');
      loadPhoneSettings();
    } catch (err) {
      $('#phone-pair-status').textContent = err.message;
    } finally {
      btn.disabled = false;
    }
  });
  const save = (body) => act('/api/remote/settings', { method: 'POST', body }, 'Saved').catch(() => {});
  $('#phone-autocopy').addEventListener('change', (e) => save({ auto_copy: e.target.checked }));
  $('#phone-deletecopied').addEventListener('change', (e) => save({ delete_after_copy: e.target.checked }));
  $('#phone-pull').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    try {
      const r = await act('/api/remote/pull', { method: 'POST', body: {} });
      toast(r.pulling ? `Pulling ${r.pulling} download${r.pulling === 1 ? '' : 's'} from the phone · ${r.here} already here`
        : r.copying ? `Still copying ${r.copying} · nothing else is missing`
          : `Nothing is missing: ${r.here} already here`, 'ok');
    } catch { /* the toast said why */ } finally {
      btn.disabled = false;
    }
  });
  $('#phone-copydir').addEventListener('change', (e) => save({ copy_dir: e.target.value.trim() }));
  $('#phone-folder').addEventListener('change', (e) => save({ folder: e.target.value.trim() }));
  $('#phone-sendto').addEventListener('change', (e) => save({ send_to: e.target.value }));
  loadPhoneSettings();
}

/* -------------------------------------------------------------- settings */
/* Simple: what decides how a download behaves. The same eight the DankBar
   widget shows, so both surfaces teach the same starting point. */
const SIMPLE_OPTIONS = [
  ['max-concurrent-downloads', 'Downloads at once', 'number', 'How many run at once; the rest wait in the queue.'],
  ['max-connection-per-server', 'Connections per server', 'number', 'Up to 16. More can be faster; some servers allow only a few.'],
  ['split', 'Parts per download', 'number', 'One file is fetched in this many pieces at once.'],
  ['max-overall-download-limit', 'Download speed limit', 'text', 'Across every download. Blank means no limit.'],
  ['max-overall-upload-limit', 'Upload speed limit', 'text', 'Torrents only. Blank means no limit.'],
  ['slow-mode-limit', 'Slow mode speed', 'text', 'The cap Slow mode (in the header and the popup) puts on every download.'],
  ['download-only', 'Torrents: download only', 'bool', 'Never seed: at most 1 B/s up while downloading, and stop the moment it finishes.'],
  ['torrent-piece-order', 'Torrents: piece order', PIECE_ORDER, 'qBittorrent only. One file at a time fetches the files in order; first and last pieces first lets a file be opened sooner. Each torrent can change it in its details.'],
  ['torrent-stalled-minutes', 'Torrents: move a stalled one back after (min)', 'number', 'When another torrent waits, one below the stalled speed (Advanced → BitTorrent) this long goes to the back of the queue, even with Actions off. 0 = never.'],
  ['app-autostart', 'Start in the tray at login', 'bool', 'The manager, with its icon in the system tray; click it for the manager window. Needs Quickshell (GNOME: the AppIndicator extension). Not on DankMaterialShell, where the bar has it.'],
  ['continue', 'Resume files from other programs', 'bool', 'Your downloads always resume. On, a file already in the folder with the same name is taken for a partial copy and written over; off, the new one gets a numbered name.'],
];

const OPTION_GROUPS = [
  ['Queue and parallelism', [
    ['max-concurrent-downloads', 'Downloads at once', 'number'],
    ['max-connection-per-server', 'Connections per server (up to 16)', 'number'],
    ['split', 'Parts per download', 'number'],
    ['min-split-size', 'Smallest part', 'text'],
    ['optimize-concurrent-downloads', 'Tune parallelism automatically', 'bool'],
  ]],
  ['Speed limits', [
    ['max-overall-download-limit', 'Download limit, all downloads', 'text'],
    ['max-download-limit', 'Download limit, each download', 'text'],
    ['max-overall-upload-limit', 'Upload limit, all downloads', 'text'],
    ['max-upload-limit', 'Upload limit, each download', 'text'],
    ['lowest-speed-limit', 'Give up below this speed', 'text'],
    ['slow-mode', 'Slow mode', 'bool', 'Every download capped at the slow mode speed; off, the limits above apply again.'],
    ['slow-mode-limit', 'Slow mode speed', 'text'],
  ]],
  ['Retries and timeouts', [
    ['max-tries', 'Attempts (0 = unlimited)', 'number'],
    ['retry-wait', 'Wait between attempts (s)', 'number'],
    ['timeout', 'Timeout (s)', 'number'],
    ['connect-timeout', 'Connect timeout (s)', 'number'],
    ['max-file-not-found', 'Not-found replies before giving up', 'number'],
  ]],
  ['Disk and files', [
    ['dir', 'Download folder', 'text'],
    ['file-allocation', 'File allocation', 'select:none,prealloc,trunc,falloc'],
    ['disk-cache', 'Disk cache', 'text'],
    ['continue', 'Resume files from other programs', 'bool'],
    ['allow-overwrite', 'Overwrite existing files', 'bool'],
    ['auto-file-renaming', 'Rename duplicates automatically', 'bool'],
    ['remote-time', 'Keep the server\'s timestamps', 'bool'],
  ]],
  ['HTTP', [
    ['user-agent', 'User agent', 'text'],
    ['referer', 'Referer', 'text'],
    ['http-accept-gzip', 'Accept gzip', 'bool'],
    ['all-proxy', 'Proxy for every protocol', 'text'],
    ['check-certificate', 'Verify TLS certificates', 'bool'],
  ]],
  ['BitTorrent', [
    ['download-only', 'Download only, never seed', 'bool', 'Never seed. While a torrent downloads it uploads at most 1 B/s, and it stops the moment it finishes. Overrides the upload limit.'],
    ['torrent-max-active-downloads', 'Torrents downloading at once', 'number', 'qBittorrent only; the rest wait queued. 0 = unlimited.'],
    ['torrent-max-active-seeding', 'Torrents seeding at once', 'number', 'qBittorrent only. 0 = unlimited.'],
    ['torrent-max-active', 'Torrents active in total', 'number', 'qBittorrent only: downloading and seeding together. 0 = unlimited.'],
    ['torrent-piece-order', 'Piece order for new torrents', PIECE_ORDER, 'qBittorrent only. One file at a time fetches the files in order; first and last pieces first lets a file be opened or previewed sooner. Each torrent can change it in its details.'],
    ['torrent-stalled-minutes', 'Move a stalled torrent to the back after (min)', 'number', 'When another torrent waits to download, one that has stayed below the speed underneath this long goes to the back of the queue and the waiting one starts. 0 = never.'],
    ['torrent-stalled-below', 'Counts as stalled below', 'text', 'The speed a torrent must stay under to count as stalled.'],
    ['follow-torrent', 'Start downloaded torrents automatically', 'bool'],
    ['bt-max-peers', 'Peers per torrent', 'number'],
    ['seed-ratio', 'Seed until this ratio', 'text'],
    ['seed-time', 'Seed for this long (min)', 'text'],
    ['enable-dht', 'Use DHT', 'bool'],
    ['bt-max-open-files', 'Open files at once', 'number'],
  ]],
  ['App', [
    ['app-autostart', 'Start in the tray at login', 'bool', 'The manager, with its icon in the system tray; click it for the manager window. Needs Quickshell (GNOME: the AppIndicator extension). Not on DankMaterialShell, where the bar has it.'],
  ]],
];

/* A <label>, not a <span>: the checkbox inside is visually hidden, so only a
   wrapping label can deliver a click to it. */
function boolSwitch(checked, unset) {
  const box = document.createElement('label');
  box.className = 'switch' + (unset ? ' unset' : '');
  const input = document.createElement('input');
  input.type = 'checkbox';
  input.checked = checked;
  const track = document.createElement('span');
  track.className = 'track';
  const knob = document.createElement('span');
  knob.className = 'knob';
  track.append(knob);
  box.append(input, track);
  return { box, input };
}

/* aria2's option names carry their topic as a prefix, the only structure on
   offer for the ~120 options beyond the curated set. First match wins. */
const ADVANCED_GROUPS = [
  ['BitTorrent', /^(bt-|dht|peer-|seed-|follow-torrent|listen-port|enable-peer-exchange|max-open-files)/],
  ['Metalink', /^(metalink|follow-metalink)/],
  ['HTTP', /^(http|header|user-agent|referer|content-disposition|use-head|enable-http)/],
  ['FTP', /^ftp/],
  ['Proxy', /proxy/],
  ['RPC', /^rpc/],
  ['Logging', /^(log|console-|quiet|summary-interval|show-|truncate-)/],
  ['Disk and files', /^(dir|disk-|file-|save-|no-file-|allow-|auto-file|conf-path|netrc|ca-cert|check-|piece-|hash-|realtime-|remove-control|force-save|auto-save)/],
  ['Transfer', /^(max-|min-|split|timeout|connect-timeout|retry|lowest-|stream-|uri-selector|server-stat|async-dns|conditional-get|always-resume|continue|deferred|reuse-uri|remote-time|parameterized|stop|pause|daemon|human-readable|no-conf|no-netrc|help)/],
];

function groupAdvanced(keys) {
  const buckets = new Map(ADVANCED_GROUPS.map(([title]) => [title, []]));
  buckets.set('Other', []);
  for (const key of keys) {
    const hit = ADVANCED_GROUPS.find(([, re]) => re.test(key));
    buckets.get(hit ? hit[0] : 'Other').push(key);
  }
  return [...buckets].filter(([, list]) => list.length);
}

function optionField(key, label, kind, value, desc) {
  const wrap = document.createElement('div');
  wrap.className = 'optfield';
  const pending = S.pendingOptions?.[key];
  if (pending !== undefined) value = pending;
  const lab = document.createElement('label');
  lab.innerHTML = `${escapeHtml(label)}`
    + (pending !== undefined ? ' <span class="tag tag-pending">After restart</span>' : '')
    + (desc ? `<em>${escapeHtml(desc)}</em>` : '')
    + (label === key ? '' : `<small>${key}</small>`);
  const original = value ?? '';
  let read;
  let reset;
  let control;
  const mark = () => wrap.classList.toggle('dirty', !sameOptionValue(read(), original));

  if (kind === 'bool') {
    // aria2 does not report every option. An unset one stays visibly undecided
    // rather than being written out as an explicit false the moment it renders.
    let unset = value == null || value === '';
    const { box, input } = boolSwitch(value === 'true', unset);
    const note = document.createElement('span');
    note.className = 'unset-note';
    note.textContent = unset ? 'Not set' : '';
    input.addEventListener('change', () => {
      unset = false;
      box.classList.remove('unset');
      note.textContent = '';
      mark();
    });
    read = () => (unset ? '' : (input.checked ? 'true' : 'false'));
    reset = () => {
      unset = original === '';
      input.checked = original === 'true';
      box.classList.toggle('unset', unset);
      note.textContent = unset ? 'Not set' : '';
    };
    control = document.createElement('span');
    control.className = 'boolcell';
    control.append(note, box);
  } else if (kind && kind.startsWith('select:')) {
    const input = document.createElement('select');
    // 'select:a,b' or, with labels, 'select:a=First,b=Second'.
    const pairs = kind.slice(7).split(',').map((c) => [c.split('=')[0], c.includes('=') ? c.slice(c.indexOf('=') + 1) : c]);
    const choices = pairs.map((p) => p[0]);
    const unset = value == null || value === '' || !choices.includes(value);
    input.innerHTML = (unset ? '<option value="">Not set</option>' : '')
      + pairs.map(([v, label]) => `<option value="${v}">${label}</option>`).join('');
    input.value = unset ? '' : value;
    input.addEventListener('change', mark);
    read = () => input.value;
    reset = () => { input.value = unset ? '' : original; };
    control = input;
  } else if (UNIT_OPTIONS[key]) {
    const unitField = unitInput(UNIT_OPTIONS[key], original === '' ? null : original, mark);
    read = unitField.read;
    reset = unitField.reset;
    control = unitField.el;
  } else {
    const input = document.createElement('input');
    input.value = original;
    input.addEventListener('input', mark);
    read = () => input.value;
    reset = () => { input.value = original; };
    control = input;
    if (kind === 'number') {
      // A count is nudged more often than typed: − and + either side.
      input.type = 'number';
      input.min = '0';
      control = document.createElement('span');
      control.className = 'stepper';
      const nudge = (by) => {
        input.value = String(Math.max(0, (Number(input.value) || 0) + by));
        input.dispatchEvent(new Event('input', { bubbles: true }));
      };
      control.append(mkBtn('remove', 'Fewer', () => nudge(-1), 'btn btn-icon btn-sm'), input,
        mkBtn('add', 'More', () => nudge(1), 'btn btn-icon btn-sm'));
    }
  }

  const ctl = document.createElement('span');
  ctl.className = 'optctl';
  const undo = mkBtn('undo', `Back to ${original === '' ? 'not set' : original}`, () => {
    reset();
    mark();
    settingsChanged();
  }, 'btn btn-icon btn-sm undo');
  ctl.append(undo, control);

  S.optInputs.set(key, { read, original, wrap, label });
  wrap.append(lab, ctl);
  return wrap;
}

function setSettingsMode(mode) {
  S.settingsMode = mode;
  localStorage.setItem('aria.settingsMode', mode);
  $('#tab-settings').classList.toggle('mode-advanced', mode === 'advanced');
  for (const btn of $$('#settings-mode [data-mode]')) btn.setAttribute('aria-pressed', String(btn.dataset.mode === mode));
  buildToc();
  if (S.state && !document.body.classList.contains('offline')) loadGlobalOptions();
}

async function loadGlobalOptions() {
  try {
    S.globalOptions = await api('/api/global/options');
  } catch (err) {
    toast(`Could not read aria2's options: ${err.message}`, 'error');
    return;
  }
  /* aria2 refuses to change most options while it is running: the RPC answers
     OK and keeps the old value. Those edits are still written to config.yaml,
     so a key whose saved value differs from the running one is shown at its
     saved value and marked as waiting for a restart. */
  S.pendingOptions = {};
  if (!S.config) { try { S.config = await api('/api/config'); } catch (err) { /* ignore */ } }
  const saved = (S.config?.aria2?.options) || {};
  for (const [key, value] of Object.entries(saved)) {
    if (key in S.globalOptions && !sameOptionValue(S.globalOptions[key], value)) {
      S.pendingOptions[key] = String(value);
    }
  }
  const note = $('#options-note');
  note.textContent = S.config?.config_path
    ? `Press Save to apply your changes to the running aria2c and keep them in ${S.config.config_path}.`
    : 'Press Save to apply your changes to the running aria2c.';

  S.optInputs.clear();

  // Simple: one card, the essentials.
  const simple = $('#options-simple');
  simple.innerHTML = '';
  if (S.settingsMode !== 'advanced') {
    for (const [key, label, kind, desc] of SIMPLE_OPTIONS) {
      simple.append(optionField(key, label, kind, S.globalOptions[key], desc));
    }
    renderRouting();  // its "dir" field registers with the rest
    settingsChanged();
    applyOptionFilter();
    return;
  }

  // Advanced: the curated groups, then everything else aria2 reports.
  const groupsHost = $('#options-groups');
  groupsHost.innerHTML = '';
  const covered = new Set();
  OPTION_GROUPS.forEach(([title, opts], i) => {
    const group = document.createElement('section');
    group.className = 'optgroup';
    group.id = `set-group-${i}`;
    group.dataset.toc = title;
    group.innerHTML = `<h3>${title}</h3>`;
    for (const [key, label, kind, desc] of opts) {
      covered.add(key);
      group.append(optionField(key, label, kind, S.globalOptions[key], desc));
    }
    groupsHost.append(group);
  });
  const advanced = $('#options-advanced');
  advanced.innerHTML = '';
  const rest = Object.keys(S.globalOptions).sort().filter((k) => !covered.has(k));
  const counter = $('#advanced-count');
  if (counter) counter.textContent = ` · ${rest.length}`;
  for (const [title, keys] of groupAdvanced(rest)) {
    const group = document.createElement('div');
    group.className = 'optgroup';
    group.innerHTML = `<h3>${title}</h3>`;
    for (const key of keys) {
      const raw = S.globalOptions[key];
      const kind = (raw === 'true' || raw === 'false') ? 'bool' : 'text';
      group.append(optionField(key, key, kind, raw,
        (typeof OPTION_HELP === 'object' && OPTION_HELP[key]) || ''));
    }
    advanced.append(group);
  }
  applyOptionFilter();
  renderRouting();
  buildToc();
  settingsChanged();
}

/* --------------------------------------------- settings: save bar, nav */
//: An option's value as the save bar says it: "16", "2.0 MiB/s", "not set".
function optionWordsFor(key, value) {
  if (value === '' || value == null) return 'not set';
  const unit = UNIT_OPTIONS[key];
  if (unit && /^\d+$/.test(String(value))) {
    if (unit === 'speed') return Number(value) ? fmtSpeed(Number(value)) : 'no limit';
    return fmtBytes(Number(value));
  }
  return String(value);
}

function settingsChanged() {
  const changes = [];
  for (const [key, { read, original, label }] of S.optInputs) {
    const now = read();
    if (!sameOptionValue(now, original)) changes.push(`${label} ${optionWordsFor(key, original)} → ${optionWordsFor(key, now)}`);
  }
  if (S.routingDirty) changes.push('Folders & sorting');
  if (S.vpnDirty) changes.push('VPN');
  changes.push(...ExtSettings.changes());
  const n = changes.length;
  $('#settings-savebar').hidden = n === 0;
  $('#settings-dirty').textContent = n === 1
    ? `1 unsaved change · ${changes[0]}`
    : `${n} unsaved changes`;
  $('#settings-dirty').title = changes.join('\n');
}

async function discardSettings() {
  ExtSettings.discard();
  if (document.body.classList.contains('offline')) { settingsChanged(); return; }
  S.routingDirty = false;
  S.vpnDirty = false;
  await loadRouting();
  await loadVpn();
  await loadGlobalOptions();
}

/* The section list down the left: built from the cards shown in the current
   mode, so Simple lists three and Advanced lists them all. */
function buildToc() {
  const toc = $('#settings-toc');
  if (!toc) return;
  const sections = $$('#tab-settings [data-toc]');
  const errors = S.events.filter((e) => e.level === 'error').length;
  // While searching, only the sections that hold a match.
  toc.replaceChildren(...sections.filter((el) => visibleInMode(el) && el.style.display !== 'none').map((el) => {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'nav';
    btn.dataset.target = el.id;
    btn.textContent = el.dataset.toc;
    if (el.id === 'set-log' && errors) {
      const n = document.createElement('span');
      n.className = 'n bad';
      n.textContent = `${errors} error${errors === 1 ? '' : 's'}`;
      btn.append(n);
    }
    btn.addEventListener('click', () => {
      if (el.tagName === 'DETAILS') el.open = true;
      el.scrollIntoView({ behavior: 'smooth', block: 'start' });
    });
    return btn;
  }));
  // After layout: until the cards fill in, the page is short enough to read as scrolled to the end.
  requestAnimationFrame(spyToc);
}

//: Whether a section shows in the current Simple / Advanced mode.
function visibleInMode(el) {
  const level = el.closest('[data-level]')?.dataset.level;
  if (el.id === 'set-basics') return S.settingsMode !== 'advanced';
  return level !== 'advanced' || S.settingsMode === 'advanced';
}

//: Marks the section at the top of the window in the list.
function spyToc() {
  const buttons = $$('#settings-toc .nav');
  if (!buttons.length) return;
  const head = $('.masthead')?.offsetHeight || 0;
  let current = buttons[0];
  // At the very bottom the last sections can't reach the top; the last one is it.
  const atEnd = window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 4;
  if (atEnd) current = buttons[buttons.length - 1];
  else for (const btn of buttons) {
    const el = document.getElementById(btn.dataset.target);
    if (el && el.getBoundingClientRect().top - head < 120) current = btn;
  }
  for (const btn of buttons) btn.classList.toggle('active', btn === current);
}

/* One search for every setting: aria2's options and the manager's own cards
   (folders, sorting, VPN, the process, the log) alike, in both modes. A card
   shows when its own words match (titles, labels, hints, chips, typed values)
   or an option in it does. Simple searches what Simple shows and offers "N
   more matches in Advanced"; switching is the user's choice, since it
   rebuilds the fields. */
function applyOptionFilter() {
  const needle = $('#opt-search').value.trim().toLowerCase();
  for (const [key, { wrap }] of S.optInputs) {
    const label = wrap.querySelector('label')?.textContent.toLowerCase() || '';
    wrap.style.display = !needle || key.includes(needle) || label.includes(needle) ? '' : 'none';
  }
  // A group with nothing left to show folds away with its heading.
  for (const group of $$('.optgroup')) {
    const anyVisible = $$('.optfield', group).some((f) => f.style.display !== 'none');
    group.style.display = anyVisible ? '' : 'none';
  }
  const said = (el) => `${el.textContent} ${$$('input, select', el).map((f) => f.value).join(' ')}`.toLowerCase();
  // The extension's card: by any word in it, its settings' names included.
  for (const card of $$('#set-extension')) card.style.display = !needle || said(card).includes(needle) ? '' : 'none';
  for (const card of $$('#set-basics, #set-folders, #set-vpn, #set-proc, #set-log')) {
    const optionShown = $$('.optfield', card).some((f) => f.style.display !== 'none' && f.offsetParent !== null);
    const ownWords = said(card.querySelector('.card-head') || card) + ' ' + $$('.hint, .chip, .route-head', card).map(said).join(' ');
    card.style.display = !needle || optionShown || ownWords.includes(needle) ? '' : 'none';
  }
  // Simple: what only Advanced would show.
  const more = $('#search-more');
  let extra = 0;
  if (needle && S.settingsMode !== 'advanced') {
    const simpleKeys = new Set(SIMPLE_OPTIONS.map(([key]) => key));
    const labels = new Map(OPTION_GROUPS.flatMap(([, opts]) => opts.map(([key, label]) => [key, label])));
    for (const key of new Set([...labels.keys(), ...Object.keys(S.globalOptions || {})])) {
      if (!simpleKeys.has(key) && (key.includes(needle) || String(labels.get(key) || '').toLowerCase().includes(needle))) extra += 1;
    }
    for (const card of $$('#set-proc, #set-log')) if (said(card).includes(needle)) extra += 1;
  }
  more.hidden = extra === 0;
  more.firstElementChild.textContent = extra === 1 ? '1 more match in Advanced' : `${extra} more matches in Advanced`;
  buildToc();
}

async function saveGlobalOptions() {
  const options = {};
  for (const [key, { read, original }] of S.optInputs) {
    const value = read();
    if (!sameOptionValue(value, original)) options[key] = value;
  }
  // The browser extension's card is kept in the browser: saved first, and
  // the only one that can be while the manager is down.
  const extChanged = ExtSettings.changes().length > 0;
  if (extChanged) {
    try {
      await ExtSettings.save();
    } catch (err) {
      toast(err.message, 'error');
      return;
    }
  }
  // One Save button for the page, so the folder and VPN cards go with it.
  const cardsChanged = S.routingDirty || S.vpnDirty;
  if (!Object.keys(options).length) {
    if (!cardsChanged) {
      if (extChanged) toast('Saved', 'ok'); else toast('Nothing changed');
      settingsChanged();
      return;
    }
    try {
      await saveRouting();
      await saveVpn();
      toast('Saved', 'ok');
    } catch (err) {
      toast(err.message, 'error');
    }
    return;
  }
  if (cardsChanged) {
    try {
      await saveRouting();
      await saveVpn();
    } catch (err) {
      toast(err.message, 'error');
    }
  }
  try {
    const res = await api('/api/global/options', { method: 'POST', body: { options } });
    const live = Object.keys(res.applied || {}).length;
    const later = Object.keys(res.pending || {}).length;
    if (later) {
      toast(live
        ? `${live} applied · ${later} saved, applies after an aria2c restart`
        : `Saved. aria2c will not change ${later === 1 ? 'this' : 'these'} while running; restart it to apply`,
      'ok');
    } else {
      toast(`Applied ${live} change${live === 1 ? '' : 's'}`, 'ok');
    }
    try { S.config = await api('/api/config'); } catch (err) { /* keep the old copy */ }
    await loadGlobalOptions();
  } catch (err) {
    toast(err.message, 'error');
  }
}

// Which engine downloads torrents, in one line.
function torrentEngineText(qb) {
  if (!qb || !qb.wanted) return 'aria2c';
  if (qb.running) return `qBittorrent ${qb.version || ''} · ${qb.url || ''}`;
  return `aria2c (qBittorrent unavailable: ${qb.last_error || 'not running'})`;
}

function renderProcInfo() {
  const aria2 = S.state?.aria2 || {};
  $('#proc-info').innerHTML = Object.entries({
    Managed: aria2.managed ? 'Yes, started by the manager' : 'No, external process',
    Running: aria2.running ? 'Yes' : 'No',
    PID: aria2.pid ?? '—',
    Version: aria2.version || '—',
    'RPC address': aria2.rpc_url || '—',
    Uptime: fmtEta(aria2.uptime),
    Restarts: aria2.restarts ?? 0,
    'Log file': aria2.log_file || '—',
    'Session file': aria2.session_file || '—',
    'Last error': aria2.last_error || 'None',
    Torrents: torrentEngineText(S.state?.qbittorrent),
  }).map(([k, v]) => `<label>${k}</label><code>${escapeHtml(v)}</code>`).join('');
}

/* ----------------------------------------------------------------- sort */
// Each field starts in the direction people expect of it: the queue from the
// front, dates newest first.
// The same choices as the widget's Sort (DownloadsTab.qml).
const SORT_DEFAULT_DESC = { queue: false, added: true, finished: true, name: false, size: true,
  progress: true, down: true, up: true, eta: false };
// Which way it runs, in words: [this way, the other way].
const SORT_WORDS = {
  queue: ['Front of the queue first', 'Back of the queue first'], name: ['A to Z', 'Z to A'],
  size: ['Smallest first', 'Largest first'], progress: ['Least done first', 'Most done first'],
  down: ['Slowest first', 'Fastest first'], up: ['Slowest first', 'Fastest first'],
  eta: ['Soonest done first', 'Longest left first'],
};
// What a row is ordered by; null (nothing to order by) sinks to the end.
function liveValue(d, field) {
  switch (field) {
    case 'added': return d.addedAt ?? null;
    case 'finished': return d.finishedAt ?? null;
    case 'size': return d.total || null;
    case 'progress': return d.progress || 0;
    case 'down': return d.downloadSpeed || 0;
    case 'up': return d.uploadSpeed || 0;
    case 'eta': return d.status === 'active' && d.eta > 0 ? d.eta : null;
  }
  return null;
}
function pastValue(e, field) {
  switch (field) {
    case 'added': return e.added_at ?? e.first_seen ?? null;
    case 'finished': return e.finished_at ?? e.first_seen ?? null;
    case 'size': return e.total || e.completed || null;
    case 'progress': return e.status === 'error' && e.total ? (100 * (e.completed || 0)) / e.total : 100;
    case 'down': case 'up': return 0;
  }
  return null;
}
const naturalName = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });
const SORT_ICON = {
  up: 'M4 12l1.41 1.41L11 7.83V20h2V7.83l5.58 5.59L20 12l-8-8-8 8z',
  down: 'M20 12l-1.41-1.41L13 16.17V4h-2v12.17l-5.58-5.59L4 12l8 8 8-8z',
};

function setSort(field, desc = SORT_DEFAULT_DESC[field]) {
  S.sort = field in SORT_DEFAULT_DESC ? field : 'queue';
  S.sortDesc = Boolean(desc);
  try {
    localStorage.setItem('aria.sort', S.sort);
    localStorage.setItem('aria.sortDesc', String(S.sortDesc));
  } catch { /* remembered or not, the list still sorts */ }
  renderSortControl();
  S.pastSignature = '';
  renderDownloads();
}

function renderSortControl() {
  const select = $('#sort-field');
  const field = S.sort;
  const desc = S.sortDesc;
  select.value = field;
  const btn = $('#sort-dir');
  const words = (SORT_WORDS[field] || ['Oldest first', 'Newest first'])[desc ? 1 : 0];
  btn.title = `${words} — click to reverse`;
  btn.setAttribute('aria-label', words);
  $('path', btn).setAttribute('d', desc ? SORT_ICON.down : SORT_ICON.up);
}

function sortHistory(entries) {
  const dir = S.sort === 'queue' || S.sortDesc ? -1 : 1;
  if (S.sort === 'name') return entries.slice().sort((a, b) => dir * naturalName.compare(a.name || a.key, b.name || b.key));
  const field = S.sort === 'queue' ? 'finished' : S.sort;
  const at = (e) => pastValue(e, field) ?? 0;
  return entries.slice().sort((a, b) => dir * (at(a) - at(b)));
}

/* --------------------------------------------------------------- routing */
const CATEGORY_LABELS = {
  archive: 'Archives', music: 'Music', video: 'Video', image: 'Images', other: 'Everything else',
};

async function loadRouting() {
  try {
    S.routing = await api('/api/routing');
  } catch (err) {
    return;  // the card stays as it was; the options above still work
  }
  S.routingSaved = structuredClone(S.routing);
  S.routingDirty = false;
  renderRouting();
}

// A category's tile: the same file-kind icons the download rows use.
const CATEGORY_KIND = { archive: 'archive', music: 'audio', video: 'video', image: 'picture', other: 'file' };

function renderRouting() {
  const data = S.routing;
  if (!data) return;
  // aria2's own download folder leads the card: every folder below is
  // relative to it, so the two belong together. It stays an ordinary option
  // field, saved with the rest.
  const defaultHost = $('#route-default');
  defaultHost.innerHTML = '';
  defaultHost.append(optionField('dir', 'Download folder', 'text', S.globalOptions.dir,
    'Where downloads go unless a type below sends them elsewhere.'));
  // Dirty only while it differs from what the manager has, so putting a
  // change back clears the save bar.
  const dirty = () => {
    const saved = S.routingSaved || {};
    S.routingDirty = Boolean(data.enabled) !== Boolean(saved.enabled)
      || !sameMap(data.folders, saved.folders) || !sameMap(data.extensions, saved.extensions);
    settingsChanged();
  };
  $('#route-enabled').checked = Boolean(data.enabled);
  $('#route-enabled').onchange = (e) => {
    data.enabled = e.target.checked;
    $('#route-folders').classList.toggle('off', !data.enabled);
    dirty();
  };

  /* One row per type: its folder, then the extensions that count as it, as
     chips — × takes one out, typing and Enter puts one in. */
  const host = $('#route-folders');
  host.classList.toggle('off', !data.enabled);
  host.innerHTML = '';
  for (const category of data.categories || Object.keys(data.folders || {})) {
    const row = document.createElement('div');
    row.className = 'route';
    const kind = FILE_KINDS[CATEGORY_KIND[category] || 'file'];
    const head = document.createElement('div');
    head.className = 'route-head';
    head.innerHTML = `<span class="dl-tile kind-${CATEGORY_KIND[category] || 'file'}"><svg class="ico" viewBox="0 0 24 24" aria-hidden="true"><path d="${kind[1]}"/></svg></span>
      <b>${escapeHtml(CATEGORY_LABELS[category] || capitalise(category))}</b><span class="arrow">→</span>`;
    const input = document.createElement('input');
    input.value = data.folders[category] ?? '';
    input.placeholder = category === 'other' ? 'The download folder' : 'Subfolder';
    input.setAttribute('aria-label', `Folder for ${CATEGORY_LABELS[category] || category}`);
    input.addEventListener('input', () => { data.folders[category] = input.value.trim(); dirty(); });
    head.append(input);
    row.append(head);

    if (category !== 'other' && data.extensions) {
      const chips = document.createElement('div');
      chips.className = 'chiprow route-exts';
      const paint = () => {
        const list = data.extensions[category] || [];
        const nodes = list.map((ext) => {
          const chip = document.createElement('span');
          chip.className = 'chip removable';
          chip.textContent = ext;
          const x = document.createElement('button');
          x.type = 'button';
          x.className = 'x';
          x.textContent = '×';
          x.setAttribute('aria-label', `Remove ${ext}`);
          x.addEventListener('click', () => {
            data.extensions[category] = list.filter((e) => e !== ext);
            paint();
            dirty();
          });
          chip.append(x);
          return chip;
        });
        const add = document.createElement('input');
        add.className = 'chip-input';
        add.placeholder = '+ add';
        add.setAttribute('aria-label', `Add an extension to ${CATEGORY_LABELS[category] || category}`);
        const take = () => {
          const items = add.value.split(/[\s,]+/).map((v) => v.trim().replace(/^\*?\./, '').toLowerCase()).filter(Boolean);
          if (!items.length) return;
          data.extensions[category] = [...new Set([...(data.extensions[category] || []), ...items])];
          paint();
          dirty();
          chips.querySelector('.chip-input')?.focus();
        };
        add.addEventListener('keydown', (e) => {
          if (e.key === 'Enter' || e.key === ',') { e.preventDefault(); take(); }
        });
        add.addEventListener('blur', take);
        chips.replaceChildren(...nodes, add);
      };
      paint();
      row.append(chips);
    }
    host.append(row);
  }
}

// Two maps of settings hold the same values: key order aside, a list compared
// as a set, a missing key as an empty value. (DankBar: Units.sameMap.)
function sameMap(a, b) {
  a = a || {};
  b = b || {};
  return [...new Set([...Object.keys(a), ...Object.keys(b)])].every((k) => {
    const x = a[k];
    const y = b[k];
    if (Array.isArray(x) || Array.isArray(y)) return [...(x || [])].sort().join('\n') === [...(y || [])].sort().join('\n');
    return String(x ?? '') === String(y ?? '');
  });
}

/* The same two-column row the option lists use, without an aria2 key behind it. */
function optionFieldShell(label, desc) {
  const wrap = document.createElement('div');
  wrap.className = 'optfield';
  const lab = document.createElement('label');
  lab.innerHTML = escapeHtml(label) + (desc ? `<em>${escapeHtml(desc)}</em>` : '');
  wrap.append(lab);
  return wrap;
}

async function saveRouting() {
  if (!S.routingDirty || !S.routing) return null;
  const { enabled, folders, extensions } = S.routing;
  const saved = await api('/api/routing', { method: 'POST', body: { enabled, folders, extensions } });
  S.routing = saved;
  S.routingSaved = structuredClone(saved);
  S.routingDirty = false;
  renderRouting();
  settingsChanged();
  return saved;
}

/* ------------------------------------------------- when downloads finish */
// Shut down or suspend once the downloads are done: a one-off the manager
// keeps (internal/afterall). The button wears it while it is set; the banner counts
// its last minute down, second by second between the state's frames.
const AFTER_WORDS = { shutdown: ['Shut down', 'Shutting down'], suspend: ['Suspend', 'Suspending'] };
let afterTick = 0;

function renderAfterAll() {
  const after = S.state?.afterAll || {};
  const btn = $('#btn-after');
  btn.classList.toggle('is-active', Boolean(after.action));
  // "Downloads done" until one is chosen: a power icon there read as "quit".
  btn.innerHTML = `${icon(after.action === 'suspend' ? 'bedtime' : after.action === 'shutdown' ? 'power' : 'downloadDone')}<span>${
    after.action ? `Then ${AFTER_WORDS[after.action][0].toLowerCase()}` : 'When done'}</span>`;
  btn.title = after.action ? `When downloads finish: ${AFTER_WORDS[after.action][0].toLowerCase()}` : 'When downloads finish…';
  const banner = $('#after-banner');
  banner.hidden = !after.deadline;
  clearTimeout(afterTick);
  if (!after.deadline) return;
  const left = Math.max(0, Math.round(after.deadline - Date.now() / 1000));
  $('#after-title').textContent = `${AFTER_WORDS[after.action]?.[1] || 'Shutting down'} in ${left} s`;
  if (left > 0) afterTick = setTimeout(renderAfterAll, 1000);
}

//: The session pause: one toggle in the header, a banner while it holds.
function renderSession() {
  const session = S.state?.session || {};
  const btn = $('#btn-session');
  btn.classList.toggle('is-active', Boolean(session.paused));
  // Pause all changes each download; Halt only stops the traffic.
  btn.innerHTML = `${icon(session.paused ? 'playcircle' : 'pausecircle')}<span>${session.paused ? 'Halted' : 'Halt'}</span>`;
  btn.title = session.paused
    ? 'Click to resume transfers: everything carries on from where it stopped'
    : 'Halt transfers: everything stops for now, each download kept as it is. Pause all pauses each one instead';
  btn.setAttribute('aria-label', session.paused ? 'Resume transfers' : 'Halt transfers');
  btn.setAttribute('aria-pressed', String(Boolean(session.paused)));
  btn.disabled = !(S.state?.aria2 || {}).running;
  $('#session-banner').hidden = !session.paused;
  if (session.paused) {
    const n = session.held || 0;
    const since = session.since ? ` since ${new Date(session.since * 1000).toLocaleTimeString()}` : '';
    $('#session-why').textContent = `${n} download${n === 1 ? '' : 's'} halted where ${n === 1 ? 'it is' : 'they are'}${since}; `
      + 'anything added waits until transfers resume.';
  }
}

//: Slow mode (the manager's internal/modes): one cap on every download.
function renderSlow() {
  const slow = S.state?.slowMode;
  const btn = $('#btn-slow');
  btn.hidden = !slow;
  if (!slow) return;
  const speed = fmtSpeed(parseSize(slow.limit) || 0);
  btn.classList.toggle('is-active', Boolean(slow.enabled));
  btn.setAttribute('aria-pressed', String(Boolean(slow.enabled)));
  btn.innerHTML = `${icon('speed')}<span>${slow.enabled ? `Slow · ${speed}` : 'Slow'}</span>`;
  btn.title = slow.enabled
    ? `Slow mode is on: every download capped at ${speed}. Click for full speed`
    : `Slow mode: cap every download at ${speed} (set in Settings)`;
  btn.disabled = !(S.state?.aria2 || {}).running;
}

function toggleSlow() {
  const on = !S.state?.slowMode?.enabled;
  post('/api/global/options', { options: { 'slow-mode': String(on) } },
    on ? 'Slow mode on' : 'Slow mode off: normal speed');
}

function toggleSession() {
  const paused = Boolean(S.state?.session?.paused);
  post(paused ? '/api/session/resume' : '/api/session/pause', null,
    paused ? 'Transfers resumed' : 'Transfers halted: each download kept as it is');
}

const KIND_WORDS = { all: 'everything', torrent: 'all torrents', direct: 'all direct downloads' };

function pauseResumeAll(pause, kind = 'all') {
  post(`/api/global/${pause ? 'pause-all' : 'resume-all'}?kind=${kind}`, null,
    `${pause ? 'Paused' : 'Resumed'} ${KIND_WORDS[kind]}`);
}

function setAfterAll(action) {
  const words = { '': 'Cancelled: nothing happens when downloads finish', shutdown: 'Will shut down when downloads finish',
    suspend: 'Will suspend when downloads finish' };
  act('/api/after-all', { method: 'POST', body: { action } }, words[action]).catch(() => {});
}

/* ------------------------------------------------------------------ vpn */
async function loadVpn() {
  try {
    S.vpn = await api('/api/vpn');
  } catch (err) {
    return;
  }
  S.vpnDraft = { enabled: S.vpn.enabled, folder: S.vpn.folder, server: S.vpn.server, sites: [...S.vpn.sites] };
  S.vpnDirty = false;
  renderVpn();
}

// A config's name as the server menu shows it.
const vpnServerName = (file) => String(file || '').replace(/\.conf$/i, '');

// What the tunnel is doing, in words, and a tone for the dot before it.
function vpnStatus(v) {
  if (!v || !v.enabled) return ['Off. All downloads use your normal connection.', 'off'];
  if (!v.installed) return ['wireproxy isn’t installed. Install it with: sudo pacman -S wireproxy', 'err'];
  if (!v.servers?.length) return [`No WireGuard configs found in ${v.folder}. Add your Proton .conf files there.`, 'err'];
  if (v.connected) return [`Connected via ${vpnServerName(v.server)}`, 'ok'];
  if (v.running) return [`Connecting via ${vpnServerName(v.server)}…`, 'busy'];
  return [`Not running${v.lastError ? `: ${v.lastError}` : ''}`, 'err'];
}

// Live with every state frame: the card's line, while the saved state is shown.
function renderVpnStatus() {
  const line = $('#vpn-status');
  if (!line) return;
  const live = S.state?.vpn || S.vpn;
  const [text, tone] = S.vpnDirty
    ? ['Unsaved changes. Save to apply them.', 'off']
    : vpnStatus(live);
  line.className = `vpn-status ${tone}`;
  line.textContent = text;
}

function renderVpn() {
  const d = S.vpnDraft;
  if (!d) return;
  // Dirty only while it differs from what the manager has, so putting a
  // change back clears the save bar.
  const dirty = () => {
    const v = S.vpn || {};
    S.vpnDirty = Boolean(d.enabled) !== Boolean(v.enabled) || (d.folder || '') !== (v.folder || '')
      || (d.server || '') !== (v.server || '') || JSON.stringify(d.sites) !== JSON.stringify(v.sites || []);
    settingsChanged();
    renderVpnStatus();
  };
  $('#vpn-enabled').checked = Boolean(d.enabled);
  $('#vpn-enabled').onchange = (e) => {
    d.enabled = e.target.checked;
    body.classList.toggle('off', !d.enabled);
    dirty();
  };
  const body = $('#vpn-body');
  body.classList.toggle('off', !d.enabled);
  body.innerHTML = '';

  // The server: one of the folder's .conf files.
  const serverField = optionFieldShell('Server', 'Choose a WireGuard config from the folder below.');
  const select = document.createElement('select');
  const servers = S.vpn?.servers || [];
  select.innerHTML = servers.length
    ? servers.map((s) => `<option value="${escapeHtml(s)}"${s === d.server ? ' selected' : ''}>${escapeHtml(vpnServerName(s))}</option>`).join('')
    : '<option value="">No configs found</option>';
  select.disabled = !servers.length;
  select.addEventListener('change', () => { d.server = select.value; dirty(); });
  serverField.append(select);

  // The folder of configs; a change lists its files once saved.
  const folderField = optionFieldShell('Config folder', 'One .conf file per server. In Proton, get them from Downloads → WireGuard configuration.');
  const folderRow = document.createElement('div');
  folderRow.className = 'row';
  const folder = document.createElement('input');
  folder.value = d.folder || '';
  folder.spellcheck = false;
  folder.addEventListener('input', () => { d.folder = folder.value.trim(); dirty(); });
  const choose = document.createElement('button');
  choose.type = 'button';
  choose.className = 'btn btn-sm';
  choose.innerHTML = `${icon('folder')}Choose…`;
  choose.addEventListener('click', async () => {
    try {
      const out = await api('/api/pick-folder', { method: 'POST', body: { start: d.folder } });
      if (out.path) { d.folder = out.path; folder.value = out.path; dirty(); }
    } catch (err) {
      toast(err.message, 'error');
    }
  });
  folderRow.append(folder, choose);
  folderField.append(folderRow);

  // The sites whose downloads use it, as chips: × takes one off, typing and
  // Enter puts one on (a link pasted in becomes its site).
  const sitesField = optionFieldShell('Sites that use the VPN', 'Downloads from these sites, including their subdomains, use the VPN unless set to Direct.');
  const chips = document.createElement('div');
  chips.className = 'chiprow vpn-sites';
  const paint = () => {
    const nodes = d.sites.map((site) => {
      const chip = document.createElement('span');
      chip.className = 'chip removable';
      chip.textContent = site;
      const x = document.createElement('button');
      x.type = 'button';
      x.className = 'x';
      x.textContent = '×';
      x.setAttribute('aria-label', `Remove ${site}`);
      x.addEventListener('click', () => { d.sites = d.sites.filter((s) => s !== site); paint(); dirty(); });
      chip.append(x);
      return chip;
    });
    const add = document.createElement('input');
    add.className = 'chip-input';
    add.placeholder = '+ add site';
    add.setAttribute('aria-label', 'Add a site');
    const take = () => {
      const items = add.value.split(/[\s,]+/).map(vpnSiteOf).filter(Boolean);
      if (!items.length) return;
      d.sites = [...new Set([...d.sites, ...items])];
      paint();
      dirty();
      chips.querySelector('.chip-input')?.focus();
    };
    add.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ',') { e.preventDefault(); take(); }
    });
    add.addEventListener('blur', take);
    chips.replaceChildren(...nodes, add);
  };
  paint();
  sitesField.append(chips);

  body.append(serverField, folderField, sitesField);
  renderVpnStatus();
}

async function saveVpn() {
  if (!S.vpnDirty || !S.vpnDraft) return null;
  const saved = await api('/api/vpn', { method: 'POST', body: S.vpnDraft });
  S.vpn = saved;
  S.vpnDraft = { enabled: saved.enabled, folder: saved.folder, server: saved.server, sites: [...saved.sites] };
  S.vpnDirty = false;
  renderVpn();
  settingsChanged();
  return saved;
}

/* -------------------------------------------------------------- history */
async function loadHistory() {
  try {
    S.history = await api('/api/history?limit=300');
  } catch (err) {
    toast(err.message, 'error');
    return;
  }
  if (S.state) applyState(S.state);
  renderDownloads();
}

/* The finished rows aria2 forgot, after the live ones, in a box of their own
   so the live rows' incremental updates leave them be. Same shape as a
   download row: tile, name, one line, one action — Open when the file is
   there, Again when it is not. Under Done, the record can be cleared. */
function renderPast(container, rows) {
  const data = S.history;
  const bar = $('#history-bar');
  bar.hidden = S.filter !== 'complete' || !rows.length;
  if (data && !bar.hidden) {
    const s = data.summary || {};
    $('#history-summary').textContent =
      `${rows.length} that aria2 no longer holds · ${s.count || 0} recorded · kept in ${s.file || ''}`;
  }
  if (!S.pastBox) {
    S.pastBox = document.createElement('div');
    S.pastBox.className = 'past-rows';
  }
  if (S.pastBox.parentNode !== container || container.lastElementChild !== S.pastBox) container.append(S.pastBox);
  // Redrawn only when what it shows changed: an open detail keeps its place.
  const signature = JSON.stringify([rows.map((e) => [e.key, e.status, e.file_exists, e.finished_at, S.selection.has(`h:${e.key}`)]),
    S.historyOpen, S.selecting, S.paneGid, WIDE.matches]);
  if (signature === S.pastSignature) return;
  S.pastSignature = signature;
  const host = S.pastBox;
  host.innerHTML = rows.map((e) => {
    const kind = fileKind(e.name || e.key);
    const missing = e.file_exists === false;
    const failed = e.status === 'error';
    // Removed part-way: what is on disk is kept, so it resumes.
    const partway = e.status === 'removed' && e.total && e.completed < e.total;
    const meta = [
      e.isTorrent ? 'Torrent' : '',
      `${fmtBytes(e.completed)}${e.total && e.total !== e.completed ? ` of ${fmtBytes(e.total)}` : ''}`,
      e.finished_at ? new Date(e.finished_at * 1000).toLocaleString() : '',
      e.dir ? escapeHtml(e.dir.replace(/^\/home\/[^/]+/, '~')) : '',
    ].filter(Boolean).join(' · ');
    const key = escapeHtml(e.key);
    const open = S.historyOpen === e.key && !WIDE.matches;
    const current = WIDE.matches && S.paneGid === `h:${e.key}`;
    const primary = open ? '' : failed || missing || partway
      ? (e.url ? `<button class="btn btn-sm" data-hist="readd" data-key="${key}">${icon(partway ? 'play' : 'retry')}${
        failed ? 'Retry' : partway ? 'Resume' : 'Again'}</button>` : '')
      : `<button class="btn btn-sm" data-hist="open" data-key="${key}">${icon('open')}Open</button>`;
    const picked = S.selection.has(`h:${e.key}`);
    return `<article class="dl is-${failed ? 'error' : missing ? 'missing' : 'complete'}${open ? ' is-open' : ''}${picked ? ' is-selected' : ''}${current ? ' is-current' : ''}" data-entry="${key}">
      <div class="dl-main" data-hist="${S.selecting ? 'pick' : 'toggle'}" data-key="${key}">
        ${S.selecting ? `<input type="checkbox" class="dl-pick" tabindex="-1" aria-label="Select"${picked ? ' checked' : ''}>` : ''}
        <span class="dl-tile" aria-hidden="true"><svg class="ico" viewBox="0 0 24 24"><path d="${kind.path}"/></svg></span>
        <div class="dl-body">
          <div class="dl-title"><span class="dl-name" title="${escapeHtml(e.path || e.name || '')}">${escapeHtml(e.name || e.key)}</span>
            <span class="dl-badges">${missing ? '<span class="tag tag-missing">File missing</span>' : ''}</span></div>
          <div class="dl-meta">${failed ? `<span class="err">${escapeHtml(e.error || 'Failed')}</span>` : meta}</div>
        </div>
        <div class="dl-actions"${S.selecting ? ' hidden' : ''}>
          ${primary}
          ${!missing && !failed && !open ? `<button class="btn btn-icon btn-sm" data-hist="folder" data-key="${key}" title="Show in folder" aria-label="Show in folder">${icon('folder')}</button>` : ''}
          ${open ? `<button class="btn btn-icon btn-sm hist-fold" data-hist="toggle" data-key="${key}" title="Fold" aria-label="Fold">${icon('chevron')}</button>`
            : `<button class="btn btn-icon btn-sm btn-danger" data-hist="remove" data-key="${key}" title="Forget this entry" aria-label="Forget this entry">${icon('trash')}</button>`}
        </div>
      </div>
      ${open ? '<div class="hdetail"><p class="hint">Loading…</p></div>' : ''}
    </article>`;
  }).join('');

  const opened = host.querySelector('.dl.is-open');
  if (opened) {
    const entry = rows.find((e) => e.key === S.historyOpen);
    if (entry) fillHistoryDetail(opened.querySelector('.hdetail'), entry);
  }

  for (const btn of $$('[data-hist]', host)) {
    btn.addEventListener('click', async (ev) => {
      const key = btn.dataset.key;
      const what = btn.dataset.hist;
      // Selecting, the row's click ticks it.
      if (what === 'pick') {
        ev.stopPropagation();
        const id = `h:${key}`;
        if (S.selection.has(id)) S.selection.delete(id); else S.selection.add(id);
        renderBulkBar();
        renderDownloads();
        return;
      }
      // A click on the row opens its detail; its own buttons do their own thing.
      if (what === 'toggle') {
        if (ev.target.closest('button') && ev.target.closest('button') !== btn) return;
        ev.stopPropagation();
        if (WIDE.matches) {
          // Beside the list, as a live download's detail is.
          S.paneGid = S.paneGid === `h:${key}` ? '' : `h:${key}`;
          for (const [g, r] of S.rows) r.classList.toggle('is-current', g === S.paneGid);
          renderPane();
        } else {
          S.historyOpen = S.historyOpen === key ? '' : key;
        }
        renderDownloads();
        return;
      }
      ev.stopPropagation();
      try {
        if (what === 'readd') await act('/api/history/readd', { method: 'POST', body: { key } }, 'Added again');
        else if (what === 'open') await act('/api/history/open', { method: 'POST', body: { key, folder: false } });
        else if (what === 'folder') await act('/api/history/open', { method: 'POST', body: { key, folder: true } });
        else await act('/api/history/remove', { method: 'POST', body: { key } });
      } catch { return; }
      if (what === 'readd' || what === 'remove') loadHistory();
    });
  }
}

/* A finished download's detail, under its History row (board 4). A torrent
   lists its files — done, skipped, or no longer on disk — and "Download N
   more" adds it again for the ticked ones, keeping what is there. A one-file
   download shows the file, its link and its folder. */
async function fillHistoryDetail(host, entry) {
  let record;
  try {
    record = await api(`/api/history/${encodeURIComponent(entry.key)}`);
  } catch (err) {
    host.innerHTML = `<p class="hint err">${escapeHtml(err.message)}</p>`;
    return;
  }
  const torrent = Boolean(entry.isTorrent);
  const stopped = entry.status === 'error' || entry.status === 'removed';
  const magnet = record.magnet || (String(record.url || '').startsWith('magnet:') ? record.url : '');
  const folder = entry.dir || String(entry.path || '').replace(/\/[^/]*$/, '');
  const home = (p) => String(p || '').replace(/^\/home\/[^/]+/, '~');
  const files = record.files || [];

  const buttons = [];
  if (torrent) buttons.push(['folder', 'Open folder', 'folder', 'btn btn-sm btn-primary']);
  else if (entry.file_exists !== false) buttons.push(['open', 'Open', 'open', 'btn btn-sm btn-primary']);
  if (!torrent && folder) buttons.push(['folder', 'Show in folder', 'folder', 'btn btn-sm btn-outline']);
  if (torrent && magnet) buttons.push(['copy', 'Copy magnet', 'link', 'btn btn-sm btn-outline']);
  if ((torrent && magnet && files.length) || entry.url) {
    buttons.push(['again', stopped ? 'Resume' : torrent ? 'Download all again' : 'Download again', stopped ? 'play' : 'retry', 'btn btn-sm btn-outline']);
  }
  buttons.push(['forget', 'Forget', 'trash', 'btn btn-sm btn-text btn-danger']);

  let body = '';
  if (!torrent) {
    body += `<dl class="hfacts"><dt>File</dt><dd>${escapeHtml(String(entry.path || entry.name || '').replace(/^.*\//, ''))}</dd>
      <dt>Link</dt><dd class="mono">${escapeHtml(entry.url || '—')}</dd><dt>Folder</dt><dd class="mono">${escapeHtml(home(folder) || '—')}</dd></dl>`;
  }
  if (stopped && entry.total) {
    const pct = Math.floor((entry.completed || 0) / entry.total * 100);
    body += `<div class="hpart"><span class="ft-bar-track"><span class="ft-bar-fill" style="width:${pct}%"></span></span>
      <span class="hint">${pct}% · ${fmtBytes(entry.completed || 0)} of ${fmtBytes(entry.total)}</span></div>`;
  }
  if (torrent && !files.length) {
    body += '<p class="hint">Its file list was not recorded: it finished before this version of the manager kept one.</p>';
  }
  if (torrent && files.length) {
    body += `<div class="htree" data-role="tree"></div>${magnet ? ''
      : '<p class="hint">No magnet link was recorded, so changes here cannot fetch it again.</p>'}`;
  }
  host.innerHTML = `<div class="hactions">${buttons.map(([what, label, ico, cls]) =>
    `<button class="${cls}" data-do="${what}">${icon(ico)}<span>${escapeHtml(label)}</span></button>`).join('')}</div>${body}`;

  const fetchFiles = async (body, ok) => {
    try {
      await act('/api/history/fetch', { method: 'POST', body: { key: entry.key, ...body } }, ok);
      loadHistory();
    } catch { /* the toast said why */ }
  };
  // The same tree a live torrent has: what is on disk is its progress. A
  // changed priority (or "don't download") fetches that choice once the
  // clicks settle, keeping what is there.
  if (torrent && files.length > 1) {
    const levels = Object.fromEntries(files.map((f) => [String(f.index), f.level ?? (f.selected ? 1 : 0)]));
    const notes = Object.fromEntries(files.filter((f) => f.selected && !f.exists).map((f) => [String(f.index), 'not on disk']));
    let timer = 0;
    mountFileTree(host.querySelector('[data-role="tree"]'), {
      files: files.map((f) => ({ index: String(f.index), path: f.path, length: f.length, completedLength: f.exists ? f.completed : 0 })),
      base: entry.dir || '',
      levels,
      notes,
      progress: true,
      onOpen: (path, folder) => act('/api/history/open', { method: 'POST', body: { key: entry.key, file: path, folder: !!folder } }).catch(() => {}),
      menu: popMenu,
      onChange: (next) => {
        clearTimeout(timer);
        timer = setTimeout(() => {
          const wanted = files.filter((f) => Number(next[String(f.index)]) > 0 && !f.exists).length;
          if (wanted && magnet) fetchFiles({ levels: next }, `Fetching ${wanted} file${wanted === 1 ? '' : 's'}`);
        }, 1200);
      },
    });
  }
  for (const btn of host.querySelectorAll('[data-do]')) {
    btn.addEventListener('click', async () => {
      const what = btn.dataset.do;
      try {
        if (what === 'folder') await act('/api/history/open', { method: 'POST', body: { key: entry.key, folder: !torrent } });
        else if (what === 'open') await act('/api/history/open', { method: 'POST', body: { key: entry.key, folder: false } });
        else if (what === 'copy') { await navigator.clipboard.writeText(magnet); toast('Magnet copied', 'ok'); }
        else if (what === 'again') {
          if (torrent && magnet && files.length) await fetchFiles({ indices: files.map((f) => f.index) }, stopped ? 'Resumed' : 'Added again');
          else { await act('/api/history/readd', { method: 'POST', body: { key: entry.key } }, 'Added again'); loadHistory(); }
        } else if (what === 'forget') {
          await act('/api/history/remove', { method: 'POST', body: { key: entry.key } }, 'Forgotten');
          S.historyOpen = '';
          loadHistory();
        }
      } catch { /* the toast said why */ }
    });
  }
}

/* ----------------------------------------------------------------- rules */
const ACTION_LABEL = {
  pause_resume: 'Pause, then resume',
  force_pause_resume: 'Force pause, then resume',
  restart: 'Remove and add again',
  set_option: 'Change its options',
  stop: 'Pause and leave paused',
  move_to_back: 'Move to the back of the queue',
  log_only: 'Only log it',
  extract: 'Extract it',
  run: 'Run a command',
  delete_from_phone: 'Delete it from the phone',
};
const ACTIONS = Object.keys(ACTION_LABEL);
const actionLabel = (value) => ACTION_LABEL[value] || String(value || '').replace(/_/g, ' ');

const getPath = (obj, path) => path.split('.').reduce((node, key) => (node == null ? node : node[key]), obj);
function setPath(obj, path, value) {
  const keys = path.split('.');
  const last = keys.pop();
  let node = obj;
  for (const key of keys) node = node[key] ??= {};
  if (value === '' || value == null) delete node[last];
  else node[last] = value;
}

/* An action reads as one sentence with its values inline, worded as the
   DankBar's editor words it (dms-plugin/lib/Rules.js), so both read alike:
   "When an active download of any kind stays below 50 KiB/s for 3 s, pause,
   then resume it after 1.5 s." The rarer conditions are removable chips. */
const ACTION_WORDS = {
  pause_resume: 'pause, then resume it',
  force_pause_resume: 'force-pause, then resume it',
  restart: 'remove it and add it again',
  set_option: 'change its options',
  stop: 'pause it and leave it paused',
  move_to_back: 'move it to the back of the queue',
  log_only: 'only log it',
  extract: 'extract it',
  run: 'run a command',
  delete_from_phone: 'delete it from the phone',
};
const ACTION_DONE = {
  pause_resume: 'paused and resumed',
  force_pause_resume: 'force-paused and resumed',
  restart: 'removed and added again',
  set_option: 'options changed',
  stop: 'paused',
  move_to_back: 'moved to the back of the queue',
  log_only: 'logged',
  extract: 'extracted',
  run: 'command run',
  delete_from_phone: 'deleted from the phone',
};
const RESUMES = new Set(['pause_resume', 'force_pause_resume']);

// The editor's choices (board 2), worded as the DankBar's (dms-plugin/lib/Rules.js).
const RULE_STATUSES = [['active', 'Active'], ['waiting', 'Queued'], ['paused', 'Paused']];
const RULE_ACTIONS = ['pause_resume', 'force_pause_resume', 'restart', 'set_option', 'stop', 'move_to_back', 'log_only'];
// An action that fires once for a download: when it finishes (the manager's
// internal/finishing), or when it has been copied here from the phone.
const FINISH_ACTIONS = ['extract', 'run', 'log_only'];
const COPIED_ACTIONS = ['delete_from_phone', 'log_only'];
const isCopiedRule = (rule) => rule?.when?.event === 'copied';
const isFinishRule = (rule) => rule?.when?.event === 'finished' || isCopiedRule(rule);
// The file types a finish rule can be limited to, by the sorting lists.
const RULE_KINDS = [['', 'Any'], ['archive', 'Archives'], ['video', 'Video'], ['music', 'Music'], ['image', 'Images']];
const KIND_NOUNS = { archive: 'an archive', video: 'a video', music: 'a music file', image: 'an image' };

// The optional limits, one row each once set:
// [path, label, unit, value it starts at, 'number' | 'text', step]
const RULE_LIMITS = [
  ['when.min_age_seconds', 'Ignore the first', 'seconds after start', 8, 'number', 1],
  ['cooldown_seconds', 'Cooldown', 'seconds between runs', 25, 'number', 1],
  ['max_triggers', 'At most', 'times per download', 5, 'number', 1],
  ['when.min_progress', 'Only after', '% done', 5, 'number', 1],
  ['when.max_progress', 'Only before', '% done', 95, 'number', 1],
  ['when.connections_below', 'Fewer than', 'connections', 2, 'number', 1],
  ['when.name_matches', 'Name matches', 'pattern', '\\.iso$', 'text', 0],
];
const LIMIT_WORDS = {
  'when.min_age_seconds': 'start', cooldown_seconds: 'cooldown', max_triggers: 'times',
  'when.min_progress': 'past %', 'when.max_progress': 'before %', 'when.connections_below': 'connections',
  'when.name_matches': 'name',
};
// What a "change its options" action can set without knowing aria2's names.
const RULE_OPTIONS = {
  'max-download-limit': ['Download limit', 'speed', '2M'],
  'max-upload-limit': ['Upload limit', 'speed', '1M'],
  'max-connection-per-server': ['Connections', 'count', '4'],
};

// Whether a limit is in force; "at most 0 times" is how config.yaml says none.
const limitSet = (rule, path) => !blank(getPath(rule, path)) && !(path === 'max_triggers' && Number(getPath(rule, path)) === 0);

/* What is wrong with an action, field by field ({path: message}); Save waits
   until there is nothing. Same checks as the DankBar's Rules.problems(). */
function ruleProblems(rule, otherNames) {
  const out = {};
  const when = rule.when || {};
  const name = String(rule.name || '').trim();
  if (!name) out.name = 'Give it a name';
  else if (otherNames.includes(name)) out.name = 'Another action has this name';
  if (isFinishRule(rule)) {
    if (rule.action === 'run' && !String(rule.command || '').trim()) out.command = 'Enter a command';
    if (!blank(when.name_matches)) {
      try { new RegExp(when.name_matches); } catch { out['when.name_matches'] = 'Not a valid pattern'; }
    }
    return out;
  }
  if (!(when.statuses || ['active']).length) out['when.statuses'] = 'Pick at least one';
  const speed = blank(when.speed_below) ? when.speed_above : when.speed_below;
  if (!blank(speed) && !(Number(speed) > 0)) out['when.speed'] = 'Must be more than 0';
  if (blank(speed) && blank(when.connections_below)) out['when.speed'] = 'Set a speed, or a connections limit below';
  const count = (path) => {
    const v = getPath(rule, path);
    if (!blank(v) && !(Number.isFinite(Number(v)) && Number(v) >= 0)) out[path] = 'Must be 0 or more';
  };
  count('when.for_seconds');
  if (RESUMES.has(rule.action || 'pause_resume')) count('resume_after_seconds');
  for (const [path, , , , kind] of RULE_LIMITS) if (kind === 'number') count(path);
  for (const path of ['when.min_progress', 'when.max_progress']) {
    if (!out[path] && !blank(getPath(rule, path)) && Number(getPath(rule, path)) > 100) out[path] = 'At most 100';
  }
  if (!blank(when.name_matches)) {
    try { new RegExp(when.name_matches); } catch { out['when.name_matches'] = 'Not a valid pattern'; }
  }
  if (rule.action === 'set_option' && !Object.keys(rule.options || {}).length) out.options = 'Add the option it changes';
  return out;
}

// How many values differ from the saved action ("3 unsaved changes"); one
// not saved yet counts as one. The switch is never counted: it saves at once.
function ruleChangeCount(rule, saved) {
  if (!saved) return 1;
  let n = 0;
  const walk = (a, b) => {
    for (const k of new Set([...Object.keys(a || {}), ...Object.keys(b || {})])) {
      if (k === 'enabled') continue;
      const x = a?.[k];
      const y = b?.[k];
      if (x && y && typeof x === 'object' && typeof y === 'object' && !Array.isArray(x)) walk(x, y);
      else if (JSON.stringify(x ?? null) !== JSON.stringify(y ?? null)) n += 1;
    }
  };
  walk(rule, saved);
  return n;
}

function savedRule(index) {
  const name = S.ruleOrigins[index];
  return name ? JSON.parse(S.rulesSaved || '[]').find((r) => r.name === name) || null : null;
}

const otherRuleNames = (index) => S.rules.filter((r, i) => i !== index).map((r) => String(r.name || '').trim());
const rulesBlocked = () => S.rules.some((r, i) => Object.keys(ruleProblems(r, otherRuleNames(i))).length > 0);

function ruleChanges() {
  const saved = JSON.parse(S.rulesSaved || '[]');
  let n = saved.filter((r) => !S.ruleOrigins.includes(r.name)).length;
  const names = [];
  S.rules.forEach((rule, i) => {
    const c = ruleChangeCount(rule, savedRule(i));
    if (c) names.push(rule.name || 'an action');
    n += c;
  });
  return { n, names };
}
// The empty tab's starting points; each is added and opened in one click.
const RULE_TEMPLATES = [
  { icon: 'speed', title: 'Kick stalled downloads', rule: {
    name: 'Stall kick', enabled: true, description: 'Pause and resume a download that stalls',
    when: { statuses: ['active'], speed_below: 51200, for_seconds: 3, min_age_seconds: 8 },
    action: 'pause_resume', resume_after_seconds: 1.5, cooldown_seconds: 25, max_triggers: 20 } },
  { icon: 'retry', title: 'Restart dead torrents', rule: {
    name: 'Dead torrent', enabled: true, description: 'Start a torrent over when it stops getting data',
    when: { statuses: ['active'], torrent_only: true, speed_below: 1024, for_seconds: 120, min_progress: 5 },
    action: 'restart', cooldown_seconds: 600, max_triggers: 3 } },
  { icon: 'down', title: 'Rotate stalled torrents', rule: {
    name: 'Stalled to back', enabled: true, description: 'Let a waiting torrent have the slot of one that gets no data',
    when: { statuses: ['active'], torrent_only: true, speed_below: 1024, for_seconds: 600 },
    action: 'move_to_back', cooldown_seconds: 60 } },
  { icon: 'zip', title: 'Extract archives when done', rule: {
    name: 'Extract archives', enabled: true, description: 'Extract archives as soon as they finish downloading',
    when: { event: 'finished', kinds: ['archive'] }, action: 'extract', delete_archive: false } },
  { icon: 'phone', title: 'Free up the phone', rule: {
    name: 'Delete from phone', enabled: true, description: 'Delete a download from the phone once it is copied here',
    when: { event: 'copied' }, action: 'delete_from_phone' } },
  { icon: 'down', title: 'Slow down big files', rule: {
    name: 'Slow ISOs', enabled: true, description: 'Keep disk images from taking the whole line',
    when: { statuses: ['active'], name_matches: '\\.iso$', speed_above: 2097152, for_seconds: 5 },
    action: 'set_option', options: { 'max-download-limit': '2M' }, max_triggers: 1 } },
];

const blank = (v) => v === undefined || v === null || v === '';

// What a set_option action sets, in words where the option is a common one.
function optionWords(options) {
  return Object.entries(options).map(([key, value]) => {
    if (key === 'max-download-limit') return `limit it to ${fmtSpeed(parseSize(value) || 0)}`;
    if (key === 'max-upload-limit') return `limit its uploads to ${fmtSpeed(parseSize(value) || 0)}`;
    if (key === 'max-connection-per-server') return `use ${value} connections per server`;
    return `set ${key} = ${value}`;
  }).join(', ');
}

// "Under 50 KiB/s for 3 s → pause, then resume it after 1.5 s"
function ruleSummary(rule) {
  const when = rule.when || {};
  if (isFinishRule(rule)) {
    // "When an archive finishes → extract it, then delete the archive"
    const kind = (when.kinds || [])[0];
    let what = KIND_NOUNS[kind] || (when.torrent_only ? 'a torrent' : when.http_only ? 'a normal download' : 'a download');
    if (kind && when.torrent_only) what += ' from a torrent';
    if (when.name_matches) what += ` named /${when.name_matches}/`;
    let action = ACTION_WORDS[rule.action] || actionLabel(rule.action);
    if (rule.action === 'extract' && rule.delete_archive) action += ', then delete the archive';
    if (rule.action === 'run' && rule.command) action = `run ${rule.command}`;
    return `When ${what} ${isCopiedRule(rule) ? 'is copied from the phone' : 'finishes'} → ${action}`;
  }
  const lead = [];
  if (when.torrent_only) lead.push('Torrents');
  else if (when.http_only) lead.push('Normal downloads');
  if (when.name_matches) lead.push(`named /${when.name_matches}/`);
  let cond = '';
  if (!blank(when.speed_below)) cond = `under ${fmtSpeed(Number(when.speed_below))}`;
  else if (!blank(when.speed_above)) cond = `over ${fmtSpeed(Number(when.speed_above))}`;
  else if (!blank(when.connections_below)) cond = `under ${when.connections_below} connections`;
  if (when.for_seconds) cond += ` for ${when.for_seconds} s`;
  if (when.min_progress) cond += ` past ${when.min_progress}%`;
  let action = rule.action === 'set_option' && Object.keys(rule.options || {}).length
    ? optionWords(rule.options)
    : ACTION_WORDS[rule.action || 'pause_resume'] || actionLabel(rule.action);
  if (RESUMES.has(rule.action || 'pause_resume') && rule.resume_after_seconds) action += ` after ${rule.resume_after_seconds} s`;
  const head = capitalise((lead.length ? `${lead.join(', ')}: ` : '') + cond.trim());
  return `${head || 'Always'} → ${action}`;
}

/* A download's "Actions on this download": one line per action, what it did,
   how often and when last, newest first. Same wording as the DankBar's
   Rules.actionLines(). */
function actionLines(triggers) {
  const groups = new Map();
  for (const t of triggers || []) {
    const key = `${t.rule}|${t.action}`;
    if (!groups.has(key)) groups.set(key, { rule: t.rule, action: t.action, detail: t.detail, count: 0, last: t.ts });
    groups.get(key).count += 1;
  }
  return [...groups.values()].map((g) => {
    let what = ACTION_DONE[g.action] || String(g.action || '').replace(/_/g, ' ');
    if (g.action === 'set_option' && g.detail) {
      const limit = /max-download-limit=([^,]+)/.exec(g.detail);
      what = limit ? `limited to ${fmtSpeed(parseSize(limit[1]) || 0)}` : `set ${g.detail}`;
    }
    if (g.count > 1 || g.action !== 'set_option') what += ` ${g.count}×`;
    const time = new Date(g.last * 1000).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
    return { rule: g.rule, what, when: `${g.count > 1 ? 'last ' : ''}${time}` };
  });
}

/* -------------------------------------------------------- load and save */
async function loadRules() {
  try {
    const data = await api('/api/rules');
    S.rules = data.rules || [];
    S.rulesSaved = JSON.stringify(S.rules);
    S.ruleOrigins = S.rules.map((r) => r.name);
    S.rulesEnabled = !!data.enabled;
    S.speedSource = data.speed_source || 'hybrid';
    $('#rules-master').checked = S.rulesEnabled;
    paintMeasure();
    renderRules();
  } catch (err) {
    toast(err.message, 'error');
  }
}

function paintMeasure() {
  for (const btn of document.querySelectorAll('#rules-measure [data-source]')) {
    btn.setAttribute('aria-pressed', String(btn.dataset.source === S.speedSource));
  }
}

/* Unsaved edits show as a bar with Save and Discard, and only then; it names
   the action when just one changed. */
function rulesChanged() {
  const { n, names } = ruleChanges();
  const blocked = rulesBlocked();
  $('#rules-savebar').hidden = n === 0;
  $('#btn-rules-save').disabled = blocked;
  const what = n === 1 ? '1 unsaved change' : `${n} unsaved changes`;
  $('#rules-dirty').textContent = blocked ? 'Fix the marked fields to save'
    : names.length === 1 ? `${what} to ${names[0]}` : what;
}

/* Leaving unsaved edits asks once: Save, Discard or Keep editing. `then` is
   where it was going, and only happens once the edits are saved or dropped. */
function askLeave({ title, text, blocked, save, discard, then }) {
  document.querySelector('.leave-prompt')?.remove();
  const shade = document.createElement('div');
  shade.className = 'leave-prompt';
  shade.innerHTML = `<div class="card" role="dialog" aria-modal="true" aria-labelledby="leave-title">
    <b id="leave-title">${escapeHtml(title)}</b>
    <span class="hint">${escapeHtml(blocked ? 'Some fields are not valid yet, so they can only be fixed or discarded.' : text)}</span>
    <div class="row"><button class="btn btn-text" data-a="keep">Keep editing</button>
      <button class="btn btn-text" data-a="discard">Discard</button>
      <button class="btn btn-primary" data-a="save"${blocked ? ' disabled' : ''}>Save</button></div></div>`;
  const onKey = (e) => { if (e.key === 'Escape') { e.stopPropagation(); close(); } };
  const close = () => { shade.remove(); document.removeEventListener('keydown', onKey, true); };
  document.addEventListener('keydown', onKey, true);
  shade.addEventListener('click', async (e) => {
    const a = e.target.closest('[data-a]')?.dataset.a;
    if (e.target === shade || a === 'keep') close();
    else if (a === 'discard') { close(); await discard(); then(); }
    else if (a === 'save') { close(); if (await save()) then(); }
  });
  document.body.append(shade);
  shade.querySelector('[data-a="keep"]').focus();
}

function leaveRule(then) {
  const { n, names } = ruleChanges();
  if (!n) { then(); return; }
  askLeave({
    title: names.length === 1 ? `Save changes to ${names[0]}?` : 'Save your changes?',
    text: `${n} unsaved change${n === 1 ? '' : 's'}.`,
    blocked: rulesBlocked(), save: saveRules, discard: discardRules, then,
  });
}

const settingsDirty = () => !$('#settings-savebar').hidden;

function leaveSettings(then) {
  if (!settingsDirty()) { then(); return; }
  askLeave({
    title: 'Save your settings?',
    text: $('#settings-dirty').textContent,
    blocked: false,
    save: async () => { await saveGlobalOptions(); return !settingsDirty(); },
    discard: discardSettings, then,
  });
}

async function saveRules() {
  try {
    const data = await api('/api/rules', { method: 'POST', body: { rules: S.rules } });
    S.rules = data.rules;
    S.rulesSaved = JSON.stringify(S.rules);
    S.ruleOrigins = S.rules.map((r) => r.name);
    toast('Actions saved', 'ok');
    renderRules();
    return true;
  } catch (err) {
    toast(err.message, 'error');
    return false;
  }
}

function discardRules() {
  S.rules = JSON.parse(S.rulesSaved || '[]');
  S.ruleOrigins = S.rules.map((r) => r.name);
  S.openRule = Math.min(S.openRule ?? -1, S.rules.length - 1);
  renderRules();
}

/* The switch on a row saves straight away, like the master switch, and is
   never one of the unsaved edits: the saved copy changes with it. Only an
   action that is not on the manager yet waits for Save with the rest. */
async function setRuleEnabled(index, on) {
  S.rules[index].enabled = on;
  const name = S.ruleOrigins[index];
  if (name) {
    try {
      await api(`/api/rules/${encodeURIComponent(name)}/toggle`, { method: 'POST', body: { enabled: on } });
      const saved = JSON.parse(S.rulesSaved || '[]');
      for (const rule of saved) if (rule.name === name) rule.enabled = on;
      S.rulesSaved = JSON.stringify(saved);
      toast(`${on ? 'On' : 'Off'}: ${name}`, 'ok');
    } catch (err) {
      S.rules[index].enabled = !on;
      toast(err.message, 'error');
    }
  }
  renderRules();
}

function duplicateRule(index) {
  const copy = structuredClone(S.rules[index]);
  copy.name = uniqueRuleName(`${copy.name} copy`);
  S.rules.splice(index + 1, 0, copy);
  S.ruleOrigins.splice(index + 1, 0, '');
  if (S.openRule > index) S.openRule += 1;
  renderRules();
}

function removeRule(index) {
  S.rules.splice(index, 1);
  S.ruleOrigins.splice(index, 1);
  if (S.openRule === index) S.openRule = -1;
  else if (S.openRule > index) S.openRule -= 1;
  renderRules();
}

function uniqueRuleName(base) {
  const names = new Set(S.rules.map((r) => r.name));
  if (!names.has(base)) return base;
  let n = 2;
  while (names.has(`${base} ${n}`)) n += 1;
  return `${base} ${n}`;
}

function addRule(template = RULE_TEMPLATES[0].rule) {
  const rule = structuredClone(template);
  rule.name = uniqueRuleName(rule.name);
  S.rules.push(rule);
  S.ruleOrigins.push('');
  S.openRule = S.rules.length - 1;
  renderRules();
}

/* ------------------------------------------------------------- render */
function renderRules() {
  const host = $('#rules-list');
  host.innerHTML = '';
  if (!S.rules.length) host.append(ruleTemplates());
  S.rules.forEach((rule, index) => host.append(ruleCard(rule, index)));
  paintRuleCount();
  rulesChanged();
}

//: "3 of 4 on", and while the master switch is off, that none run.
function paintRuleCount() {
  $('#rules-list').classList.toggle('dimmed', !S.rulesEnabled);
  const on = S.rules.filter((r) => r.enabled !== false).length;
  $('#rules-count').textContent = S.rules.length
    ? `${on} of ${S.rules.length} on${S.rulesEnabled ? '' : ' · none run while automatic actions are off'}`
    : 'None yet';
}

function ruleTemplates() {
  const box = document.createElement('div');
  box.className = 'card rule-empty';
  box.innerHTML = `<div class="rule-empty-head">${icon('wand')}<b>Let the manager babysit downloads</b>
    <span class="hint">Start from one of these — each opens ready to edit.</span></div>`;
  for (const t of RULE_TEMPLATES) {
    const row = document.createElement('button');
    row.type = 'button';
    row.className = 'rule-template';
    row.innerHTML = `<span class="tile">${icon(t.icon)}</span>
      <span class="text"><b>${escapeHtml(t.title)}</b><span class="hint">${escapeHtml(ruleSummary(t.rule))}</span></span>${icon('add')}`;
    row.addEventListener('click', () => addRule(t.rule));
    box.append(row);
  }
  return box;
}

function ruleCard(rule, index) {
  const open = S.openRule === index;
  const card = document.createElement('div');
  card.className = `rule${rule.enabled === false ? ' disabled' : ''}${open ? ' open' : ''}`;

  const head = document.createElement('div');
  head.className = 'rule-head';
  const { box: toggleBox, input: toggle } = boolSwitch(rule.enabled !== false, false);
  toggleBox.title = 'Action on or off';
  toggle.setAttribute('aria-label', `${rule.name || 'Action'} on or off`);
  toggle.addEventListener('change', () => setRuleEnabled(index, toggle.checked));
  head.append(toggleBox);

  if (open) {
    const label = document.createElement('label');
    label.className = 'rname-wrap';
    label.innerHTML = '<span class="flabel-top">Name</span>';
    const name = document.createElement('input');
    name.className = 'fld rname';
    name.dataset.path = 'name';
    name.value = rule.name || '';
    name.placeholder = 'Name this action';
    name.addEventListener('input', () => { rule.name = name.value.trim(); paintRuleForm(card, rule, index); rulesChanged(); });
    label.append(name, Object.assign(document.createElement('span'), { className: 'rname-msg' }));
    head.append(label,
      mkBtn('code', 'Edit as JSON', () => { S.ruleJson = !S.ruleJson; renderRules(); },
        `btn btn-icon btn-sm${S.ruleJson ? ' on' : ''}`),
      mkBtn('trash', 'Delete action', () => removeRule(index), 'btn btn-icon btn-sm btn-danger'));
  } else {
    // The whole row opens the editor; right-click offers the rest.
    const text = document.createElement('button');
    text.type = 'button';
    text.className = 'rule-fold';
    text.innerHTML = `<span class="rule-name"><b>${escapeHtml(rule.name || 'Unnamed action')}</b>${
      rule.enabled === false ? '<span class="tag tag-off">Off</span>' : ''}</span>
      <span class="hint">${escapeHtml(ruleSummary(rule))}</span>`;
    const openIt = () => leaveRule(() => { S.openRule = index; renderRules(); });
    text.addEventListener('click', openIt);
    card.addEventListener('contextmenu', (e) => {
      e.preventDefault();
      popMenu(e.clientX, e.clientY, [
        ['edit', 'Edit', openIt],
        ['copy', 'Duplicate', () => duplicateRule(index)],
        null,
        ['trash', 'Delete', () => removeRule(index), true],
      ]);
    });
    head.append(text);
  }
  head.append(mkBtn('chevron', open ? 'Fold' : 'Edit', () => leaveRule(() => {
    S.openRule = open ? -1 : index;
    renderRules();
  }), 'btn btn-icon btn-sm rule-chev'));
  card.append(head);
  if (!open) return card;

  const body = document.createElement('div');
  body.className = 'rule-body';
  card.append(body);
  if (S.ruleJson) body.append(ruleJsonEditor(rule, index));
  else body.append(ruleForm(rule, index, card));
  paintRuleForm(card, rule, index);
  return card;
}

/* The action as a form (board 2): labelled groups with the labels in a fixed
   column, every value in a bordered field. A field that differs from the
   saved action gets an accent border and a dot; one that is not valid an
   error border and a line saying why. Typing repaints those marks in place;
   adding or removing a row draws the card again. */
function ruleForm(rule, index, card) {
  const form = document.createElement('div');
  form.className = 'rule-form';
  rule.when ??= {};
  const touch = (structural) => {
    if (structural) { renderRules(); return; }
    paintRuleForm(card, rule, index);
    rulesChanged();
  };
  const set = (path, value, structural) => { setPath(rule, path, value); touch(structural); };
  const asNumber = (text) => {
    const t = String(text).trim();
    return t === '' ? '' : Number.isFinite(Number(t)) ? Number(t) : t;
  };
  const el = (tag, cls, html) => Object.assign(document.createElement(tag), cls ? { className: cls } : {}, html ? { innerHTML: html } : {});

  const group = (title) => {
    const g = el('div', 'rule-group', `<span class="rule-gh">${title}</span>`);
    form.append(g);
    return g;
  };
  // A label, its controls and a dot; under them, what is wrong.
  const row = (g, label, changes, problems, ...controls) => {
    const r = el('div', 'frow');
    r.dataset.changes = changes.join(' ');
    r.dataset.problems = problems.join(' ');
    const ctl = el('div', 'fctl');
    ctl.append(...controls.filter(Boolean), el('span', 'fdot'));
    r.append(el('span', 'flabel', escapeHtml(label)), ctl, el('span', 'fmsg'));
    g.append(r);
    return r;
  };
  const words = (text, cls = 'funit') => el('span', cls, escapeHtml(text));

  const stepper = (path, { step = 1, max = 0, fallback = '' } = {}) => {
    const box = el('div', 'fld fstep');
    box.dataset.path = path;
    const input = el('input');
    input.inputMode = 'decimal';
    input.setAttribute('aria-label', path);
    const now = getPath(rule, path);
    input.value = blank(now) ? fallback : String(now);
    const bump = (by) => {
      let next = Math.max(0, (Number(input.value) || 0) + by);
      if (max) next = Math.min(max, next);
      next = Math.round(next * 100) / 100;
      input.value = String(next);
      set(path, next);
    };
    box.append(mkBtn('remove', 'Less', () => bump(-step), 'step'), input, mkBtn('add', 'More', () => bump(step), 'step'));
    input.addEventListener('input', () => set(path, asNumber(input.value)));
    return box;
  };
  const textField = (path, placeholder, cls = '') => {
    const input = el('input', `fld ftext ${cls}`);
    input.dataset.path = path;
    input.value = String(getPath(rule, path) ?? '');
    input.placeholder = placeholder || '';
    input.addEventListener('input', () => set(path, input.value));
    return input;
  };
  const select = (labels, current, onPick, path, cls = '') => {
    const box = el('div', `fld fsel ${cls}`);
    if (path) box.dataset.path = path;
    const sel = el('select');
    sel.innerHTML = labels.map((l, i) => `<option value="${i}">${escapeHtml(l)}</option>`).join('');
    sel.value = String(current);
    sel.addEventListener('change', () => onPick(Number(sel.value)));
    box.append(sel, el('span', 'farrow', icon('drop')));
    return box;
  };
  // A speed as a number and KiB/s or MiB/s; writes bytes.
  const speedField = (raw, path, onEdit) => {
    const box = el('div', 'fld fspeed');
    box.dataset.path = path;
    const bytes = blank(raw) ? null : parseSize(raw);
    let unit = bytes != null && bytes >= 1048576 ? 1 : 0;
    const factors = [1024, 1048576];
    const input = el('input');
    input.inputMode = 'decimal';
    input.placeholder = 'none';
    input.setAttribute('aria-label', 'Speed');
    input.value = blank(raw) ? '' : bytes == null ? String(raw) : String(Number((bytes / factors[unit]).toFixed(2)));
    const send = () => {
      const t = input.value.trim();
      onEdit(t === '' ? '' : Number.isFinite(Number(t)) ? Math.round(Number(t) * factors[unit]) : t);
    };
    const units = select(['KiB/s', 'MiB/s'], unit, (i) => { unit = i; if (input.value.trim()) send(); });
    units.classList.remove('fld');
    input.addEventListener('input', send);
    box.append(input, el('span', 'fsep'), units);
    return box;
  };

  const finishing = isFinishRule(rule);
  const copied = isCopiedRule(rule);
  // ---- applies to
  const applies = group('Applies to');
  const statuses = rule.when.statuses || ['active'];
  if (!finishing) {
  const chips = el('div', 'fchips');
  for (const [value, label] of RULE_STATUSES) {
    const on = statuses.includes(value);
    const chip = el('button', `fchip${on ? ' on' : ''}`, `${on ? icon('check') : ''}${label}`);
    chip.type = 'button';
    chip.setAttribute('aria-pressed', String(on));
    chip.addEventListener('click', () => {
      rule.when.statuses = RULE_STATUSES.map(([v]) => v).filter((v) => (v === value ? !on : statuses.includes(v)));
      touch(true);
    });
    chips.append(chip);
  }
  row(applies, 'Downloads that are', ['when.statuses'], ['when.statuses'], chips);
  } else {
    // A finished download has no status to pick; its file type instead.
    const current = (rule.when.kinds || [])[0] || '';
    const types = el('div', 'seg seg-sm');
    types.setAttribute('role', 'group');
    types.setAttribute('aria-label', 'File type');
    for (const [value, label] of RULE_KINDS) {
      const btn = el('button', '', label);
      btn.type = 'button';
      btn.setAttribute('aria-pressed', String(value === current));
      btn.addEventListener('click', () => {
        if (value) rule.when.kinds = [value];
        else delete rule.when.kinds;
        touch(true);
      });
      types.append(btn);
    }
    row(applies, 'File type', ['when.kinds'], [], types);
  }
  const kind = rule.when.torrent_only ? 1 : rule.when.http_only ? 2 : 0;
  const seg = el('div', 'seg seg-sm');
  seg.setAttribute('role', 'group');
  seg.setAttribute('aria-label', 'Kind');
  ['Any', 'Torrents', 'Normal'].forEach((label, i) => {
    const btn = el('button', '', label);
    btn.type = 'button';
    btn.setAttribute('aria-pressed', String(i === kind));
    btn.addEventListener('click', () => {
      delete rule.when.torrent_only;
      delete rule.when.http_only;
      if (i === 1) rule.when.torrent_only = true;
      if (i === 2) rule.when.http_only = true;
      touch(true);
    });
    seg.append(btn);
  });
  row(applies, 'Kind', ['when.torrent_only', 'when.http_only'], [], seg);

  // ---- trigger: a speed (or connections) held for a while, or finishing.
  const trigger = group('Trigger');
  const fires = el('div', 'seg seg-sm');
  fires.setAttribute('role', 'group');
  fires.setAttribute('aria-label', 'Trigger type');
  const firesOn = copied ? 2 : finishing ? 1 : 0;
  ['Speed', 'On finish', 'Copied from phone'].forEach((label, i) => {
    const btn = el('button', '', label);
    btn.type = 'button';
    btn.setAttribute('aria-pressed', String(i === firesOn));
    btn.addEventListener('click', () => {
      if (i === firesOn) return;
      // Keep what they share (torrents or not, the name); the rest
      // starts over as the new one's sensible default.
      const keep = {};
      for (const k of ['torrent_only', 'http_only', 'name_matches']) if (k in rule.when) keep[k] = rule.when[k];
      for (const k of ['resume_after_seconds', 'cooldown_seconds', 'max_triggers', 'options', 'delete_archive', 'command']) delete rule[k];
      if (i === 2) {
        rule.when = { event: 'copied', ...keep };
        rule.action = 'delete_from_phone';
      } else if (i === 1) {
        rule.when = { event: 'finished', kinds: ['archive'], ...keep };
        rule.action = 'extract';
      } else {
        rule.when = { statuses: ['active'], speed_below: 51200, for_seconds: 3, ...keep };
        rule.action = 'pause_resume';
        rule.resume_after_seconds = 1.5;
      }
      touch(true);
    });
    fires.append(btn);
  });
  row(trigger, 'Type', ['when.event'], [], fires);
  if (finishing) {
    trigger.append(words(copied
      ? 'Runs once for each phone download, when all its files have arrived on this computer and been checked.'
      : 'Runs once for each download, as soon as it finishes: when aria2 completes it, or when a torrent starts seeding.', 'hint'));
  }
  const above = blank(rule.when.speed_below) && !blank(rule.when.speed_above);
  const speedKey = above ? 'speed_above' : 'speed_below';
  const cmp = select(['below', 'above'], above ? 1 : 0, (i) => {
    const v = rule.when[speedKey];
    delete rule.when.speed_below;
    delete rule.when.speed_above;
    if (!blank(v)) rule.when[i === 1 ? 'speed_above' : 'speed_below'] = v;
    touch(true);
  });
  const speed = speedField(rule.when[speedKey], 'when.speed', (v) => {
    delete rule.when.speed_below;
    delete rule.when.speed_above;
    if (v !== '') rule.when[speedKey] = v;
    touch(false);
  });
  if (!finishing) {
    row(trigger, 'Speed stays', ['when.speed_below', 'when.speed_above'], ['when.speed'], cmp, speed);
    row(trigger, 'For at least', ['when.for_seconds'], ['when.for_seconds'],
      stepper('when.for_seconds', { fallback: '0' }), words('seconds'));
  }

  // ---- then
  const then = group('Then');
  const action = rule.action || 'pause_resume';
  const choices = copied ? COPIED_ACTIONS : finishing ? FINISH_ACTIONS : RULE_ACTIONS;
  row(then, 'Do', ['action'], [],
    select(choices.map(actionLabel), Math.max(0, choices.indexOf(action)), (i) => set('action', choices[i], true), 'action', 'fwide'));
  if (finishing && action === 'extract') {
    const { box, input } = boolSwitch(Boolean(rule.delete_archive), false);
    input.addEventListener('change', () => set('delete_archive', input.checked || ''));
    row(then, 'Archive', ['delete_archive'], [], box, words('Delete after extracting'));
    then.append(words('An archive with a single top-level folder is extracted as that folder; otherwise its files go into a new folder named after it. Password-protected archives are skipped.', 'hint'));
  }
  if (finishing && action === 'run') {
    row(then, 'Command', ['command'], ['command'], textField('command', 'notify-send "Downloaded" {name}', 'fmono fwide'));
    then.append(words('{path}, {dir} and {name} are replaced with the download’s path, folder and name (quoted). They’re also available as ARIA_PATH, ARIA_DIR and ARIA_NAME.', 'hint'));
  }
  if (RESUMES.has(action)) {
    const zero = Number(rule.resume_after_seconds || 0) === 0;
    row(then, 'Resume after', ['resume_after_seconds'], ['resume_after_seconds'],
      stepper('resume_after_seconds', { step: 0.5, fallback: '0' }), words('seconds'),
      zero ? words('0 = straight back', 'funit fwarn') : null);
  }
  if (action === 'set_option') {
    for (const key of Object.keys(rule.options || {})) {
      const known = RULE_OPTIONS[key];
      const path = `options.${key}`;
      let control;
      if (known?.[1] === 'speed') {
        control = speedField(rule.options[key], path, (v) => set(path, v === '' ? '0' : String(v)));
      } else if (known?.[1] === 'count') control = stepper(path, { max: 16 });
      else control = textField(path, 'value', 'fmono');
      const remove = mkBtn('close', `Stop changing ${known ? known[0] : key}`, () => {
        delete rule.options[key];
        touch(true);
      }, 'btn btn-icon btn-sm fremove');
      const r = row(then, known ? known[0] : key, [path], [], control, remove);
      if (!known) r.querySelector('.flabel').classList.add('fmono');
    }
    const add = el('button', 'fadd', `${icon('add')}<span>Add an option</span>`);
    add.type = 'button';
    add.addEventListener('click', () => {
      const r = add.getBoundingClientRect();
      const missing = Object.keys(RULE_OPTIONS).filter((k) => !(k in (rule.options || {})));
      popMenu(r.left, r.bottom + 4, [
        ...missing.map((k) => ['add', RULE_OPTIONS[k][0], () => { rule.options = { ...rule.options, [k]: RULE_OPTIONS[k][2] }; touch(true); }]),
        ['code', 'Other option…', () => {
          const key = el('input', 'fld ftext fmono');
          key.placeholder = 'aria2 option, e.g. split';
          key.addEventListener('change', () => {
            const k = key.value.trim();
            if (k) { rule.options = { ...rule.options, [k]: '' }; touch(true); }
          });
          add.replaceWith(key);
          key.focus();
        }],
      ]);
    });
    row(then, '', [], ['options'], add);
  }

  // ---- limits (a finish rule fires once anyway: only the name is left)
  const limits = group('Limits');
  const available = finishing ? RULE_LIMITS.filter(([path]) => path === 'when.name_matches') : RULE_LIMITS;
  const set_ = available.filter(([path]) => limitSet(rule, path));
  const unset = available.filter(([path]) => !limitSet(rule, path));
  if (!set_.length) limits.append(words(finishing ? 'None. Applies to every matching download.' : 'None. It can run on any download, any number of times.', 'hint'));
  for (const [path, label, unit, , kindOf, step] of set_) {
    const control = kindOf === 'text' ? textField(path, '', 'fmono')
      : stepper(path, { step, max: path.includes('progress') ? 100 : 0 });
    const remove = mkBtn('close', `Remove “${label}”`, () => set(path, '', true), 'btn btn-icon btn-sm fremove');
    row(limits, label, [path], [path], control, words(unit), remove);
  }
  if (unset.length) {
    const add = el('button', 'fadd', `${icon('add')}<span>Add a limit</span><span class="hint">· ${
      escapeHtml(unset.map(([path]) => LIMIT_WORDS[path]).join(', '))}</span>`);
    add.type = 'button';
    add.addEventListener('click', () => {
      const r = add.getBoundingClientRect();
      popMenu(r.left, r.bottom + 4, unset.map(([path, label, unit, start]) => ['add', `${label} · ${unit}`, () => set(path, start, true)]));
    });
    // Under the limit rows it lines up with their controls; with none set it
    // starts at the left, under "None.", with the whole width for its list.
    if (set_.length) row(limits, '', [], [], add);
    else limits.append(add);
  }

  // ---- note
  const note = el('label', 'rule-note-field', '<span class="flabel-top">Note</span>');
  note.append(textField('description', 'What this action is for (optional)'));
  form.append(note);
  return form;
}

// The changed and not-valid marks, repainted after every keystroke.
function paintRuleForm(card, rule, index) {
  const saved = savedRule(index);
  const problems = ruleProblems(rule, otherRuleNames(index));
  const differs = (path) => !!saved && JSON.stringify(getPath(rule, path) ?? null) !== JSON.stringify(getPath(saved, path) ?? null);
  for (const field of card.querySelectorAll('[data-path]')) {
    const path = field.dataset.path;
    const paths = path === 'when.speed' ? ['when.speed_below', 'when.speed_above'] : [path];
    field.classList.toggle('changed', paths.some(differs));
    field.classList.toggle('invalid', !!problems[path]);
  }
  for (const r of card.querySelectorAll('.frow')) {
    r.classList.toggle('changed', r.dataset.changes.split(' ').filter(Boolean).some(differs));
    $('.fmsg', r).textContent = r.dataset.problems.split(' ').map((p) => problems[p]).find(Boolean) || '';
  }
  const nameMsg = card.querySelector('.rname-msg');
  if (nameMsg) nameMsg.textContent = problems.name || '';
}
function ruleJsonEditor(rule, index) {
  const wrap = document.createElement('div');
  wrap.className = 'rule-json';
  const area = document.createElement('textarea');
  area.rows = 14;
  area.spellcheck = false;
  area.value = JSON.stringify(rule, null, 2);
  const problem = document.createElement('span');
  problem.className = 'hint err';
  area.addEventListener('input', () => {
    try {
      S.rules[index] = JSON.parse(area.value);
      problem.textContent = '';
      rulesChanged();
    } catch (err) {
      problem.textContent = `Not valid JSON yet: ${err.message}`;
    }
  });
  wrap.append(area, problem);
  return wrap;
}

/* ------------------------------------------------------------------- log */
function renderLog() {
  const show = S.logShow || 'all';
  const counts = { all: S.events.length, error: 0, rule: 0 };
  for (const e of S.events) if (e.level in counts) counts[e.level] += 1;
  for (const chip of $$('#log-filter [data-show]')) {
    chip.classList.toggle('active', chip.dataset.show === show);
    $('.n', chip).textContent = counts[chip.dataset.show] || '';
  }
  const shown = show === 'all' ? S.events : S.events.filter((e) => e.level === show);
  $('#loglist').innerHTML = shown.map((e) => `
    <div class="logline ${e.level}">
      <time>${fmtTime(e.ts)}</time><span class="lvl">${e.level}</span>
      <span class="msg">${escapeHtml(e.message)}</span>
    </div>`).join('') || `<p class="hint">${show === 'all' ? 'Nothing logged yet.' : 'Nothing of this kind logged.'}</p>`;
  if ($('#tab-settings').classList.contains('active')) buildToc();
}

/* ------------------------------------------------------------- bulk mode */
function setSelecting(on) {
  S.selecting = on;
  if (!on) S.selection.clear();
  // A tick is a tick: no detail stays open while picking.
  if (on) {
    for (const gid of [...S.expanded]) toggleDetail(gid);
    if (S.paneGid) toggleDetail(S.paneGid);
    S.historyOpen = '';
  }
  S.pastSignature = '';
  $('#btn-select').classList.toggle('btn-primary', on);
  $('#btn-select').classList.toggle('btn-outline', !on);
  $('#btn-select').textContent = on ? 'Done' : 'Select';
  $('#bulk-confirm').hidden = true;
  renderBulkBar();
  renderDownloads();
}

function selectedRows() {
  const known = new Map((S.state?.downloads || []).map((d) => [d.gid, d]));
  return [...S.selection].map((gid) => known.get(gid)).filter(Boolean);
}

// Finished ones aria2 forgot are selected as "h:" + key: they can only be
// forgotten, and their files stay.
const selectedPast = () => [...S.selection].filter((id) => id.startsWith('h:')).map((id) => id.slice(2));
const selectedLive = () => [...S.selection].filter((id) => !id.startsWith('h:'));

function renderBulkBar() {
  const bar = $('#bulk-bar');
  bar.hidden = !S.selecting;
  const n = S.selection.size;
  $('#bulk-count').textContent = n === 1 ? '1 selected' : `${n} selected`;
  const live = selectedLive().length;
  $('#bulk-pause').disabled = !live;
  $('#bulk-resume').disabled = !live;
  $('#bulk-remove').disabled = !n;
  $('#bulk-remove').title = live ? 'Remove the selected downloads' : 'Forget the selected entries (files are kept)';
  const visible = visibleDownloads().length + visiblePast().length;
  $('#bulk-all').textContent = n && n >= visible ? 'None' : 'All';
}

async function bulk(action, gids, deleteFiles) {
  if (!gids.length) return null;
  return act('/api/downloads/bulk', {
    method: 'POST',
    body: { action, gids, delete_files: !!deleteFiles, force: true },
  });
}

// Whole files: a finished download, or a torrent still seeding.
const isDone = (d) => d.status === 'complete' || !!d.seeder;

/* Unfinished downloads are cleaned up without asking. Only the finished ones
   in the selection raise the question. */
function askBulkRemove() {
  const rows = selectedRows();
  if (!rows.length) { runBulkRemove(false); return; }
  const finished = rows.filter(isDone);
  if (!finished.length) { runBulkRemove(false); return; }
  const rest = rows.length - finished.length;
  $('#bulk-question').textContent =
    `${finished.length} finished. Keep the files?`
    + (rest ? ` (${rest} unfinished will be cleaned up.)` : '');
  $('#bulk-confirm').hidden = false;
}

async function runBulkRemove(keepFinishedFiles) {
  const rows = selectedRows();
  const finished = rows.filter(isDone).map((d) => d.gid);
  const unfinished = rows.filter((d) => !isDone(d)).map((d) => d.gid);
  $('#bulk-confirm').hidden = true;
  let out = null;
  if (unfinished.length) out = await bulk('remove', unfinished, true);
  if (finished.length) out = await bulk('remove', finished, !keepFinishedFiles);
  if (out && out.message) toast(out.message, 'ok');
  const past = selectedPast();
  for (const key of past) await api('/api/history/remove', { method: 'POST', body: { key } }).catch(() => {});
  if (past.length) toast(past.length === 1 ? 'Forgotten' : `Forgot ${past.length}`, 'ok');
  if (past.length || finished.length) loadHistory();
  S.selection.clear();
  renderBulkBar();
}

/* ------------------------------------------------------------------ wire */
//: One filter, whichever control picked it: a rail entry or a narrow-window chip.
function setFilter(filter) {
  S.filter = filter;
  $$('[data-filter]').forEach((c) => c.classList.toggle('active', c.dataset.filter === filter));
  for (const [, row] of S.rows) row.remove();
  S.rows.clear();
  $('#downloads').innerHTML = '';
  S.pastSignature = '';
  S.selection.clear();
  renderBulkBar();
  renderSortControl();
  renderDownloads();
}

//: Changing tabs leaves unsaved Actions or Settings only by choice.
function switchTab(name, then) {
  const here = document.body.dataset.tab;
  const go = () => { showTab(name); if (then) then(); };
  if (here === 'rules' && name !== 'rules') leaveRule(go);
  else if (here === 'settings' && name !== 'settings') leaveSettings(go);
  else go();
}

function showTab(name) {
  $$('.tab').forEach((t) => t.classList.toggle('active', t.dataset.tab === name));
  $$('.rail [data-tab]').forEach((t) => t.classList.toggle('active', t.dataset.tab === name));
  $$('.rail [data-filter]').forEach((t) => t.classList.toggle('active', name === 'downloads' && t.dataset.filter === S.filter));
  document.body.dataset.tab = name;
  $$('.tabpane').forEach((p) => p.classList.toggle('active', p.id === `tab-${name}`));
  // Offline only the browser extension's card shows: nothing to ask the manager.
  const online = !document.body.classList.contains('offline');
  if (name === 'settings' && online) { loadGlobalOptions(); loadRouting(); loadVpn(); loadPhoneSettings(); renderPhones(); }
  if (name === 'rules') loadRules();
}

/* The details pane's width, dragged by the grip on its left edge and kept
   in this browser; it leaves the list at least 360 px. */
const PANE_DEFAULT = 380;
function setPaneWidth(px, save) {
  const rail = parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--rail')) || 220;
  const width = Math.round(Math.max(300, Math.min(innerWidth - rail - 360, px)));
  document.documentElement.style.setProperty('--pane', `${width}px`);
  if (save) {
    try { localStorage.setItem('aria.paneWidth', String(width)); } catch { /* the width still holds for now */ }
  }
}

function wirePaneGrip() {
  let stored = 0;
  try { stored = Number(localStorage.getItem('aria.paneWidth')) || 0; } catch { /* default width */ }
  if (stored) setPaneWidth(stored, false);
  const grip = $('#pane-grip');
  grip.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    grip.setPointerCapture(e.pointerId);
    grip.classList.add('dragging');
    const move = (ev) => setPaneWidth(innerWidth - ev.clientX, false);
    const up = (ev) => {
      grip.releasePointerCapture(ev.pointerId);
      grip.classList.remove('dragging');
      grip.removeEventListener('pointermove', move);
      grip.removeEventListener('pointerup', up);
      setPaneWidth(innerWidth - ev.clientX, true);
    };
    grip.addEventListener('pointermove', move);
    grip.addEventListener('pointerup', up);
  });
  grip.addEventListener('dblclick', () => setPaneWidth(PANE_DEFAULT, true));
}

function init() {
  wirePaneGrip();
  wirePhone();
  S.addUnits = {
    minSplit: unitInput('size', null, null, 'Default'),
    limit: unitInput('speed', null),
  };
  $('#add-minsplit').append(S.addUnits.minSplit.el);
  $('#add-limit').append(S.addUnits.limit.el);
  setAddMode(S.addMode);
  setSettingsMode(S.settingsMode);

  $$('.tab, .rail [data-tab]').forEach((tab) => tab.addEventListener('click', () => switchTab(tab.dataset.tab)));
  $$('[data-filter]').forEach((chip) => chip.addEventListener('click', () => {
    switchTab('downloads', () => setFilter(chip.dataset.filter));
  }));
  // Closing or reloading the page with unsaved Actions or Settings asks first.
  window.addEventListener('beforeunload', (e) => {
    if (ruleChanges().n || settingsDirty()) { e.preventDefault(); e.returnValue = ''; }
  });
  $('#btn-add-rail').addEventListener('click', openAdd);
  $('#pane-close').addEventListener('click', () => { if (S.paneGid) toggleDetail(S.paneGid); });
  // Crossing the wide/narrow line moves the details between pane and row.
  WIDE.addEventListener('change', () => {
    if (S.paneGid && !WIDE.matches) { const gid = S.paneGid; S.paneGid = ''; renderPane(); toggleDetail(gid); }
    for (const gid of [...S.expanded]) if (WIDE.matches) { toggleDetail(gid); toggleDetail(gid); }
  });
  $('#trouble-ext').hidden = !ExtSettings.available;
  $('#trouble-ext').addEventListener('click', revealExtension);
  $('#ext-back')?.addEventListener('click', () => {
    document.body.classList.remove('ext-only');
    history.replaceState(null, '', location.pathname);
  });
  $('#trouble-retry').addEventListener('click', () => {
    api('/api/state').then(applyState).catch((err) => toast(err.message, 'error'));
  });
  $('#trouble-copy').addEventListener('click', () => {
    navigator.clipboard.writeText($('#trouble-cmd').textContent).then(() => toast('Copied', 'ok'), () => {});
  });
  $('#banner-restart').addEventListener('click', () => post('/api/aria2/restart', null, 'aria2c restarted'));
  $('#banner-log').addEventListener('click', () => revealLog());
  $('#sort-field').addEventListener('change', (e) => setSort(e.target.value));
  $('#sort-dir').addEventListener('click', () => {
    const field = $('#sort-field').value;
    setSort(field, !S.sortDesc);
  });
  renderSortControl();
  $('#btn-history-clear').addEventListener('click', async () => {
    if (!confirm('Forget every recorded download? Files on disk are untouched.')) return;
    if (!confirm('This also clears aria2\'s finished results, so finished and failed rows leave the Downloads list. Continue?')) return;
    const out = await act('/api/history-clear', { method: 'POST' });
    toast(`Cleared ${out.removed} record${out.removed === 1 ? '' : 's'}`
      + (out.purgedAria2Results ? ' and aria2\'s finished results' : ''), 'ok');
    if (out) loadHistory();
  });
  $('#search').addEventListener('input', (e) => { S.search = e.target.value; renderDownloads(); });

  $('#btn-select').addEventListener('click', () => setSelecting(!S.selecting));
  $('#bulk-all').addEventListener('click', () => {
    const visible = [...visibleDownloads().map((d) => d.gid), ...visiblePast().map((e) => `h:${e.key}`)];
    if (S.selection.size >= visible.length) S.selection.clear();
    else for (const id of visible) S.selection.add(id);
    S.pastSignature = '';
    renderBulkBar();
    renderDownloads();
  });
  $('#bulk-pause').addEventListener('click', async () => {
    const out = await bulk('pause', selectedLive(), false);
    if (out?.message) toast(out.message, 'ok');
  });
  $('#bulk-resume').addEventListener('click', async () => {
    const out = await bulk('resume', selectedLive(), false);
    if (out?.message) toast(out.message, 'ok');
  });
  $('#bulk-remove').addEventListener('click', askBulkRemove);
  $('#bulk-cancel').addEventListener('click', () => { $('#bulk-confirm').hidden = true; });
  $('#bulk-keep').addEventListener('click', () => runBulkRemove(true));
  $('#bulk-delete').addEventListener('click', () => runBulkRemove(false));

  $('#btn-add').addEventListener('click', openAdd);
  $('#add-cancel').addEventListener('click', () => $('#add-dialog').close());
  $('#add-uris').addEventListener('input', () => { renderAddFolders(); probeAddLinks(); });
  // A .torrent that holds several files: "Choose torrent files first" is
  // ticked for it, unless it was set by hand in this dialog.
  $('#add-pick-files').addEventListener('change', () => { S.addPickTouched = true; });
  $('#add-file').addEventListener('change', async () => {
    const file = $('#add-file').files[0];
    if (!file || S.addPickTouched || !/\.torrent$/i.test(file.name)) return;
    try {
      // Bencoded: a multi-file torrent's info has a "files" list.
      const text = new TextDecoder('latin1').decode(await file.arrayBuffer());
      $('#add-pick-files').checked = /5:filesl/.test(text);
    } catch { /* unreadable: leave the switch as it is */ }
  });
  $('#add-submit').addEventListener('click', submitAdd);
  $('#add-dialog').addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) submitAdd();
  });
  for (const btn of $$('#add-mode [data-mode]')) btn.addEventListener('click', () => setAddMode(btn.dataset.mode));
  for (const btn of $$('#settings-mode [data-mode]')) btn.addEventListener('click', () => setSettingsMode(btn.dataset.mode));

  $('#btn-flip').addEventListener('click', (e) => pauseResumeAll(e.currentTarget.dataset.mode === 'pause'));
  $('#btn-flip-kind').addEventListener('click', () => {
    const r = $('#btn-flip').getBoundingClientRect();
    popMenu(r.left, r.bottom + 4, [
      'Pause',
      ['pause', 'All downloads', () => pauseResumeAll(true, 'all')],
      ['pause', 'Torrents only', () => pauseResumeAll(true, 'torrent')],
      ['pause', 'Direct links only', () => pauseResumeAll(true, 'direct')],
      null,
      'Resume',
      ['play', 'All downloads', () => pauseResumeAll(false, 'all')],
      ['play', 'Torrents only', () => pauseResumeAll(false, 'torrent')],
      ['play', 'Direct links only', () => pauseResumeAll(false, 'direct')],
    ]);
  });
  $('#btn-session').addEventListener('click', toggleSession);
  $('#btn-slow').addEventListener('click', toggleSlow);
  document.addEventListener('keydown', deleteKey);
  $('#session-resume').addEventListener('click', toggleSession);
  $('#btn-after').addEventListener('click', () => {
    const r = $('#btn-after').getBoundingClientRect();
    const now = S.state?.afterAll?.action || '';
    const mark = (value) => (value === now ? 'check' : 'none');
    popMenu(r.left, r.bottom + 4, [
      'When downloads finish',
      [mark(''), 'Do nothing', () => setAfterAll('')],
      [mark('suspend'), 'Suspend', () => setAfterAll('suspend')],
      [mark('shutdown'), 'Shut down', () => setAfterAll('shutdown')],
    ]);
  });
  $('#after-cancel').addEventListener('click', () => setAfterAll(''));
  // Clearing asks first: one stray click would empty the list.
  $('#btn-purge').addEventListener('click', async () => {
    const count = (S.state?.counts?.stopped || 0) + pastEntries().length;
    if (!confirm(`Clear ${count} finished and failed ${count === 1 ? 'download' : 'downloads'} from the list? Their files stay on disk.`)) return;
    await act('/api/global/purge', { method: 'POST' }, 'Cleared finished and failed');
    loadHistory();
  });

  $('#btn-opt-reload').addEventListener('click', loadGlobalOptions);
  $('#btn-opt-save').addEventListener('click', saveGlobalOptions);
  $('#opt-search').addEventListener('input', applyOptionFilter);
  $('#search-more button').addEventListener('click', () => setSettingsMode('advanced'));
  $('#btn-restart-aria2').addEventListener('click', async () => {
    if (!confirm('Restart aria2c? Active downloads pause and pick up again from the session file.')) return;
    await act('/api/aria2/restart', { method: 'POST' }, 'aria2c restarted');
  });

  for (const btn of document.querySelectorAll('#rules-measure [data-source]')) {
    btn.addEventListener('click', async () => {
      S.speedSource = btn.dataset.source;
      paintMeasure();
      await act('/api/rules', { method: 'POST', body: { speed_source: S.speedSource } },
        `Speed measured by ${btn.textContent.trim()}`);
    });
  }
  $('#btn-rule-add').addEventListener('click', () => addRule());
  $('#btn-rules-save').addEventListener('click', saveRules);
  $('#btn-rules-discard').addEventListener('click', discardRules);
  $('#rules-master').addEventListener('change', async (e) => {
    await act('/api/rules', { method: 'POST', body: { enabled: e.target.checked } },
      e.target.checked ? 'Actions on' : 'Actions off');
  });
  $('#btn-log-clear').addEventListener('click', () => { S.events = []; renderLog(); });
  for (const chip of $$('#log-filter [data-show]')) {
    chip.addEventListener('click', () => { S.logShow = chip.dataset.show; renderLog(); });
  }
  $('#btn-log-copy').addEventListener('click', () => {
    const text = S.events.map((e) => `${fmtDate(e.ts)}  ${e.level.toUpperCase().padEnd(5)}  ${e.message}`).join('\n');
    navigator.clipboard.writeText(text).then(() => toast('Log copied', 'ok'), (err) => toast(err.message, 'error'));
  });
  $('#btn-opt-discard').addEventListener('click', discardSettings);
  // Every edit in the settings tab updates the save bar.
  $('#tab-settings').addEventListener('input', settingsChanged);
  $('#tab-settings').addEventListener('change', settingsChanged);
  window.addEventListener('scroll', () => { if (document.body.dataset.tab === 'settings') spyToc(); }, { passive: true });

  document.addEventListener('keydown', (e) => {
    if (e.key === 'n' && !e.ctrlKey && !e.metaKey && !/^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement.tagName)) {
      e.preventDefault();
      openAdd();
    }
  });

  api('/api/config').then((cfg) => { S.config = cfg; }).catch(() => {});
  api('/api/global/options').then((opts) => { S.globalOptions = opts; }).catch(() => {});
  api('/api/log').then((data) => pushEvents(data.events || [], true)).catch(() => {});
  loadRules().catch(() => {});

  // Opening the manager is looking: the toolbar icon's finished-download dot goes.
  const ext = globalThis.browser || globalThis.chrome;
  ext?.runtime?.sendMessage?.({ type: 'seen' })?.catch?.(() => {});

  // The popup's "Open log" lands here with #log, its torrent button with #add.
  ExtSettings.init(settingsChanged).catch(() => {});
  if (location.hash === '#log') revealLog();
  else if (location.hash === '#extension') revealExtension();
  else if (location.hash === '#rules' || location.hash === '#settings') switchTab(location.hash.slice(1));
  else switchTab('downloads');
  // The toolbar popup's Settings and the old options page land on #extension,
  // also in a manager page that is already open.
  window.addEventListener('hashchange', () => { if (location.hash === '#extension') revealExtension(); });
  // The popup's torrent button, on Firefox: pick the file here, in a tab.
  // An open manager only sees the hash change, so listen for that too.
  const addFromHash = () => {
    if (location.hash !== '#add') return;
    history.replaceState(null, '', location.pathname);
    if (!$('#add-dialog').open) openAdd();
  };
  addFromHash();
  window.addEventListener('hashchange', addFromHash);

  connect();
}

//: Settings, Advanced, scrolled to the event log.
//: Settings → Browser extension; offline, that card alone.
function revealExtension() {
  if (!$('#set-extension')) { switchTab('settings'); return; }
  // Offline the card is all there is: shown from the top, with the header.
  if (document.body.classList.contains('offline')) {
    document.body.classList.add('ext-only');
    switchTab('settings', () => scrollTo(0, 0));
    return;
  }
  switchTab('settings', () => holdInView($('#set-extension')));
}

/* Scrolls to a settings card and keeps it there while the cards above it
   fill in (they load from the manager after the tab opens), until the page
   settles or the reader scrolls themselves. */
function holdInView(card) {
  const body = $('#tab-settings .settings-body');
  const put = () => card.scrollIntoView({ block: 'start' });
  let watch = null;
  const stop = () => {
    watch?.disconnect();
    for (const ev of ['wheel', 'keydown', 'touchstart', 'mousedown']) removeEventListener(ev, stop, true);
  };
  for (const ev of ['wheel', 'keydown', 'touchstart', 'mousedown']) addEventListener(ev, stop, true);
  watch = new ResizeObserver(put);
  watch.observe(body);
  put();
  setTimeout(stop, 3000);
}

function revealLog() {
  switchTab('settings');
  if (S.settingsMode !== 'advanced') setSettingsMode('advanced');
  requestAnimationFrame(() => $('#loglist')?.scrollIntoView({ behavior: 'smooth', block: 'center' }));
}

document.addEventListener('DOMContentLoaded', init);

