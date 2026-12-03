import { useEffect, useState, type FormEvent } from "react";
import { Artwork } from "./NativeIcon";
import { config, request } from "./api";
import {
  accounts,
  announceSession,
  loginPlatform,
  nextLogin,
  platformAvailable,
  registerPlatform,
  remember,
} from "./finder-auth";

export function Login({
  done,
  initialUsername,
  forceSetup = false,
  cancel,
  mcpOAuth = false,
}: {
  done: () => Promise<void>;
  initialUsername?: string;
  forceSetup?: boolean;
  cancel?: () => void;
  mcpOAuth?: boolean;
}) {
  const [user, setUser] = useState(() => initialUsername ?? nextLogin());
  const [pwd, setPwd] = useState("");
  const [otp, setOtp] = useState("");
  const [replacement, setReplacement] = useState("");
  const [changeRequired, setChangeRequired] = useState(false);
  const [otpRequired, setOtpRequired] = useState(false);
  const [enrolURL, setEnrolURL] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [available, setAvailable] = useState(false);
  const [signedIn, setSignedIn] = useState<string[]>([]);
  useEffect(() => {
    if (cancel) return;
    const controller = new AbortController();
    request<{ accounts: { username: string }[] }>("auth/accounts", {
      signal: controller.signal,
    })
      .then((data) => setSignedIn(data.accounts.map((a) => a.username)))
      .catch(() => {});
    return () => controller.abort();
  }, [cancel]);

  async function resume(name: string) {
    setBusy(true);
    setError("");
    try {
      await request("auth/accounts/switch", {
        method: "POST",
        json: { username: name },
      });
      await complete();
    } catch {
      setSignedIn((list) => list.filter((n) => n !== name));
      setUser(name);
      setError("請重新驗證此帳戶。");
    } finally {
      setBusy(false);
    }
  }

  const [choose, setChoose] = useState(false);
  const username = user.trim();

  useEffect(() => {
    void platformAvailable().then(setAvailable);
  }, []);

  async function complete() {
    nextLogin("");
    announceSession();
    await done();
  }

  async function verifyDevice(enroll: boolean) {
    setError("");
    setBusy(true);
    try {
      if (enroll) await registerPlatform(username);
      else await loginPlatform(username);
      await complete();
    } catch {
      setError(
        enroll
          ? "未能啟用裝置驗證。你可以再試，或者繼續使用密碼。"
          : "未能完成裝置驗證。請再試或使用密碼登入。",
      );
    } finally {
      setBusy(false);
    }
  }

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    const headers = { "X-Password": encodeURIComponent(pwd), "X-Secret": otp };
    const query = { username, session: "finder-web" };
    try {
      if (enrolURL) {
        await request("auth/otp/verify", {
          method: "POST",
          headers,
          query,
          omitCredentials: true,
        });
        setEnrolURL("");
      }
      if (changeRequired) {
        await request("auth/password/change-required", {
          method: "POST",
          headers,
          query,
          json: { password: replacement, passwordConfirm: replacement },
        });
      } else await request("auth/login", { method: "POST", headers, query });
      setPwd("");
      setReplacement("");
      setOtp("");
      const saved = accounts().find((a) => a.username === username);
      if ((forceSetup || !saved?.choice) && (await platformAvailable())) {
        announceSession();
        setChoose(true);
      } else {
        remember(saved || { username });
        await complete();
      }
    } catch (reason) {
      const msg = reason instanceof Error ? reason.message : String(reason);
      if (msg.includes("password change")) {
        setChangeRequired(true);
        setError("請設定新密碼再登入。");
      } else if (msg.includes("not configured") && msg.includes("OTP")) {
        try {
          const r = await request<{ url: string }>("auth/otp/generate", {
            method: "POST",
            query,
            headers,
            omitCredentials: true,
          });
          setEnrolURL(r.url);
          setOtpRequired(true);
        } catch {
          setError("未能準備雙重認證。");
        }
      } else if (msg.includes("OTP") || msg.toLowerCase().includes("totp")) {
        setOtpRequired(true);
        setError("請輸入驗證器顯示的一次性驗證碼。");
      } else setError(msg);
    } finally {
      setBusy(false);
    }
  }

  if (choose)
    return (
      <div className="login-screen">
        <section className="login-card" aria-label="裝置驗證">
          <h1>啟用裝置驗證？</h1>
          <p>
            {username} 下次可用此裝置的 Face ID、Touch ID
            或螢幕鎖登入，亦可繼續使用密碼及已設定的一次性驗證碼。
          </p>
          {error && <div role="alert">{error}</div>}
          <button
            className="primary"
            disabled={busy}
            onClick={() => void verifyDevice(true)}
          >
            啟用裝置驗證
          </button>
          <button
            disabled={busy}
            onClick={() => {
              remember({ username, choice: "password" });
              void complete();
            }}
          >
            繼續使用密碼
          </button>
        </section>
      </div>
    );

  return (
    <div className="login-screen">
      <form className="login-card" onSubmit={submit}>
        <div className="login-icon">
          <Artwork name="finder" size={60} />
        </div>
        <h1>Finder</h1>
        <p>
          {mcpOAuth ? "登入 Finder 以繼續 OAuth 授權。" : `連接至 ${location.hostname}`}
        </p>
        {signedIn.map((name) => (
          <button
            type="button"
            key={name}
            disabled={busy}
            onClick={() => void resume(name)}
          >
            繼續以 {name} 登入
          </button>
        ))}
        <label>
          用戶名稱
          <input
            name="username"
            autoComplete="username"
            required
            autoFocus
            list="finder-accounts"
            value={user}
            disabled={busy}
            onChange={(e) => {
              setUser(e.target.value);
              setPwd("");
              setReplacement("");
              setOtp("");
              setChangeRequired(false);
              setOtpRequired(false);
              setEnrolURL("");
              setError("");
            }}
          />
        </label>
        <datalist id="finder-accounts">
          {accounts().map((a) => (
            <option key={a.username} value={a.username} />
          ))}
        </datalist>
        <label>
          密碼
          <input
            name="password"
            type="password"
            autoComplete="current-password"
            required
            value={pwd}
            onChange={(e) => setPwd(e.target.value)}
          />
        </label>
        {changeRequired && (
          <label>
            新密碼
            <input
              required
              type="password"
              autoComplete="new-password"
              value={replacement}
              onChange={(e) => setReplacement(e.target.value)}
            />
          </label>
        )}
        {enrolURL && <a href={enrolURL}>加入驗證器</a>}
        {otpRequired && (
          <label>
            一次性驗證碼
            <input
              autoComplete="one-time-code"
              inputMode="numeric"
              required
              value={otp}
              onChange={(e) => setOtp(e.target.value)}
            />
          </label>
        )}
        {error && (
          <div role="alert" className="message">
            {error}
          </div>
        )}
        <button
          className="primary"
          disabled={busy || config.passwordAvailable === false}
        >
          {busy ? "正在登入…" : "登入 Finder"}
        </button>
        {cancel && (
          <button type="button" disabled={busy} onClick={cancel}>
            取消
          </button>
        )}
        {available && !forceSetup && (
          <button
            type="button"
            disabled={busy || !username}
            onClick={() => void verifyDevice(false)}
          >
            使用裝置驗證登入
          </button>
        )}
      </form>
    </div>
  );
}
