import { useEffect, useState } from "react";
import { AccountAvatarEditor } from "./AccountAvatar";
import { MCPAccountPanel } from "./MCPAccountPanel";
import { APIError, request, type User } from "./api";
import {
  accounts,
  announceSession,
  loginPlatform,
  openAccountLogin,
  platformAvailable,
  remember,
} from "./finder-auth";

interface BrowserSessions {
  expiresAt?: string;
  accounts: { username: string; expiresAt: string }[];
  hasPlatform: boolean;
}

export function WebAccountPanel({
  user,
  onSessionChanged,
  openMCP = false,
}: {
  user: User;
  onSessionChanged: () => void | Promise<void>;
  openMCP?: boolean;
}) {
  const [showMCP, setShowMCP] = useState(openMCP);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [sessions, setSessions] = useState<BrowserSessions>();
  const [available, setAvailable] = useState(false);
  const metadata = accounts();
  const current = metadata.find((a) => a.username === user.username);
  const activeNames = new Set(sessions?.accounts.map((a) => a.username));
  const names = new Set([...activeNames, ...metadata.map((a) => a.username)]);
  names.delete(user.username);

  useEffect(() => {
    const controller = new AbortController();
    request<BrowserSessions>("auth/accounts", { signal: controller.signal })
      .then(setSessions)
      .catch(() => {
        if (!controller.signal.aborted) setError("未能讀取帳戶登入狀態。");
      });
    void platformAvailable().then(setAvailable);
    return () => controller.abort();
  }, [user.username]);

  function signIn(username: string, setup = false) {
    openAccountLogin({ username, setup, changed: onSessionChanged });
  }

  async function switchTo(username: string) {
    if (!activeNames.has(username)) {
      signIn(username);
      return;
    }
    setBusy(true);
    setError("");
    try {
      await request("auth/accounts/switch", {
        method: "POST",
        json: { username },
      });
      announceSession();
      await onSessionChanged();
    } catch (reason) {
      if (reason instanceof APIError && reason.status === 401) signIn(username);
      else setError("未能切換帳戶，請再試。");
    } finally {
      setBusy(false);
    }
  }

  async function renew() {
    setBusy(true);
    setError("");
    try {
      await loginPlatform(user.username, true);
      announceSession();
      setSessions(await request<BrowserSessions>("auth/accounts"));
    } catch {
      setError("未能完成裝置驗證，請再試。");
    } finally {
      setBusy(false);
    }
  }

  async function disable() {
    if (!current?.credentialID) return;
    setBusy(true);
    setError("");
    try {
      await request(
        "auth/platform/credentials/" + encodeURIComponent(current.credentialID),
        { method: "DELETE" },
      );
      remember({ username: user.username, choice: "password" });
      setSessions(await request<BrowserSessions>("auth/accounts"));
    } catch {
      setError("未能停用裝置驗證，請重新登入後再試。");
    } finally {
      setBusy(false);
    }
  }

  if (showMCP)
    return (
      <MCPAccountPanel
        key={user.username}
        user={user}
        back={() => setShowMCP(false)}
      />
    );

  return (
    <section aria-label="帳戶">
      <AccountAvatarEditor key={user.username} username={user.username} />
      {sessions?.expiresAt && (
        <p>
          登入有效至{" "}
          <time dateTime={sessions.expiresAt}>
            {new Date(sessions.expiresAt).toLocaleString("zh-HK")}
          </time>
        </p>
      )}
      {available && sessions?.hasPlatform && (
        <button disabled={busy} onClick={() => void renew()}>
          驗證並更新 14 日登入
        </button>
      )}
      {available &&
        sessions &&
        (current?.credentialID && sessions.hasPlatform ? (
          <button disabled={busy} onClick={() => void disable()}>
            停用此裝置的驗證
          </button>
        ) : (
          <button disabled={busy} onClick={() => signIn(user.username, true)}>
            重新登入以設定裝置驗證
          </button>
        ))}
      {Array.from(names).map((name) => (
        <button
          key={name}
          disabled={busy || !sessions}
          onClick={() => void switchTo(name)}
        >
          切換至 {name}
        </button>
      ))}
      <button disabled={busy} onClick={() => signIn("")}>
        登入其他帳戶
      </button>
      <button disabled={busy} onClick={() => setShowMCP(true)}>
        MCP 連接
      </button>
      {error && <p role="alert">{error}</p>}
    </section>
  );
}
