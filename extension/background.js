/* Background worker: intercepts the browser's own downloads, serves the
   context menus, and does every request to the manager (so page cookies —
   including HttpOnly ones — can be read through the cookies API). */
'use strict';

// Chrome runs this as a service worker and needs the shared code pulled in;
// Firefox lists both files in manifest background.scripts instead.
if (typeof importScripts === 'function') importScripts('lib/defaults.js', 'lib/common.js', 'lib/present.js', 'lib/link.js');

const RECENT_LIMIT = 20;

// Downloads we cancelled ourselves, so onChanged does not report them as the
// user's own interrupted downloads.
const handedOff = new Set();

/* --------------------------------------------------------- manager health */
/* Interception is destructive: it cancels the browser's own download before
   handing the URL over. If the manager is not there to take it, the user is
   left with no download at all — so nothing is cancelled until we know there is
   somewhere for it to go. The badge poll already talks to the manager every
   30s, so its result is reused rather than adding a probe to every download. */

const health = { ok: null, at: 0 };
const HEALTH_FRESH_MS = 20000;

function noteHealth(ok) {
  health.ok = ok;
  health.at = Date.now();
}

async function managerReachable() {
  if (health.ok !== null && Date.now() - health.at < HEALTH_FRESH_MS) return health.ok;
  try {
    await request('/api/intake/ping');
    noteHealth(true);
  } catch {
    noteHealth(false);
  }
  return health.ok;
}

/* ----------------------------------------------------------------- notify */
function notify(message, isError) {
  api.notifications.create({
    type: 'basic',
    iconUrl: api.runtime.getURL('icons/icon-128.png'),
    title: isError ? 'Aria Download Manager: not added' : 'Aria Download Manager',
    message: String(message).slice(0, 300),
  });
}

//: `action`, when given, puts one button on the page toast:
//: {label, kind: 'manager'} opens the manager, {label, kind: 'browser', url}
//: hands the link back to the browser.
async function report(settings, message, isError, tabId, action) {
  if (isError ? settings.notifyErrors === false : !settings.notify) return;
  // Prefer an in-page toast when the action came from a tab: it is quieter and
  // lands where the user is looking.
  if (settings.pageToasts && tabId !== undefined && tabId !== null) {
    try {
      await api.tabs.sendMessage(tabId, { type: 'toast', message, kind: isError ? 'error' : 'ok', action: action || null });
      return;
    } catch { /* no content script in that tab — fall through */ }
  }
  // A success is not worth a system notification unless asked for: the icon
  // has already animated (pulseIcon).
  if (!isError && !settings.notifySystem) return;
  notify(message, isError);
}

/* ---------------------------------------------------------- video sniffer */
/* A modern player never puts a downloadable URL in the page: it fetches an HLS
   or DASH manifest and feeds segments to the <video> element through Media
   Source Extensions, so video.src is a blob: handle to a buffer in memory. The
   manifest is still plainly visible on the network, though, and it is a
   published list of every quality the site will serve. So: watch the traffic,
   not the DOM. Observation only: nothing is blocked here. */

