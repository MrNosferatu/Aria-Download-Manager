/* Settings → Browser extension: this browser's extension settings, the ones
   that used to have their own options page. They live in the browser
   (storage.local, defaults in lib/defaults.js), not in the manager, so they
   are read and written here even while the manager is down. The page's one
   Save bar covers them: app.js asks changes(), save() and discard(). */
'use strict';

const ExtSettings = (() => {
  const ext = globalThis.browser || globalThis.chrome;
  const store = ext?.storage?.local;
  const $id = (id) => document.getElementById(`ext-${id}`);

  const CHECKBOXES = ['enabled', 'intercept', 'capture', 'captureMagnets', 'altClick', 'paused',
    'notify', 'notifyErrors', 'notifySystem', 'pageToasts', 'videoSniffer', 'askBeforeDownload'];
  const MIB = 1024 * 1024;
  //: How many chips a long list shows before "+N more".
  const CHIPS_FOLDED = 12;

  let saved = null;
  let changed = () => {};
  const chips = {};

  /* Minimum size: stored in MiB (what background.js compares against), shown
     as a number and a unit, in the largest unit it reaches 1 in. */
  function fillMinSize(mib) {
    const bytes = (Number(mib) || 0) * MIB;
    let unit = MIB;
    for (const o of $id('minSizeUnit').options) if (bytes >= Number(o.value)) unit = Number(o.value);
    $id('minSize').value = bytes ? String(+(bytes / unit).toFixed(2)) : '';
    $id('minSizeUnit').value = String(bytes ? unit : MIB);
  }

  function readMinSize() {
    const amount = Number($id('minSize').value.trim());
    if (!Number.isFinite(amount) || amount <= 0) return 0;
    return (amount * Number($id('minSizeUnit').value)) / MIB;
  }

  /* A list setting (file types, sites) as chips: × takes one out, typing and
     Enter (or a comma) puts one in. */
  function chipList(key, normalise) {
    const box = $id(key);
    const list = { items: [], open: false };
    const input = document.createElement('input');
    input.className = 'chip-input';
    input.placeholder = box.dataset.placeholder || 'Add…';
    input.setAttribute('aria-label', input.placeholder);
    const update = (items) => { list.items = items; render(); changed(); };
    const add = (raw) => {
      for (const part of String(raw).split(/[,\s]+/)) {
        const value = normalise(part);
        if (value && !list.items.includes(value)) update([...list.items, value]);
      }
    };

    function render() {
      const shown = list.open ? list.items : list.items.slice(0, CHIPS_FOLDED);
      const nodes = shown.map((value) => {
        const chip = document.createElement('span');
        chip.className = 'chip removable';
        chip.textContent = value;
        const x = document.createElement('button');
        x.type = 'button';
        x.className = 'x';
        x.setAttribute('aria-label', `Remove ${value}`);
        x.textContent = '×';
        x.addEventListener('click', () => update(list.items.filter((v) => v !== value)));
        chip.append(x);
        return chip;
      });
      if (list.items.length > CHIPS_FOLDED) {
        const more = document.createElement('button');
        more.type = 'button';
        more.className = 'btn btn-text btn-sm';
        more.textContent = list.open ? 'Show fewer' : `+${list.items.length - CHIPS_FOLDED} more`;
        more.addEventListener('click', () => { list.open = !list.open; render(); });
        nodes.push(more);
      }
      box.replaceChildren(...nodes, input);
    }

    input.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ',') {
        e.preventDefault();
        add(input.value);
        input.value = '';
      } else if (e.key === 'Backspace' && !input.value && list.items.length) {
        update(list.items.slice(0, -1));
      }
    });
    input.addEventListener('blur', () => {
      if (input.value.trim()) add(input.value);
      input.value = '';
    });
    list.set = (items) => { list.items = [...(items || [])]; render(); };
    chips[key] = list;
    render();
  }

  /* ------------------------------------------------------- fill / read */
  const LISTS = ['extensions', 'blockedHosts'];

  function fillKey(key, value) {
    if (CHECKBOXES.includes(key)) $id(key).checked = !!value;
    else if (key === 'dir') $id('dir').value = value || '';
    else if (key === 'minSizeMB') fillMinSize(value);
    else if (LISTS.includes(key)) chips[key].set(value);
  }

  function collect() {
    const now = {};
    for (const key of CHECKBOXES) now[key] = $id(key).checked;
    now.dir = $id('dir').value.trim();
    now.minSizeMB = readMinSize();
    for (const key of LISTS) now[key] = [...chips[key].items];
    return now;
  }

  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

  //: A setting's name as the save bar lists it.
  function labelOf(key) {
    const field = $id(key);
    const row = field?.closest('.setting, .field');
    const text = row?.querySelector('.label')?.textContent || row?.querySelector('span')?.firstChild?.textContent || key;
    return text.trim();
  }

  /* ------------------------------------------------------------ public */
  return {
    //: Only inside the extension: the page opened any other way has no storage.
    available: Boolean(store),

    async init(onChange) {
      const card = document.getElementById('set-extension');
      if (!store) { card.remove(); return; }
      changed = onChange;
      chipList('extensions', (raw) => String(raw || '').trim().replace(/^\*?\./, '').toLowerCase());
      chipList('blockedHosts', (raw) => String(raw || '').trim()
        .replace(/^https?:\/\//, '').replace(/\/.*$/, '').toLowerCase());
      saved = { ...DEFAULTS, ...(await store.get(DEFAULTS)) };
      for (const key of Object.keys(collect())) fillKey(key, saved[key]);
      card.addEventListener('input', () => changed());
      card.addEventListener('change', () => changed());
      $id('reset').addEventListener('click', () => this.reset());

      // Changed elsewhere (the popup's switches, the download dialog): take
      // it, unless this page holds an unsaved edit of that same setting.
      ext.storage.onChanged.addListener((delta, area) => {
        if (area !== 'local' || !saved) return;
        const now = collect();
        for (const [key, { newValue }] of Object.entries(delta)) {
          if (!(key in now)) continue;
          const value = newValue === undefined ? DEFAULTS[key] : newValue;
          if (same(now[key], saved[key])) fillKey(key, value);
          saved[key] = value;
        }
        changed();
      });
      changed();
    },

    //: What differs from what is saved, one entry per setting.
    changes() {
      if (!saved) return [];
      const now = collect();
      return Object.keys(now).filter((key) => !same(now[key], saved[key]))
        .map((key) => `Browser extension: ${labelOf(key)}`);
    },

    async save() {
      if (!saved) return;
      const now = collect();
      const patch = {};
      for (const key of Object.keys(now)) if (!same(now[key], saved[key])) patch[key] = now[key];
      if (!Object.keys(patch).length) return;
      await store.set(patch);
      Object.assign(saved, patch);
      ext.runtime.sendMessage({ type: 'refreshBadge' })?.catch?.(() => {});
    },

    discard() {
      if (!saved) return;
      for (const key of Object.keys(collect())) fillKey(key, saved[key]);
    },

    async reset() {
      if (!confirm("Put every setting of the browser extension back to its default? File types and blocked sites are reset too.")) return;
      await store.set(DEFAULTS);
      saved = { ...DEFAULTS };
      this.discard();
      changed();
    },
  };
})();
