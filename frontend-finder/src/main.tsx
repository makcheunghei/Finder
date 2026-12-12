import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useRef,
  useMemo,
  useState,
} from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { APIError, base, config, request, type User } from "./api";
import {
  announceSession,
  nextLogin,
  watchSessions,
  type AccountLogin,
} from "./finder-auth";
import { Login } from "./Login";
import "./style.css";
import { FinderWindow } from "./FinderWindow";
const SharedPage = lazy(() =>
  import("./Share").then((m) => ({ default: m.SharedPage })),
);

function mcpOAuthReturn() {
  const path = new URLSearchParams(location.search).get("mcpOAuthReturn");
  if (!path?.startsWith("/mcp/oauth/authorize?") || path.includes("#")) return;
  const target = new URL(path, location.origin);
  if (
    target.origin === location.origin &&
    target.pathname === "/mcp/oauth/authorize"
  )
    return target.href;
}

function accessKey(user: User | null | undefined) {
  if (!user) return "";
  const p = user.permissions;
  const scopes = (user.scopes || [])
    .map(
      ({ name, scope, permissions: r }) =>
        [
          name,
          scope || "/",
          !!r?.view,
          !!r?.download,
          !!r?.create,
          !!r?.modify,
          !!r?.delete,
        ] as const,
    )
    .sort((a, b) => a[0].localeCompare(b[0]) || a[1].localeCompare(b[1]));
  return JSON.stringify([
    user.username,
    user.loginMethod,
    !!p?.admin,
    !!p?.api,
    !!p?.share,
    !!p?.realtime,
    scopes,
  ]);
}

