// The Fridolin app's service worker (docs/APP.md): it keeps the app's
// shell so the app opens without the bridge, and turns the bridge's empty
// pushes into a notification. The API is never cached: what it answers
// is the bridge's live state.

const CACHE = 'fridolin-app-v5';
const SHELL = [
  '/app/', '/app/manifest.webmanifest', '/app/icon.svg', '/assets/pwa.css', '/assets/pwa-boot.js',
  '/assets/pwa/main.js', '/assets/pwa/model.js', '/assets/pwa/chat.js', '/assets/pwa/runs.js',
  '/assets/pwa/questions.js', '/assets/pwa/updates.js', '/assets/pwa/push.js',
  '/assets/pwa/themes.js', '/assets/pwa/settings.js', '/assets/pwa/notepin.js',
  '/assets/app/api.js', '/assets/app/router.js', '/assets/app/poll.js', '/assets/app/resources.js',
  '/assets/components/markdown.js', '/assets/components/toast.js', '/assets/lib/dom.js', '/assets/lib/errors.js',
  '/assets/lib/format.js', '/assets/lib/abort.js', '/assets/lib/schedules.js',
];

self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => c.addAll(SHELL)).catch(() => {}).then(() => self.skipWaiting()));
});

self.addEventListener('activate', (e) => {
  e.waitUntil(caches.keys()
    .then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k))))
    .then(() => self.clients.claim()));
});

// The network first, so an upgraded bridge's files win; the cache when
// the bridge cannot be reached (Tailscale off, the core moving).
self.addEventListener('fetch', (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== 'GET' || url.origin !== self.location.origin || url.pathname.startsWith('/api/')) return;
  e.respondWith(fetch(e.request).then((res) => {
    if (res.ok) {
      const copy = res.clone();
      caches.open(CACHE).then((c) => c.put(e.request, copy));
    }
    return res;
  }).catch(() => caches.match(e.request).then((hit) => hit || Response.error())));
});

// A push carries nothing, so it cannot say whether a run asks something
// or an alert came (docs/APP.md, "Updates"): the app shows which.
self.addEventListener('push', (e) => {
  e.waitUntil(self.registration.showNotification('Fridolin needs you', {
    body: 'A question or an alert is waiting.',
    icon: '/app/icon-192.png',
    badge: '/app/icon-192.png',
    tag: 'fridolin-attention',
    renotify: true,
    data: { url: '/app/#updates' },
  }));
});

self.addEventListener('notificationclick', (e) => {
  e.notification.close();
  const url = (e.notification.data && e.notification.data.url) || '/app/#updates';
  e.waitUntil(self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then((list) => {
    for (const c of list) {
      if (new URL(c.url).pathname.startsWith('/app/')) return c.navigate(url).then((w) => (w || c).focus());
    }
    return self.clients.openWindow(url);
  }));
});
