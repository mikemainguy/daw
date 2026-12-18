import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Output goes straight into the Go package that //go:embeds it.
export default defineConfig({
  plugins: [react()],
  build: { outDir: "../host/server/dist", emptyOutDir: true },
});
