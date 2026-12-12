import { useRef, useState, type FormEvent } from "react";
import { base, formatSize, join, parent, request } from "./api";
import { FileIcon } from "./NativeIcon";
import {
  uuid,
  validName,
  colorTags,
  tagColors,
  type FileRef,
} from "./finder-data";
export type DialogSpec = {
  action:
    | "file"
    | "copy"
    | "move"
    | "restore"
    | "purge"
    | "empty"
    | "share"
    | "go"
    | "tags";
  file?: FileRef;
  files?: FileRef[];
  path?: string;
  directory?: { source: string; path: string };
};
const headings = {
  file: "新增檔案",
  copy: "複製項目",
  move: "搬移項目",
  restore: "還原項目",
  purge: "永久清理",
  empty: "清倒垃圾桶",
  share: "分享",
  go: "前往資料夾",
  tags: "編輯標籤",
};
export function FinderDialog({
  spec,
  sources,
  source,
  initialTags,
  canUpload,
  close,
  execute,
}: {
  spec: DialogSpec;
  sources: string[];
  source: string;
  initialTags: string[];
  canUpload: boolean;
  close: () => void;
  execute: (
    spec: DialogSpec,
    dest: string,
    input: string,
    id: string,
  ) => Promise<void>;
}) {
  const { action, file } = spec;
  const transfer = action === "copy" || action === "move";
  const count = spec.files?.length ?? (file ? 1 : 0);
  const multiple = transfer && count > 1;
  const first = spec.files?.[0] ?? file;
  const preferred = first?.source || source;
  const initialDest = transfer && !sources.includes(preferred)
    ? sources[0] || ""
    : preferred;
  const [input, setInput] = useState(
    action === "go"
      ? spec.path || "/"
      : transfer && first
        ? multiple
          ? first.source === initialDest ? parent(first.path) : "/"
          : first.source === initialDest ? first.path : join("/", first.name)
        : action === "restore" ? file?.path || "/" : "",
  );
  const [dest, setDest] = useState(initialDest),
    [pass, setPass] = useState(""),
    [scope, setScope] = useState("normal"),
    [link, setLink] = useState("");
  const [tags, setTags] = useState(initialTags),
    [custom, setCustom] = useState(""),
    [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  const rid = useRef("");
  if (!rid.current) rid.current = uuid();
  const update = (s: string) => {
    setInput(s);
    rid.current = uuid();
    setError("");
  };
  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    setError("");
    setBusy(true);
    try {
      if (action === "share" && file) {
        const result = await request<{ hash: string; shareURL?: string }>(
          "share",
          {
            method: "POST",
            json: {
              source: file.source,
              path: file.path,
              shareType: scope,
              ...(pass ? { password: pass } : {}),
            },
          },
        );
        setLink(
          result.shareURL ||
            new URL(
              "public/share/" + encodeURIComponent(result.hash) + "/",
              base,
            ).href,
        );
        return;
      }
      if (action === "file" && !validName(input))
        throw Error("請輸入有效的檔案名稱。");
      await execute(
        spec,
        dest,
        action === "tags"
          ? JSON.stringify([
              ...new Set([
                ...tags,
                ...custom
                  .split(/[,，]/)
                  .map((v) => v.trim())
                  .filter(Boolean),
              ]),
            ])
          : input,
        rid.current,
      );
      close();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="sheet-layer">
      <form
        role="dialog"
        aria-label={headings[action]}
        className="finder-sheet"
        onSubmit={submit}
        onKeyDown={(e) => {
          if (e.key === "Escape" && !e.nativeEvent.isComposing && !busy) {
            e.preventDefault();
            close();
          }
        }}
      >
        {file && <FileIcon item={file} size={40} />}
        <h2>{headings[action]}</h2>
        {multiple && <p>{count} 個項目</p>}
        {action === "empty" ? (
          <p>
            目前畫面有 {spec.files?.length ?? 0} 個項目，共{" "}
            {formatSize((spec.files || []).reduce((sum, f) => sum + f.size, 0))}
            。要永久清理你目前可清理的所有回收筒項目嗎？確認後才移入的項目會保留。清理後無法還原。
          </p>
        ) : action === "purge" ? (
          <p>
            永久清理「{file?.name}」（{formatSize(file?.size || 0)}
            ）？清理後無法還原。
          </p>
        ) : action === "share" ? (
          link ? (
            <label>
              分享網址
              <input
                readOnly
                autoFocus
                value={link}
                onFocus={(e) => e.currentTarget.select()}
              />
            </label>
          ) : (
            <>
              {canUpload && file?.type === "directory" && (
                <label>
                  分享方式
                  <select
                    value={scope}
                    onChange={(e) => setScope(e.target.value)}
                  >
                    <option value="normal">瀏覽及下載</option>
                    <option value="upload">只供上傳</option>
                  </select>
                </label>
              )}
              <label>
                分享密碼（選填）
                <input
                  autoFocus
                  type="password"
                  autoComplete="new-password"
                  value={pass}
                  onChange={(e) => setPass(e.target.value)}
                />
              </label>
            </>
          )
        ) : action === "tags" ? (
          <>
            <div className="tag-options">
              {[...new Set([...colorTags, ...initialTags])].map((name) => (
                <button
                  key={name}
                  type="button"
                  aria-pressed={tags.includes(name)}
                  onClick={() =>
                    setTags(
                      tags.includes(name)
                        ? tags.filter((t) => t !== name)
                        : [...tags, name],
                    )
                  }
                >
                  <i
                    style={{ background: tagColors[name] || "var(--muted)" }}
                  />
                  {name}
                </button>
              ))}
            </div>
            <label>
              加入標籤
              <input
                value={custom}
                onChange={(e) => setCustom(e.target.value)}
                placeholder="標籤名稱"
              />
            </label>
          </>
        ) : (
          <>
            {["move", "copy", "go"].includes(action) && (
              <label>
                位置
                <select
                  value={dest}
                  onChange={(e) => {
                    setDest(e.target.value);
                    rid.current = uuid();
                  }}
                >
                  {sources.map((s) => (
                    <option key={s}>{s}</option>
                  ))}
                </select>
              </label>
            )}
            <label>
              {action === "go"
                ? "前往資料夾"
                : action === "file"
                  ? "名稱"
                  : multiple
                    ? "目的資料夾路徑"
                    : "完整目的路徑（包括檔名）"}
              <input
                required
                autoFocus
                value={input}
                onChange={(e) => update(e.target.value)}
                onFocus={(e) => e.currentTarget.select()}
              />
            </label>
          </>
        )}
        {error && (
          <p className="sheet-error" role="alert">
            {error}
          </p>
        )}
        <div className="sheet-buttons">
          <button type="button" disabled={busy} onClick={close}>
            {link ? "關閉" : "取消"}
          </button>
          {link ? (
            <button
              type="button"
              onClick={() =>
                navigator.clipboard
                  .writeText(link)
                  .catch(() => setError("請選取並複製分享網址。"))
              }
            >
              複製連結
            </button>
          ) : (
            <button
              disabled={busy}
              className={
                action === "purge" || action === "empty" ? "danger" : "default"
              }
            >
              {action === "empty"
                ? "清倒垃圾桶"
                : action === "purge"
                  ? "永久清理"
                  : action === "go"
                    ? "前往"
                    : "完成"}
            </button>
          )}
        </div>
      </form>
    </div>
  );
}
