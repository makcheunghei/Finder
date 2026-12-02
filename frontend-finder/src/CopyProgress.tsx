import { useEffect, useEffectEvent, useRef, useState } from "react";
import {
  CirclePause,
  CirclePlay,
  CircleX,
  Check,
  Files,
  AlertCircle,
} from "lucide-react";
import { Artwork } from "./NativeIcon";
import { request } from "./api";
import { supplyFiles } from "./finder-upload";
import { uuid } from "./finder-data";
import "./copy-progress.css";

export type CopyTarget = {
  fromSource?: string;
  fromPath?: string;
  toSource?: string;
  toPath?: string;
  trashId?: string;
  paths?: string[];
  tag?: string;
  enabled?: boolean;
  size?: number;
  directory?: boolean;
};
type CommandOptions = {
  requestId?: string;
  source?: string;
  confirmed?: boolean;
  undoJob?: string;
  autoName?: boolean;
};
type ConflictChoice = "merge" | "keepBoth" | "skip" | "replace";
type TransferConflict = {
  token: string;
  ordinal: number;
  source: string;
  path: string;
  targetKind: string;
  choices: ConflictChoice[];
};
export type CopyJob = {
  conflict?: TransferConflict;
  skipped?: number;
  icon: string;
  retrySource?: string;
  verb: string;
  actions: string[];
  kind: string;
  code?: number;
  retryPath?: string;
  ordinal?: number;
  undoable?: boolean;
  items?: CopyTarget[];
  received?: number;
  expected?: number;
  id: string;
  state: string;
  destination: string;
  name: string;
  count: number;
  completed: number;
  total: number;
  copied: number;
  known: boolean;
  current: string;
  reason: string;
  restart: boolean;
  rate: number;
  created: number;
  updated: number;
};
const active = (j: CopyJob) =>
  [
    "queued",
    "running",
    "preparing",
    "pausing",
    "cancelling",
    "restarting",
  ].includes(j.state);
const finished = (j: CopyJob) =>
  j.state === "completed" || j.state === "cancelled";
