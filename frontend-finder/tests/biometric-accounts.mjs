// Run against a private loopback Finder with two disposable password users.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { chromium } from "@playwright/test";

const fixture = JSON.parse(await readFile(process.env.FINDER_AUTH_QA, "utf8"));
const base = new URL(fixture.base);
assert(
  ["127.0.0.1", "localhost"].includes(base.hostname),
  "Loopback QA required",
);
base.hostname = "localhost";
const api = (route) => new URL("api/" + route, base).href;
const { writer, reader } = fixture;
const browser = await chromium.launch(
  process.env.CHROME_BINARY
    ? { executablePath: process.env.CHROME_BINARY }
    : {},
);
const ctx = await browser.newContext();
const page = await ctx.newPage();
page.setDefaultTimeout(15000);
const cdp = await ctx.newCDPSession(page);
await cdp.send("WebAuthn.enable");
const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
  options: {
    protocol: "ctap2",
    transport: "internal",
    hasResidentKey: true,
    hasUserVerification: true,
    isUserVerified: true,
    automaticPresenceSimulation: true,
  },
});
let credentialID;
const profile = async () => {
  const response = await ctx.request.get(api("users?username=self"));
  return response.ok() ? (await response.json()).username : "";
};
const avatar = (name) =>
  page.getByRole("button", { name: "帳號選單 " + name, exact: true }).first();