const MANIFEST_RE = /\.(m3u8|m3u|mpd)(\?|#|$)/i;
const DIRECT_RE = /\.(mp4|webm|mkv|mov|m4v|flv)(\?|#|$)/i;
// Segments are the *parts* a manifest lists. There can be thousands of them and
// none is worth downloading alone, so they never enter the registry.
const SEGMENT_RE = /\.(ts|m4s|aac|vtt|key)(\?|#|$)/i;

const MANIFEST_TYPES = new Set([
  'application/vnd.apple.mpegurl', 'application/x-mpegurl',
  'audio/mpegurl', 'audio/x-mpegurl', 'application/dash+xml',
]);
const DIRECT_TYPES = /^video\/(mp4|webm|x-matroska|quicktime|x-flv)/i;

// A progressive file this small is page furniture — a loading spinner, an
// animated logo, a looping background — never a video anyone came for.
const DIRECT_MIN_BYTES = 2 * 1024 * 1024;

const CANDIDATES_PER_TAB = 12;
// A webRequest listener cannot await, so the settings it needs are kept warm.
let snifferSettings = null;
loadSettings().then((s) => { snifferSettings = s; });
api.storage.onChanged.addListener(() => { loadSettings().then((s) => { snifferSettings = s; }); });
// tabId -> Map(url -> {url, contentType, kind, title, ts})
const seenMedia = new Map();

function classify(url, contentType) {
  const base = (contentType || '').split(';')[0].trim().toLowerCase();
  if (MANIFEST_TYPES.has(base)) return base === 'application/dash+xml' ? 'dash' : 'hls';
  if (DIRECT_TYPES.test(base)) return 'direct';
  if (SEGMENT_RE.test(url)) return '';
  if (MANIFEST_RE.test(url)) return /\.mpd(\?|#|$)/i.test(url) ? 'dash' : 'hls';
  if (DIRECT_RE.test(url)) return 'direct';
  return '';
}

// Full size of the resource, or 0 when unknown. A player that only probes the
// first bytes gets a 206 whose Content-Length is the slice, not the file, so the
// total after the slash in Content-Range is the number that counts.
function resourceSize(details, headers) {
  const get = (name) => {
    const h = headers.find((x) => x.name.toLowerCase() === name);
    return h ? h.value : '';
  };
  const range = /\/(\d+)\s*$/.exec(get('content-range'));
  if (range) return Number(range[1]);
  if (details.statusCode === 206) return 0;
  return Number(get('content-length')) || 0;
}

function noteMedia(tabId, url, contentType, kind) {
  if (tabId === undefined || tabId < 0) return;
  let jar = seenMedia.get(tabId);
  if (!jar) { jar = new Map(); seenMedia.set(tabId, jar); }
  // A live playlist is re-fetched every few seconds; keying by URL keeps one
  // entry rather than a scrolling wall of the same stream.
  if (!jar.has(url)) {
    jar.set(url, { url, contentType: contentType || '', kind, ts: Date.now() });
    while (jar.size > CANDIDATES_PER_TAB) jar.delete(jar.keys().next().value);
  }
  updateVideoBadge(tabId, jar);
}

// The page gets the URLs, not just a count, so it can tell a <video> playing
// one of them apart from an unrelated one that happens to be on screen.
function updateVideoBadge(tabId, jar) {
  const candidates = [...jar.values()].map(({ url, kind }) => ({ url, kind }));
  api.tabs.sendMessage(tabId, { type: 'videoFound', count: jar.size, candidates })
    .catch(() => { /* no content script in that tab */ });
}

let snifferStarted = false;

function startSniffer() {
  if (snifferStarted) return;
  if (!api.webRequest || !api.webRequest.onHeadersReceived) return;
  snifferStarted = true;
  api.webRequest.onHeadersReceived.addListener(
    (details) => {
      if (!snifferSettings || !snifferSettings.enabled) return;
      if (snifferSettings.videoSniffer === false) return;
      // documentUrl is the page the request belongs to, which is what an
      // exclusion by domain is really about — the stream itself usually comes
      // from a CDN on an unrelated host.
      if (isBlocked(snifferSettings, details.url, details.documentUrl || details.originUrl)) return;
      const headers = details.responseHeaders || [];
      const header = headers.find((h) => h.name.toLowerCase() === 'content-type');
      const kind = classify(details.url, header && header.value);
      if (!kind) return;
      if (kind === 'direct') {
        const size = resourceSize(details, headers);
        if (size && size < DIRECT_MIN_BYTES) return;
      }
      noteMedia(details.tabId, details.url, header && header.value, kind);
    },
    { urls: ['http://*/*', 'https://*/*'] },
    ['responseHeaders'],
  );

  // A page navigation makes everything gathered for the old page irrelevant.
  api.webRequest.onBeforeRequest.addListener(
    (details) => {
      if (details.type === 'main_frame') seenMedia.delete(details.tabId);
    },
    { urls: ['http://*/*', 'https://*/*'], types: ['main_frame'] },
  );
}

api.tabs.onRemoved.addListener((tabId) => seenMedia.delete(tabId));

function candidatesFor(tabId) {
  const jar = seenMedia.get(tabId);
  if (!jar) return [];
  // Manifests first: they carry a quality choice, a progressive file does not.
  const rank = { hls: 0, dash: 0, direct: 1 };
  return [...jar.values()].sort((a, b) => (rank[a.kind] - rank[b.kind]) || (b.ts - a.ts));
}

/* ------------------------------------------------------- manager handoff */
/* The manager does the work: it fetches the manifest, reads the qualities out
   of it, and runs the download. The extension's job is only to say which URL,
   with which credentials — which is the part only the browser knows. */

async function videoContext(candidate, sender) {
  const pageUrl = (sender.tab && sender.tab.url) || '';
  return {
    url: candidate.url,
    content_type: candidate.contentType || '',
    referer: pageUrl || undefined,
    // Read through the cookies API rather than document.cookie so HttpOnly
    // session cookies come too — without them a members-only stream probes as
    // an error page with no variants in it.
    cookie: (await cookieHeaderFor(candidate.url)) || undefined,
    user_agent: navigator.userAgent,
  };
}

async function probeVideo(candidate, sender) {
  try {
    const body = await videoContext(candidate, sender);
    body.title = candidate.title || (sender.tab && sender.tab.title) || '';
    const out = await request('/api/media/probe', body);
    return { ok: true, probe: out };
  } catch (err) {
    return { ok: false, error: err.message };
  }
}

async function downloadVideo(message, sender, tabId) {
  const settings = await loadSettings();
  try {
    const body = await videoContext(message.candidate, sender);
    body.title = message.title || (sender.tab && sender.tab.title) || '';
    body.variant = message.variant || undefined;
    body.variant_id = message.variantId || undefined;
    if (settings.dir) body.dir = settings.dir;
    const out = await request('/api/media/download', body);
    pulseIcon();
    const label = out.kind === 'stream'
      ? `Downloading ${out.job.name}`
      : 'Video added';
    await report(settings, label, false, tabId);
    await refreshBadge();
    return { ok: true, result: out };
  } catch (err) {
    await report(settings, `Could not add the video: ${err.message}`, true, tabId);
    return { ok: false, error: err.message };
  }
}

/* ------------------------------------------------------------- cookie jar */
async function cookieHeaderFor(url) {
  try {
    const jar = await api.cookies.getAll({ url });
    return (jar || []).map((c) => `${c.name}=${c.value}`).join('; ');
  } catch {
    return '';
  }
}

/* ------------------------------------------------------------------ intake */
async function buildPayload(settings, item) {
  const url = item.url;
  if (!isFetchable(url)) throw new Error('that link is not something aria2 can fetch');
  return {
    url,
    // Only a name that is known: the browser's, the link's download="…", or
    // the server's from a probe. The last part of the URL is not one
    // (/file?id=3, /dl/cd): sent as the name, it would override the name the
    // server gives, which aria2 otherwise uses.
    filename: item.filename || (item.downloadAttr ? filenameFromUrl(url, item.downloadAttr) : ''),
    referer: item.referer || '',
    // From the cookie store, for the file's own URL: document.cookie would be
    // the wrong site's (the page, not the file host) and miss HttpOnly ones.
    cookie: await cookieHeaderFor(url),
    userAgent: navigator.userAgent,
    dir: settings.dir || null,
    paused: !!settings.paused,
    source: item.source || hostOf(item.referer || url) || 'extension',
    // A right-click "Download on …": that device, whatever "Send downloads to"
    // says ('local' is this computer). Unset: the manager decides.
    target: item.target || null,
  };
}

async function sendToManager(settings, item, tabId) {
  const url = item.url;
  const payload = await buildPayload(settings, item);
  await request('/api/intake/add', payload);
  pulseIcon();
  await remember(payload.filename || url);
  return payload.filename || url;
}

async function remember(name) {
  const { recent = [] } = await api.storage.local.get({ recent: [] });
  recent.unshift({ name, at: Date.now() });
  await api.storage.local.set({ recent: recent.slice(0, RECENT_LIMIT) });
}

/* ------------------------------------------------------- download dialog */
/* With "Show a download dialog" on, a caught download opens a small window
   (dialog.html) instead of being queued. The window holds the details the
   background gathered — cookies included, which only this side can read — and
   does the rest itself: probing the link, adding it, and for a torrent,
   fetching its file list so files and priorities can be chosen first. */
const dialogStore = api.storage.session || api.storage.local;

async function openDialog(settings, item) {
  const payload = await buildPayload(settings, item);
  // The dialog shows a name from the start; it asks the server for the real
  // one when this is only the URL's (nameGuessed).
  payload.filename = payload.filename || filenameFromUrl(item.url, item.downloadAttr);
  payload.size = item.size > 0 ? item.size : null;
  payload.mime = item.mime || '';
  payload.fromBrowser = !!item.fromBrowser;
  // The browser's own download, held paused while the dialog decides.
  payload.browserId = item.browserId ?? null;
  // Only guessed from the URL: the server's own name (the probe) is better.
  payload.nameGuessed = !item.filename && !item.downloadAttr;
  // Already looked at on the way here: the dialog need not ask the site again.
  payload.probe = item.probe || null;
  const id = `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 8)}`;
  await dialogStore.set({ [`dialog:${id}`]: payload });
  // Compact to start with: the dialog fits its height to what it shows.
  const width = 640;
  const height = 360;
  const place = {};
  try {
    // Centred over the window the download came from.
    const parent = await api.windows.getLastFocused();
    if (parent && parent.width) {
      place.left = Math.max(0, Math.round(parent.left + (parent.width - width) / 2));
      place.top = Math.max(0, Math.round(parent.top + (parent.height - height) / 3));
    }
  } catch { /* let the browser place it */ }
  await api.windows.create({
    url: api.runtime.getURL(`dialog.html#${id}`), type: 'popup', width, height, ...place,
  });
}

async function sendOne(item, tabId) {
  const settings = await loadSettings();
  if (settings.askBeforeDownload && !item.noDialog) {
    try {
      await openDialog(settings, item);
      return { ok: true, dialog: true };
    } catch (err) {
      // No window could be opened: queue it as if the dialog were off.
      console.warn('download dialog failed, sending directly', err);
    }
  }
  try {
    const name = await sendToManager(settings, item, tabId);
    await report(settings, `Sent to Aria · ${name}`, false, tabId, { label: 'Open', kind: 'manager' });
    refreshBadge();
    return { ok: true };
  } catch (err) {
    await report(settings, `Not added — ${err.message}`, true, tabId,
      /^https?:/i.test(item.url || '') ? { label: 'Let the browser', kind: 'browser', url: item.url } : null);
    return { ok: false, error: err.message };
  }
}

async function sendMany(urls, context, tabId) {
  const settings = await loadSettings();
  if (!urls.length) {
    await report(settings, 'No links to add here.', true, tabId);
    return { ok: false };
  }
  // Cookies belong to the host a file is on, and one batch can span several
  // hosts, so each host's links go as their own batch with that host's cookies.
  const byHost = new Map();
  for (const url of urls) {
    const host = hostOf(url);
    if (!byHost.has(host)) byHost.set(host, []);
    byHost.get(host).push(url);
  }
  try {
    for (const group of byHost.values()) {
      await request('/api/intake/add', {
        urls: group,
        referer: context.referer || '',
        cookie: await cookieHeaderFor(group[0]),
        userAgent: navigator.userAgent,
        dir: settings.dir || null,
        paused: !!settings.paused,
        source: hostOf(context.referer || group[0]) || 'extension',
        target: context.target || null,
      });
    }
    pulseIcon();
    await remember(`${urls.length} links`);
    await report(settings, `Sent to Aria · ${urls.length} link${urls.length === 1 ? '' : 's'}`, false, tabId,
      { label: 'Open', kind: 'manager' });
    refreshBadge();
    return { ok: true, count: urls.length };
  } catch (err) {
    await report(settings, err.message, true, tabId);
    return { ok: false, error: err.message };
  }
}

/* ------------------------------------------- browser downloads → aria2c */
// Settings kept in memory, so a new download is held without first waiting on
// storage: a small file can finish in the browser in that time.
let interceptSettings = null;
api.storage.onChanged.addListener(() => { interceptSettings = null; });
async function settingsNow() {
  if (!interceptSettings) interceptSettings = await loadSettings();
  return interceptSettings;
}

// Hold the browser's download: paused if it is still running, or noted as
// already finished (a small file can be done before this runs). Either way it
// can still be kept for the browser, or dropped once the manager has it.
async function holdBrowserDownload(id) {
  try {
    await api.downloads.pause(id);
    return 'held';
  } catch { /* finished, failed, or not pausable */ }
  try {
    const [found] = await api.downloads.search({ id });
    if (found && found.state === 'complete') return 'finished';
  } catch { /* gone */ }
  return '';
}

api.downloads.onCreated.addListener(async (item) => {
  const settings = await settingsNow();
  if (!settings.enabled) return;                      // master switch is off
  if (!settings.intercept) return;
  if (!/^https?:/i.test(item.url || '')) return;      // blob:/data: stay local
  // Both hosts count: the file's own, and the page that asked for it.
  if (isBlocked(settings, item.url, item.referrer)) return;
  if (item.byExtensionId && item.byExtensionId === api.runtime.id) return;
  // Torrents switched off: leave .torrent files to the browser / torrent client.
  if (!settings.captureMagnets && isTorrentFile(item.url, item.filename, item.mime)) return;
  if (settings.minSizeMB > 0 && item.totalBytes > 0
      && item.totalBytes < settings.minSizeMB * 1024 * 1024) {
    return;
  }

  // Hold it before anything slow, so it cannot quietly finish in the browser
  // as well. Some sites only give the file to the browser and answer the
  // manager with a web page (MediaFire's captcha, a login, a link good for
  // one request): held, it can carry on in the browser untouched.
  handedOff.add(item.id);
  const hold = await holdBrowserDownload(item.id);
  const keepInBrowser = async () => {
    if (hold === 'held') await resumeInBrowser(item.id, item.url, item.referrer);
    handedOff.delete(item.id);
  };

  // Taking a download away from the browser and then finding nowhere to put
  // it loses the download: with the manager not answering, the browser keeps it.
  if (!(await managerReachable())) {
    await keepInBrowser();
    if (settings.notifyErrors !== false) {
      notify('The manager is not running, so the browser is downloading this itself.', false);
    }
    return;
  }

  // Chromium has no name for it yet at this point; Firefox has the server's.
  let name = item.filename ? item.filename.split(/[\\/]/).pop() : '';

  if (settings.askBeforeDownload) {
    // The dialog decides: it drops this one, or lets the browser keep it.
    const opened = await sendOne({
      url: item.url, filename: name, referer: item.referrer || '',
      source: hostOf(item.referrer || item.url), size: item.totalBytes, mime: item.mime,
      fromBrowser: true, browserId: hold ? item.id : null,
    }, undefined);
    if (!opened.dialog) {
      // No window could open, so sendOne queued it directly (or failed to).
      if (opened.ok) await dropBrowserDownload(item.id);
      else await keepInBrowser();
      handedOff.delete(item.id);
    }
    return;
  }

  // Ask the manager to look at the link: the server's name for the file, and
  // whether it gets a web page, or a refusal, where the browser got a file.
  const probe = await probeLink(item);
  if (hold && probe && (pageInsteadOfFile(name, item.mime, probe) || refusedLink(probe))) {
    await keepInBrowser();
    if (settings.notifyErrors !== false) {
      notify(`${name || probe.name || 'This file'}: the site only gives it to the browser, so the browser is downloading it.`, false);
    }
    return;
  }
  // The server's name, when it answered: a probe that failed only has the
  // URL's last part, which aria2 would beat with the server's own name.
  if (!name && probe && probe.name && !probe.error) name = probe.name;

  const result = await sendOne({
    url: item.url,
    filename: name,
    referer: item.referrer || '',
    source: hostOf(item.referrer || item.url),
    size: item.totalBytes,
    mime: item.mime,
    fromBrowser: true,
    noDialog: true,
  }, undefined);

  if (result.ok) {
    // The manager has it: the browser's copy goes, finished or not.
    await dropBrowserDownload(item.id);
  } else if (hold) {
    // The manager answered the ping and then failed anyway: the browser
    // carries on with what it has.
    noteHealth(false);
    await keepInBrowser();
    notify(`The manager could not take ${name || item.url}. The browser is downloading it instead.`, true);
  } else {
    noteHealth(false);
    try {
      await api.downloads.download({ url: item.url });
      notify(`The manager could not take ${name || item.url}. The browser is downloading it instead.`, true);
    } catch (err) {
      notify(`Could not hand off ${name || item.url}: ${result.error}`, true);
    }
  }
  handedOff.delete(item.id);
});

// Take the browser's own copy away: cancelled if still running, its file
// deleted if it had already finished, and off its list either way.
async function dropBrowserDownload(id) {
  let finished = false;
  try {
    const [found] = await api.downloads.search({ id });
    finished = !!found && found.state === 'complete';
  } catch { /* gone */ }
  if (finished) {
    try {
      await api.downloads.removeFile(id);
    } catch { /* already gone from disk */ }
  } else {
    try {
      await api.downloads.cancel(id);
    } catch { /* finished meanwhile — carry on and queue it anyway */ }
  }
  try {
    await api.downloads.erase({ id });
  } catch { /* leaving the row is harmless */ }
}

// Let the browser finish what it started; start it afresh if it cannot resume.
async function resumeInBrowser(id, url, referer) {
  if (id !== null && id !== undefined) {
    try {
      const [found] = await api.downloads.search({ id });
      if (found && found.state === 'complete') return;  // the browser has it already
    } catch { /* gone: start afresh below */ }
    try {
      await api.downloads.resume(id);
      return;
    } catch { /* not resumable: fall through to a fresh download */ }
    await dropBrowserDownload(id);
  }
  if (HOLDS_RESPONSES && /^https?:/i.test(referer || '')) {
    // Firefox takes the page along; Chromium refuses that header.
    try {
      await api.downloads.download({ url, headers: [{ name: 'Referer', value: referer }] });
      return;
    } catch { /* without it, then */ }
  }
  await api.downloads.download({ url });
}

// What the manager gets for this link (its name, size, whether it is a web
// page), or null when it could not look.
async function probeLink(item) {
  const last = recentProbes.get(item.url);
  if (last && Date.now() - last.at < PROBE_FRESH_MS) return last.probe;
  try {
    const probe = await request('/api/intake/probe', {
      url: item.url,
      referer: item.referrer || null,
      cookie: (await cookieHeaderFor(item.url)) || null,
      userAgent: navigator.userAgent,
    });
    for (const [url, seen] of recentProbes) if (Date.now() - seen.at > PROBE_FRESH_MS) recentProbes.delete(url);
    recentProbes.set(item.url, { probe, at: Date.now() });
    return probe;
  } catch {
    return null;
  }
}

// A response let through after a look becomes a browser download a moment
// later: one look serves both.
const recentProbes = new Map();
const PROBE_FRESH_MS = 15000;

// The site turns the manager away from a file it gave the browser.
const refusedLink = (probe) => [401, 403, 404, 410].includes(Number(probe.status));

/* ------------------------------------ Firefox: caught before it downloads */
/* Once a download exists, Firefox has already opened its downloads panel for
   it. Firefox (not Chromium) lets an extension hold a response, so one that is
   plainly a file is handed to the manager while only its headers are in, and
   cancelled once the manager has it: Firefox never starts a download at all.
   Whatever the manager cannot take (it is not running, the site refuses it or
   gives it a web page, a form's answer) or Firefox may show goes through untouched, and the listener above deals
   with the download as it always has. */
const HOLDS_RESPONSES = typeof api.runtime.getBrowserInfo === 'function';
const HOLD_MS = 8000;

// What Firefox may show in a tab instead of downloading. Every other
// application/… type is a file, whatever a server calls it (an ISO alone goes by
// x-iso9660-image, x-cd-image, vnd.efi.iso…). The rest (text, images, media)
// counts only when the server says "attachment".
const SHOWN_TYPES = /^application\/(?:pdf|json|xml|xhtml\+xml|.+\+(?:xml|json)|(?:x-)?(?:java|ecma)script|ogg|wasm|http-index-format|x-unknown-content-type)$/i;
const isFileType = (mime) => /^application\/./i.test(mime) && !SHOWN_TYPES.test(mime);

function responseFile(details) {
  const get = (name) => {
    const h = (details.responseHeaders || []).find((x) => x.name.toLowerCase() === name);
    return (h && h.value) || '';
  };
  const mime = get('content-type').split(';')[0].trim();
  const attached = /^\s*attachment\b/i.test(get('content-disposition'));
  if (!attached) {
    if (!isFileType(mime)) return null;
    // Firefox opens a PDF in its viewer even when it comes as plain bytes.
    if (/\.pdf$/i.test(filenameFromUrl(details.url)) || /\.pdf\b/i.test(get('content-disposition'))) return null;
  }
  return { mime, size: Number(get('content-length')) || -1, name: attachedName(get('content-disposition')) };
}

// The file name in a Content-Disposition, or ''.
function attachedName(value) {
  const coded = /filename\*\s*=\s*utf-8'[^']*'([^;]+)/i.exec(value);
  if (coded) {
    try { return decodeURIComponent(coded[1].trim()).split(/[\\/]/).pop(); } catch { /* the plain one, then */ }
  }
  const plain = /filename\s*=\s*(?:"([^"]*)"|([^;]+))/i.exec(value);
  return plain ? (plain[1] ?? plain[2]).trim().split(/[\\/]/).pop() : '';
}

// Tabs a link opened that have shown nothing yet: one opened only for a file
// closes with it, as Firefox does for its own downloads.
const blankTabs = new Set();

async function takeResponse(details) {
  if (details.method !== 'GET' || details.statusCode !== 200) return {};
  const file = responseFile(details);
  if (!file) return {};
  const settings = await settingsNow();
  if (!settings.enabled || !settings.intercept) return {};
  const from = details.originUrl || details.documentUrl || '';
  const page = /^https?:/i.test(from) ? from : '';
  if (isBlocked(settings, details.url, page)) return {};
  if (!settings.captureMagnets && isTorrentFile(details.url, '', file.mime)) return {};
  if (settings.minSizeMB > 0 && file.size > 0 && file.size < settings.minSizeMB * 1024 * 1024) return {};
  if (!(await managerReachable())) return {};

  const probe = await Promise.race([
    probeLink({ url: details.url, referrer: page }),
    new Promise((resolve) => { setTimeout(resolve, HOLD_MS, null); }),
  ]);
  // Only a clear "not for you" leaves it to Firefox. A site too slow to say
  // is no reason to: the manager gets the link then too, as it always has.
  const name = file.name || (probe && !probe.error && probe.name) || filenameFromUrl(details.url);
  if (probe && (refusedLink(probe) || pageInsteadOfFile(name, file.mime, probe))) return {};
  if (!settings.captureMagnets && ((probe && probe.kind === 'torrent') || isTorrentFile(details.url, name, file.mime))) return {};

  const item = {
    url: details.url, filename: name, referer: page, source: hostOf(page || details.url),
    size: file.size, mime: file.mime, fromBrowser: true, probe,
  };
  try {
    if (settings.askBeforeDownload) {
      await openDialog(settings, item);
    } else {
      const added = await sendToManager(settings, item);
      report(settings, `Sent to Aria · ${added}`, false, details.tabId, { label: 'Open', kind: 'manager' });
      refreshBadge();
    }
  } catch (err) {
    console.warn('not taken before the download, leaving it to the download listener', err);
    return {};
  }
  if (details.type === 'main_frame' && blankTabs.delete(details.tabId)) {
    api.tabs.remove(details.tabId).catch(() => {});
  }
  return { cancel: true };
}

if (HOLDS_RESPONSES) {
  api.webRequest.onHeadersReceived.addListener(
    (details) => takeResponse(details).catch(() => ({})),
    { urls: ['http://*/*', 'https://*/*'], types: ['main_frame', 'sub_frame'] },
    ['blocking', 'responseHeaders'],
  );
  api.webNavigation.onCreatedNavigationTarget.addListener((details) => { blankTabs.add(details.tabId); });
  api.webNavigation.onCommitted.addListener((details) => {
    if (details.frameId === 0 && details.url !== 'about:blank') blankTabs.delete(details.tabId);
  });
  api.tabs.onRemoved.addListener((tabId) => blankTabs.delete(tabId));
}

/* ------------------------------------------- magnet: link interception */
/* The content script catches clicks on magnet links. What it cannot see is a
   page sending itself to one (location.href = 'magnet:…', a redirect, a link
   in a page it does not run in): those only show up as a navigation. MV3 has
   no way to block it, so the browser may still offer it to the system's
   magnet handler as well — but the tab is left alone: an external protocol
   never replaces the page, and reloading it would lose whatever the user had
   there. */

// Magnets sent in the last few seconds: a click the content script caught can
// still surface here as a navigation, and must not be added twice.
const recentMagnets = new Map();
const MAGNET_DEDUPE_MS = 10000;

function freshMagnet(url) {
  const now = Date.now();
  for (const [seen, at] of recentMagnets) if (now - at > MAGNET_DEDUPE_MS) recentMagnets.delete(seen);
  if (recentMagnets.has(url)) return false;
  recentMagnets.set(url, now);
  return true;
}

if (api.webNavigation && api.webNavigation.onBeforeNavigate) {
  api.webNavigation.onBeforeNavigate.addListener(async (details) => {
    if (details.frameId !== 0 || details.tabId < 0 || !isMagnet(details.url)) return;
    const settings = await loadSettings();
    if (!settings.enabled || !settings.captureMagnets) return;
    // The page the magnet came from, for the exclusion list and as referer.
    let page = '';
    try {
      const tab = await api.tabs.get(details.tabId);
      page = /^https?:/i.test(tab.url || '') ? tab.url : '';
    } catch { /* tab already gone */ }
    if (isBlocked(settings, details.url, page)) return;
    if (!freshMagnet(details.url)) return;
    if (!(await managerReachable())) {
      if (settings.notifyErrors !== false) {
        notify('The manager is not running — the magnet link was not added.', true);
      }
      return;
    }
    sendOne({ url: details.url, referer: page, source: hostOf(page) || 'browser' }, details.tabId);
  });
}

/* ------------------------------------------------------------ context menus */
//: The browser files these under a submenu named after the extension, so the
//: titles do not repeat "with Aria". Only entries that fit the click show.
const MENUS = [
  { id: 'link', title: 'Download link', contexts: ['link'] },
  { id: 'selection', title: 'Download selected links', contexts: ['selection'] },
  { id: 'media', title: 'Download this file', contexts: ['image', 'video', 'audio'] },
  { id: 'all', title: 'Download all file links on this page', contexts: ['page'] },
  { id: 'page', title: 'Download this page', contexts: ['page'] },
  { id: 'sep', type: 'separator', contexts: ['all'] },
  { id: 'manager', title: 'Open the manager', contexts: ['all'] },
];

/* The exclusion list governs *automatic* behaviour — interception, click
   capture, the video button. It deliberately does not gag the context menu: a
   right-click on "Send this link to aria2c" is a deliberate act, and silently
   ignoring it because of a passive rule set months ago would be baffling. The
   master switch does apply, and takes the menus away entirely rather than
   leaving entries that do nothing. */
/* Beside each "Download …", one that sends it somewhere else than "Send
   downloads to" says: to each paired phone, and to this computer when a phone
   is the default. Ids are "<menu>@<target>". */
const ROUTED = ['link', 'selection', 'media'];
let menuTargets = [];

async function routeTargets() {
  try {
    const remote = await request('/api/remote');
    const sendTo = (await request('/api/remote/settings')).send_to || '';
    const phones = (remote.devices || []).filter((d) => d.paired);
    const onlyPhone = sendTo === 'phone' && phones.length === 1 ? phones[0].id : sendTo;
    // Only while a phone is paired; "this computer" only while one is the default.
    const out = phones.filter((d) => d.id !== onlyPhone).map((d) => ({ id: d.id, name: d.name || 'the phone' }));
    if (phones.some((d) => d.id === onlyPhone)) out.unshift({ id: 'local', name: 'this computer' });
    return out;
  } catch {
    return [];
  }
}

async function buildMenus() {
  const settings = await loadSettings();
  menuTargets = settings.enabled ? await routeTargets() : [];
  api.contextMenus.removeAll(() => {
    if (!settings.enabled) return;
    for (const menu of MENUS) {
      api.contextMenus.create(menu);
      if (!ROUTED.includes(menu.id)) continue;
      for (const t of menuTargets) {
        api.contextMenus.create({ id: `${menu.id}@${t.id}`, contexts: menu.contexts,
          title: `${menu.title} on ${t.name}` });
      }
    }
  });
}

// Phones pair and unpair, and the default changes, while the browser runs:
// Firefox says when a menu opens, so it is brought up to date then.
let menuShownAt = 0;
const menuApi = api.menus || api.contextMenus;
if (menuApi.onShown && menuApi.refresh) {
  menuApi.onShown.addListener(async () => {
    if (Date.now() - menuShownAt < 3000) return;
    menuShownAt = Date.now();
    const before = JSON.stringify(menuTargets);
    if (JSON.stringify(await routeTargets()) === before) return;
    await buildMenus();
    menuApi.refresh();
  });
}

// Flipping the master switch has to take effect without a browser restart.
api.storage.onChanged.addListener((changes, area) => {
  if (area !== 'local') return;
  if (changes.enabled) {
    buildMenus();
    refreshBadge();
    if (changes.enabled.newValue && !snifferStarted) startSniffer();
  }
  if (changes.videoSniffer && changes.videoSniffer.newValue && !snifferStarted) startSniffer();
});

api.runtime.onInstalled.addListener(buildMenus);
api.runtime.onStartup.addListener(buildMenus);

api.contextMenus.onClicked.addListener(async (info, tab) => {
  const tabId = tab && tab.id;
  const settings = await loadSettings();
  if (!settings.enabled) return;
  const [menuId, target] = String(info.menuItemId).split('@');
  // Sent where it was asked, straight away: no dialog to choose again.
  const routed = target ? { target, noDialog: true } : {};
  switch (menuId) {
    case 'manager':
      openManager();
      break;
    case 'link':
      sendOne({ url: info.linkUrl, referer: info.pageUrl, ...routed }, tabId);
      break;
    case 'media':
      sendOne({ url: info.srcUrl || info.linkUrl, referer: info.pageUrl, ...routed }, tabId);
      break;
    case 'page':
      sendOne({ url: info.pageUrl, referer: info.pageUrl }, tabId);
      break;
    case 'selection':
    case 'all': {
      if (tabId === undefined) return;
      let reply;
      try {
        reply = await api.tabs.sendMessage(tabId, {
          type: 'collect',
          scope: info.menuItemId === 'all' ? 'downloadable' : 'selection',
        });
      } catch {
        notify('This page does not let the extension read its links.', true);
        return;
      }
      sendMany((reply && reply.urls) || [], { referer: info.pageUrl, target }, tabId);
      break;
    }
  }
});

//: The manager page, brought forward if a copy is already open.
async function openManager() {
  const base = api.runtime.getURL('manager/index.html');
  const open = (await api.tabs.query({})).find((t) => (t.url || '').startsWith(base));
  if (open) {
    await api.tabs.update(open.id, { active: true });
    await api.windows.update(open.windowId, { focused: true });
  } else {
    await api.tabs.create({ url: base });
  }
}

/* ----------------------------------------------------------------- badge */
/* The toolbar icon is the DankBar pill: the same states, drawn. A ring around
   the arrow is the overall progress while anything runs; a held download greys
   the arrow and counts; aria2c down or the manager gone turns it red with "!";
   a download that finished since the popup was last opened leaves a dot. The
   badge is only for words. Drawn on an OffscreenCanvas; where that is missing
   the static icon stays and only the badge changes. */

const ICON_SIZES = [16, 32];
const ICON_COLORS = { busy: '#5b8def', held: '#8a8f98', error: '#e5534b', off: '#8a8f98' };
const TRAY = 'M5 20h14v-2H5v2z';
const ARROW = 'M19 9h-4V3H9v6H5l7 7 7-7z';
const GLYPH = TRAY + ARROW;
let iconDrawn = false;
let lastIconKey = '';

function drawIcon(size, { color, progress, dim }) {
  const canvas = new OffscreenCanvas(size, size);
  const g = canvas.getContext('2d');
  const ring = progress >= 0;
  if (ring) {
    const width = Math.max(1.5, size / 10);
    const radius = (size - width) / 2;
    g.lineWidth = width;
    g.lineCap = 'round';
    g.strokeStyle = 'rgba(138, 143, 152, 0.45)';
    g.beginPath();
    g.arc(size / 2, size / 2, radius, 0, Math.PI * 2);
    g.stroke();
    if (progress > 0) {
      g.strokeStyle = color;
      g.beginPath();
      g.arc(size / 2, size / 2, radius, -Math.PI / 2, -Math.PI / 2 + Math.PI * 2 * Math.min(1, progress));
      g.stroke();
    }
  }
  const box = ring ? size * 0.6 : size * 0.92;
  g.save();
  g.translate((size - box) / 2, (size - box) / 2);
  g.scale(box / 24, box / 24);
  g.globalAlpha = dim ? 0.6 : 1;
  g.fillStyle = color;
  g.fill(new Path2D(GLYPH));
  g.restore();
  return g.getImageData(0, 0, size, size);
}

/* A download was just sent: the arrow drops into the tray twice, white on a
   solid disc so it catches the eye at 16px. Whatever look is asked for
   meanwhile waits and is drawn when it ends. */
const PULSE_DROPS = 2;
const PULSE_DROP_MS = 600;
const PULSE_FRAME_MS = 50;
let pulsing = false;
let wantedLook = null;

//: `phase` runs 0..1 over one drop: in from above, rest, out through the tray.
function drawPulse(size, phase) {
  const canvas = new OffscreenCanvas(size, size);
  const g = canvas.getContext('2d');
  g.fillStyle = ICON_COLORS.busy;
  g.beginPath();
  g.arc(size / 2, size / 2, size / 2, 0, Math.PI * 2);
  g.fill();
  const box = size * 0.8;
  g.translate((size - box) / 2, (size - box) / 2);
  g.scale(box / 24, box / 24);
  g.fillStyle = '#ffffff';
  g.fill(new Path2D(TRAY));
  // The arrow vanishes behind the tray rather than sliding over it.
  g.beginPath();
  g.rect(0, 0, 24, 17);
  g.clip();
  let shift = 0;
  if (phase < 0.4) shift = -17 * (1 - phase / 0.4) ** 2;
  else if (phase > 0.7) shift = 15 * ((phase - 0.7) / 0.3) ** 2;
  g.translate(0, shift);
  g.fill(new Path2D(ARROW));
  return g.getImageData(0, 0, size, size);
}

async function pulseIcon() {
  if (pulsing || typeof OffscreenCanvas !== 'function') return;
  pulsing = true;
  try {
    // The badge would cover half of it.
    await api.action.setBadgeText({ text: '' });
    const started = Date.now();
    for (;;) {
      const at = (Date.now() - started) / PULSE_DROP_MS;
      if (at >= PULSE_DROPS) break;
      const imageData = {};
      for (const size of ICON_SIZES) imageData[size] = drawPulse(size, at % 1);
      await api.action.setIcon({ imageData });
      await new Promise((resolve) => { setTimeout(resolve, PULSE_FRAME_MS); });
    }
  } catch { /* action API missing (very old builds) */ }
  pulsing = false;
  iconDrawn = true;
  lastIconKey = '';
  // Nothing asked for yet when the worker was only just woken by the download.
  if (wantedLook) await setLook(...wantedLook);
  else await refreshBadge();
}

//: look = null puts the extension's own icon back.
async function setLook(look, badge, badgeColor) {
  wantedLook = [look, badge, badgeColor];
  if (pulsing) return;
  const key = JSON.stringify([look, badge, badgeColor]);
  if (key === lastIconKey) return;
  lastIconKey = key;
  try {
    if (look && typeof OffscreenCanvas === 'function') {
      const imageData = {};
      for (const size of ICON_SIZES) imageData[size] = drawIcon(size, look);
      await api.action.setIcon({ imageData });
      iconDrawn = true;
    } else if (iconDrawn) {
      await api.action.setIcon({ path: api.runtime.getManifest().action.default_icon });
      iconDrawn = false;
    }
    await api.action.setBadgeText({ text: badge });
    if (badgeColor) await api.action.setBadgeBackgroundColor({ color: badgeColor });
  } catch { /* action API missing (very old builds) */ }
}

//: Finished downloads not yet seen in the popup or the manager page. Kept in
//: session storage so a service worker restart does not forget it.
const seenStore = api.storage.session || api.storage.local;

async function noteFinished(complete) {
  const { seenComplete = -1, unseen = 0 } = await seenStore.get(['seenComplete', 'unseen']);
  let next = unseen;
  if (seenComplete >= 0 && complete > seenComplete) next += complete - seenComplete;
  if (complete !== seenComplete || next !== unseen) await seenStore.set({ seenComplete: complete, unseen: next });
  return next;
}

async function markSeen() {
  await seenStore.set({ unseen: 0 });
  lastIconKey = '';
  refreshBadge();
}

async function paintFromState(state) {
  const counts = state.counts || {};
  const aria2 = state.aria2 || {};
  const active = counts.active || 0;
  const held = (counts.waiting || 0) + (counts.paused || 0);
  const unseen = await noteFinished(counts.complete || 0);
  if (!aria2.running) {
    await setLook({ color: ICON_COLORS.error, progress: -1 }, '!', ICON_COLORS.error);
  } else if (active) {
    const totals = activeTotals(state);
    // A ring needs every size; a magnet still fetching its list has none.
    await setLook({ color: ICON_COLORS.busy, progress: totals.progress >= 0 ? totals.progress : 0 }, '', null);
  } else if (held) {
    await setLook({ color: ICON_COLORS.held, progress: -1, dim: true }, String(held), ICON_COLORS.held);
  } else if (unseen) {
    await setLook(null, '•', '#3fb37f');
  } else {
    await setLook(null, '', null);
  }
  followStream(active > 0);
}

/* While something runs the ring should move with it, so the background follows
   the manager's live stream then — and lets go the moment nothing does, so an
   idle browser keeps no helper process or service worker awake for it. Frames
   are drawn at most every two seconds. */
let streamStop = null;
let lastPaint = 0;

function followStream(on) {
  if (on && !streamStop) {
    streamStop = ManagerLink.subscribe({
      onFrame(kind, data) {
        if (kind !== 'state' || Date.now() - lastPaint < 2000) return;
        lastPaint = Date.now();
        paintFromState(data);
      },
      onError() {},
    });
  } else if (!on && streamStop) {
    streamStop();
    streamStop = null;
  }
}

async function refreshBadge() {
  const settings = await loadSettings();
  if (!settings.enabled) {
    followStream(false);
    await setLook({ color: ICON_COLORS.off, progress: -1, dim: true }, 'off', '#6b7280');
    return;
  }
  try {
    const state = await request('/api/state');
    noteHealth(true);
    await paintFromState(state);
  } catch {
    noteHealth(false);
    followStream(false);
    await setLook({ color: ICON_COLORS.off, progress: -1, dim: true }, '!', ICON_COLORS.error);
  }
}

api.alarms.create('badge', { periodInMinutes: 0.5 });
api.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === 'badge') refreshBadge();
});
api.runtime.onStartup.addListener(refreshBadge);
api.runtime.onInstalled.addListener(refreshBadge);

