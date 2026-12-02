import { useState, type FormEvent } from "react";
import { join, parent } from "./api";
import { itemKey, validName, type FileRef } from "./finder-data";
import type { CopyTarget } from "./CopyProgress";
type Scheme = "replace" | "add" | "format";
function parts(f: FileRef) {
  const i = f.type === "directory" ? -1 : f.name.lastIndexOf(".");
  return i > 0 ? [f.name.slice(0, i), f.name.slice(i)] : [f.name, ""];
}
function datePart(d: Date) {
  const pad = (n: number) => String(n).padStart(2, "0");
  return (
    d.getFullYear() +
    "-" +
    pad(d.getMonth() + 1) +
    "-" +
    pad(d.getDate()) +
    " " +
    pad(d.getHours()) +
    "." +
    pad(d.getMinutes()) +
    "." +
    pad(d.getSeconds())
  );
}
export function BatchRename({
  submit: submitJob,
  files,
  close,
  changed,
}: {
  submit: (items: CopyTarget[]) => Promise<void>;
  files: FileRef[];
  close: () => void;
  changed: () => void;
}) {
  const [mode, setMode] = useState<Scheme>("replace"),
    [find, setFind] = useState(""),
    [replace, setReplace] = useState(""),
    [affix, setAffix] = useState("");
  const [position, setPosition] = useState("after"),
    [format, setFormat] = useState("index"),
    [custom, setCustom] = useState("檔案"),
    [number, setNumber] = useState("1"),
    [date] = useState(() => datePart(new Date()));
  const [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  const preview = files.map((file, index) => {
    const [stem, ext] = parts(file);
    const counter = String(index + Number(number)),
      addition =
        mode === "add"
          ? affix
          : format === "date"
            ? date
            : format === "counter"
              ? counter.padStart(5, "0")
              : counter;
    const base = mode === "format" ? custom : stem;
    const name =
      mode === "replace"
        ? find
          ? stem.split(find).join(replace)
          : stem
        : position === "after"
          ? base + addition
          : addition + base;
    return { file, name: name + ext };
  });
  const plan = preview;
  const changes = plan.filter((r) => r.name !== r.file.name);
  const valid =
    changes.length > 0 &&
    (mode !== "format" ||
      format === "date" ||
      (/^\d+$/.test(number) &&
        Number.isSafeInteger(Number(number) + files.length)));
  async function submit(e: FormEvent) {
    e.preventDefault();
    if (!valid || busy) return;
    setBusy(true);
    setError("");
    try {
      const used = new Set<string>(),
        original = new Set(files.map(itemKey));
      for (const { file, name } of plan) {
        const key = itemKey({ ...file, path: join(parent(file.path), name) });
        if (!validName(name)) throw Error("請輸入有效名稱。");
        if (used.has(key) || (name !== file.name && original.has(key)))
          throw Error("兩個項目會使用同一個名稱。");
        used.add(key);
      }
      await submitJob(
        changes.map(({ file, name }) => ({
          fromSource: file.source,
          fromPath: file.path,
          toSource: file.source,
          toPath: join(parent(file.path), name),
        })),
      );
      changed();
      close();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }
  const locked = busy;
  return (
    <div className="sheet-layer">
      <form
        role="dialog"
        aria-label="重新命名 Finder 項目"
        className="batch-rename"
        onSubmit={submit}
        onKeyDown={(e) => {
          if (e.key === "Escape" && !e.nativeEvent.isComposing && !busy)
            close();
        }}
      >
        <h2>重新命名 Finder 項目：</h2>
        <fieldset disabled={locked}>
          <select
            aria-label="重新命名方式"
            autoFocus
            value={mode}
            onChange={(e) => {
              setMode(e.target.value as Scheme);
              setError("");
            }}
          >
            <option value="replace">取代文字</option>
            <option value="add">加入文字</option>
            <option value="format">格式</option>
          </select>
          {mode === "replace" ? (
            <div className="rename-fields">
              <label>
                尋找：
                <input value={find} onChange={(e) => setFind(e.target.value)} />
              </label>
              <label>
                取代：
                <input
                  value={replace}
                  onChange={(e) => setReplace(e.target.value)}
                />
              </label>
            </div>
          ) : (
            <>
              <div className="rename-fields">
                {mode === "format" ? (
                  <label>
                    名稱格式：
                    <select
                      value={format}
                      onChange={(e) => setFormat(e.target.value)}
                    >
                      <option value="index">名稱和索引</option>
                      <option value="counter">名稱和計數器</option>
                      <option value="date">名稱和日期</option>
                    </select>
                  </label>
                ) : (
                  <input
                    aria-label="加入文字"
                    value={affix}
                    onChange={(e) => setAffix(e.target.value)}
                  />
                )}
                <label>
                  位置：
                  <select
                    value={position}
                    onChange={(e) => setPosition(e.target.value)}
                  >
                    <option value="after">於名稱之後</option>
                    <option value="before">於名稱之前</option>
                  </select>
                </label>
              </div>
              {mode === "format" && (
                <div className="rename-fields">
                  <label>
                    自訂格式：
                    <input
                      value={custom}
                      onChange={(e) => setCustom(e.target.value)}
                    />
                  </label>
                  {format !== "date" && (
                    <label>
                      號碼開始於：
                      <input
                        type="number"
                        min="0"
                        step="1"
                        value={number}
                        onChange={(e) => setNumber(e.target.value)}
                      />
                    </label>
                  )}
                </div>
              )}
            </>
          )}
        </fieldset>
        {error && (
          <p className="sheet-error" role="alert">
            {error}
          </p>
        )}
        <div className="batch-footer">
          <span>例子：{plan[0]?.name}</span>
          <div className="sheet-buttons">
            <button type="button" disabled={busy} onClick={close}>
              取消
            </button>
            <button className="default" disabled={!valid || busy}>
              重新命名
            </button>
          </div>
        </div>
      </form>
    </div>
  );
}
