// Start a real loopback Finder with an empty database and synthetic documents.
import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { access, mkdir, mkdtemp, rm, symlink, writeFile } from "node:fs/promises";
import { createServer } from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium, expect, webkit } from "@playwright/test";

const backend = fileURLToPath(new URL("../../backend/", import.meta.url));
const dist = path.join(backend, "internal/web/dist");
await access(path.join(dist, "public/index.html"));

function samplePDF() {
  const objects = [
    "<< /Type /Catalog /Pages 2 0 R >>",
    "<< /Type /Pages /Kids [3 0 R 5 0 R] /Count 2 >>",
  ];
  for (const [i, word] of ["First", "Second"].entries()) {
    const text = "BT /F1 22 Tf 36 170 Td (" + word + " sample page) Tj ET";
    objects.push(
      "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 320 240] " +
        "/Resources << /Font << /F1 7 0 R >> >> /Contents " + (4 + 2 * i) + " 0 R >>",
      "<< /Length " + text.length + " >>\nstream\n" + text + "\nendstream",
    );
  }
  objects.push("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>");
  let file = "%PDF-1.4\n";
  const offsets = [0];
  for (const [i, obj] of objects.entries()) {
    offsets.push(file.length);
    file += (i + 1) + " 0 obj\n" + obj + "\nendobj\n";
  }
  const xref = file.length;
  file += "xref\n0 " + offsets.length + "\n0000000000 65535 f \n";
  for (const offset of offsets.slice(1)) file += String(offset).padStart(10, "0") + " 00000 n \n";
  return Buffer.from(file + "trailer\n<< /Size " + offsets.length + " /Root 1 0 R >>\nstartxref\n" + xref + "\n%%EOF\n");
}

async function freePort() {
  const socket = createServer().listen(0, "127.0.0.1");
  await once(socket, "listening");
  const port = socket.address().port;
  await new Promise((resolve) => socket.close(resolve));
  return port;
}

async function decoded(image, family, fallbackOnly = false) {
  const png = path.join(dist, "file-icons", family + ".png");
  const hasBitmap = !fallbackOnly && await access(png).then(() => true, () => false);
  const suffix = "/public/static/file-icons/" + family + (hasBitmap ? ".png" : ".svg");
  await expect.poll(() => image.evaluate((img, expected) =>
    img.complete && img.naturalWidth > 0 && new URL(img.currentSrc).pathname.endsWith(expected),
    suffix,
  )).toBe(true);
}

async function checkBrowser(engine, name, base, secret) {
  const browser = await engine.launch(name === "Chromium" && process.env.CHROME_BINARY
    ? { executablePath: process.env.CHROME_BINARY } : {});
  try {
    const page = await browser.newPage({ viewport: { width: 1280, height: 800 }, colorScheme: "light" });
    const errors = [];
    page.on("pageerror", (err) => errors.push(err.message));
    const response = await page.request.post(new URL("api/auth/login", base).href, {
      params: { username: "tester", session: "finder-web" },
      headers: { "X-Password": secret },
    });
    assert(response.ok(), "Fixture login returned " + response.status());
    await page.goto(base.href);
    await expect(page.locator(".finder-window")).toHaveCSS("background-color", "rgb(36, 36, 35)");
    const list = page.getByRole("button", { name: "列表顯示方式", exact: true });
    await expect(list.locator("svg.finder-symbol")).toBeVisible();
    await list.click();
    await expect(list).toHaveAttribute("aria-pressed", "true");
    await decoded(page.locator(".dock-folder-icon").first(), "finder-folder");
    const item = (label) => page.locator('[data-finder-item="' + label + '"]');
    await decoded(item("Projects").locator("img.native-file-icon"), "finder-folder");
    await decoded(item("Sample.pdf").locator("img.native-file-icon"), "pdf");
    await decoded(item("Sample.unknown").locator("img.native-file-icon"), "document");

    await item("Sample.pdf").dblclick();
    const doc = page.getByRole("dialog", { name: "文件視窗 Sample.pdf" });
    await expect(doc.locator(".sr-only")).toContainText("First sample page");
    await doc.getByRole("button", { name: "PDF 下一頁" }).click();
    await expect(doc.locator(".sr-only")).toContainText("Second sample page");
    const drawn = await doc.locator(".pdf-pages canvas").evaluate((canvas) => {
      const pixels = canvas.getContext("2d").getImageData(0, 0, canvas.width, canvas.height).data;
      let ink = 0, white = 0;
      for (let i = 0; i < pixels.length; i += 4) {
        if (pixels[i + 3] !== 255) continue;
        if (pixels[i] < 128) ink++;
        if (pixels[i] > 250) white++;
      }
      return ink > 0 && white > ink;
    });
    assert(drawn, "The second PDF page must contain rendered text and background");
    await doc.getByRole("button", { name: "關閉文件視窗" }).click();

    // Exercise the actual fallback through the image load-error handler.
    await page.route("**/public/static/file-icons/*.png", (route) => route.abort());
    await page.reload();
    await decoded(page.locator(".dock-folder-icon").first(), "finder-folder", true);
    await list.click();
    await decoded(item("Sample.pdf").locator("img.native-file-icon"), "pdf", true);
    assert.deepEqual(errors, []);
    console.log(name + " passed: toolbar, folder/document icons, SVG fallback, two rendered PDF pages");
  } finally {
    await browser.close();
  }
}

