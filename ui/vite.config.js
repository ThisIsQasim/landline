import { defineConfig } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import { VitePWA } from "vite-plugin-pwa";

// The build goes to ../web, which the Go binary embeds.
export default defineConfig({
  plugins: [
    svelte(),
    VitePWA({
      registerType: "prompt",
      injectRegister: false,
      includeAssets: ["icon.svg", "apple-touch-icon.png", "audio-worklet.js", "heartbeat.js"],
      manifest: {
        name: "Landline",
        short_name: "Landline",
        description: "Voicemail and calls for the home line",
        start_url: "/",
        scope: "/",
        display: "standalone",
        background_color: "#f6f7f9",
        theme_color: "#2563eb",
        icons: [
          { src: "icon-192.png", sizes: "192x192", type: "image/png", purpose: "any" },
          { src: "icon-512.png", sizes: "512x512", type: "image/png", purpose: "any" },
          { src: "icon-maskable-512.png", sizes: "512x512", type: "image/png", purpose: "maskable" },
        ],
      },
      workbox: {
        globPatterns: ["**/*.{js,css,html,svg,png}"],
        navigateFallback: "/index.html",
        // Sign-in and the API always go to the network; nothing private is cached.
        navigateFallbackDenylist: [/^\/auth\//, /^\/api\//],
      },
    }),
  ],
  build: { outDir: "../web", emptyOutDir: true },
  server: {
    proxy: {
      "/api": { target: "http://127.0.0.1:8099", ws: true },
      "/auth": "http://127.0.0.1:8099",
    },
  },
});