async function accountPanel(account) {
  await avatar(account.user).click();
  await page.getByRole("menuitem", { name: "帳號", exact: true }).click();
}
async function password(account) {
  await page.getByLabel("用戶名稱", { exact: true }).fill(account.user);
  await page.getByLabel("密碼", { exact: true }).fill(account.password);
  const pending = page.waitForResponse((r) =>
    new URL(r.url()).pathname.endsWith("/auth/login"),
  );
  await page.getByRole("button", { name: "登入 Finder", exact: true }).click();
  let response = await pending;
  if (account.user === writer.user && process.env.FINDER_TEST_WRITER_OTP) {
    assert.equal(response.status(), 403);
    await page
      .getByLabel("一次性驗證碼")
      .fill(process.env.FINDER_TEST_WRITER_OTP);
    const verified = page.waitForResponse((r) =>
      new URL(r.url()).pathname.endsWith("/auth/login"),
    );
    await page
      .getByRole("button", { name: "登入 Finder", exact: true })
      .click();
    response = await verified;
  }
  assert.equal(response.status(), 204);
  assert.equal(await response.text(), "");
}
async function cookie(expectedLifetime = 14 * 86400) {
  const values = (await ctx.cookies(base.href)).filter(
    (c) => c.name === "filebrowser_quantum_jwt",
  );
  assert.equal(values.length, 1);
  const [value] = values;
  assert(value.httpOnly && value.sameSite === "Strict");
  const claims = JSON.parse(
    Buffer.from(value.value.split(".")[1], "base64url"),
  );
  assert.equal(claims.exp - claims.iat, expectedLifetime);
  assert(claims.aud.includes("finder-web"));
  return value;
}
try {
  const cap = await ctx.request.get(api("finder/capabilities"));
  assert.deepEqual((await cap.json()).authProviders, {
    password: true,
    nativeBiometric: true,
    webAuthn: true,
  });
  await page.goto(base.href);
  assert.equal(
    await page.getByRole("button", { name: /apple|google/i }).count(),
    0,
  );
  await password(writer);
  const options = page.waitForResponse((r) =>
    r.url().includes("/platform/begin-register"),
  );
  const finish = page.waitForResponse((r) =>
    r.url().includes("/platform/finish-register"),
  );
  await page.getByRole("button", { name: "啟用裝置驗證", exact: true }).click();
  const registration = (await (await options).json()).publicKey;
  assert.equal(
    registration.authenticatorSelection.userVerification,
    "required",
  );
  assert.equal(
    registration.authenticatorSelection.authenticatorAttachment,
    "platform",
  );
  const registered = await finish;
  assert.equal(registered.status(), 200);
  ({ credentialID } = await registered.json());
  assert(credentialID);
  await avatar(writer.user).waitFor();
  // An isolated test issuer can shorten only the initial password session.
  // The assertion still runs through the normal RP and production 14-day policy.
  if (process.env.FINDER_TEST_SHORT_PASSWORD_TTL) {
    const seconds = Number(process.env.FINDER_TEST_SHORT_PASSWORD_TTL);
    assert(seconds > 0 && seconds <= 30);
    const old = await cookie(seconds);
    const { exp } = JSON.parse(
      Buffer.from(old.value.split(".")[1], "base64url"),
    );
    await new Promise((resolve) =>
      setTimeout(resolve, Math.max(0, exp * 1000 - Date.now() + 100)),
    );
    const denied = await ctx.request.get(api("users?username=self"), {
      headers: { Authorization: "Bearer " + old.value },
    });
    assert.equal(denied.status(), 401);
    await page.reload();
    await page.getByLabel("用戶名稱").fill(writer.user);
    await page.getByRole("button", { name: "使用裝置驗證登入" }).click();
    await avatar(writer.user).waitFor();
    assert((await cookie()).value !== old.value);
    assert.equal(await profile(), writer.user);
    console.log(
      "PASS server rejected expired password token and accepted fresh platform UV for new 336-hour login",
    );
  } else {
    const initial = await cookie();
    assert.equal(await profile(), writer.user);
    console.log(
      "PASS platform registration with required UV, fixed 14-day HttpOnly session",
    );

    const sibling = await ctx.newPage();
    await sibling.goto(base.href);
    await sibling
      .getByRole("button", { name: "帳號選單 " + writer.user, exact: true })
      .first()
      .waitFor();
    await accountPanel(writer);
    await page.getByRole("button", { name: "登入其他帳戶" }).click();
    await page.getByLabel("用戶名稱").fill(reader.user);
    await page
      .getByLabel("密碼", { exact: true })
      .fill("incorrect-fixture-password");
    await page.getByRole("button", { name: "登入 Finder" }).click();
    await page.getByRole("alert").waitFor();
    assert.equal((await cookie()).value, initial.value);
    assert.equal(await profile(), writer.user);
    await page.getByRole("button", { name: "取消", exact: true }).click();
    await avatar(writer.user).waitFor();
    await accountPanel(writer);
    await page.getByRole("button", { name: "登入其他帳戶" }).click();
    await password(reader);
    await page.getByRole("button", { name: "繼續使用密碼" }).click();
    await avatar(reader.user).waitFor();
    await sibling
      .getByRole("button", { name: "帳號選單 " + reader.user, exact: true })
      .first()
      .waitFor();
    await cookie();
    await accountPanel(reader);
    await page
      .getByRole("button", { name: "切換至 " + writer.user, exact: true })
      .click();
    await avatar(writer.user).waitFor();
    assert.equal((await cookie()).value, initial.value);
    assert.equal(await profile(), writer.user);
    await sibling
      .getByRole("button", { name: "帳號選單 " + writer.user, exact: true })
      .first()
      .waitFor();
    await sibling.close();
    console.log(
      "PASS failed/cancelled account addition preserves A, A/B/A restores original session across tabs",
    );

    await accountPanel(writer);
    const deadline = await page
      .locator("time[datetime]")
      .last()
      .getAttribute("datetime");
    // User cancellation produces no assertion or cookie changes.
    await cdp.send("WebAuthn.setAutomaticPresenceSimulation", {
      authenticatorId,
      enabled: false,
    });
    const begin = page.waitForResponse((r) =>
      r.url().includes("/platform/begin-login"),
    );
    await page.getByRole("button", { name: "驗證並更新 14 日登入" }).click();
    await begin;
    await page.keyboard.press("Escape");
    // Headless Chrome may not present a cancellable OS sheet. Leaving the pending ceremony
    // has the same server effect. A reload aborts the browser request.
    await page.reload();
    await avatar(writer.user).waitFor();
    await accountPanel(writer);
    assert.equal((await cookie()).value, initial.value);
    assert.equal(
      await page.locator("time[datetime]").last().getAttribute("datetime"),
      deadline,
    );
    await cdp.send("WebAuthn.setAutomaticPresenceSimulation", {
      authenticatorId,
      enabled: true,
    });
    await cdp.send("WebAuthn.setResponseOverrideBits", {
      authenticatorId,
      isBadUV: true,
    });
    const denial = page.waitForResponse((r) =>
      r.url().includes("/platform/finish-login"),
    );
    await page.getByRole("button", { name: "驗證並更新 14 日登入" }).click();
    assert.equal((await denial).status(), 403);
    await page.getByRole("alert").waitFor();
    assert.equal(await profile(), writer.user);
    assert.equal((await cookie()).value, initial.value);
    await cdp.send("WebAuthn.setResponseOverrideBits", {
      authenticatorId,
      isBadUV: false,
    });
    const assertion = page.waitForResponse((r) =>
      r.url().includes("/platform/finish-login"),
    );
    await page.getByRole("button", { name: "驗證並更新 14 日登入" }).click();
    const success = await assertion;
    assert.equal(success.status(), 204);
    assert.equal(await success.text(), "");
    await avatar(writer.user).waitFor();
    assert.equal(await profile(), writer.user);
    const refreshed = await cookie();
    assert.notEqual(refreshed.value, initial.value);
    assert(
      Date.parse(
        await page.locator("time[datetime]").last().getAttribute("datetime"),
      ) >= Date.parse(deadline),
    );
    const retired = await ctx.request.get(api("users?username=self"), {
      headers: { Authorization: "Bearer " + initial.value },
    });
    assert.equal(retired.status(), 401);
    const replay = await ctx.request.post(success.url(), {
      headers: { Origin: base.origin, "Content-Type": "application/json" },
      data: success.request().postData(),
    });
    assert.equal(replay.status(), 403);
    assert.equal((await cookie()).value, refreshed.value);
    const renewal = await ctx.request.post(api("auth/renew"));
    assert.equal(renewal.status(), 204);
    assert.equal(await renewal.text(), "");
    const exposed = await page.evaluate(() =>
      [
        document.cookie,
        ...Object.values(localStorage),
        ...Object.values(sessionStorage),
      ].join(" "),
    );
    assert(
      !exposed.includes(refreshed.value) &&
        !exposed.includes(reader.password) &&
        !exposed.includes(writer.password),
    );
    console.log(
      "PASS UV-negative denial, verified assertion, replay denial, cookie-only renewal",
    );

    // Logout removes A's saved cookie and revokes its bearer; B remains available.
    await page.reload();
    await avatar(writer.user).click();
    await page.getByRole("menuitem", { name: "登出", exact: true }).click();
    await page.getByLabel("用戶名稱").waitFor();
    const savedForA = (await ctx.cookies(api("auth/accounts"))).find(
      (c) => c.value === refreshed.value,
    );
    assert.equal(savedForA, undefined);
    const stale = await ctx.request.get(api("users?username=self"), {
      headers: { Authorization: "Bearer " + refreshed.value },
    });
    assert.equal(stale.status(), 401);
    await page
      .getByRole("button", { name: "繼續以 " + reader.user + " 登入" })
      .click();
    await avatar(reader.user).waitFor();
    await accountPanel(reader);
    await page
      .getByRole("button", { name: "切換至 " + writer.user, exact: true })
      .click();
    await page.getByLabel("密碼", { exact: true }).waitFor();
    assert.equal(await profile(), reader.user);
    // With no valid target session, authenticate A independently of B.
    await page.getByRole("button", { name: "使用裝置驗證登入" }).click();
    await avatar(writer.user).waitFor();
    assert.equal(await profile(), writer.user);
    await page.reload();
    await avatar(writer.user).click();
    await page.getByRole("menuitem", { name: "登出", exact: true }).click();
    await page.getByLabel("用戶名稱").waitFor();
    await password(writer);
    await avatar(writer.user).waitFor();
    assert.equal(await profile(), writer.user);
    await accountPanel(writer);
    await page
      .getByRole("button", { name: "停用此裝置的驗證", exact: true })
      .click();
    await page
      .getByRole("button", { name: "重新登入以設定裝置驗證" })
      .waitFor();
    const removed = await ctx.request.post(
      api(
        "auth/platform/begin-login?username=" + encodeURIComponent(writer.user),
      ),
      { headers: { Origin: base.origin } },
    );
    assert.equal(removed.status(), 403);
    credentialID = undefined;
    console.log(
      "PASS password fallback after registration and server-side credential removal",
    );
  }
} finally {
  if (credentialID) {
    const cleanup = await ctx.request.post(
      api(
        "auth/login?session=finder-web&username=" +
          encodeURIComponent(writer.user),
      ),
      {
        headers: {
          "X-Password": encodeURIComponent(writer.password),
          "X-Secret": process.env.FINDER_TEST_WRITER_OTP || "",
        },
      },
    );
    if (cleanup.ok())
      await ctx.request.delete(
        api("auth/platform/credentials/" + encodeURIComponent(credentialID)),
        { headers: { Origin: base.origin } },
      );
  }
  await browser.close();
}
