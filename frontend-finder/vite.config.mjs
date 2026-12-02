import { createHash } from "node:crypto";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { defineConfig } from "vite";

const pack = "public/apple-icons";
const catalog =
  process.env.FINDER_NATIVE_CATALOG ||
  "../apps/apple/FinderApp/Assets.xcassets";
const icons = new Map();
const additions = [];
const pngHeader = Buffer.from("89504e470d0a1a0a", "hex");

function include(name, file, source, fromCatalog = false) {
  const data = readFileSync(source);
  if (data.length < 24 || !data.subarray(0, 8).equals(pngHeader)) return;
  const width = data.readUInt32BE(16);
  if (fromCatalog) file = `${name}-${width}.png`;
  if (
    !width ||
    data.readUInt32BE(20) !== width ||
    file !== `${name}-${width}.png`
  )
    return;
  const variants = icons.get(name) || [];
  variants.push({
    width,
    url: file,
    sha256: createHash("sha256").update(data).digest("hex"),
  });
  icons.set(name, variants);
  if (fromCatalog)
    additions.push({ fileName: "apple-icons/" + file, source: data });
}

// Prefer the private Mac export, including locally extracted Finder folders.
// A source checkout also contains the app's versioned artwork for each file type.
for (const file of existsSync(pack) ? readdirSync(pack) : []) {
  const match = file.match(/^([a-z][a-z0-9-]*)-(\d+)\.png$/);
  if (match) include(match[1], file, path.join(pack, file));
}
for (const folder of existsSync(catalog) ? readdirSync(catalog) : []) {
  const match = folder.match(/^File-([a-z][a-z0-9-]*)\.imageset$/);
  if (match && !icons.has(match[1])) {
    const image = path.join(catalog, folder, "icon.png");
    if (existsSync(image)) include(match[1], undefined, image, true);
  }
}
for (const variants of icons.values())
  variants.sort((a, b) => a.width - b.width);
const sizes = Object.fromEntries(
  [...icons].map(([key, variants]) => [key, variants.map((v) => v.width)]),
);
const sprite = existsSync(path.join(pack, "finder-symbols-v1.png"));

export default defineConfig({
  base: "./",
  define: {
    __FINDER_ICON_SIZES__: JSON.stringify(sizes),
    __FINDER_SYMBOL_ATLAS__: JSON.stringify(sprite),
  },
  plugins: [
    {
      name: "finder-icon-pack",
      generateBundle() {
        for (const entry of additions)
          this.emitFile({ type: "asset", ...entry });
        const old = path.join(pack, "icon-manifest.json");
        const manifest = existsSync(old)
          ? JSON.parse(readFileSync(old, "utf8"))
          : {};
        this.emitFile({
          type: "asset",
          fileName: "apple-icons/icon-manifest.json",
          source: JSON.stringify({
            ...manifest,
            schemaVersion: 1,
            icons: Object.fromEntries(icons),
          }),
        });
      },
    },
  ],
  build: {
    outDir: "../backend/internal/web/dist",
    emptyOutDir: true,
    manifest: true,
    rollupOptions: { input: "src/main.tsx" },
  },
});
