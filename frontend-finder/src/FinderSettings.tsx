import { useEffect, useRef, useState, type FormEvent } from "react";
import { APIError, request, type Rights, type User } from "./api";
import "./settings.css";

type Source = { name: string; readOnly: boolean };
type Scope = { name: string; scope: string; permissions: Rights };
type Member = {
  id: string;
  username: string;
  admin: boolean;
  current: boolean;
  scopes: Scope[];
};
type Policy = { name: string; enabled: boolean; days: number };
type Directory = { users: Member[]; sources: Source[] };
const grants = [
  ["view", "瀏覽"],
  ["download", "下載"],
  ["create", "新增"],
  ["modify", "修改"],
  ["delete", "刪除"],
] as const;
const emptyRights = {
  view: true,
  download: false,
  create: false,
  modify: false,
  delete: false,
};
const adminPath = "finder/admin/";
const describe = (reason: unknown) =>
  reason instanceof Error ? reason.message : String(reason);

function ScopeEditor({
  sources,
  scopes,
  set,
  locked,
}: {
  sources: Source[];
  scopes: Scope[];
  set: (next: Scope[]) => void;
  locked: boolean;
}) {
  return (
    <div className="settings-scopes">
      {sources.map((source) => {
        const item = scopes.find((s) => s.name === source.name);
        const replace = (scope: Scope) =>
          set(scopes.map((s) => (s.name === source.name ? scope : s)));
        return (
          <fieldset key={source.name} disabled={locked}>
            <legend>
              {source.name}
              {source.readOnly && "（唯讀）"}
            </legend>
            <label className="settings-check">
              <input
                type="checkbox"
                checked={!!item?.permissions.view}
                onChange={(e) =>
                  set([
                    ...scopes.filter((s) => s.name !== source.name),
                    ...(e.target.checked
                      ? [
                          {
                            name: source.name,
                            scope: item?.scope || "/",
                            permissions: { ...emptyRights },
                          },
                        ]
                      : []),
                  ])
                }
              />
              顯示此來源
            </label>
            {item?.permissions.view && (
              <>
                <label>
                  可見資料夾
                  <input
                    value={item.scope}
                    required
                    placeholder="/"
                    autoCapitalize="none"
                    spellCheck={false}
                    onChange={(e) =>
                      replace({ ...item, scope: e.target.value })
                    }
                  />
                </label>
                <div className="settings-grants">
                  {grants.slice(1).map(([key, label]) => (
                    <label key={key} className="settings-check">
                      <input
                        type="checkbox"
                        disabled={source.readOnly && key !== "download"}
                        checked={
                          !!item.permissions[key] &&
                          (!source.readOnly || key === "download")
                        }
                        onChange={(e) =>
                          replace({
                            ...item,
                            permissions: {
                              ...item.permissions,
                              [key]: e.target.checked,
                            },
                          })
                        }
                      />
                      {label}
                    </label>
                  ))}
                </div>
              </>
            )}
          </fieldset>
        );
      })}
    </div>
  );
}

