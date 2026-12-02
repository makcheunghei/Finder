// Run with FINDER_QA_CONFIG pointing to two dedicated, initially avatar-free QA accounts.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { chromium, expect, webkit } from "@playwright/test";

const { base, writer, reader } = JSON.parse(
  await readFile(process.env.FINDER_QA_CONFIG, "utf8"),
);
assert(["127.0.0.1", "localhost"].includes(new URL(base).hostname));
const api = (route) => new URL("api/" + route, base).href;
const avatar = api("finder/avatar");
const engine = process.env.FINDER_TEST_ENGINE || "chromium";
const browser = await { chromium, webkit }[engine].launch(
  engine === "chromium" && process.env.CHROME_BINARY
    ? { executablePath: process.env.CHROME_BINARY }
    : {},
);
const client = await browser.newContext();
const other = await browser.newContext();
const page = await client.newPage();
const remote = await other.newPage();
const sheet = page.getByRole("dialog", { name: "帳號", exact: true });
const toolbar = (tab) => tab.locator(".account-avatar");
const headers = (account) => ({
  "X-Finder-Username": encodeURIComponent(account.user),
});

async function signIn(context, account) {
  const result = await context.request.post(
    api(
      "auth/login?session=finder-web&username=" +
        encodeURIComponent(account.user),
    ),
    { headers: { "X-Password": encodeURIComponent(account.password) } },
  );
  assert.equal(result.status(), 204);
}
async function openSheet() {
  await toolbar(page).click();
  await page.getByRole("menuitem", { name: "帳號", exact: true }).click();
  await expect(sheet).toBeVisible();
}
async function choose() {
  const event = page.waitForEvent("filechooser");
  await sheet.getByRole("button", { name: "更改頭像", exact: true }).click();
  return event;
}
async function put(file, status = 204) {
  const pending = page.waitForResponse(
    (r) => r.url() === avatar && r.request().method() === "PUT",
  );
  await (await choose()).setFiles(file);
  const response = await pending;
  assert.equal(response.status(), status);
  return response.request();
}
async function pixels(container) {
  return container.locator("img").evaluate(async (img) => {
    await img.decode();
    const box = img.getBoundingClientRect();
    if (!img.isConnected) return null;
    const frame = img.parentElement.getBoundingClientRect();
    if (
      box.width < 24 ||
      Math.abs(box.width - frame.width) > 1 ||
      Math.abs(box.height - frame.height) > 1
    )
      throw new Error("Portrait does not fill its frame");
    const canvas = document.createElement("canvas");
    canvas.width = canvas.height = 256;
    const ctx = canvas.getContext("2d");
    ctx.drawImage(img, 0, 0, 256, 256);
    const pixel = (x, y) =>
      Array.from(ctx.getImageData(x, y, 1, 1).data).slice(0, 3);
    return [img.naturalWidth, img.naturalHeight, pixel(250, 5), pixel(5, 250)];
  });
}
async function expectPicture(container, colors) {
  await expect
    .poll(async () => {
      if (!(await container.locator("img").count())) return false;
      const sample = await pixels(container);
      if (!sample) return false;
      const [width, height, ...actual] = sample;
      return (
        width === 256 &&
        height === 256 &&
        actual.every((rgb, i) =>
          rgb.every((c, j) => Math.abs(c - colors[i][j]) < 6),
        )
      );
    })
    .toBe(true);
}
async function fixtureFile() {
  const jpeg = await page.evaluate(() => {
    const canvas = document.createElement("canvas");
    canvas.width = 1024;
    canvas.height = 640;
    const ctx = canvas.getContext("2d");
    ctx.fillStyle = "#ff0000";
    ctx.fillRect(0, 0, 1024, 640);
    ctx.fillStyle = "#00aa00";
    ctx.fillRect(192, 0, 320, 640);
    ctx.fillStyle = "#0000dd";
    ctx.fillRect(512, 0, 320, 640);
    return canvas.toDataURL("image/jpeg", 0.98).split(",")[1];
  });
  const image = Buffer.from(jpeg, "base64");
  // EXIF orientation 6 rotates the green left half to the top before cropping.
  const orientation = Buffer.from(
    "ffe1002245786966000049492a0008000000010012010300010000000600000000000000",
    "hex",
  );
  return {
    name: "portrait.jpg",
    mimeType: "image/jpeg",
    buffer: Buffer.concat([
      image.subarray(0, 2),
      orientation,
      image.subarray(2),
    ]),
  };
}

