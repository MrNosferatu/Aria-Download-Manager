'use strict';

/* The toolbar popup: the DankBar quick menu, in the browser. What is happening
   first (a headline, the overall progress, the few downloads that matter, each
   with its one action), then the bulk buttons, then the quick add and the
   switches. When a link in the chain is broken it says which one and how to
   fix it, instead of a red status line. */

const $ = (id) => document.getElementById(id);
let settings = null;
let currentHost = '';
let lastState = null;

const LISTED = 4;
const RANK = { active: 0, error: 1, paused: 2, waiting: 3 };

/* The manager pushes a frame the moment it has new figures. Polling on a
   timer of our own instead showed numbers up to a tick behind the DankBar,
   which streams — the speed here read lower than the one in the bar. */
function watchState() {
  ManagerLink.subscribe({
    onFrame(kind, data) {
      if (kind === 'state') render(data);
    },
    onError(reason) {
      showTrouble(/native host/i.test(reason || '') ? 'host' : 'manager', reason);
    },
  });
}

async function refresh() {
  const reply = await ManagerLink.call('GET', '/api/state');
  const problem = linkProblem(reply);
  if (problem) {
    showTrouble(problem, ManagerLink.errorText(reply));
    return;
  }
  render(reply.body || {});
}

async function act(method, path, body) {
  const reply = await ManagerLink.call(method, path, body);
  if (reply.status < 200 || reply.status >= 300) {
    flashHint(ManagerLink.errorText(reply), true);
    return false;
  }
  refresh();
  return true;
}

/* ------------------------------------------------------------- trouble */
function copy(text) {
  navigator.clipboard.writeText(text).then(() => flashHint('Copied'), () => {});
}

function showTrouble(kind, reason) {
  lastState = null;
  $('headline').textContent = kind === 'aria2' ? 'Downloads on hold' : 'Not connected';
  $('subline').textContent = '';
  for (const id of ['overall', 'list', 'slow-row']) $(id).hidden = true;
  $('bulk').hidden = kind !== 'aria2';
  $('trouble').hidden = false;
  $('trouble').dataset.kind = kind;
  const cmd = $('trouble-cmd');
  const primary = $('trouble-primary');
  const secondary = $('trouble-secondary');
  secondary.hidden = true;
  cmd.hidden = true;
  if (kind === 'host') {
    $('trouble-title').textContent = "The browser can't reach the helper";
    $('trouble-text').textContent = 'Register it once, then restart the browser:';
    cmd.textContent = INSTALL_HOST_CMD;
    cmd.hidden = false;
    primary.textContent = 'Copy command';
    primary.onclick = () => copy(INSTALL_HOST_CMD);
  } else if (kind === 'manager') {
    $('trouble-title').textContent = "The manager isn't running";
    $('trouble-text').textContent = 'Start it with ./run.sh or its systemd user unit:';
    cmd.textContent = START_MANAGER_CMD;
    cmd.hidden = false;
    primary.textContent = 'Try again';
    primary.onclick = () => refresh();
    secondary.textContent = 'Copy command';
    secondary.hidden = false;
    secondary.onclick = () => copy(START_MANAGER_CMD);
  } else {
    $('trouble-title').textContent = 'aria2c stopped';
    $('trouble-text').textContent = `${reason || 'It stopped without saying why.'} Downloads resume where they were once it is back.`;
    primary.textContent = 'Restart aria2c';
    primary.onclick = () => act('POST', '/api/aria2/restart');
    secondary.textContent = 'Open log';
    secondary.hidden = false;
    secondary.onclick = () => openManager('#log');
  }
  paintBulk(null);
}

