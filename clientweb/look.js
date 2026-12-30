// Day or night whatever this device is set to (Settings, Look). Not a module: it runs before the first picture.
(() => {
  const root = document.documentElement, metas = [...document.querySelectorAll('meta[name=theme-color]')].map((m) => [m, m.media]);
  window.mydeskLook = {
    get() { try { const v = localStorage.getItem('mydesk.look'); return v === 'day' || v === 'night' ? v : 'auto'; } catch { return 'auto'; } },
    set(v) { try { if (v === 'auto') localStorage.removeItem('mydesk.look'); else localStorage.setItem('mydesk.look', v); } catch { /* it lasts until the page is closed */ } show(v); },
  };
  function show(v) {
    if (v === 'auto') delete root.dataset.look; else root.dataset.look = v;
    for (const [m, media] of metas) m.media = v === 'auto' ? media : media.includes(v === 'day' ? 'light' : 'dark') ? 'all' : 'not all';
  }
  show(window.mydeskLook.get());
})();
