import { useEffect, useRef, useState, type FormEvent } from "react";
import { APIError, request, type User } from "./api";
import "./mcp-account.css";

const accessScopes = {
  "finder:read": "讀取",
  "finder:create": "新增",
  "finder:modify": "修改",
  "finder:delete": "移入回收筒及搬移",
  "finder:download": "簽發下載連結",
  "finder:share": "建立及管理分享",
  "finder:revoke": "撤銷檔案分享",
  "finder:purge": "永久清理",
  "finder:admin": "管理操作",
};

const extraScopes = [
  "finder:download",
  "finder:share",
  "finder:revoke",
  "finder:purge",
  "finder:admin",
] as const;

type ExtraScope = (typeof extraScopes)[number];
type Mode = "oauth" | "token";
type Credential = {
  id: string;
  name: string;
  client_id?: string;
  scopes: string[];
  created_at: string;
  expires_at: string;
};
type CredentialList = { grants: Credential[] } | { tokens: Credential[] };
type IssuedToken = { token: string; credential: Credential };
type TokenInput = {
  name: string;
  preset: "read" | "inherit";
  expires_in_days: number;
  extra_scopes: ExtraScope[];
};

const routes: Record<Mode, string> = {
  oauth: "finder/mcp/oauth-grants",
  token: "finder/mcp/tokens",
};

function requestError(error: unknown, fallback: string) {
  if (error instanceof APIError) {
    if (error.status === 401) return "登入已失效，請重新登入。";
    if (error.status === 409)
      return "帳戶或授權狀態有變，請重新開啟 MCP 連接。";
  }
  return fallback;
}

export function MCPAccountPanel({
  user,
  back,
}: {
  user: User;
  back: () => void;
}) {
  const [mode, setMode] = useState<Mode>("oauth");
  const [resource, setResource] = useState<string>();
  const heading = useRef<HTMLHeadingElement>(null);

  useEffect(() => {
    heading.current?.focus();
    const controller = new AbortController();
    void fetch("/.well-known/oauth-protected-resource/mcp", {
      credentials: "omit",
      cache: "no-store",
      redirect: "error",
      signal: controller.signal,
    })
      .then(async (response) => {
        if (!response.ok) return;
        const metadata: { resource?: string } = await response.json();
        if (!controller.signal.aborted && typeof metadata.resource === "string")
          setResource(metadata.resource);
      })
      .catch(() => {});
    return () => controller.abort();
  }, []);

  return (
    <section className="mcp-account" aria-labelledby="mcp-account-title">
      <button type="button" className="mcp-back" onClick={back}>
        返回帳號
      </button>
      <h3 id="mcp-account-title" ref={heading} tabIndex={-1}>
        MCP 連接
      </h3>
      <p className="mcp-current-account">
        瀏覽器目前登入 <strong>{user.username}</strong>
      </p>
      <p>
        檔案存取即時跟隨此帳戶的資料夾、來源及群組權限。選擇的操作範圍是上限。
      </p>
      {resource && (
        <p>
          MCP 網址 <code>{resource}</code>
        </p>
      )}
      <div className="mcp-actions" role="group" aria-label="連接方式">
        <button
          type="button"
          aria-pressed={mode === "oauth"}
          onClick={() => setMode("oauth")}
        >
          OAuth
        </button>
        <button
          type="button"
          aria-pressed={mode === "token"}
          onClick={() => setMode("token")}
        >
          個人 Token
        </button>
      </div>
      <Credentials key={mode} mode={mode} username={user.username} />
    </section>
  );
}