const scratch = await mkdtemp(path.join(os.tmpdir(), "finder-web-smoke-"));
let server, stopped;
try {
  const binary = process.env.FINDER_TEST_BINARY || path.join(scratch, process.platform === "win32" ? "finder.exe" : "finder");
  if (!process.env.FINDER_TEST_BINARY) {
    execFileSync("go", ["build", "-o", binary, "."], { cwd: backend, stdio: "inherit" });
  }
  const volume = path.join(scratch, "files");
  const vault = path.join(scratch, "trash");
  await mkdir(path.join(volume, "Projects"), { recursive: true });
  await mkdir(vault);
  await mkdir(path.join(scratch, "internal/web"), { recursive: true });
  await symlink(dist, path.join(scratch, "internal/web/dist"), "junction");
  await writeFile(path.join(volume, "Sample.pdf"), samplePDF());
  await writeFile(path.join(volume, "Sample.unknown"), "Sample");
  const port = await freePort();
  const base = new URL("http://127.0.0.1:" + port + "/files-test/");
  const config = {
    http: { port, listen: "127.0.0.1", baseURL: base.pathname, disableWebDAV: true },
    server: {
      database: { path: path.join(scratch, "finder.sqlite") },
      cacheDir: path.join(scratch, "cache"),
      sources: [{ name: "Files", path: volume, config: { defaultEnabled: true, trashPath: vault } }],
    },
    auth: { methods: { password: { enabled: true, adminUsername: "tester", signup: false } } },
  };
  const secret = randomBytes(24).toString("hex");
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !key.startsWith("FILEBROWSER_")));
  const configFile = path.join(scratch, "config.yaml");
  await writeFile(configFile, JSON.stringify(config));
  server = spawn(path.resolve(binary), ["-c", configFile], {
    cwd: scratch, env: { ...env, FILEBROWSER_ADMIN_PASSWORD: secret }, stdio: "ignore",
  });
  stopped = once(server, "close");
  // The initial probe may race the HTTP listener.
  await expect.poll(async () => {
    if (server.exitCode !== null) throw Error("Fixture server exited " + server.exitCode);
    try { return (await fetch(new URL("health", base))).status; } catch { return 0; }
  }, { timeout: 20000 }).toBe(200);
  await checkBrowser(chromium, "Chromium", base, secret);
  await checkBrowser(webkit, "WebKit", base, secret);
} finally {
  if (server && server.exitCode === null) server.kill();
  if (stopped) await stopped;
  await rm(scratch, { recursive: true, force: true });
}
