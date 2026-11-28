/* Minimal pass-through service worker: exists only so the PWA is installable. No caching. */
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()));
// Handler present (installability) but never calls respondWith: the browser handles every request normally.
self.addEventListener('fetch', () => {});
