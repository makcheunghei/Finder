import { cp, mkdir, readFile, writeFile, unlink } from "node:fs/promises";
import path from "node:path";
import { gzipSync } from "node:zlib";
import { readdir } from "node:fs/promises";
const dist = path.resolve("../backend/internal/web/dist");
const manifest = JSON.parse(
  await readFile(path.join(dist, ".vite/manifest.json"), "utf8"),
);
const entry = manifest["src/main.tsx"];
if (!entry?.isEntry) throw new Error("Finder entry missing");
const assetURL = "{{ .htmlVars.staticURL }}/";
const styles = (entry.css ?? [])
  .map((file) => '<link rel="stylesheet" href="' + assetURL + file + '">')
  .join("\n");
const script =
  '<script type="module" nonce="{{ .cspNonce }}" src="' +
  assetURL +
  entry.file +
  '"></script>';
const template = await readFile(path.join(dist, "index-template.html"), "utf8");
await mkdir(path.join(dist, "public"), { recursive: true });
await writeFile(
  path.join(dist, "public/index.html"),
  template
    .replace(
      "<!-- FINDER_STYLES -->",
      '<link rel="modulepreload" href="' +
        assetURL +
        entry.file +
        '">\n' +
        styles,
    )
    .replace("<!-- FINDER_SCRIPT -->", script),
);
await unlink(path.join(dist, "index-template.html"));
for (const file of await readdir(path.join(dist, "assets"))) {
  if (/\.(js|css)$/.test(file)) {
    const target = path.join(dist, "assets", file);
    await writeFile(
      target + ".gz",
      gzipSync(await readFile(target), { level: 9 }),
    );
  }
}

const pdfSource = path.resolve("node_modules/pdfjs-dist");
const { version: pdfVersion } = JSON.parse(
  await readFile(path.join(pdfSource, "package.json"), "utf8"),
);
for (const folder of ["cmaps", "standard_fonts", "wasm", "iccs"]) {
  await cp(
    path.join(pdfSource, folder),
    path.join(dist, "pdfjs", pdfVersion, folder),
    { recursive: true },
  );
}

const notices = path.join(dist, "licenses");
await mkdir(notices, { recursive: true });
for (const dependency of ["lucide-react", "react", "react-dom", "scheduler", "pdfjs-dist"]) {
  await cp(path.join("node_modules", dependency, "LICENSE"), path.join(notices, dependency + ".txt"));
}