/* -------------------------------------------------------------- render */
function render(state) {
  lastState = state;
  const aria2 = state.aria2 || {};
  const counts = state.counts || {};
  const speed = Number((state.global || {}).downloadSpeed || 0);
  const active = counts.active || 0;
  const paused = counts.paused || 0;
  const queued = counts.waiting || 0;

  if (!aria2.running) {
    showTrouble('aria2', aria2.last_error || '');
    return;
  }
  $('trouble').hidden = true;
  paintSlow(state);

  const totals = activeTotals(state);
  const session = state.session || {};
  if (session.paused) {
    $('headline').textContent = 'Transfers halted';
    const n = session.held || 0;
    $('subline').textContent = `${n} download${n === 1 ? '' : 's'} halted where ${n === 1 ? 'it is' : 'they are'}`;
  } else if (active > 0) {
    const seeding = counts.seeding || 0;
    $('headline').textContent = [active - seeding > 0 ? `${active - seeding} downloading` : '',
      seeding ? `${seeding} seeding` : ''].filter(Boolean).join(', ');
    const eta = humanEta(totals.eta);
    $('subline').textContent = `${humanSpeed(speed)}${eta ? ` · ${eta} left` : ''}`;
  } else if (paused || queued) {
    $('headline').textContent = [paused ? `${paused} paused` : '', queued ? `${queued} waiting` : '']
      .filter(Boolean).join(', ');
    $('subline').textContent = 'Nothing is moving';
  } else {
    $('headline').textContent = 'Nothing downloading';
    const done = counts.complete || 0;
    $('subline').textContent = done ? `${done} finished` : 'Ready';
  }

  // Overall progress, while anything runs and every size is known.
  $('overall').hidden = !(active > 0 && totals.progress >= 0);
  if (!$('overall').hidden) {
    $('overall-bar').style.width = `${Math.round(totals.progress * 100)}%`;
    const bits = [`${humanBytes(totals.completed)} of ${humanBytes(totals.total)}`];
    if (paused + queued) bits.push(`${paused + queued} waiting`);
    if (counts.error) bits.push(`${counts.error} failed`);
    $('overall-text').textContent = bits.join(' · ');
  }

  renderList(state);
  paintBulk(counts);
}

function rowFor(d) {
  const item = document.createElement('div');
  item.className = `pitem is-${d.status}`;

  const main = document.createElement('div');
  main.className = 'pmain';
  const top = document.createElement('div');
  top.className = 'ptop';
  const name = document.createElement('span');
  name.className = 'name';
  // Built as nodes rather than innerHTML: a download name is remote text.
  name.textContent = d.isMetadata ? 'Magnet · getting the file list' : d.name;
  name.title = d.name;
  const figure = document.createElement('span');
  figure.className = 'figure';
  const pct = `${Math.floor(d.progress || 0)}%`;
  figure.textContent = d.sessionHeld ? `Halted · ${pct}` : {
    active: d.isMetadata ? `${d.connections || 0} peers` : pct,
    paused: `Paused · ${pct}`,
    waiting: 'Waiting',
    error: '',
  }[d.status] ?? pct;
  top.append(name, figure);
  main.append(top);

  if (d.status === 'error') {
    const why = document.createElement('span');
    why.className = 'why';
    why.textContent = d.errorMessage || 'Failed';
    why.title = d.errorMessage || '';
    main.append(why);
  } else {
    const bar = document.createElement('div');
    bar.className = 'progress';
    const fill = document.createElement('i');
    fill.style.width = `${d.isMetadata ? 30 : Math.min(100, d.progress || 0)}%`;
    bar.append(fill);
    main.append(bar);
  }

  const button = document.createElement('button');
  button.type = 'button';
  if (d.status === 'error') {
    button.className = 'btn btn-sm';
    button.textContent = 'Retry';
    button.addEventListener('click', () => act('POST', `/api/download/${d.gid}/retry`));
  } else {
    const running = d.status === 'active';
    button.className = 'btn btn-icon btn-sm';
    button.title = running ? 'Pause' : 'Resume';
    button.setAttribute('aria-label', button.title);
    button.innerHTML = running
      ? '<svg class="ico" viewBox="0 0 24 24"><path d="M6 19h4V5H6v14zm8-14v14h4V5h-4z"/></svg>'
      : '<svg class="ico" viewBox="0 0 24 24"><path d="M8 5v14l11-7z"/></svg>';
    button.addEventListener('click', () => act('POST', `/api/download/${d.gid}/${running ? 'pause' : 'resume'}`));
  }
  item.append(main, button);
  return item;
}

