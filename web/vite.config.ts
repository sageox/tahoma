import fs from "node:fs";
import path from "node:path";
import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";

const MIME: Record<string, string> = {
  ".json": "application/json; charset=utf-8",
  ".glb": "model/gltf-binary",
  ".gltf": "model/gltf+json",
  ".hdr": "application/octet-stream",
  ".exr": "application/octet-stream",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".png": "image/png",
  ".webp": "image/webp",
  ".ktx2": "image/ktx2",
  ".bin": "application/octet-stream",
  ".wasm": "application/wasm",
};

/**
 * Serves ../.context/studio-assets directly at /studio-assets in dev mode so
 * `npm run dev` immediately renders local GLB / PBR / HDRI assets without
 * needing the Go server running. Falls through to the /studio-assets proxy if
 * a requested file isn't present locally.
 */
function localStudioAssetsPlugin(): Plugin {
  const assetsRoot = path.resolve(__dirname, "../.context/studio-assets");
  return {
    name: "tahoma-local-studio-assets",
    configureServer(server) {
      server.middlewares.use("/studio-assets", (req, res, next) => {
        if (!req.url) return next();
        try {
          const urlPath = decodeURIComponent(req.url.split("?")[0]);
          const rel = urlPath.replace(/^\/+/, "");
          const abs = path.resolve(assetsRoot, rel);
          if (!abs.startsWith(assetsRoot + path.sep)) return next();
          const st = fs.statSync(abs);
          if (!st.isFile()) return next();
          const ext = path.extname(abs).toLowerCase();
          const ct = MIME[ext];
          if (!ct) return next();
          res.setHeader("Content-Type", ct);
          res.setHeader("X-Content-Type-Options", "nosniff");
          res.setHeader("Cross-Origin-Resource-Policy", "same-origin");
          res.setHeader("Cache-Control", "no-cache");
          fs.createReadStream(abs).pipe(res);
        } catch {
          next();
        }
      });
    },
  };
}

export default defineConfig({
  base: "/studio/",
  plugins: [react(), localStudioAssetsPlugin()],
  build: {
    outDir: "../internal/tahoma/web/studio",
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 1200,
    rollupOptions: {
      output: {
        manualChunks: {
          three: ["three"],
          r3f: ["@react-three/fiber", "@react-three/drei"],
          post: ["@react-three/postprocessing", "postprocessing"],
        },
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/api": {
        target: "http://127.0.0.1:8080",
        changeOrigin: true,
      },
      "/auth": {
        target: "http://127.0.0.1:8080",
        // Preserve Host so loopback OIDC canonicalization sees localhost vs 127.0.0.1
        // before setting the state cookie.
        changeOrigin: false,
      },
      "/studio-assets": {
        target: "http://127.0.0.1:8080",
        changeOrigin: true,
      },
      "/logo.png": {
        target: "http://127.0.0.1:8080",
        changeOrigin: true,
      },
    },
  },
});
