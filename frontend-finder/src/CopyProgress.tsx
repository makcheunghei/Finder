import { useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import {
  ArrowLeftRight,
  ArrowUpRight,
  CircleAlert,
  CircleCheck,
  CirclePause,
  ChevronDown,
  Clock,
  Ellipsis,
  Pause,
  Play,
  X,
  Check,
  Copy,
  File,
  FileArchive,
  FileUp,
  Folder,
  Pencil,
  Tag,
  Trash2,
  Undo2,
} from "lucide-react";
import { request } from "./api";
import { supplyFiles } from "./finder-upload";
import { dirKey, uuid } from "./finder-data";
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
  existingDirectory?: boolean;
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
  rate?: number | null;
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
const jobOrder = (a: CopyJob, b: CopyJob) =>
  b.created - a.created || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);
const jobGlyphs: Record<string, typeof File> = {
  copy: Copy,
  move: Folder,
  mkdir: Folder,
  pin: Folder,
  unpin: Folder,
  shortcut: Folder,
  trash: Trash2,
  empty: Trash2,
  purge: Trash2,
  restore: Undo2,
  upload: FileUp,
  archive: FileArchive,
  extract: FileArchive,
  rename: Pencil,
  tag: Tag,
};
function changingOrigins(kind: string, items: readonly CopyTarget[] = []) {
  if (!["trash", "move", "rename"].includes(kind)) return [];
  return items.flatMap(({ fromSource, fromPath }) =>
    fromSource && fromPath ? [dirKey(fromSource, fromPath)] : [],
  );
}
const megabytes = new Intl.NumberFormat("zh-HK", {
  useGrouping: false,
  maximumFractionDigits: 6,
});
function bytes(value: number) {
  return megabytes.format(value / 1_000_000) + " MB";
}
const speed = new Intl.NumberFormat("zh-HK", {
  minimumFractionDigits: 1,
  maximumFractionDigits: 1,
});
const percent = new Intl.NumberFormat("zh-HK", { style: "percent" });
function remaining(j: CopyJob) {
  if (j.state !== "running" || !j.rate || j.rate <= 0 || !j.known || j.copied >= j.total)
    return "";
  const seconds = Math.max(1, Math.ceil((j.total - j.copied) / j.rate));
  if (seconds < 60) return "約 " + seconds + " 秒";
  if (seconds < 3600) return "約 " + Math.ceil(seconds / 60) + " 分鐘";
  return "約 " + Math.ceil(seconds / 3600) + " 小時";
}
function title(j: CopyJob) {
  const item = j.count === 1 && j.name ? "「" + j.name + "」" : j.count + " 個項目";
  const verb = j.verb || (j.kind === "copy" ? "複製" : j.kind === "move" ? "搬移" : j.kind === "upload" ? "上傳" : "檔案工作");
  return (j.kind === "purge" || j.kind === "empty" ? verb + "（無法還原）" : verb) + " " + item;
}
const states: Record<string, string> = {
  queued: "等候處理",
  preparing: "準備中",
  restarting: "正在重新準備",
  running: "傳輸中",
  waiting: "等候裝置傳送",
  waitingJob: "等候移至回收筒的工作完成",
  paused: "已暫停",
  pausing: "正在暫停",
  cancelling: "正在停止",
  cancelled: "已停止",
  failed: "工作中斷",
  completed: "已完成",
};
function status(j: CopyJob) {
  if (j.conflict || j.actions.includes("retarget")) return "需要決定";
  if (j.state === "running" && progress(j).fraction === null) return "計算大小中";
  return states[j.state] || j.state;
}
function progress(j: CopyJob) {
  const receiving = j.kind === "upload" && j.state === "waiting";
  // Older command jobs either leave byte counters unset or reuse them for item counts.
  const sampledRate = (j.rate ?? 0) > 0;
  const hasBytes = j.total > 0 || j.copied > 0 || sampledRate;
  const legacyCounts = j.known && j.total === j.count && j.copied === j.completed;
  const byteTransfer = j.kind === "copy" || receiving ||
    ((j.kind === "move" || j.kind === "upload") &&
      hasBytes && (!legacyCounts || sampledRate));
  const total = receiving ? j.expected ?? 0 : byteTransfer ? j.total : j.count;
  const copied = receiving ? j.received ?? 0 : byteTransfer ? j.copied : j.completed;
  const known = receiving ? j.expected != null
    : !byteTransfer || j.known || (j.state === "completed" && total > 0);
  const fraction = j.state === "completed" ? 1 : !known ? null
    : total > 0 ? Math.max(0, Math.min(1, copied / total)) : 0;
  return { total, copied, fraction, byteTransfer, known };
}
function rate(j: CopyJob, byteTransfer: boolean) {
  if (j.state !== "running" || !byteTransfer) return null;
  const sample = j.rate;
  return (typeof sample === "number" && Number.isFinite(sample) && sample >= 0
    ? speed.format(sample / 1_000_000) : "—") + " MB/s";
}
function amount(j: CopyJob, meter: ReturnType<typeof progress>) {
  if (!meter.byteTransfer) return j.completed + " / " + j.count + " 個項目";
  return meter.known ? bytes(meter.copied) + " / " + bytes(meter.total) : "總容量待定";
}
export function useCopies(refresh: () => void, username: string) {
  const [jobs, setJobs] = useState<CopyJob[]>([]),
    [open, setOpen] = useState(false),
    [connection, setConnection] = useState("");
  const [submittingOrigins, setSubmittingOrigins] = useState<string[][]>([]);
  const changing = useMemo(
    () =>
      new Set([
        ...submittingOrigins.flat(),
        ...jobs.filter(active).flatMap((job) => changingOrigins(job.kind, job.items)),
      ]),
    [jobs, submittingOrigins],
  );
  const latest = useRef<CopyJob[]>([]),
    pendingIDs = useRef(new Map<string, string>()),
    revision = useRef(0);
  const timers = useRef(new Set<ReturnType<typeof setTimeout>>()),
    hidden = useRef(false),
    trigger = useRef<HTMLButtonElement>(null);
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
      [j, ...latest.current.filter((x) => x.id !== j.id)].sort(jobOrder),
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
    const origins = changingOrigins(kind, items);
    if (origins.length) {
      // Tear down affected previews before the server can change these paths.
      flushSync(() => setSubmittingOrigins((current) => [...current, origins]));
    }
    try {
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
    } finally {
      if (origins.length)
        setSubmittingOrigins((current) => current.filter((batch) => batch !== origins));
    }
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
  function close() {
    hide();
    (trigger.current?.isConnected ? trigger.current :
      document.querySelector<HTMLButtonElement>(".copy-indicator"))?.focus({ preventScroll: true });
  }
  const ordered = useMemo(() => [...jobs].sort(jobOrder), [jobs]);
  return {
    jobs: ordered,
    changing,
    open,
    show: (button?: HTMLButtonElement) => {
      if (button) trigger.current = button;
      setOpen(true);
    },
    hide,
    close,
    enqueue,
    submit,
    waitForJob,
    control,
    connection,
  };
}
type Copies = ReturnType<typeof useCopies>;
export function CopyButton({ copies }: { copies: Copies }) {
  const jobs = copies.jobs.filter((job) => !finished(job));
  return (
    <button
      type="button"
      className="copy-indicator"
      data-proof-id="transfer-toggle"
      title="檔案工作"
      aria-label="檔案工作"
      aria-controls={copies.open ? "transfer-panel" : undefined}
      aria-expanded={copies.open}
      aria-description={[
        jobs.length + " 項工作",
        ...jobs.slice(0, 2).map((job) => {
          const { fraction, byteTransfer } = progress(job);
          return [title(job), status(job), fraction === null ? "" : percent.format(fraction), rate(job, byteTransfer)]
            .filter(Boolean).join("，");
        }),
      ].join("。")}
      onClick={copies.open ? copies.hide : (e) => copies.show(e.currentTarget)}
      onKeyDown={(e) => {
        if (e.key === "Escape" && copies.open) {
          e.stopPropagation();
          copies.hide();
        }
      }}
    >
      <span className="copy-rings" aria-hidden="true">
        <svg viewBox="0 0 40 40" fill="none" width="40" height="40">
          {jobs.slice(0, 2).map((job, index) => {
            const fraction = progress(job).fraction;
            const radius = index === 0 ? 18 : 13.5;
            return (
              <g key={job.id} className={job.state === "paused" ? "paused" : undefined}>
                <circle cx="20" cy="20" r={radius} className="copy-ring-track" />
                {fraction !== null && fraction > 0 && (
                  <circle cx="20" cy="20" r={radius} pathLength="100"
                    className="copy-ring-value" transform="rotate(-90 20 20)"
                    strokeDasharray={fraction * 100 + " " + (1 - fraction) * 100} />
                )}
              </g>
            );
          })}
        </svg>
        <span className="copy-ring-count">{jobs.length}</span>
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
  const canPause = j.actions.includes("pause");
  const canCancel = j.actions.includes("cancel");
  const canDismiss = j.actions.includes("dismiss");
  const retry = j.actions.includes("restart") ? "restart" : j.actions.includes("resume") ? "resume" : null;
  const paused = j.state === "paused" && j.actions.includes("resume");
  const meter = progress(j);
  const speed = rate(j, meter.byteTransfer);
  const name = title(j);
  const state = status(j);
  const amountText = amount(j, meter);
  const note = [remaining(j), j.skipped ? "已略過 " + j.skipped + " 項" : ""].filter(Boolean).join(" · ");
  const titleId = "copy-title-" + j.id;
  const metricsId = "copy-metrics-" + j.id;
  const intervention = j.state === "failed" || !!j.reason || !!j.conflict || j.actions.some((action) =>
    action === "input" || action === "retarget");
  const JobGlyph = jobGlyphs[j.kind] ?? File;
  const StateGlyph = j.state === "paused" ? CirclePause
    : j.state === "failed" ? CircleAlert
      : j.state === "completed" ? CircleCheck
        : j.state === "running" && meter.fraction !== null ? ArrowUpRight : Clock;
  const [details, setDetails] = useState<{ intervention: boolean; open: boolean }>();
  const expanded = details?.intervention === intervention ? details.open : intervention;
  const hasDetails = intervention || canCancel || j.count > 1 || j.actions.includes("undo") || canDismiss;
  return (
    <article className={"copy-row state-" + j.state} data-job-id={j.id} data-kind={j.kind}
      aria-labelledby={titleId}>
      <div className="copy-description">
        <div className="copy-row-head">
          <div className="copy-job-slot">
            {hasDetails ? (
              <button type="button" className="copy-job-disclosure"
                aria-expanded={expanded} aria-controls={"copy-details-" + j.id}
                aria-label={expanded ? "收起工作詳細資料" : "顯示工作詳細資料"}
                aria-description={name}
                data-proof-id={"details-" + j.id} onClick={() => setDetails({ intervention, open: !expanded })}>
                <span className="copy-job-icon" aria-hidden="true">
                  <JobGlyph />
                  <span className="copy-disclosure-mark">{expanded ? <ChevronDown /> : <Ellipsis />}</span>
                </span>
              </button>
            ) : (
              <span className="copy-job-icon" aria-hidden="true">
                <JobGlyph />
              </span>
            )}
          </div>
          <div className="copy-identity">
            <strong id={titleId} title={name} data-proof-id={"title-" + j.id}>{name}</strong>
            <div className="copy-context">
              <span className="copy-state"><StateGlyph aria-hidden="true" />
                <span data-proof-id={"status-" + j.id}>{state}</span>
              </span>
              {j.destination && <span className="copy-route" title={j.destination}>{j.destination}</span>}
            </div>
          </div>
          <div className="copy-metrics" id={metricsId}>
            {meter.fraction !== null && (
              <span className="copy-percent" data-proof-id={"percent-" + j.id}>{percent.format(meter.fraction)}</span>
            )}
            {speed !== null && <span className="copy-rate">
              <span className="sr-only">傳輸速度 </span>
              <span data-proof-id={"rate-" + j.id}>{speed}</span>
            </span>}
          </div>
          <div className="copy-actions">
            {(canPause || paused) && (
              <button type="button" data-proof-id={"pause-" + j.id} disabled={pending}
                onClick={() => act(paused ? "resume" : "pause")}
                aria-label={paused
                  ? (j.kind === "copy" ? "繼續複製" : "繼續工作")
                  : (j.kind === "copy" ? "暫停複製" : "暫停工作")}>
                <span aria-hidden="true">{paused ? <Play /> : <Pause />}</span>
              </button>
            )}
          </div>
        </div>
        <progress className="copy-meter" data-proof-id={"track-" + j.id}
          data-animating={active(j) || (j.kind === "upload" && j.state === "waiting")}
          aria-label={meter.byteTransfer ? "傳輸容量" : "工作進度"}
          aria-valuetext={meter.fraction === null ? amountText : amountText + "，" + percent.format(meter.fraction)}
          aria-describedby={metricsId} max={Math.max(1, meter.total)}
          value={meter.fraction === null ? undefined : meter.fraction * Math.max(1, meter.total)} />
        <div className="copy-detail">
          <span data-proof-id={"amount-" + j.id}>{amountText}</span>
          {!expanded && note && <span className="sr-only"> · {note}</span>}
        </div>
        {hasDetails && <div id={"copy-details-" + j.id} className="copy-more" hidden={!expanded}>
          {j.count > 0 && <p className="copy-current">{j.completed} / {j.count} 個項目</p>}
          {note && <p className="copy-current">{note}</p>}
          {j.current && j.state !== "failed" && <p className="copy-current">{j.current}</p>}
          {canCancel && (
            <button type="button" className="copy-resume" disabled={pending} onClick={() => setConfirm(true)}>
              {j.kind === "copy" ? "取消複製" : "停止餘下項目"}
            </button>
          )}
          {canDismiss && (
            <button type="button" className="copy-resume" disabled={pending}
              onClick={() => act("dismiss")} aria-label="清除此工作紀錄">
              <Check aria-hidden="true" /> 清除此工作紀錄
            </button>
          )}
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
          {j.state === "failed" && retry && (
            <button className="copy-resume" disabled={pending} onClick={() => act(retry)}>
              {j.kind !== "copy"
                ? "重試未完成項目"
                : retry === "restart"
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
          {expanded && j.count > 1 && <JobItems job={j} />}
        </div>}
        {error && <p role="alert">{error}</p>}
      </div>
    </article>
  );
}
type JobPart = {
  ordinal: number;
  source: string;
  path: string;
  toSource?: string;
  toPath?: string;
  state: string;
};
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
                  {x.toPath && <small className="copy-part-destination">→ {x.toSource}{x.toPath}</small>}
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
  const [showHistory, setShowHistory] = useState(false);
  if (!copies.open) return null;
  const unresolved = copies.jobs.filter((job) => !finished(job));
  const history = copies.jobs.filter(finished);
  return (
    <section id="transfer-panel" data-proof-id="transfer-panel" aria-labelledby="transfer-title"
      className="copy-window"
      onKeyDown={(e) => {
        if (e.key === "Escape") {
          e.stopPropagation();
          copies.close();
        }
      }}
      onClick={(e) => e.stopPropagation()}
      onDragOver={(e) => e.stopPropagation()}
      onDrop={(e) => e.stopPropagation()}>
      <header className="copy-titlebar">
        <span className="copy-panel-icon" aria-hidden="true"><ArrowLeftRight /></span>
        <div className="copy-heading">
          <h2 id="transfer-title" data-proof-id="transfer-title">檔案工作</h2>
          <span className="copy-subtitle">{unresolved.length} 項工作</span>
        </div>
        {history.length > 0 && (
          <button type="button" className="copy-hide copy-history" data-proof-id="transfer-history"
            aria-label={showHistory ? "收起工作紀錄" : "顯示工作紀錄"}
            aria-description={history.length + " 項工作紀錄"}
            aria-expanded={showHistory} aria-controls="transfer-history"
            onClick={() => setShowHistory(!showHistory)}>
            <span aria-hidden="true"><Clock /></span>
          </button>
        )}
        <button type="button" className="copy-hide" data-proof-id="transfer-close"
          aria-label="收起檔案工作面板" onClick={copies.close}>
          <span aria-hidden="true"><X /></span>
        </button>
      </header>
      {copies.connection && (
        <p role="status" className="copy-connection">{copies.connection}</p>
      )}
      <div className="copy-rows">
        {unresolved.map((job) => <CopyRow key={job.id} j={job} control={copies.control} />)}
        {!copies.jobs.length && <p className="copy-empty">目前沒有檔案工作</p>}
        {history.length > 0 && (
          <div id="transfer-history" className="copy-rows" hidden={!showHistory}>
            {showHistory && history.map((job) => <CopyRow key={job.id} j={job} control={copies.control} />)}
          </div>
        )}
      </div>
    </section>
  );
}
