import { useEffect, useRef, useState } from "react";
import { base, endpoint } from "./api";
import "./account-avatar.css";

const route = endpoint("finder/avatar");
const avatarChanged = "finder-avatar-changed";
const tabKey = "finder.avatar:" + base.pathname;

function avatarRequest(
  username: string,
  init: { method?: "PUT" | "DELETE"; body?: Blob; signal?: AbortSignal } = {},
) {
  return fetch(route, {
    ...init,
    headers: {
      ...(init.body ? { "Content-Type": init.body.type } : {}),
      "X-Finder-Username": encodeURIComponent(username),
    },
    credentials: "same-origin",
    redirect: "error",
    cache: "no-store",
  });
}

function announceChange(username: string) {
  window.dispatchEvent(new CustomEvent(avatarChanged, { detail: username }));
  try {
    // Other tabs reread the image with their own session cookie.
    localStorage.setItem(tabKey + username, crypto.randomUUID());
  } catch {
    /* Focus also revalidates when storage is unavailable. */
  }
}

function useAvatar(username: string) {
  const [image, setImage] = useState<{ owner: string; url: string } | null>(
    null,
  );
  useEffect(() => {
    let read: AbortController | undefined;
    let currentURL: string | undefined;
    function replace(blob?: Blob) {
      const old = currentURL;
      currentURL = blob ? URL.createObjectURL(blob) : undefined;
      setImage(currentURL ? { owner: username, url: currentURL } : null);
      if (old) URL.revokeObjectURL(old);
    }
    async function refresh() {
      read?.abort();
      const controller = new AbortController();
      read = controller;
      try {
        const response = await avatarRequest(username, {
          signal: controller.signal,
        });
        if (controller.signal.aborted) return;
        if (
          response.status === 200 &&
          response.headers.get("Content-Type")?.split(";")[0] === "image/png"
        ) {
          const blob = await response.blob();
          if (!controller.signal.aborted) replace(blob);
        } else if ([204, 401, 403, 409].includes(response.status)) {
          replace();
        }
      } catch {
        /* Keep the current account's last image while offline. */
      }
    }
    const foreground = () => {
      if (!document.hidden) void refresh();
    };
    const changed = (event: Event) => {
      if ((event as CustomEvent<string>).detail === username) void refresh();
    };
    const otherTab = (event: StorageEvent) => {
      if (event.key === tabKey + username) void refresh();
    };
    window.addEventListener(avatarChanged, changed);
    window.addEventListener("storage", otherTab);
    window.addEventListener("focus", foreground);
    document.addEventListener("visibilitychange", foreground);
    // Opening the account sheet also refreshes the already-mounted toolbar
    // when a second client changed the server portrait in the meantime.
    window.dispatchEvent(new CustomEvent(avatarChanged, { detail: username }));
    return () => {
      read?.abort();
      if (currentURL) URL.revokeObjectURL(currentURL);
      window.removeEventListener(avatarChanged, changed);
      window.removeEventListener("storage", otherTab);
      window.removeEventListener("focus", foreground);
      document.removeEventListener("visibilitychange", foreground);
    };
  }, [username]);
  return image?.owner === username ? image.url : undefined;
}

function Portrait({ username, src }: { username: string; src?: string }) {
  const [unreadable, setUnreadable] = useState<string>();
  return (
    <span className="finder-avatar-portrait" aria-hidden="true">
      {src && src !== unreadable ? (
        <img key={src} src={src} alt="" draggable={false} onError={() => setUnreadable(src)} />
      ) : (
        Array.from(username.trim())[0]?.toLocaleUpperCase() || "●"
      )}
    </span>
  );
}

export function AccountAvatar({ username }: { username: string }) {
  const src = useAvatar(username);
  return <Portrait username={username} src={src} />;
}

async function squarePNG(file: File) {
  const bitmap = await createImageBitmap(file, {
    imageOrientation: "from-image",
  });
  try {
    const side = Math.min(bitmap.width, bitmap.height);
    const canvas = document.createElement("canvas");
    canvas.width = canvas.height = Math.min(side, 512);
    const context = canvas.getContext("2d");
    if (!context || !side) throw Error("未能讀取圖片。");
    context.imageSmoothingQuality = "high";
    context.drawImage(
      bitmap,
      (bitmap.width - side) / 2,
      (bitmap.height - side) / 2,
      side,
      side,
      0,
      0,
      canvas.width,
      canvas.height,
    );
    return await new Promise<Blob>((resolve, reject) =>
      canvas.toBlob(
        (blob) =>
          blob && blob.size <= 2 * 1024 * 1024
            ? resolve(blob)
            : reject(Error("未能轉換圖片。")),
        "image/png",
      ),
    );
  } finally {
    bitmap.close();
  }
}

export function AccountAvatarEditor({ username }: { username: string }) {
  const src = useAvatar(username);
  const picker = useRef<HTMLInputElement>(null);
  const operation = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  useEffect(() => () => operation.current?.abort(), [username]);

  async function change(file?: File) {
    if (operation.current) return;
    const controller = new AbortController();
    operation.current = controller;
    setBusy(true);
    setMessage("");
    try {
      const body = file
        ? await squarePNG(file).catch(() => {
            throw Error("未能讀取圖片。請選擇 JPEG、PNG 或 WebP 圖片。");
          })
        : undefined;
      if (controller.signal.aborted) return;
      // Once sent, let the server finish the identity-checked write even if
      // the sheet closes. Its completion only invalidates this account.
      const response = await avatarRequest(username, {
        method: file ? "PUT" : "DELETE",
        body,
      });
      if (response.status === 401 || response.status === 409) {
        if (!controller.signal.aborted)
          window.dispatchEvent(new Event("finder-session-expired"));
        throw Error("登入帳戶已變更，請重新開啟帳號頁。");
      }
      if (response.status !== 204) throw Error("未能儲存頭像，請再試。");
      announceChange(username);
      if (!controller.signal.aborted)
        setMessage(file ? "已更新頭像。" : "已還原預設頭像。");
    } catch (error) {
      if (!controller.signal.aborted)
        setMessage(
          error instanceof TypeError
            ? "未能連接伺服器，請再試。"
            : error instanceof Error
              ? error.message
              : "未能儲存頭像。",
        );
    } finally {
      operation.current = null;
      if (!controller.signal.aborted) setBusy(false);
    }
  }

  return (
    <div className="finder-avatar-editor">
      <Portrait username={username} src={src} />
      <div className="finder-avatar-details">
        <p>
          目前帳戶 <strong>{username}</strong>
        </p>
        <div className="finder-avatar-actions">
          <button
            type="button"
            disabled={busy}
            onClick={() => picker.current?.click()}
          >
            更改頭像
          </button>
          {src && (
            <button type="button" disabled={busy} onClick={() => void change()}>
              還原預設頭像
            </button>
          )}
        </div>
        <input
          ref={picker}
          type="file"
          accept="image/jpeg,image/png,image/webp"
          hidden
          aria-label="選擇頭像圖片"
          onChange={(event) => {
            const file = event.currentTarget.files?.[0];
            event.currentTarget.value = "";
            if (file) void change(file);
          }}
        />
        <div className="finder-avatar-status" role="status">
          {busy ? "正在儲存頭像…" : message}
        </div>
      </div>
    </div>
  );
}
