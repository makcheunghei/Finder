import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { APIError, basename, formatSize, parent, request } from "./api";
import {
  folder,
  order,
  useDirectory,
  type Directories,
  type FileRef,
  type Place,
} from "./finder-data";
import { FileIcon, SymbolIcon } from "./NativeIcon";
import "./archive-preview.css";

type ArchiveListing = {
  format: string;
  entries: { path: string; directory: boolean; size: number }[];
  totalSize: number;
};

function ArchivePanel({
  label,
  close,
  step,
  children,
}: {
  label: string;
  close: () => void;
  step?: (delta: number) => void;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    dialog.focus({ preventScroll: true });
    return () => dialog.close();
  }, []);
  return (
    <dialog
      className="archive-panel"
      aria-label={label}
      ref={ref}
      tabIndex={-1}
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
      onKeyDown={(e) => {
        if (!step || e.nativeEvent.isComposing || e.target !== e.currentTarget) return;
        if (e.key === " ") {
          e.preventDefault();
          close();
        } else if (["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown"].includes(e.key)) {
          e.preventDefault();
          step(e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 1);
        }
      }}
    >
      {children}
    </dialog>
  );
}

function ArchiveHeader({
  file,
  title,
  subtitle,
  close,
}: {
  file: FileRef;
  title: string;
  subtitle: string;
  close: () => void;
}) {
  return (
    <header>
      <FileIcon item={file} size={32} />
      <div>
        <h2 title={title}>{title}</h2>
        <p>{subtitle}</p>
      </div>
      <button aria-label="關閉預覽" onClick={close}>
        <SymbolIcon name="close" size={15} />
      </button>
    </header>
  );
}

function FolderBar({
  title,
  back,
  children,
}: {
  title: string;
  back?: () => void;
  children: ReactNode;
}) {
  return (
    <div className="archive-bar">
      <button aria-label="上一層" disabled={!back} onClick={back}>
        <SymbolIcon name="back" size={16} />
      </button>
      <strong title={title}>{title}</strong>
      {children}
    </div>
  );
}

function Contents({
  rows,
  enter,
  status,
  error,
  showPath,
}: {
  rows: FileRef[];
  enter: (path: string) => void;
  status: string;
  error?: ReactNode;
  showPath?: boolean;
}) {
  // Keep the initial render bounded for large archives and broad searches.
  const [limit, setLimit] = useState(150);
  const more = () => setLimit((n) => n + 150);
  return (
    <div
      className="archive-contents"
      onScroll={(e) => {
        const el = e.currentTarget;
        if (limit < rows.length && el.scrollHeight - el.scrollTop < el.clientHeight + 300) more();
      }}
    >
      {error || !rows.length ? (
        <p role={error ? "alert" : "status"}>{error || status}</p>
      ) : (
        rows.slice(0, limit).map((row) => {
          const directory = row.type === "directory";
          const label = showPath ? row.path : row.name;
          const contents = (
            <>
              <FileIcon item={row} size={26} />
              <span title={label}>{label}</span>
              {directory ? (
                <SymbolIcon name="next" size={14} />
              ) : (
                <small>{formatSize(row.size)}</small>
              )}
            </>
          );
          return directory ? (
            <button key={row.path} onClick={() => enter(row.path)}>
              {contents}
            </button>
          ) : (
            <div key={row.path}>{contents}</div>
          );
        })
      )}
      {!error && limit < rows.length && <button onClick={more}>顯示更多項目</button>}
    </div>
  );
}

function archiveError(e: unknown) {
  if (e instanceof APIError) {
    if (e.status === 422) return "壓縮檔無效、已損壞、已加密或格式不受支援。";
    if (e.status === 413) return "壓縮檔超出預覽限制。";
    if (e.status === 403) return "你沒有權限預覽此壓縮檔。";
    return e.message;
  }
  return "未能讀取壓縮檔，請稍後再試。";
}