function App() {
  // An external navigation or its reload can omit the Strict cookie on the
  // document request. A same-origin API request can still see the session.
  const [user, setUser] = useState<User | null | undefined>(
    config.finderUser ?? undefined,
  );
  const [oauthReturn] = useState(mcpOAuthReturn);
  const [openMCP, setOpenMCP] = useState(
    () => new URLSearchParams(location.search).get("finderMCP") === "manage",
  );
  const [adding, setAdding] = useState<AccountLogin | null>(null);
  useEffect(() => {
    const open = (e: Event) =>
      setAdding((e as CustomEvent<AccountLogin>).detail);
    window.addEventListener("finder-account-login", open);
    return () => window.removeEventListener("finder-account-login", open);
  }, []);
  useEffect(watchSessions, []);
  const [fatal, setFatal] = useState("");
  const hash =
    config.shareHash ||
    decodeURIComponent(
      location.pathname.match(/\/public\/share\/([^/]+)/)?.[1] || "",
    );
  const authority = useRef(accessKey(user));
  const inFlight = useRef<AbortController | null>(null);
  const changingSession = useRef(false);
  const [sessionChange, setSessionChange] = useState<"switch" | "logout" | null>(null);
  const [checking, setChecking] = useState(false);
  const bootstrap = useCallback(async (guardWorkspace = false) => {
    inFlight.current?.abort();
    const check = new AbortController();
    inFlight.current = check;
    if (guardWorkspace) setChecking(true);
    try {
      const result = await request<User>("users", {
        query: { username: "self" },
        signal: check.signal,
      });
      if (check.signal.aborted) return;
      const profile = result.username === "anonymous" ? null : result;
      const key = accessKey(profile);
      if (authority.current && authority.current !== key) {
        delete window.finderFirstDirectory;
        history.replaceState(null, "", base);
      }
      authority.current = key;
      setUser((previous) =>
        previous !== undefined && accessKey(previous) === key
          ? previous
          : profile,
      );
      setFatal("");
    } catch (e) {
      if (check.signal.aborted) return;
      if (e instanceof APIError && [401, 403, 404].includes(e.status)) {
        delete window.finderFirstDirectory;
        authority.current = "";
        setUser(null);
        setFatal("");
      } else if (guardWorkspace || !authority.current)
        setFatal((e as Error).message);
    } finally {
      if (inFlight.current === check) {
        inFlight.current = null;
        if (!check.signal.aborted) setChecking(false);
      }
    }
  }, []);
  async function finishSessionChange() {
    delete window.finderFirstDirectory;
    history.replaceState(null, "", base);
    await bootstrap(true);
  }
  async function switchAccount(username: string) {
    if (changingSession.current) return;
    changingSession.current = true;
    inFlight.current?.abort();
    delete window.finderFirstDirectory;
    // The response can change the cookie before its promise resumes in the UI.
    flushSync(() => setSessionChange("switch"));
    try {
      await request("auth/accounts/switch", { method: "POST", json: { username } });
      announceSession();
      await finishSessionChange();
    } catch (e) {
      if (e instanceof APIError && e.status === 401)
        setAdding({ username, setup: false, changed: finishSessionChange });
      else setFatal("未能切換帳戶，請再試。");
    } finally {
      changingSession.current = false;
      setSessionChange(null);
    }
  }
  async function logout(username: string) {
    if (changingSession.current) return;
    changingSession.current = true;
    inFlight.current?.abort();
    // Stop workspace polling and previews before revoking their session.
    flushSync(() => setSessionChange("logout"));
    try {
      await request("auth/logout", { method: "POST" });
      delete window.finderFirstDirectory;
      history.replaceState(null, "", base);
      authority.current = "";
      setChecking(false);
      setUser(null);
      nextLogin(username);
      announceSession();
    } catch {
      await bootstrap(true);
    } finally {
      changingSession.current = false;
      setSessionChange(null);
    }
  }
  useEffect(() => {
    if (!hash && !config.finderUser) void bootstrap();
    return () => inFlight.current?.abort();
  }, [hash, bootstrap]);
  const signedIn = !!user;
  useEffect(() => {
    if (!signedIn || fatal || hash || adding || sessionChange) return;
    if (oauthReturn) {
      location.replace(oauthReturn);
    } else if (openMCP) {
      const entry = new URL(location.href);
      entry.searchParams.delete("finderMCP");
      history.replaceState(history.state, "", entry);
      setOpenMCP(false);
    }
  }, [signedIn, fatal, hash, adding, sessionChange, oauthReturn, openMCP]);
  useEffect(() => {
    if (!signedIn || hash || adding || sessionChange) return;
    const foreground = () => {
      if (!document.hidden && !changingSession.current) void bootstrap(true);
    };
    const visibility = () => {
      if (document.hidden) {
        inFlight.current?.abort();
        setChecking(true);
      } else foreground();
    };
    window.addEventListener("focus", foreground);
    document.addEventListener("visibilitychange", visibility);
    window.addEventListener("finder-session-expired", foreground);
    const timer = setInterval(() => {
      if (!document.hidden && !inFlight.current && !changingSession.current) void bootstrap();
    }, 60000);
    return () => {
      clearInterval(timer);
      window.removeEventListener("focus", foreground);
      document.removeEventListener("visibilitychange", visibility);
      window.removeEventListener("finder-session-expired", foreground);
    };
  }, [signedIn, hash, adding, sessionChange, bootstrap]);
  const visibleUser = useMemo(
    () =>
      user && {
        ...user,
        scopes: user.scopes?.filter((s) => s.permissions?.view !== false),
      },
    [user],
  );
  if (hash)
    return (
      <Suspense fallback={null}>
        <SharedPage hash={hash} />
      </Suspense>
    );
  if (sessionChange)
    return (
      <div className="empty" role="status">
        {sessionChange === "logout" ? "登出中⋯" : "切換帳戶中⋯"}
      </div>
    );
  if (fatal)
    return (
      <div className="empty">
        <p>{fatal}</p>
        <button onClick={() => void bootstrap()}>再試一次</button>
      </div>
    );
  if (user === undefined) return <div className="empty">載入 Finder⋯</div>;
  if (adding)
    return (
      <Login
        initialUsername={adding.username}
        forceSetup={adding.setup}
        cancel={() => {
          void bootstrap(true).finally(() => setAdding(null));
        }}
        done={async () => {
          await adding.changed();
          setAdding(null);
        }}
      />
    );
  if (!user || !visibleUser)
    return <Login done={bootstrap} mcpOAuth={!!oauthReturn} />;
  if (oauthReturn)
    return <div className="empty" role="status">開啟 OAuth 授權⋯</div>;
  return (
    <div
      className="finder-session-workspace"
      data-checking={checking || undefined}
      inert={checking}
    >
      <FinderWindow
        key={accessKey(user)}
        user={visibleUser}
        openMCP={openMCP}
        onSessionChanged={finishSessionChange}
        switchAccount={switchAccount}
        logout={() => logout(user.username)}
      />
    </div>
  );
}
createRoot(document.getElementById("root")!).render(<App />);
