// paths and version are supplied by serve. Never store a browser request: even a request
// for an icon may carry credentials or a referrer. The only writes happen at install.
const prefix = "munsu-static-";
const cacheName = prefix + version;
const urls = new Set(paths.map(path => self.location.origin + path));

self.addEventListener("install", event => {
  event.waitUntil(caches.open(cacheName).then(cache => cache.addAll(paths.map(path =>
    new Request(path, { credentials: "omit", redirect: "error", referrerPolicy: "no-referrer" })
  ))));
});

self.addEventListener("activate", event => {
  event.waitUntil((async () => {
    for (const key of await caches.keys()) {
      if (key.startsWith(prefix) && key !== cacheName) await caches.delete(key);
    }
    await self.clients.claim();
  })());
});

self.addEventListener("fetch", event => {
  const r = event.request;
  if (r.method !== "GET" || r.mode === "navigate" || !urls.has(r.url) || r.headers.has("Range")) return;
  event.respondWith(caches.match(r.url, { cacheName }).then(hit => hit || fetch(r)));
});
