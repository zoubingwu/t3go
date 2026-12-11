import { defineConfig } from "vite-plus";
import stylex from "@stylexjs/unplugin/vite";

export default defineConfig({
  plugins: [stylex()],
  build: { assetsDir: "ui", license: { fileName: "ui/licenses.txt" } },
});