const quantity = new Intl.NumberFormat("zh-HK", { maximumFractionDigits: 2 });
function bytes(value: number) {
  const units = ["byte", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (value >= 1000 && i < units.length - 1) {
    value /= 1000;
    i++;
  }
  return quantity.format(value) + " " + units[i];
}
function remaining(j: CopyJob) {
  if (j.state !== "running" || j.rate <= 0 || !j.known || j.copied >= j.total)
    return "";
  const seconds = Math.max(1, Math.ceil((j.total - j.copied) / j.rate));
  if (seconds < 60) return "約 " + seconds + " 秒";
  if (seconds < 3600) return "約 " + Math.ceil(seconds / 60) + " 分鐘";
  return "約 " + Math.ceil(seconds / 3600) + " 小時";
}
function title(j: CopyJob) {
  const item = j.count === 1 ? "「" + j.name + "」" : j.count + " 個項目";
  if (j.state === "waitingJob") return "等候移至回收筒的工作完成";
  if (j.kind !== "copy") {
    const verb = j.verb || "檔案工作";
    return (
      (j.kind === "purge" || j.kind === "empty"
        ? verb + "（無法還原）"
        : verb) +
      " · " +
      item +
      (j.state === "completed"
        ? "（已完成）"
        : j.state === "cancelled"
          ? "（已停止）"
          : "")
    );
  }
  switch (j.state) {
    case "completed":
      if (j.skipped) return "複製工作已完成";
      return "已將 " + item + "複製到「" + j.destination + "」";
    case "cancelled":
      return "已取消複製 " + item;
    case "failed":
      return "複製 " + item + "時中斷";
    default:
      return "正在將 " + item + "複製到「" + j.destination + "」";
  }
}
function detail(j: CopyJob) {
  if (j.kind !== "copy") {
    const states: Record<string, string> = {
      queued: "等候處理",
      preparing: "準備中",
      running: "處理中",
      waiting: "等候裝置傳送",
      waitingJob: "等候上一份工作",
      paused: "已暫停",
      pausing: "正在暫停",
      cancelling: "正在停止",
      cancelled: "已停止",
      failed: "工作中斷",
      completed: "已完成",
    };
    if (j.actions.includes("retarget")) states.failed = "需要決定";
    const amount =
      j.kind === "upload" && j.state === "waiting"
        ? bytes(j.received || 0) + " / " + bytes(j.expected || 0)
        : j.completed + " / " + j.count + " 個項目";
    return (
      (states[j.state] || j.state) +
      " · " +
      amount +
      (j.state === "running" && j.current ? " · " + j.current : "")
    );
  }
  const size = j.known ? bytes(j.copied) + " / " + bytes(j.total) : "";
  const note: Record<string, string> = {
    queued: "等候複製",
    preparing: "正在計算項目大小",
    restarting: "正在重新準備",
    pausing: "正在暫停",
    paused: "已暫停",
    cancelling: "正在取消",
    cancelled: "已取消",
    failed: "已保存",
    completed: "已完成",
  };
  if (j.state === "running")
    return [size, remaining(j)].filter(Boolean).join(" – ");
  return [note[j.state], size].filter(Boolean).join(" · ");
}
export function useCopies(refresh: () => void, username: string) {
  const [jobs, setJobs] = useState<CopyJob[]>([]),
    [open, setOpen] = useState(false),
    [connection, setConnection] = useState("");
  const latest = useRef<CopyJob[]>([]),
    pendingIDs = useRef(new Map<string, string>()),
    revision = useRef(0);
  const timers = useRef(new Set<ReturnType<typeof setTimeout>>()),
    hidden = useRef(false);
  const changed = useEffectEvent(refresh);
  const running = jobs.some(active);
  function apply(next: CopyJob[]) {
    const previous = new Map(latest.current.map((j) => [j.id, j]));
    if (
      next.some(
        (j) =>
          j.completed > (previous.get(j.id)?.completed ?? 0) ||
          (j.state === "completed" &&
            previous.get(j.id)?.state !== "completed"),
      )
    )
      changed();
    latest.current = next;
    setJobs(next);
  }
  const hydrated = useRef(false);
  const receive = useEffectEvent((next: CopyJob[]) => {
    if (!hydrated.current && latest.current.length === 0) {
      latest.current = next;
      setJobs(next);
    } else apply(next);
    hydrated.current = true;
  });
  useEffect(() => {
    const ab = new AbortController();
    let timer: ReturnType<typeof setTimeout>,
      busy = false;
    async function poll() {
      clearTimeout(timer);
      if (ab.signal.aborted || document.hidden || busy) return;
      busy = true;
      const epoch = revision.current;
      try {
        const result = await request<CopyJob[]>("finder/jobs", {
          signal: ab.signal,
        });
        if (!ab.signal.aborted && epoch === revision.current) {
          receive(result);
          setConnection("");
        }
      } catch {
        if (!ab.signal.aborted)
          setConnection("未能連接伺服器，正在重新讀取工作進度。");
      } finally {
        busy = false;
        if (!ab.signal.aborted)
          timer = setTimeout(
            poll,
            latest.current.some((j) => active(j) || j.state === "waiting")
              ? 350
              : open
                ? 1200
                : 9000,
          );
      }
    }
    timer = setTimeout(poll, running || open ? 0 : 250);
    document.addEventListener("visibilitychange", poll);
    window.addEventListener("online", poll);
    return () => {
      ab.abort();
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", poll);
      window.removeEventListener("online", poll);
    };
  }, [running, open]);
  useEffect(
    () => () => {
      for (const t of timers.current) clearTimeout(t);
    },
    [],
  );
  function merge(j: CopyJob) {
    revision.current++;
    apply(
      [j, ...latest.current.filter((x) => x.id !== j.id)].sort(
        (a, b) => b.created - a.created,
      ),
    );
  }
  async function submit(
    kind: string,
    items: CopyTarget[],
    options: CommandOptions = {},
  ) {
    const key = JSON.stringify([kind, items, options]),
      id = options.requestId || pendingIDs.current.get(key) || uuid();
    pendingIDs.current.set(key, id);
    const j = await request<CopyJob>("finder/jobs", {
      headers: { "X-Finder-Username": encodeURIComponent(username) },
      method: "POST",
      json: { ...options, requestId: id, kind, items },
    });
    pendingIDs.current.delete(key);
    hidden.current = false;
    merge(j);
    const timer = setTimeout(() => {
      timers.current.delete(timer);
      const current = latest.current.find((x) => x.id === j.id);
      if (current && !finished(current) && !hidden.current) setOpen(true);
    }, 500);
    timers.current.add(timer);
    return j;
  }
  const enqueue = (items: CopyTarget[]) => submit("copy", items);
  async function waitForJob(job: CopyJob) {
    let current = job;
    while (["queued", "running", "preparing"].includes(current.state)) {
      await new Promise((resolve) => setTimeout(resolve, 100));
      current = await request<CopyJob>("finder/jobs/" + job.id);
    }
    if (current.state !== "completed")
      throw Error(current.reason || "工作已暫停或停止。");
    return current;
  }
  async function control(
    j: CopyJob,
    action: string,
    payload?: Record<string, unknown>,
  ) {
    const updated = await request<CopyJob>(
      "finder/jobs/" + encodeURIComponent(j.id) + "/" + action,
      { method: "POST", json: payload },
    );
    if (action === "dismiss") {
      revision.current++;
      apply(latest.current.filter((x) => x.id !== j.id));
    } else merge(updated);
  }
  function hide() {
    hidden.current = true;
    setOpen(false);
  }
  return {
    jobs,
    open,
    show: () => setOpen(true),
    hide,
    enqueue,
    submit,
    waitForJob,
    control,
    connection,
  };
}
type Copies = ReturnType<typeof useCopies>;
export function CopyButton({ copies }: { copies: Copies }) {
  const job =
    copies.jobs.find((j) => j.state === "failed") ??
    copies.jobs.find(active) ??
    copies.jobs.find((j) => j.state === "paused" || j.state === "waiting");
  const percent = job?.total
    ? Math.min(100, (job.copied / job.total) * 100)
    : 0;
  return (
    <button
      type="button"
      className="copy-indicator"
      title="檔案工作"
      aria-label="檔案工作"
      aria-expanded={copies.open}
      aria-description={job ? title(job) + "，" + detail(job) : undefined}
      onClick={copies.show}
    >
      <span
        className="copy-ring"
        style={
          job
            ? {
                background:
                  "conic-gradient(var(--accent) " +
                  percent +
                  "%, var(--border) 0)",
              }
            : undefined
        }
      >
        {job?.state === "failed" ? (
          <AlertCircle size={15} />
        ) : job?.state === "paused" ? (
          <CirclePause size={15} />
        ) : (
          <Files size={14} />
        )}
      </span>
    </button>
  );
}
function ConflictOptions({
  conflict,
  pending,
  resolve,
}: {
  conflict: TransferConflict;
  pending: boolean;
  resolve: (choice: ConflictChoice, applyAll: boolean) => void;
}) {
  const [all, setAll] = useState(false);
  const folder = conflict.targetKind === "directory";
  const labels: Record<ConflictChoice, string> = {
    merge: "合併資料夾",
    keepBoth: "保留兩者",
    skip: "略過",
    replace: folder ? "取代整個資料夾" : "取代檔案",
  };
  return (
    <fieldset className="transfer-conflict" disabled={pending}>
      <legend>
        {conflict.source}
        {conflict.path}
      </legend>
      <label>
        <input
          type="checkbox"
          checked={all}
          onChange={(e) => setAll(e.target.checked)}
        />
        套用至這份工作餘下的同類衝突
      </label>
      {conflict.choices.includes("merge") && (
        <small>合併會保留目的地獨有項目，並逐層處理同名檔案。</small>
      )}
      {conflict.choices.includes("replace") && (
        <small>
          {folder
            ? "取代會將目的地整個資料夾及其內容移至回收筒。"
            : "取代會將目的地原有項目移至回收筒。"}
        </small>
      )}
      <div>
        {conflict.choices.map((choice) => (
          <button
            key={choice}
            className={"copy-resume choice-" + choice}
            onClick={() => resolve(choice, all)}
          >
            {labels[choice]}
          </button>
        ))}
      </div>
    </fieldset>
  );
}
function CopyRow({ j, control }: { j: CopyJob; control: Copies["control"] }) {
  const [path, setPath] = useState<string | null>(null);
  const [confirm, setConfirm] = useState(false),
    [pending, setPending] = useState(false),
    [error, setError] = useState("");
  async function act(action: string, payload?: Record<string, unknown>) {
    if (pending) return;
    setPending(true);
    setError("");
    try {
      await control(j, action, payload);
      setPath(null);
      setConfirm(false);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setPending(false);
    }
  }
  const canPause = j.actions.includes("pause"),
    canCancel = j.actions.includes("cancel"),
    paused = j.state === "paused" && j.actions.includes("resume");
  return (
    <article
      className={"copy-row state-" + j.state}
      data-job-id={j.id}
      data-kind={j.kind}
      aria-label={title(j)}
    >
      <Artwork name={j.icon} size={48} className="copy-file-icon" />
      <div className="copy-description">
        <strong title={title(j)}>{title(j)}</strong>
        <div className="copy-meter-line">
          <progress
            aria-label={j.kind === "copy" ? "已複製容量" : "工作進度"}
            max={Math.max(
              1,
              j.kind === "upload" && j.state === "waiting"
                ? j.expected || 0
                : j.total,
            )}
            value={
              j.known
                ? j.kind === "upload" && j.state === "waiting"
                  ? j.received || 0
                  : j.state === "completed"
                    ? Math.max(1, j.total)
                    : j.copied
                : undefined
            }
          />
          <div className="copy-actions">
            {canPause && (
              <button
                disabled={pending}
                onClick={() => act("pause")}
                title={j.kind === "copy" ? "暫停複製" : "暫停工作"}
                aria-label={j.kind === "copy" ? "暫停複製" : "暫停工作"}
              >
                <CirclePause />
              </button>
            )}
            {paused && (
              <button
                disabled={pending}
                onClick={() => act("resume")}
                title={j.kind === "copy" ? "繼續複製" : "繼續工作"}
                aria-label={j.kind === "copy" ? "繼續複製" : "繼續工作"}
              >
                <CirclePlay />
              </button>
            )}
            {canCancel && (
              <button
                disabled={pending}
                onClick={() => setConfirm(true)}
                title={j.kind === "copy" ? "取消複製" : "停止餘下項目"}
                aria-label={j.kind === "copy" ? "取消複製" : "停止餘下項目"}
              >
                <CircleX />
              </button>
            )}
            {finished(j) && (
              <button
                disabled={pending}
                onClick={() => act("dismiss")}
                aria-label="清除此工作紀錄"
                title="清除此工作紀錄"
              >
                <Check />
              </button>
            )}
          </div>
        </div>
        <div className="copy-detail">
          {detail(j)}
          {j.skipped ? " · 已略過 " + j.skipped + " 項" : ""}
        </div>
        {j.reason && (
          <p className="copy-reason">
            {j.current && j.state === "failed" && <b>{j.current} · </b>}
            {j.reason}
          </p>
        )}
        {j.conflict && (
          <ConflictOptions
            key={j.conflict.token}
            conflict={j.conflict}
            pending={pending}
            resolve={(choice, applyAll) =>
              void act("resolve", {
                token: j.conflict!.token,
                choice,
                applyAll,
              })
            }
          />
        )}
        {j.state === "failed" && (
          <button
            className="copy-resume"
            disabled={pending}
            onClick={() => act(j.restart ? "restart" : "resume")}
          >
            {j.kind !== "copy"
              ? "重試未完成項目"
              : j.restart
                ? "重新複製未完成項目"
                : "從已保存位置繼續"}
          </button>
        )}
        {j.actions.includes("retarget") &&
          (path === null ? (
            <button
              className="copy-resume"
              onClick={() => setPath(j.retryPath || "/")}
            >
              更改還原名稱或位置
            </button>
          ) : (
            <form
              onSubmit={(e) => {
                e.preventDefault();
                void act("retarget", {
                  ordinal: j.ordinal || 0,
                  destination: path,
                });
              }}
            >
              <label>
                完整還原路徑
                <input
                  aria-label="完整還原路徑"
                  value={path}
                  onChange={(e) => setPath(e.target.value)}
                />
              </label>
              <button disabled={pending}>還原到此位置</button>
            </form>
          ))}
        {j.actions.includes("undo") && (
          <button
            className="copy-resume"
            disabled={pending}
            onClick={() => act("undo", { requestId: uuid() })}
          >
            還原已移至回收筒的項目
          </button>
        )}
        {j.actions.includes("input") && (
          <div className="job-input">
            {[false, true].map((folder) => (
              <label key={String(folder)}>
                {folder ? "選擇原資料夾" : "選擇原檔續傳"}
                <input
                  type="file"
                  multiple
                  ref={(el) => {
                    if (folder) el?.setAttribute("webkitdirectory", "");
                  }}
                  onChange={async (e) => {
                    const files = Array.from(e.target.files || []);
                    e.target.value = "";
                    try {
                      setError("");
                      await supplyFiles(j.id, files, true);
                    } catch (err) {
                      setError((err as Error).message);
                    }
                  }}
                />
              </label>
            ))}
          </div>
        )}
        {confirm && canCancel && (
          <div className="copy-confirm">
            <span>
              {j.kind === "copy"
                ? "取消未完成的複製？"
                : j.kind === "purge" || j.kind === "empty"
                  ? "只停止餘下項目，已永久清理的項目無法還原。"
                  : "停止餘下項目？已執行的動作會保留。"}
              {j.kind === "copy" && <>已完成的 {j.completed} 個項目會保留。</>}
            </span>
            <button onClick={() => setConfirm(false)}>返回</button>
            <button disabled={pending} onClick={() => act("cancel")}>
              {j.kind === "copy" ? "確定取消" : "確定停止"}
            </button>
          </div>
        )}
        {j.count > 1 && <JobItems job={j} />}
        {error && <p role="alert">{error}</p>}
      </div>
    </article>
  );
}
type JobPart = { ordinal: number; source: string; path: string; state: string };
const partStates: Record<string, string> = {
  skipped: "已略過",
  merged: "已合併",
  queued: "等候",
  running: "處理中",
  preparing: "準備中",
  waiting: "等候傳送",
  paused: "已暫停",
  pausing: "正在暫停",
  failed: "中斷",
  completed: "已完成",
  cancelled: "已停止",
  cancelling: "正在停止",
};
function JobItems({ job }: { job: CopyJob }) {
  const [open, setOpen] = useState(false),
    [first, setFirst] = useState(0),
    [data, setData] = useState<{ items: JobPart[]; next: number | null }>({
      items: [],
      next: null,
    }),
    [error, setError] = useState("");
  useEffect(() => {
    if (!open) return;
    const ab = new AbortController();
    request<typeof data>("finder/jobs/" + job.id + "/items", {
      query: { first: String(first) },
      signal: ab.signal,
    })
      .then((value) => {
        if (!ab.signal.aborted) {
          setData(value);
          setError("");
        }
      })
      .catch((e) => {
        if (!ab.signal.aborted) setError(e.message);
      });
    return () => ab.abort();
  }, [open, first, job.id, job.completed, job.state]);
  return (
    <details
      className="job-items"
      onToggle={(e) => setOpen(e.currentTarget.open)}
    >
      <summary>檢視項目</summary>
      {error && <p role="alert">{error}</p>}
      {open && (
        <>
          <ul>
            {data.items.map((x) => (
              <li key={x.ordinal}>
                <span>
                  {x.source}
                  {x.path}
                </span>
                <em>{partStates[x.state] || x.state}</em>
              </li>
            ))}
          </ul>
          {first > 0 && (
            <button onClick={() => setFirst(Math.max(0, first - 100))}>
              上一頁
            </button>
          )}
          {data.next !== null && (
            <button onClick={() => setFirst(data.next!)}>下一頁</button>
          )}
        </>
      )}
    </details>
  );
}
export function CopyPanel({ copies }: { copies: Copies }) {
  const panel = useRef<HTMLElement>(null);
  const [position, setPosition] = useState<{ x: number; y: number } | null>(
    null,
  );
  if (!copies.open) return null;
  return (
    <section
      ref={panel}
      role="dialog"
      aria-label="檔案工作"
      className="copy-window"
      style={
        position
          ? { left: position.x, top: position.y, transform: "none" }
          : undefined
      }
      onKeyDown={(e) => {
        if (e.key === "Escape") {
          e.stopPropagation();
          copies.hide();
        }
      }}
    >
      <header
        className="copy-titlebar"
        onPointerDown={(e) => {
          if (
            e.pointerType !== "mouse" ||
            e.button !== 0 ||
            (e.target as HTMLElement).closest("button") ||
            !panel.current
          )
            return;
          const r = panel.current.getBoundingClientRect(),
            handle = e.currentTarget,
            dx = e.clientX - r.left,
            dy = e.clientY - r.top;
          handle.setPointerCapture(e.pointerId);
          const move = (ev: PointerEvent) =>
            setPosition({
              x: Math.max(0, Math.min(innerWidth - r.width, ev.clientX - dx)),
              y: Math.max(0, Math.min(innerHeight - 50, ev.clientY - dy)),
            });
          const end = () => {
            handle.removeEventListener("pointermove", move);
          };
          handle.addEventListener("pointermove", move);
          handle.addEventListener("lostpointercapture", end, { once: true });
        }}
      >
        <div className="copy-lights">
          <button
            aria-label="關閉進度窗並在背景繼續"
            title="關閉視窗，複製會繼續"
            onClick={copies.hide}
          />
          <button
            aria-label="縮小檔案工作窗"
            title="縮小"
            onClick={copies.hide}
          />
          <i />
        </div>
        <span className="copy-mobile-title">檔案工作</span>
        <button className="copy-hide" onClick={copies.hide}>
          收起
        </button>
      </header>
      {copies.connection && (
        <p role="status" className="copy-connection">
          {copies.connection}
        </p>
      )}
      <div className="copy-rows">
        {!copies.jobs.length ? (
          <p className="copy-empty">目前沒有檔案工作</p>
        ) : (
          [...copies.jobs]
            .sort((a, b) => Number(finished(a)) - Number(finished(b)))
            .map((j) => <CopyRow key={j.id} j={j} control={copies.control} />)
        )}
      </div>
    </section>
  );
}