function lastFinished(state) {
  return (state.downloads || [])
    .filter((d) => d.status === 'complete' && d.fileExists !== false)
    .sort((a, b) => (b.finishedAt || 0) - (a.finishedAt || 0))[0];
}

function renderList(state) {
  const list = $('list');
  list.textContent = '';
  const all = (state.downloads || [])
    .filter((d) => RANK[d.status] !== undefined)
    .sort((a, b) => RANK[a.status] - RANK[b.status]);

  if (!all.length) {
    // Nothing running: the most likely next click is the file that just finished.
    const done = lastFinished(state);
    list.hidden = !done;
    if (!done) return;
    const item = document.createElement('div');
    item.className = 'pitem is-complete';
    const name = document.createElement('span');
    name.className = 'name';
    name.textContent = done.name;
    name.title = done.path || done.name;
    const open = document.createElement('button');
    open.type = 'button';
    open.className = 'btn btn-sm';
    open.textContent = 'Open';
    open.addEventListener('click', () => act('POST', `/api/download/${done.gid}/open`, { folder: false }));
    const folder = document.createElement('button');
    folder.type = 'button';
    folder.className = 'btn btn-icon btn-sm';
    folder.title = 'Show in folder';
    folder.setAttribute('aria-label', 'Show in folder');
    folder.innerHTML = '<svg class="ico" viewBox="0 0 24 24"><path d="M20 6h-8l-2-2H4a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2zm0 12H4V8h16v10z"/></svg>';
    folder.addEventListener('click', () => act('POST', `/api/download/${done.gid}/open`, { folder: true }));
    const main = document.createElement('div');
    main.className = 'pmain';
    main.append(name);
    item.append(main, folder, open);
    list.append(item);
    return;
  }

  list.hidden = false;
  for (const d of all.slice(0, LISTED)) list.append(rowFor(d));
  if (all.length > LISTED) {
    const more = document.createElement('button');
    more.type = 'button';
    more.className = 'more';
    more.textContent = `+${all.length - LISTED} more in the manager`;
    more.addEventListener('click', () => openManager());
    list.append(more);
  }
}

const SESSION_ICON = {
  pause: 'M9 16h2V8H9v8zm3-14C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 18c-4.41 0-8-3.59-8-8s3.59-8 8-8 8 3.59 8 8-3.59 8-8 8zm1-4h2V8h-2v8z',
  resume: 'M10 16.5l6-4.5-6-4.5v9zM12 2C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 18c-4.41 0-8-3.59-8-8s3.59-8 8-8 8 3.59 8 8-3.59 8-8 8z',
};

//: Which downloads Pause all / Resume apply to: all, torrents or direct links.
let bulkKind = 'all';
try { bulkKind = localStorage.getItem('aria.bulkKind') || 'all'; } catch { /* no storage */ }

//: The manager's own split (internal/session): a torrent or magnet, or a direct link.
function kindOf(dl) {
  if ((dl.engine || 'aria2') !== 'aria2' || dl.isTorrent || dl.isMetadata) return 'torrent';
  return /^magnet:/i.test(dl.firstUri || '') ? 'torrent' : 'direct';
}

