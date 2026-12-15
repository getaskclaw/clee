const CACHE = "clee-shell-01b6b871175feab6";
const PRECACHE_URLS = ["/","/manifest.webmanifest","/icon.svg","/assets/index--hRDiH8X.js","/assets/index-BRIPk2IK.css"];
const BASE = new URL("./", self.location.href).pathname.replace(/\/+$/, "");
const SCOPED_PRECACHE = PRECACHE_URLS.map((u) => BASE + u);
const SHELL_URL = BASE + "/";

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches.open(CACHE).then((cache) => cache.addAll(SCOPED_PRECACHE))
  );
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches.keys().then((keys) =>
      Promise.all(
        keys
          .filter((k) => k.startsWith("clee-shell-") && k !== CACHE)
          .map((k) => caches.delete(k))
      )
    )
  );
  self.clients.claim();
});

self.addEventListener("fetch", (event) => {
  const url = new URL(event.request.url);
  // Only intercept same-origin requests within this app's mounted base path.
  if (
    url.origin !== self.location.origin ||
    (BASE && url.pathname !== BASE && !url.pathname.startsWith(BASE + "/"))
  ) {
    return;
  }
  // Exclude APIs, private authenticated /media/ blobs (up to 20MB each), and health checks
  if (
    event.request.method !== "GET" ||
    url.pathname.startsWith(BASE + "/api/") ||
    url.pathname.startsWith(BASE + "/agent/") ||
    url.pathname.startsWith(BASE + "/media/") ||
    url.pathname.startsWith(BASE + "/health")
  ) {
    return;
  }
  if (event.request.mode === "navigate") {
    event.respondWith(
      fetch(event.request)
        .then((resp) => {
          if (resp.ok) {
            const clone = resp.clone();
            caches.open(CACHE).then((c) => c.put(SHELL_URL, clone)).catch(() => {});
          }
          return resp;
        })
        .catch(() => caches.match(SHELL_URL))
    );
    return;
  }
  event.respondWith(
    caches.match(event.request).then((cached) => {
      if (cached) return cached;
      return fetch(event.request).then((resp) => {
        if (resp.ok && url.origin === self.location.origin) {
          const clone = resp.clone();
          caches.open(CACHE).then((c) => c.put(event.request, clone)).catch(() => {});
        }
        return resp;
      });
    })
  );
});
