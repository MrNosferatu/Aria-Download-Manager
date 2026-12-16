'use strict';

/* The browser's "Extension options" lands here: open Settings → Browser
   extension in the manager page (bringing an open one forward), then close. */
(async () => {
  const api = globalThis.browser || globalThis.chrome;
  const base = api.runtime.getURL('manager/index.html');
  const target = `${base}#extension`;
  const me = await api.tabs.getCurrent().catch(() => null);
  const open = (await api.tabs.query({})).find((t) => (t.url || '').startsWith(base) && (!me || t.id !== me.id));
  if (!open || !me) { location.replace(target); return; }
  await api.tabs.update(open.id, { active: true, url: target });
  await api.windows.update(open.windowId, { focused: true });
  await api.tabs.remove(me.id);
})();
