import { defineConfig } from "vite-plus";
import tailwindcss from "@tailwindcss/vite";
import { fileURLToPath } from "node:url";

export default defineConfig({
  plugins: [tailwindcss()],
  resolve: { alias: { "~": fileURLToPath(new URL("./src/upstream", import.meta.url)) } },
  build: { assetsDir: "ui", license: { fileName: "ui/licenses.txt" } },
});
