import fs from "node:fs";
import path from "node:path";
import { defineConfig, type Plugin } from "vite";

const OUT_DIR = path.resolve(__dirname, "../internal/tahoma/web");
const ASSETS_DIR = path.join(OUT_DIR, "assets");
const TEMPLATE_HTML = path.resolve(__dirname, "dashboard.html");
const D3_LICENSE = path.resolve(__dirname, "node_modules/d3/LICENSE");
const DASHBOARD_SPA_RE = /^\/($|c\/|conv\/|goals(\/|$)|runs(\/|$)|turns(\/|$)|analytics(\/|$)|audit$|skills$|settings$)/;

/**
 * Builds src/dashboard/main.ts directly as the Rollup entry (so
 * preserveEntrySignatures keeps its pure-helper exports intact for Node-based
 * Go tests running without node_modules), cleans internal/tahoma/web/assets/
 * without disturbing static files or studio/, preserves D3's ISC license notice
 * alongside the emitted d3 chunk, and emits index.html from dashboard.html
 * pointing at the hashed entry bundle.
 */
function dashboardOutputPlugin(): Plugin {
  return {
    name: "tahoma-dashboard-output",
    configureServer(server) {
      server.middlewares.use((req, _res, next) => {
        const pathname = req.url?.split("?")[0];
        if (pathname && DASHBOARD_SPA_RE.test(pathname)) {
          req.url = "/dashboard.html";
        }
        next();
      });
    },
    buildStart() {
      fs.rmSync(ASSETS_DIR, { recursive: true, force: true });
    },
    generateBundle(_options, bundle) {
      let entryFile = "";
      let d3LicenseBanner = "";
      for (const chunk of Object.values(bundle)) {
        if (chunk.type === "chunk" && chunk.isEntry && chunk.name === "dashboard") {
          entryFile = chunk.fileName;
        }
        if (chunk.type === "chunk" && chunk.name === "d3") {
          const license = fs.readFileSync(D3_LICENSE, "utf8").trim();
          d3LicenseBanner = license;
          chunk.code = `/*!\n * D3 — ISC License\n *\n${license
            .split("\n")
            .map((line) => (line ? ` * ${line}` : " *"))
            .join("\n")}\n */\n${chunk.code}`;
        }
      }
      if (!entryFile) {
        this.error("dashboard entry chunk was not emitted");
      }
      if (d3LicenseBanner) {
        this.emitFile({
          type: "asset",
          fileName: "assets/d3-LICENSE.txt",
          source: `${d3LicenseBanner}\n`,
        });
      }
      const template = fs.readFileSync(TEMPLATE_HTML, "utf8");
      const marker = '<script type="module" src="/src/dashboard/main.ts"></script>';
      if (!template.includes(marker)) {
        this.error(`dashboard.html is missing ${marker}`);
      }
      const html = template.replace(
        marker,
        `<script type="module" crossorigin src="/${entryFile}"></script>`,
      );
      this.emitFile({
        type: "asset",
        fileName: "index.html",
        source: html,
      });
    },
  };
}

export default defineConfig({
  base: "/",
  publicDir: false,
  plugins: [dashboardOutputPlugin()],
  build: {
    outDir: "../internal/tahoma/web",
    emptyOutDir: false,
    sourcemap: false,
    modulePreload: { polyfill: false },
    rollupOptions: {
      input: {
        dashboard: path.resolve(__dirname, "src/dashboard/main.ts"),
      },
      // Preserve pure helper exports on the entry module so Go's Node-based
      // unit tests (markdown, words, conversation) test the exact compiled bundle
      // without needing node_modules installed in CI.
      preserveEntrySignatures: "exports-only",
      output: {
        entryFileNames: "assets/[name]-[hash].js",
        chunkFileNames: "assets/[name]-[hash].js",
        assetFileNames: "assets/[name]-[hash][extname]",
        manualChunks(id) {
          if (id.includes("node_modules/d3")) return "d3";
        },
      },
    },
  },
  server: {
    port: 5174,
    headers: {
      "X-Frame-Options": "DENY",
      "Content-Security-Policy": "frame-ancestors 'none'",
    },
    proxy: {
      // Preserve the incoming Host header so websocket.Accept's default
      // same-origin check and loopback OIDC canonicalization see the browser's host.
      "/api": { target: "http://127.0.0.1:8080", changeOrigin: false, ws: true },
      "/auth": { target: "http://127.0.0.1:8080", changeOrigin: false },
      "/style.css": { target: "http://127.0.0.1:8080", changeOrigin: true },
      "/icons.svg": { target: "http://127.0.0.1:8080", changeOrigin: true },
      "/logo.png": { target: "http://127.0.0.1:8080", changeOrigin: true },
      "/logos.svg": { target: "http://127.0.0.1:8080", changeOrigin: true },
      "/studio": { target: "http://127.0.0.1:8080", changeOrigin: true },
    },
  },
});