function MemberEditor({
  member,
  sources,
  requiresPassword,
  changed,
  cancel,
}: {
  member?: Member;
  sources: Source[];
  requiresPassword: boolean;
  changed: (member: Member, deleted?: boolean) => void;
  cancel: () => void;
}) {
  const creating = !member;
  const locked = !!(member?.current || member?.admin);
  const [username, setUsername] = useState(member?.username ?? "");
  const [password, setPassword] = useState("");
  const [actor, setActor] = useState("");
  const [scopes, setScopes] = useState(member?.scopes ?? []);
  const [deleting, setDeleting] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy || locked) return;
    setBusy(true);
    setError("");
    setSaved(false);
    try {
      const headers = requiresPassword
        ? { "X-Password": encodeURIComponent(actor) }
        : undefined;
      if (member && deleting) {
        await request(adminPath + "users/" + member.id, {
          method: "DELETE",
          headers,
        });
        changed(member, true);
      } else {
        const next = await request<Member>(
          adminPath + (member ? "users/" + member.id + "/scopes" : "users"),
          {
            method: creating ? "POST" : "PUT",
            headers,
            json: creating
              ? { username: username.trim(), password, scopes }
              : { scopes },
          },
        );
        setPassword("");
        setActor("");
        setScopes(next.scopes);
        changed(next);
        setSaved(true);
      }
    } catch (err) {
      setError(
        err instanceof APIError && err.status === 401
          ? "未能確認管理員身分，請重新輸入密碼。"
          : describe(err),
      );
    } finally {
      setBusy(false);
    }
  }
  return (
    <form className="settings-member" onSubmit={submit}>
      <h3>{creating ? "新增普通帳戶" : username}</h3>
      {creating && (
        <>
          <label>
            帳戶名稱
            <input
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              required
              autoComplete="off"
            />
          </label>
          <label>
            新帳戶密碼
            <input
              type="password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              required
              autoComplete="new-password"
            />
          </label>
        </>
      )}
      {!deleting && (
        <ScopeEditor
          sources={sources}
          scopes={scopes}
          set={(next) => {
            setSaved(false);
            setScopes(next);
          }}
          locked={locked || busy}
        />
      )}
      {deleting && (
        <p>刪除帳戶「{username}」後，該帳戶會失去 Finder 存取權。</p>
      )}
      {!locked && requiresPassword && (
        <label>
          目前管理員密碼
          <input
            type="password"
            value={actor}
            onChange={(e) => setActor(e.target.value)}
            autoComplete="current-password"
            required
          />
        </label>
      )}
      {error && <p role="alert">{error}</p>}
      {saved && <p role="status">已儲存權限</p>}
      <div className="settings-buttons">
        {!locked && (
          <button
            className={deleting ? "settings-danger" : "primary"}
            disabled={busy}
            type="submit"
          >
            {deleting ? "確認刪除帳戶" : creating ? "建立帳戶" : "儲存權限"}
          </button>
        )}
        {!locked && !creating && !deleting && (
          <button
            type="button"
            className="settings-danger"
            disabled={busy}
            onClick={() => {
              setDeleting(true);
              setError("");
            }}
          >
            刪除帳戶…
          </button>
        )}
        {(creating || deleting) && (
          <button
            type="button"
            disabled={busy}
            onClick={() =>
              deleting ? (setDeleting(false), setActor("")) : cancel()
            }
          >
            取消
          </button>
        )}
      </div>
    </form>
  );
}

function RetentionEditor({
  policy,
  changed,
}: {
  policy: Policy;
  changed: (p: Policy) => void;
}) {
  const [enabled, enable] = useState(policy.enabled);
  const [days, setDays] = useState(String(policy.days));
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [error, setError] = useState("");
  async function save(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    if (
      enabled &&
      (!policy.enabled || Number(days) < policy.days) &&
      !confirm
    ) {
      setConfirm(true);
      return;
    }
    setBusy(true);
    setError("");
    try {
      const next = await request<Policy>(adminPath + "retention", {
        method: "PUT",
        json: { name: policy.name, enabled, days: Number(days) },
      });
      changed(next);
      setConfirm(false);
    } catch (err) {
      setError(describe(err));
    } finally {
      setBusy(false);
    }
  }
  return (
    <form onSubmit={save} className="settings-policy">
      <h3>{policy.name}</h3>
      <label className="settings-check">
        <input
          type="checkbox"
          checked={enabled}
          onChange={(e) => {
            enable(e.target.checked);
            if (!e.target.checked) setDays(String(policy.days));
            setConfirm(false);
          }}
        />
        自動清理回收筒
      </label>
      {enabled && (
        <label>
          保留日數
          <input
            type="number"
            min="1"
            max="3650"
            step="1"
            required
            value={days}
            onChange={(e) => {
              setDays(e.target.value);
              setConfirm(false);
            }}
          />
        </label>
      )}
      {confirm && <p>回收筒內已超過 {days} 日的項目亦會永久清理。</p>}
      {error && <p role="alert">{error}</p>}
      {(enabled !== policy.enabled || Number(days) !== policy.days) && (
        <div className="settings-buttons">
          <button
            className={confirm ? "settings-danger" : "primary"}
            disabled={busy}
          >
            {confirm ? "確認永久清理規則" : "儲存規則"}
          </button>
          {confirm && (
            <button
              type="button"
              onClick={() => {
                enable(policy.enabled);
                setDays(String(policy.days));
                setConfirm(false);
              }}
            >
              取消
            </button>
          )}
        </div>
      )}
    </form>
  );
}