export function ArchivePreview({
  file,
  close,
  step,
  actions,
  allowed,
}: {
  file: FileRef;
  close: () => void;
  step: (delta: number) => void;
  actions: { label: string; disabled: boolean; primary?: boolean; run: () => void }[];
  allowed: boolean;
}) {
  const { source, path, name } = file;
  const [attempt, setAttempt] = useState(0);
  const [listing, setListing] = useState<ArchiveListing>();
  const [error, setError] = useState("");
  const [current, setCurrent] = useState("");
  const [search, setSearch] = useState("");
  useEffect(() => {
    if (!allowed) return;
    const controller = new AbortController();
    request<ArchiveListing>("finder/archive", {
      query: { source, path },
      signal: controller.signal,
    })
      .then((data) => {
        if (!controller.signal.aborted) setListing(data);
      })
      .catch((e) => {
        if (!controller.signal.aborted) setError(archiveError(e));
      });
    return () => controller.abort();
  }, [source, path, allowed, attempt]);

  const query = search.trim().toLowerCase();
  const rows = useMemo(() => {
    if (!listing || !allowed) return [];
    const prefix = current ? current + "/" : "";
    const entries = listing.entries.filter((entry) =>
      query
        ? entry.path.toLowerCase().includes(query)
        : entry.path.slice(0, entry.path.lastIndexOf("/") + 1) === prefix,
    );
    return order(
      entries.map((entry) => ({
        source,
        path: entry.path,
        name: basename(entry.path),
        type: entry.directory ? "directory" : "file",
        size: entry.size,
      })),
      "name",
      false,
    );
  }, [listing, allowed, query, current, source]);
  const enter = (path: string) => {
    setSearch("");
    setCurrent(path);
  };
  const ready = !!listing && allowed;
  return (
    <ArchivePanel label={"預覽壓縮檔 " + name} close={close} step={step}>
      <ArchiveHeader
        file={file}
        title={name}
        close={close}
        subtitle={
          ready
            ? listing.format.toUpperCase() +
              " · " +
              listing.entries.length +
              " 個項目 · " +
              formatSize(listing.totalSize)
            : error || !allowed
              ? "無法預覽"
              : "正在讀取壓縮檔…"
        }
      />
      <FolderBar
        title={current ? basename(current) : "壓縮檔內容"}
        back={current ? () => enter(current.split("/").slice(0, -1).join("/")) : undefined}
      >
        <label>
          <SymbolIcon name="search" size={15} />
          <input
            type="search"
            placeholder="搜尋壓縮檔"
            aria-label="搜尋壓縮檔"
            autoCapitalize="none"
            autoCorrect="off"
            spellCheck={false}
            disabled={!ready}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </label>
      </FolderBar>
      <Contents
        key={JSON.stringify([current, query])}
        rows={rows}
        enter={enter}
        showPath={!!query}
        error={
          !allowed
            ? "你沒有權限預覽此壓縮檔。"
            : error && (
                <>
                  {error}
                  <button
                    onClick={() => {
                      setError("");
                      setAttempt(attempt + 1);
                    }}
                  >
                    再試一次
                  </button>
                </>
              )
        }
        status={!listing ? "正在載入…" : query ? "沒有相符項目" : "資料夾是空的"}
      />
      <footer>
        {actions.map((action) => (
          <button
            key={action.label}
            title={action.label}
            disabled={!ready || action.disabled}
            className={action.primary ? "archive-primary" : undefined}
            onClick={action.run}
          >
            {action.label}
          </button>
        ))}
      </footer>
    </ArchivePanel>
  );
}

export function ArchiveDestination({
  file,
  sources,
  store,
  revision,
  close,
  submit,
}: {
  file: FileRef;
  sources: string[];
  store: Directories;
  revision: number;
  close: () => void;
  submit: (destination: Place) => Promise<void>;
}) {
  const [place, setPlace] = useState(() =>
    sources.includes(file.source)
      ? folder(file.source, parent(file.path))
      : folder(sources[0] || ""),
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const current = useDirectory(store, place.source, place.path, revision);
  const rows = useMemo(
    () =>
      order(
        current.rows.filter((row) => row.type === "directory"),
        "name",
        false,
      ),
    [current.rows],
  );
  function go(path: string, source = place.source) {
    if (busy) return;
    setError("");
    setPlace(folder(source, path));
  }
  async function confirm() {
    if (busy) return;
    setBusy(true);
    try {
      await submit(place);
    } catch (e) {
      setError((e as Error).message);
      setBusy(false);
    }
  }
  const cancel = () => {
    if (!busy) close();
  };
  return (
    <ArchivePanel label="選擇解壓縮位置" close={cancel}>
      <ArchiveHeader file={file} title="選擇解壓縮位置" subtitle={file.name} close={cancel} />
      <FolderBar
        title={place.path}
        back={place.path !== "/" ? () => go(parent(place.path)) : undefined}
      >
        <select
          aria-label="位置"
          value={place.source}
          disabled={busy}
          onChange={(e) => go("/", e.target.value)}
        >
          {sources.map((s) => (
            <option key={s}>{s}</option>
          ))}
        </select>
      </FolderBar>
      <Contents
        key={JSON.stringify(place)}
        rows={rows}
        enter={(path) => go(path)}
        error={current.error}
        status={current.loading ? "正在載入…" : "沒有子資料夾"}
      />
      {error && <p role="alert">{error}</p>}
      <footer>
        <button disabled={busy} onClick={close}>
          取消
        </button>
        <button
          className="archive-primary"
          disabled={
            busy || current.refreshing || !!current.error || !sources.includes(place.source)
          }
          onClick={confirm}
        >
          解壓縮至此位置
        </button>
      </footer>
    </ArchivePanel>
  );
}
