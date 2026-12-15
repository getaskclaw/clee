import { defineConfig, type Plugin } from "vite";
import solid from "vite-plugin-solid";
import { createHash } from "node:crypto";
import { readdirSync, readFileSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";

const distDir = resolve(__dirname, "../internal/webembed/dist");

// Inject the exact hashed /assets/*.js and /assets/*.css filenames into dist/sw.js
// with a SHA-256 cache key covering ALL assets so CSS-only rebuilds always bust cache.
function injectSWPrecache(): Plugin {
  return {
    name: "clee-sw-precache",
    closeBundle() {
      const assetsDir = resolve(distDir, "assets");
      let assetFiles: string[] = [];
      try {
        assetFiles = readdirSync(assetsDir)
          .filter((f) => /\.(js|css|woff2?)$/i.test(f))
          .sort()
          .map((f) => `/assets/${f}`);
      } catch {
        return;
      }
      const precache = ["/", "/manifest.webmanifest", "/icon.svg", ...assetFiles];
      const versionTag = createHash("sha256").update(precache.join("|")).digest("hex").slice(0, 16);
      const swPath = resolve(distDir, "sw.js");
      let sw = readFileSync(swPath, "utf8");
      sw = sw.replace("__CACHE_NAME__", `clee-shell-${versionTag}`);
      sw = sw.replace("__PRECACHE_URLS__", JSON.stringify(precache));
      writeFileSync(swPath, sw, "utf8");
    },
  };
}

export default defineConfig({
  plugins: [solid(), injectSWPrecache()],
  build: {
    outDir: distDir,
    emptyOutDir: true,
    target: "es2022",
    sourcemap: false,
  },
  server: {
    port: 5179,
    proxy: {
      "/api": "http://127.0.0.1:8765",
      "/media": "http://127.0.0.1:8765",
      "/health": "http://127.0.0.1:8765",
    },
  },
});