function paintBulk(counts) {
  const usable = !!counts;
  const c = counts || {};
  const stopped = c.stopped || 0;
  // Counts for the kind chosen, from the rows; the manager's totals for all.
  const rows = ((lastState && lastState.downloads) || []).filter((d) => bulkKind === 'all' || kindOf(d) === bulkKind);
  const count = (status) => (bulkKind === 'all' ? c[status] || 0 : rows.filter((d) => d.status === status).length);
  const running = count('active');
  const waiting = count('waiting') + count('paused');
  $('bulk').hidden = !lastState && $('trouble').dataset.kind !== 'aria2';
  $('bulk-kind-row').hidden = $('bulk').hidden || !usable;
  for (const btn of document.querySelectorAll('#bulk-kind [data-kind]')) {
    btn.setAttribute('aria-pressed', String(btn.dataset.kind === bulkKind));
  }
  const set = (id, label, n, enabled) => {
    const btn = $(id);
    btn.disabled = !enabled;
    btn.querySelector('span').textContent = n > 0 ? `${label} · ${n}` : label;
  };
  set('b-pause', 'Pause', running, usable && running > 0);
  // Resume is worth offering with nothing paused — aria2 may still be holding
  // downloads back — but pausing or clearing nothing is a no-op.
  // Its count lives in the tooltip: four buttons to a row leave no room.
  set('b-resume', 'Resume', 0, usable);
  $('b-resume').title = waiting > 0 ? `${waiting} paused or queued` : '';
  set('b-clear', 'Clear', stopped, usable && stopped > 0);
  const session = (lastState && lastState.session) || {};
  const sessionBtn = $('b-session');
  sessionBtn.disabled = !usable;
  sessionBtn.classList.toggle('is-active', !!session.paused);
  // Narrow column: the label stays short; the tint and the icon say which way.
  // Pause all changes each download; Halt only stops the traffic.
  sessionBtn.querySelector('span').textContent = session.paused ? 'Halted' : 'Halt';
  sessionBtn.querySelector('path').setAttribute('d', session.paused ? SESSION_ICON.resume : SESSION_ICON.pause);
  sessionBtn.setAttribute('aria-label', session.paused ? 'Resume transfers' : 'Halt transfers');
  sessionBtn.setAttribute('aria-pressed', String(!!session.paused));
  sessionBtn.title = session.paused
    ? 'Click to resume transfers: everything carries on from where it stopped'
    : 'Halt transfers: everything stops for now, each download kept as it is. Pause instead pauses each one';
}

/* ----------------------------------------------------------- slow mode */
//: "1M" / "300K" / "1048576" -> bytes, as the manager page reads speeds.
function speedBytes(value) {
  const m = String(value || '').trim().match(/^([\d.]+)\s*([kmg])?/i);
  if (!m) return 0;
  return Math.round(parseFloat(m[1]) * ({ k: 1024, m: 1024 ** 2, g: 1024 ** 3 }[(m[2] || '').toLowerCase()] || 1));
}

function paintSlow(state) {
  const slow = state.slowMode;
  $('slow-row').hidden = !slow;
  if (!slow) return;
  $('slow').checked = !!slow.enabled;
  $('slow-hint').textContent = `${slow.enabled ? 'On: every download' : 'Caps every download'} at ${humanSpeed(speedBytes(slow.limit))}`;
}

/* ------------------------------------------------------------ add hint */
let hintTimer = null;
function flashHint(text, isError = false, ms = 0) {
  const el = $('add-hint');
  el.textContent = text;
  el.classList.toggle('err', isError);
  el.hidden = !text;
  clearTimeout(hintTimer);
  if (text) hintTimer = setTimeout(() => { el.hidden = true; }, ms || (isError ? 6000 : 2400));
}

//: What the box holds, said back as it is typed or pasted: "2 links · 1 magnet".
function describeLinks(text) {
  const links = text.split(/\s+/).filter((t) => isFetchable(t));
  if (!links.length) return text.trim() ? "That isn't a link the manager can fetch" : '';
  const magnets = links.filter(isMagnet).length;
  const head = links.length === 1 ? (magnets ? 'A magnet link' : hostOf(links[0]) || '1 link') : `${links.length} links`;
  return magnets && links.length > 1 ? `${head} · ${magnets} magnet` : head;
}

