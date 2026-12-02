// Private QA only. The admin changes and then removes a newly created disposable account.
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { readFile } from "node:fs/promises";
import { chromium, expect, request } from "@playwright/test";
const fixture = JSON.parse(await readFile(process.env.FINDER_SCOPE_QA, "utf8"));
const base = new URL(fixture.base);
assert(["127.0.0.1", "localhost"].includes(base.hostname));
const api = (path) => new URL("api/" + path, base).href;
const admin = await request.newContext();
const browser = await chromium.launch(
  process.env.CHROME_BINARY
    ? { executablePath: process.env.CHROME_BINARY }
    : {},
);
const ctx = await browser.newContext();
const page = await ctx.newPage();
const headers = { "X-Password": encodeURIComponent(fixture.admin.password) };
const account = {
  username: "scope-check-" + randomUUID(),
  password: randomUUID(),
  scopes: [
    {
      name: fixture.source,
      scope: fixture.path,
      permissions: {
        view: true,
        download: true,
        modify: false,
        create: false,
        delete: false,
      },
    },
  ],
};
let created;
try {
  const signed = await admin.post(
    api(
      "auth/login?session=finder-web&username=" +
        encodeURIComponent(fixture.admin.user),
    ),
    { headers },
  );
  assert.equal(signed.status(), 204);
  const made = await admin.post(api("finder/admin/users"), {
    headers,
    data: account,
  });
  assert.equal(made.status(), 201);
  created = (await made.json()).id;
  const scopes = async (value) => {
    const res = await admin.put(
      api("finder/admin/users/" + created + "/scopes"),
      { headers, data: { scopes: value } },
    );
    assert.equal(res.status(), 200);
  };
  await page.goto(base.href);
  await page.getByLabel("用戶名稱").fill(account.username);
  await page.getByLabel("密碼", { exact: true }).fill(account.password);
  await page.getByRole("button", { name: "登入 Finder" }).click();
  const item = page
    .locator("[data-finder-item]")
    .filter({ hasText: fixture.document })
    .first();
  const skip = page.getByRole("button", { name: "繼續使用密碼" });
  await item.or(skip).first().waitFor();
  if (await skip.isVisible()) await skip.click();
  await item.dblclick();
  const preview = page.getByRole("dialog", {
    name: "文件視窗 " + fixture.document,
    exact: true,
  });
  await expect(preview).toBeVisible();
  await page.mouse.click(2, 2);
  const dock = page.getByRole("button", {
    name: "還原文件視窗 " + fixture.document,
  });
  await expect(dock).toBeVisible();
  await dock.evaluate((el) => (window.qaOriginalDockButton = el));
  const selfURL = api("users?username=self");
  const focus = () =>
    page.evaluate(() => window.dispatchEvent(new Event("focus")));
  const unchanged = page.waitForResponse(selfURL);
  await focus();
  await unchanged;
  await expect(dock).toBeVisible();
  assert(
    await dock.evaluate((el) => el === window.qaOriginalDockButton),
    "unchanged profile remounted a document",
  );

  // Delay the already-authorized profile response across a newer foreground check.
  let sampled, release, delivered;
  const completed = new Promise((r) => (delivered = r));
  const captured = new Promise((r) => (sampled = r));
  const held = new Promise((r) => (release = r));
  await page.route(
    selfURL,
    async (route) => {
      const response = await route.fetch();
      sampled();
      await held;
      await route.fulfill({ response }).catch(() => {});
      delivered();
    },
    { times: 1 },
  );
  await focus();
  await captured;
  await expect(dock).toBeHidden();
  await scopes([]);
  const updated = page.waitForResponse(selfURL);
  await focus();
  await updated;
  await expect(dock).toHaveCount(0);
  release();
  await completed;
  await expect(page.locator("[data-finder-item]")).toHaveCount(0);
  await expect(page.locator(".quick-window")).toHaveCount(0);
  const self = await ctx.request.get(selfURL);
  assert.equal((await self.json()).scopes.length, 0);
  await expect(
    page.getByRole("button", { name: "帳號選單 " + account.username }).first(),
  ).toBeVisible();
  console.log(
    "PASS unchanged rights retain parked document; focus masks stale UI and drops Dock, preview and listing after admin removal",
  );
  await page.clock.install();
  await scopes(account.scopes);
  // Register the app's interval against the installed clock by reloading.
  await page.reload();
  await item.waitFor();
  await scopes([]);
  const tick = page.waitForResponse(selfURL);
  await page.clock.fastForward(60001);
  await tick;
  await expect(item).toHaveCount(0);
  console.log(
    "PASS periodic self check adopts revoked source without a focus event",
  );
} finally {
  if (created)
    await admin.delete(api("finder/admin/users/" + created), { headers });
  await admin.dispose();
  await browser.close();
}
