import { existsSync, readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { defineConfig } from "vite";
import { artworkFamilies, fallbackArtwork } from "./tools/file-artwork.mjs";

// Docker may bind the exported Apple catalog outside the frontend build stage.
const catalog = process.env.FINDER_NATIVE_CATALOG ??
  "../apps/apple/FinderApp/Assets.xcassets";
const assets = new Map();
const families = new Set(artworkFamilies);
const nativeFiles = new Map();
if (existsSync(catalog)) {
  for (const item of readdirSync(catalog, { withFileTypes: true })) {
    const match = /^File-([a-z][a-z0-9-]*)\.imageset$/.exec(item.name);
    if (!item.isDirectory() || !match) continue;
    const file = path.join(catalog, item.name, "icon.png");
    if (!existsSync(file)) continue;
    const bytes = readFileSync(file);
    if (bytes.length < 24 || !bytes.subarray(0, 8).equals(Buffer.from("89504e470d0a1a0a", "hex")) ||
        !bytes.readUInt32BE(16) || !bytes.readUInt32BE(20)) {
      throw new Error("Invalid artwork in " + item.name);
    }
    const name = match[1];
    const url = "file-icons/" + name + ".png";
    assets.set(url, bytes);
    nativeFiles.set(name, url);
    families.add(name);
  }
}

const icons = Object.fromEntries([...families].sort().map((name) => {
  const fallback = "file-icons/" + name + ".svg";
  assets.set(fallback, fallbackArtwork(name));
  return [name, { fallback, image: nativeFiles.get(name) }];
}));

export default defineConfig({
  base: "./",
  define: { __FINDER_FILE_ICONS__: JSON.stringify(icons) },
  plugins: [{
    name: "finder-file-artwork",
    generateBundle() {
      for (const [fileName, source] of assets)
        this.emitFile({ type: "asset", fileName, source });
    },
  }],
  build: {
    outDir: "../backend/internal/web/dist",
    emptyOutDir: true,
    manifest: true,
    rollupOptions: { input: "src/main.tsx" },
  },
});
