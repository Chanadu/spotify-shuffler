// Cache only the public interface. Never intercept session, OAuth or shuffle traffic.
const prefix = "shuffle-shell:" + self.registration.scope + ":";
const cacheName = prefix + "v1";
const shell = [
  "./", "assets/app.js", "assets/styles.css", "assets/record.webp", "assets/spotify.png",
  "assets/manifest.webmanifest", "assets/shuffle.svg", "assets/shuffle-180.png",
  "assets/shuffle-192.png", "assets/shuffle-512.png",
].map(path => new URL(path, self.registration.scope).href);

self.addEventListener("install", event => {
  event.waitUntil(caches.open(cacheName).then(cache => cache.addAll(shell)));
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
  const request = event.request;
  if (request.method !== "GET" || !shell.includes(request.url)) return;
  event.respondWith((async () => {
    try {
      const response = await fetch(request);
      if (response.ok && !response.redirected) {
        const copy = response.clone();
        await caches.open(cacheName).then(cache => cache.put(request, copy)).catch(() => {});
      }
      return response;
    } catch (error) {
      const cached = await caches.match(request, { cacheName });
      if (cached) return cached;
      throw error;
    }
  })());
});