function Credentials({ mode, username }: { mode: Mode; username: string }) {
  const [items, setItems] = useState<Credential[]>();
  const [unavailable, setUnavailable] = useState(false);
  const [invalidated, setInvalidated] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [confirm, setConfirm] = useState<Credential>();
  const [issued, setIssued] = useState<IssuedToken>();
  const lifetime = useRef<AbortController>(null);
  const route = routes[mode];
  const oauth = mode === "oauth";
  const credentialName = oauth ? "OAuth 授權" : "個人 Token";
  const accountHeader = encodeURIComponent(username);
  const confirmTitle = "mcp-revoke-title";

  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    const invalidate = () => {
      controller.abort();
      setIssued(undefined);
      setItems(undefined);
      setConfirm(undefined);
      setInvalidated(true);
    };
    window.addEventListener("finder-session-changing", invalidate);
    window.addEventListener("pagehide", invalidate);
    void request<CredentialList>(route, {
      signal: controller.signal,
      headers: { "X-Finder-Username": accountHeader },
    })
      .then((result) => {
        if (!controller.signal.aborted)
          setItems(("grants" in result ? result.grants : result.tokens) ?? []);
      })
      .catch((reason) => {
        if (controller.signal.aborted) return;
        if (reason instanceof APIError && reason.status === 404)
          setUnavailable(true);
        else setError(requestError(reason, "未能載入連接，請再試。"));
      });
    return () => {
      controller.abort();
      window.removeEventListener("finder-session-changing", invalidate);
      window.removeEventListener("pagehide", invalidate);
    };
  }, [route, accountHeader, attempt]);

  async function createToken(json: TokenInput) {
    const signal = lifetime.current?.signal;
    if (!signal || signal.aborted || busy) return false;
    setError("");
    setNotice("");
    setBusy(true);
    try {
      const result = await request<IssuedToken>(route, {
        method: "POST",
        headers: { "X-Finder-Username": accountHeader },
        json,
        signal,
      });
      if (signal.aborted) return false;
      setIssued(result);
      setItems((previous) => [result.credential, ...(previous ?? [])]);
      return true;
    } catch (reason) {
      if (!signal.aborted)
        setError(
          requestError(
            reason,
            "未能確認 Token 是否已建立。請重新開啟清單查看。",
          ),
        );
      return false;
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  }

  async function revoke() {
    const signal = lifetime.current?.signal;
    if (!confirm || !signal || signal.aborted || busy) return;
    setError("");
    setNotice("");
    setBusy(true);
    try {
      await request(route + "/" + encodeURIComponent(confirm.id), {
        method: "DELETE",
        headers: { "X-Finder-Username": accountHeader },
        signal,
      });
      if (signal.aborted) return;
      setItems((previous) =>
        previous?.filter((item) => item.id !== confirm.id),
      );
      if (issued?.credential.id === confirm.id) setIssued(undefined);
      setConfirm(undefined);
      setNotice(`已撤銷「${confirm.name}」。`);
    } catch (reason) {
      if (!signal.aborted)
        setError(requestError(reason, "未能撤銷連接，請再試。"));
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  }

  if (invalidated) return <p role="status">正在更新瀏覽器帳戶⋯</p>;
  if (unavailable) return <p role="status">此 Finder 未啟用 MCP 自助連接。</p>;

  return (
    <>
      {oauth ? (
        <p>
          在支援 OAuth 的 MCP 客戶端加入此 MCP 網址。客戶端會開啟 Finder
          授權頁。登入後核對應用程式、回傳網址及操作範圍，再允許或拒絕。
        </p>
      ) : (
        <p>
          在客戶端加入此 MCP 網址，並填寫個人 Token。手動設定 HTTP header
          時，使用 <code>Authorization: Bearer &lt;Token&gt;</code>。
        </p>
      )}
      {error && <p role="alert">{error}</p>}
      {notice && <p role="status">{notice}</p>}
      {!items &&
        (error ? (
          <button
            type="button"
            onClick={() => {
              setError("");
              setAttempt((n) => n + 1);
            }}
          >
            再試一次
          </button>
        ) : (
          <p role="status">載入連接⋯</p>
        ))}
      {items && (
        <>
          {!oauth &&
            (issued ? (
              <NewToken
                token={issued.token}
                done={(copied) => {
                  setIssued(undefined);
                  if (copied) setNotice("已複製 Token。");
                }}
              />
            ) : (
              <TokenForm
                username={username}
                busy={busy || !!confirm}
                create={createToken}
              />
            ))}
          <h4>{credentialName}紀錄</h4>
          {items.length === 0 ? (
            <p>暫時未有{credentialName}。</p>
          ) : (
            <ul className="mcp-credentials">
              {items.map((item) => (
                <li key={item.id}>
                  <strong>{item.name}</strong>
                  {item.client_id && (
                    <p>
                      客戶端 ID <code>{item.client_id}</code>
                    </p>
                  )}
                  <p>
                    {item.scopes
                      .map(
                        (scope) =>
                          accessScopes[scope as keyof typeof accessScopes] ??
                          scope,
                      )
                      .join("、")}
                  </p>
                  <p>
                    到期時間{" "}
                    <time dateTime={item.expires_at}>
                      {new Date(item.expires_at).toLocaleString("zh-HK")}
                    </time>
                    {Date.parse(item.expires_at) <= Date.now() && "（已到期）"}
                  </p>
                  {confirm?.id === item.id ? (
                    <div
                      className="mcp-confirm"
                      role="group"
                      aria-labelledby={confirmTitle}
                    >
                      <p id={confirmTitle}>
                        撤銷 <strong>{username}</strong> 的「{item.name}
                        」？此憑證將立即失效。
                      </p>
                      <div className="mcp-actions">
                        <button
                          type="button"
                          autoFocus
                          disabled={busy}
                          onClick={() => setConfirm(undefined)}
                        >
                          取消
                        </button>
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void revoke()}
                        >
                          確認撤銷
                        </button>
                      </div>
                    </div>
                  ) : (
                    <button
                      type="button"
                      disabled={busy || !!confirm}
                      onClick={() => setConfirm(item)}
                      aria-label={`撤銷 ${item.name}`}
                    >
                      撤銷
                    </button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </>
      )}
    </>
  );
}

function TokenForm({
  username,
  busy,
  create,
}: {
  username: string;
  busy: boolean;
  create: (input: TokenInput) => Promise<boolean>;
}) {
  const [name, setName] = useState("");
  const [preset, setPreset] = useState<TokenInput["preset"]>("read");
  const [days, setDays] = useState(14);
  const [extra, setExtra] = useState<ExtraScope[]>([]);
  const [confirm, setConfirm] = useState(false);
  const label = name.trim();
  const invalidName = Array.from(label).length > 80 || /\p{Cc}/u.test(label);

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (label && !invalidName) setConfirm(true);
  }

  async function issue() {
    const created = await create({
      name: label,
      preset,
      expires_in_days: days,
      extra_scopes: extra,
    });
    if (!created) setConfirm(false);
  }

  return (
    <form className="mcp-token-form" onSubmit={submit}>
      <fieldset disabled={busy || confirm}>
        <legend>建立個人 Token</legend>
        <label>
          名稱
          <input
            autoComplete="off"
            required
            value={name}
            aria-invalid={invalidName || undefined}
            aria-describedby={invalidName ? "mcp-token-name-error" : undefined}
            onChange={(event) => setName(event.target.value)}
          />
        </label>
        {invalidName && (
          <p id="mcp-token-name-error">
            名稱最多 80 字，並須使用可顯示的字元。
          </p>
        )}
        <label>
          操作範圍
          <select
            value={preset}
            onChange={(event) =>
              setPreset(event.target.value === "inherit" ? "inherit" : "read")
            }
          >
            <option value="read">唯讀</option>
            <option value="inherit">跟隨帳戶檔案權限</option>
          </select>
        </label>
        {preset === "inherit" && (
          <p>包括讀取、新增、修改、搬移及移入回收筒，仍受帳戶權限限制。</p>
        )}
        <fieldset className="mcp-extra">
          <legend>額外操作</legend>
          {extraScopes.map((scope) => (
            <label key={scope}>
              <input
                type="checkbox"
                checked={extra.includes(scope)}
                onChange={(event) => {
                  setExtra(
                    event.target.checked
                      ? [...extra, scope]
                      : extra.filter((entry) => entry !== scope),
                  );
                }}
              />
              {accessScopes[scope]}
            </label>
          ))}
        </fieldset>
        <label>
          有效期
          <select
            value={days}
            onChange={(event) => setDays(Number(event.target.value))}
          >
            {[7, 14, 30, 90].map((value) => (
              <option key={value} value={value}>
                {value} 日
              </option>
            ))}
          </select>
        </label>
        <button type="submit" disabled={!label || invalidName}>
          建立 Token
        </button>
      </fieldset>
      {confirm && (
        <div
          className="mcp-confirm"
          role="group"
          aria-labelledby="mcp-issue-title"
        >
          <p id="mcp-issue-title">
            為 <strong>{username}</strong> 建立「{label}」？
          </p>
          <div className="mcp-actions">
            <button
              type="button"
              autoFocus
              disabled={busy}
              onClick={() => setConfirm(false)}
            >
              取消
            </button>
            <button type="button" disabled={busy} onClick={() => void issue()}>
              確認建立
            </button>
          </div>
        </div>
      )}
    </form>
  );
}

function NewToken({
  token,
  done,
}: {
  token: string;
  done: (copied: boolean) => void;
}) {
  const [copyError, setCopyError] = useState(false);
  const [copying, setCopying] = useState(false);
  const value = useRef<HTMLInputElement>(null);

  async function copy() {
    setCopying(true);
    try {
      await navigator.clipboard.writeText(token);
      done(true);
    } catch {
      setCopying(false);
      setCopyError(true);
      value.current?.focus();
      value.current?.select();
    }
  }

  return (
    <section className="mcp-issued" aria-label="新 Token">
      <p>Token 只顯示一次。複製或關閉後會隱藏，請立即保存。</p>
      <input
        ref={value}
        aria-label="新 Token"
        autoFocus
        autoComplete="off"
        readOnly
        spellCheck={false}
        value={token}
      />
      {copyError && (
        <p role="alert">未能自動複製。請手動複製已選取的 Token，再按完成。</p>
      )}
      <div className="mcp-actions">
        <button type="button" disabled={copying} onClick={() => void copy()}>
          複製 Token
        </button>
        <button type="button" disabled={copying} onClick={() => done(false)}>
          完成
        </button>
      </div>
    </section>
  );
}