/* ----------------------------------------------------------------- open */
async function openManager(hash = '') {
  // The manager ships inside the extension, so it opens without any server.
  // An already-open copy is brought forward instead of stacking up tabs.
  const base = api.runtime.getURL('manager/index.html');
  const open = (await api.tabs.query({})).find((t) => (t.url || '').startsWith(base));
  if (open) {
    await api.tabs.update(open.id, { active: true, ...(hash ? { url: base + hash } : {}) });
    await api.windows.update(open.windowId, { focused: true });
  } else {
    await api.tabs.create({ url: base + hash });
  }
  window.close();
}

/* ----------------------------------------------------------------- init */
async function init() {
  settings = await loadSettings();

  function paintEnabled(on) {
    document.body.classList.toggle('off', !on);
    $('enabled').checked = on;
    $('enabled').title = on
      ? 'On: downloads go to the manager. Turn off to leave them to the browser.'
      : 'Off: the browser is handling its own downloads.';
    $('off-banner').hidden = on;
    const site = $('site-block');
    if (site) site.disabled = !on || !currentHost;
    $('captureMagnets').disabled = !on;
  }

  async function setEnabled(on) {
    settings.enabled = on;
    await saveSettings({ enabled: on });
    paintEnabled(on);
    api.runtime.sendMessage({ type: 'refreshBadge' }).catch(() => {});
    if (on) refresh();
  }

  paintEnabled(settings.enabled !== false);
  $('enabled').addEventListener('change', (event) => setEnabled(event.target.checked));
  $('turn-on').addEventListener('click', () => setEnabled(true));

  const [tab] = await api.tabs.query({ active: true, currentWindow: true });
  // Only web pages can be excluded; an about:/moz-extension: tab has no host.
  const url = tab && tab.url ? tab.url : '';
  currentHost = /^https?:/i.test(url) ? hostOf(url) : '';
  $('host').textContent = currentHost || 'this site';
  $('site-block').checked = !!currentHost && settings.blockedHosts.includes(currentHost);
  $('site-block').disabled = !currentHost || settings.enabled === false;

  $('site-block').addEventListener('change', async (event) => {
    const hosts = new Set(settings.blockedHosts);
    if (event.target.checked) hosts.add(currentHost);
    else hosts.delete(currentHost);
    settings.blockedHosts = [...hosts];
    await saveSettings({ blockedHosts: settings.blockedHosts });
  });

  // Same switch as "Catch torrents" in settings: magnets and .torrent files.
  $('captureMagnets').checked = settings.captureMagnets !== false;
  $('captureMagnets').title = 'Off leaves magnet links and .torrent files to the browser or your torrent client.';
  $('captureMagnets').addEventListener('change', async (event) => {
    settings.captureMagnets = event.target.checked;
    await saveSettings({ captureMagnets: settings.captureMagnets });
  });

  $('url').addEventListener('input', () => flashHint(describeLinks($('url').value)));
  $('add').addEventListener('submit', async (event) => {
    event.preventDefault();
    const links = $('url').value.split(/\s+/).filter((t) => isFetchable(t));
    if (!links.length) {
      flashHint("That isn't a link the manager can fetch", true);
      return;
    }
    const reply = links.length === 1
      ? await api.runtime.sendMessage({ type: 'send', item: { url: links[0], referer: '', source: 'popup' } })
      : await api.runtime.sendMessage({ type: 'sendMany', urls: links, context: { source: 'popup' } });
    if (reply && reply.ok) {
      $('url').value = '';
      flashHint(links.length === 1 ? 'Sent to Aria' : `Sent ${links.length} links to Aria`);
      refresh();
    } else {
      flashHint(reply && reply.error ? reply.error : 'Could not add that', true);
    }
  });

  /* ---- .torrent file picker and drag-drop ---- */
  async function sendTorrentFile(file) {
    if (!file || !file.name.toLowerCase().endsWith('.torrent')) {
      flashHint('That does not look like a .torrent file', true);
      return;
    }
    flashHint(`Reading ${file.name}…`);
    try {
      const data = await new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => {
          // FileReader gives a data: URL; strip the prefix to get bare base64.
          const b64 = reader.result.split(',')[1];
          resolve(b64);
        };
        reader.onerror = () => reject(reader.error);
        reader.readAsDataURL(file);
      });
      const reply = await api.runtime.sendMessage({
        type: 'sendTorrentFile',
        data,
        filename: file.name,
      });
      if (reply && reply.ok) {
        flashHint(`Added ${file.name}`);
        refresh();
      } else {
        flashHint(reply && reply.error ? reply.error : 'Could not add the torrent', true);
      }
    } catch (err) {
      flashHint(`Could not read the file: ${err.message}`, true);
    }
  }

  // Firefox closes its toolbar popup as soon as a file chooser opens, taking
  // the change listener with it, so there the button opens the manager's Add
  // dialog instead, which picks files in a tab.
  const popupLosesFilePicker = typeof api.runtime.getBrowserInfo === 'function';
  $('torrent-btn').addEventListener('click', () => {
    if (popupLosesFilePicker) openManager('#add');
    else $('torrent-file').click();
  });
  $('torrent-file').addEventListener('change', (event) => {
    const file = event.target.files && event.target.files[0];
    if (file) sendTorrentFile(file);
    // Reset so the same file can be chosen again.
    event.target.value = '';
  });

  // Drag a .torrent file onto the popup. Only file drops are taken over, so a
  // link dragged into the box still lands there as text.
  const carriesFiles = (event) => event.dataTransfer && [...event.dataTransfer.types].includes('Files');
  document.addEventListener('dragover', (event) => { if (carriesFiles(event)) event.preventDefault(); });
  document.addEventListener('drop', (event) => {
    if (!carriesFiles(event)) return;
    event.preventDefault();
    const file = event.dataTransfer.files[0];
    if (file) sendTorrentFile(file);
  });

  $('b-pause').addEventListener('click', () => act('POST', `/api/global/pause-all?kind=${bulkKind}`));
  $('b-resume').addEventListener('click', () => act('POST', `/api/global/resume-all?kind=${bulkKind}`));
  $('b-session').addEventListener('click', () => {
    const paused = !!(lastState && lastState.session && lastState.session.paused);
    act('POST', paused ? '/api/session/resume' : '/api/session/pause');
  });
  for (const btn of document.querySelectorAll('#bulk-kind [data-kind]')) {
    btn.addEventListener('click', () => {
      bulkKind = btn.dataset.kind;
      try { localStorage.setItem('aria.bulkKind', bulkKind); } catch { /* no storage */ }
      paintBulk(lastState ? lastState.counts || {} : null);
    });
  }
  // Clearing takes the finished and failed rows off the list in one go, so
  // it asks: a second click within a few seconds does it.
  let clearArmed = 0;
  $('b-clear').addEventListener('click', () => {
    if (Date.now() - clearArmed > 4000) {
      clearArmed = Date.now();
      const n = ((lastState && lastState.counts) || {}).stopped || 0;
      flashHint(`Click Clear again to take ${n} finished and failed off the list. Files stay on disk.`, false, 4000);
      return;
    }
    clearArmed = 0;
    flashHint('');
    act('POST', '/api/global/purge');
  });
  $('slow').addEventListener('change', async (event) => {
    const on = event.target.checked;
    const ok = await act('POST', '/api/global/options', { options: { 'slow-mode': String(on) } });
    if (!ok) event.target.checked = !on;
  });
  $('open-ui').addEventListener('click', () => openManager());
  // The extension's settings are a section of the manager page's Settings.
  $('options').addEventListener('click', () => openManager('#extension'));

  // Opening the popup is looking: the finished-download dot on the icon goes.
  api.runtime.sendMessage({ type: 'seen' }).catch(() => {});

  // Ctrl+V straight into the box: the popup opens with it focused.
  $('url').focus();
  refresh();
  watchState();
}

init();