loadSettings().then((settings) => {
  if (settings.enabled && settings.videoSniffer !== false) startSniffer();
});

/* --------------------------------------------------------------- messages */
api.runtime.onMessage.addListener((message, sender, sendResponse) => {
  const tabId = sender.tab && sender.tab.id;
  (async () => {
    switch (message.type) {
      case 'send':
        if (message.item && isMagnet(message.item.url)) recentMagnets.set(message.item.url, Date.now());
        sendResponse(await sendOne(message.item, tabId));
        break;
      case 'sendMany':
        sendResponse(await sendMany(message.urls, message.context || {}, tabId));
        break;
      // "Send downloads to" is the manager's setting (remote.send_to): shown and
      // changed here, the same one its own Settings page shows.
      case 'phones': {
        try {
          const remote = await request('/api/remote');
          const settings = await request('/api/remote/settings');
          sendResponse({ ok: true, phones: (remote.devices || []).filter((d) => d.paired),
            sendTo: settings.send_to || '' });
        } catch (err) {
          sendResponse({ ok: false, error: err.message, phones: [] });
        }
        break;
      }
      case 'setSendTo': {
        try {
          const reply = await request('/api/remote/settings', { send_to: message.sendTo || '' });
          sendResponse({ ok: true, sendTo: reply.send_to || '' });
          buildMenus();
        } catch (err) {
          sendResponse({ ok: false, error: err.message });
        }
        break;
      }
      case 'ping': {
        try {
          sendResponse({ ok: true, info: await request('/api/intake/ping') });
        } catch (err) {
          sendResponse({ ok: false, error: err.message });
        }
        break;
      }
      case 'state': {
        try {
          sendResponse({ ok: true, state: await request('/api/state') });
        } catch (err) {
          sendResponse({ ok: false, error: err.message });
        }
        break;
      }
      case 'refreshBadge':
        await refreshBadge();
        sendResponse({ ok: true });
        break;
      case 'seen':
        // The popup or the manager page is open: finished downloads are seen.
        await markSeen();
        sendResponse({ ok: true });
        break;
      case 'toastAction':
        if (message.kind === 'manager') await openManager();
        else if (message.kind === 'browser' && /^https?:/i.test(message.url || '')) {
          await resumeInBrowser(null, message.url);
        }
        sendResponse({ ok: true });
        break;
      case 'dialogAdded':
        pulseIcon();
        await remember(message.name || 'download');
        await refreshBadge();
        sendResponse({ ok: true });
        break;
      case 'dialogBrowser':
        // "Let the browser download it": resume the browser's own download if
        // it was held, else start one (started by this extension, so the
        // interception listener leaves it alone).
        try {
          await resumeInBrowser(message.browserId, message.url, message.referer);
          handedOff.delete(message.browserId);
          sendResponse({ ok: true });
        } catch (err) {
          sendResponse({ ok: false, error: err.message });
        }
        break;
      case 'dialogDropBrowser':
        // The manager has it now, or the user cancelled: the held browser copy goes.
        if (message.browserId !== null && message.browserId !== undefined) {
          await dropBrowserDownload(message.browserId);
          handedOff.delete(message.browserId);
        }
        sendResponse({ ok: true });
        break;
      case 'dialogAbandon':
        // The dialog closed on a torrent it had added to read the file list:
        // nothing was chosen, so nothing stays.
        for (const gid of message.gids || []) {
          try {
            await ManagerLink.call('DELETE', `/api/download/${gid}?force=true&delete_files=true`);
          } catch { /* already gone */ }
        }
        sendResponse({ ok: true });
        break;
      case 'videoCandidates':
        sendResponse({ ok: true, candidates: candidatesFor(tabId) });
        break;
      case 'videoProbe':
        sendResponse(await probeVideo(message.candidate, sender));
        break;
      case 'videoDownload':
        sendResponse(await downloadVideo(message, sender, tabId));
        break;
      case 'sendTorrentFile': {
        // A .torrent file the popup read (base64): straight to the manager's
        // file intake, with the extension's folder and paused choice.
        try {
          const settings = await loadSettings();
          await request('/api/downloads/file', {
            data: message.data,
            kind: 'torrent',
            filename: message.filename || '',
            paused: !!settings.paused,
            options: settings.dir ? { dir: settings.dir } : {},
          });
          pulseIcon();
          await remember(message.filename || 'torrent');
          await refreshBadge();
          sendResponse({ ok: true });
        } catch (err) {
          sendResponse({ ok: false, error: err.message });
        }
        break;
      }
      default:
        sendResponse({ ok: false, error: `unknown message ${message.type}` });
    }
  })();
  return true;  // keep the channel open for the async reply
});