export function FinderSettings({
  user,
  hidden,
  toggleHidden,
  close,
}: {
  user: User;
  hidden: boolean;
  toggleHidden: () => void;
  close: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [page, setPage] = useState("一般");
  const [directory, setDirectory] = useState<Directory>();
  const [policies, setPolicies] = useState<Policy[]>([]);
  const [requiresPassword, setRequiresPassword] = useState(true);
  const [selection, select] = useState<string | null>(null);
  const [error, setError] = useState("");
  const [attempt, retry] = useState(0);
  useEffect(() => {
    const node = dialog.current;
    node?.showModal();
    return () => node?.close();
  }, []);
  useEffect(() => {
    if (!user.permissions?.admin) return;
    const controller = new AbortController();
    const options = { signal: controller.signal };
    setError("");
    Promise.all([
      request<Directory>(adminPath + "users", options),
      request<{ sources: Policy[] }>(adminPath + "retention", options),
      request<{ requiresActorPassword: boolean }>(
        adminPath + "status",
        options,
      ),
    ])
      .then(([accounts, retention, status]) => {
        if (!controller.signal.aborted) {
          setDirectory(accounts);
          setPolicies(retention.sources);
          setRequiresPassword(status.requiresActorPassword);
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted) setError(describe(err));
      });
    return () => controller.abort();
  }, [attempt, user.username, user.permissions?.admin]);
  return (
    <dialog
      ref={dialog}
      className="finder-settings"
      aria-label="Finder 設定"
      onCancel={close}
      onClick={(e) => {
        if (e.target === dialog.current) close();
      }}
    >
      <section>
        <header>
          <h2>設定</h2>
          <button type="button" onClick={close}>
            完成
          </button>
        </header>
        <nav aria-label="設定分類">
          {(user.permissions?.admin
            ? ["一般", "帳戶與權限", "回收筒"]
            : ["一般"]
          ).map((label) => (
            <button
              key={label}
              aria-pressed={page === label}
              onClick={() => setPage(label)}
            >
              {label}
            </button>
          ))}
        </nav>
        <main>
          {page === "一般" ? (
            <>
              <h3>{user.username}</h3>
              <label className="settings-check">
                <input
                  type="checkbox"
                  checked={hidden}
                  onChange={toggleHidden}
                />
                顯示隱藏檔案
              </label>
              <h3>可見來源</h3>
              {(user.scopes ?? [])
                .filter((s) => s.permissions.view)
                .map((s) => (
                  <p key={s.name}>
                    <strong>{s.name}</strong>　
                    {grants
                      .filter(([key]) => s.permissions[key])
                      .map(([, v]) => v)
                      .join("、")}
                  </p>
                ))}
            </>
          ) : error ? (
            <>
              <p role="alert">{error}</p>
              <button onClick={() => retry((v) => v + 1)}>重新載入</button>
            </>
          ) : !directory ? (
            <p role="status">載入中⋯</p>
          ) : page === "回收筒" ? (
            policies.map((p) => (
              <RetentionEditor
                key={p.name}
                policy={p}
                changed={(next) =>
                  setPolicies((old) =>
                    old.map((x) => (x.name === next.name ? next : x)),
                  )
                }
              />
            ))
          ) : (
            <>
              <label>
                選擇帳戶
                <select
                  value={selection ?? ""}
                  onChange={(e) => select(e.target.value || null)}
                >
                  <option value="">選擇帳戶…</option>
                  {directory.users.map((m) => (
                    <option key={m.id} value={m.id}>
                      {m.username}
                      {m.admin ? "（管理員）" : ""}
                    </option>
                  ))}
                  <option value="new">新增普通帳戶…</option>
                </select>
              </label>
              {selection && (
                <MemberEditor
                  key={selection}
                  member={directory.users.find((m) => m.id === selection)}
                  sources={directory.sources}
                  requiresPassword={requiresPassword}
                  cancel={() => select(null)}
                  changed={(member, deleted) => {
                    setDirectory(
                      (old) =>
                        old && {
                          ...old,
                          users: [
                            ...old.users.filter((x) => x.id !== member.id),
                            ...(deleted ? [] : [member]),
                          ].sort((a, b) =>
                            a.username.localeCompare(b.username),
                          ),
                        },
                    );
                    select(deleted ? null : member.id);
                  }}
                />
              )}
            </>
          )}
        </main>
      </section>
    </dialog>
  );
}
