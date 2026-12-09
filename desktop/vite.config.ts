import { defineConfig } from "vite";

const inputPath = (name: string): string => {
  const path = decodeURIComponent(new URL(name, import.meta.url).pathname);
  return path.replace(/^\/(?=[A-Za-z]:\/)/, "");
};

export default defineConfig({
  clearScreen: false,
  server: { host: "127.0.0.1", port: 1420, strictPort: true, watch: { ignored: ["**/src-tauri/**"] } },
  build: { target: "es2022", rollupOptions: { input: { index: inputPath("index.html"), windows: inputPath("windows.html") } } },
});