let ownsAvatar = false;
try {
  await signIn(client, reader);
  assert.equal(
    (await client.request.get(avatar, { headers: headers(reader) })).status(),
    204,
    "reader must start with initials",
  );
  await signIn(client, writer);
  assert.equal(
    (await client.request.get(avatar, { headers: headers(writer) })).status(),
    204,
    "writer must start with initials",
  );
  await signIn(other, writer);
  await page.goto(base);
  await remote.goto(base);
  await expect(toolbar(page)).toHaveText(
    Array.from(writer.user.trim())[0].toLocaleUpperCase(),
  );
  await openSheet();
  const file = await fixtureFile();
  const greenBlue = [
    [0, 170, 0],
    [0, 0, 221],
  ];
  ownsAvatar = true;
  // Chromium's network event can omit a Blob request body. Inspect only its
  // PNG header in the page, then pass the original fetch arguments through.
  await page.evaluate((url) => {
    const send = window.fetch;
    window.fetch = async (input, options) => {
      if (
        input === url &&
        options?.method === "PUT" &&
        options.body instanceof Blob
      ) {
        const header = new DataView(
          await options.body.slice(0, 24).arrayBuffer(),
        );
        window.qaAvatarUpload = {
          dimensions: [header.getUint32(16), header.getUint32(20)],
          size: options.body.size,
        };
      }
      return send(input, options);
    };
  }, avatar);
  const uploaded = await put(file);
  assert.equal(
    uploaded.headers()["x-finder-username"],
    encodeURIComponent(writer.user),
  );
  assert.equal(uploaded.headers()["content-type"], "image/png");
  const { dimensions, size } = await page.evaluate(() => window.qaAvatarUpload);
  assert.deepEqual(dimensions, [512, 512]);
  assert(size <= 2 * 1024 * 1024);
  await expectPicture(sheet.locator(".finder-avatar-editor"), greenBlue);
  await expectPicture(toolbar(page), greenBlue);
  const evidence = process.env.FINDER_QA_DIR;
  if (evidence)
    await sheet.screenshot({
      path: path.join(evidence, engine + "-account-avatar.png"),
    });
  await remote.evaluate(() => window.dispatchEvent(new Event("focus")));
  await expectPicture(toolbar(remote), greenBlue);
  await page.reload();
  await expectPicture(toolbar(page), greenBlue);
  if (evidence)
    await toolbar(page).screenshot({
      path: path.join(evidence, engine + "-toolbar-avatar.png"),
    });
  console.log(
    "PASS oriented and center-cropped local JPEG upload, 512px PNG request, server 256px portrait in toolbar and account sheet, reload and independent client",
  );

  await openSheet();
  const replacement = await page.evaluate(() => {
    const c = document.createElement("canvas");
    c.width = c.height = 96;
    const context = c.getContext("2d");
    context.fillStyle = "#cc6633";
    context.fillRect(0, 0, 96, 96);
    return c.toDataURL("image/png").split(",")[1];
  });
  const orange = [
    [204, 102, 51],
    [204, 102, 51],
  ];
  const secondFile = {
    name: "new-portrait.png",
    mimeType: "image/png",
    buffer: Buffer.from(replacement, "base64"),
  };
  await put(secondFile);
  await expectPicture(sheet.locator(".finder-avatar-editor"), orange);
  await expectPicture(toolbar(page), orange);
  await (
    await choose()
  ).setFiles({
    name: "damaged.png",
    mimeType: "image/png",
    buffer: Buffer.from("unreadable"),
  });
  await expect(sheet.getByRole("status")).toContainText("未能讀取圖片");
  await expectPicture(sheet.locator(".finder-avatar-editor"), orange);
  await remote.reload();
  await expectPicture(toolbar(remote), orange);
  console.log(
    "PASS replace existing portrait with PNG, unreadable selection preserves saved portrait",
  );
  // Deliver a delayed A read only after the application has switched to B.
  const fetched = Promise.withResolvers(),
    release = Promise.withResolvers(),
    delivered = Promise.withResolvers();
  await page.route(
    avatar,
    async (route) => {
      const response = await route.fetch();
      fetched.resolve();
      await release.promise;
      try {
        await route.fulfill({ response });
      } catch {
        /* Account switch aborted this read. */
      }
      delivered.resolve();
    },
    { times: 1 },
  );
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await fetched.promise;
  await sheet
    .getByRole("button", { name: "切換至 " + reader.user, exact: true })
    .click();
  await expect(toolbar(page)).toHaveAccessibleName("帳號選單 " + reader.user);
  release.resolve();
  await delivered.promise;
  await expect(toolbar(page).locator("img")).toHaveCount(0);
  await expect(toolbar(page)).toHaveText(
    Array.from(reader.user.trim())[0].toLocaleUpperCase(),
  );
  await openSheet();
  await expect(sheet.locator(".finder-avatar-editor img")).toHaveCount(0);
  await sheet
    .getByRole("button", { name: "切換至 " + writer.user, exact: true })
    .click();
  await expectPicture(toolbar(page), orange);
  await openSheet();

  // Change only the active cookie while A's chooser is open, as another tab can.
  const stale = await choose();
  const switched = await client.request.post(api("auth/accounts/switch"), {
    headers: { Origin: new URL(base).origin },
    data: { username: reader.user },
  });
  assert.equal(switched.status(), 204);
  const rejected = page.waitForResponse(
    (r) => r.url() === avatar && r.request().method() === "PUT",
  );
  await stale.setFiles(file);
  const response = await rejected;
  assert.equal(
    response.request().headers()["x-finder-username"],
    encodeURIComponent(writer.user),
  );
  assert.equal(response.status(), 409);
  await expect(toolbar(page)).toHaveAccessibleName("帳號選單 " + reader.user);
  assert.equal(
    (await client.request.get(avatar, { headers: headers(reader) })).status(),
    204,
  );
  console.log(
    "PASS A/B/A switch, delayed old photo ignored, stale chooser write rejected, B keeps its own initials",
  );

  await openSheet();
  await sheet
    .getByRole("button", { name: "切換至 " + writer.user, exact: true })
    .click();
  await expectPicture(toolbar(page), orange);
  await openSheet();
  const reset = page.waitForResponse(
    (r) => r.url() === avatar && r.request().method() === "DELETE",
  );
  await sheet
    .getByRole("button", { name: "還原預設頭像", exact: true })
    .click();
  assert.equal((await reset).status(), 204);
  ownsAvatar = false;
  await expect(sheet.locator(".finder-avatar-editor img")).toHaveCount(0);
  await expect(toolbar(page).locator("img")).toHaveCount(0);
  await remote.reload();
  await expect(toolbar(remote)).toHaveText(
    Array.from(writer.user.trim())[0].toLocaleUpperCase(),
  );
  assert.equal(
    (await other.request.get(avatar, { headers: headers(writer) })).status(),
    204,
  );
  console.log(
    "PASS reset via account sheet and server-backed initials on another client",
  );
} finally {
  if (ownsAvatar)
    await other.request.delete(avatar, { headers: headers(writer) });
  await browser.close();
}
