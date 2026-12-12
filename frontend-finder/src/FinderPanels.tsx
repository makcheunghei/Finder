import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { endpoint, formatSize, request, basename } from "./api";
import { PreviewContent, previewType } from "./PreviewContent";
import { PreviewWindow, movePanel } from "./PreviewWindow";
import { FileIcon, SymbolIcon } from "./NativeIcon";
import {
  dateText,
  kind,
  itemKey,
  type FileRef,
  type Mark,
  tagColors,
} from "./finder-data";

export type MenuEntry = {
  label: string;
  run?: () => void;
  disabled?: boolean;
  shortcut?: string;
  checked?: boolean;
  separator?: boolean;
  colors?: boolean;
};
export function ContextMenu({
  x,
  y,
  entries,
  onClose,
  touch,
  tag,
}: {
  x: number;
  y: number;
  entries: MenuEntry[];
  onClose: () => void;
  touch: boolean;
  tag?: (name: string) => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const viewport = window.visualViewport;
    function position() {
      if (!el) return;
      const left = viewport?.offsetLeft || 0,
        top = viewport?.offsetTop || 0,
        width = viewport?.width || innerWidth,
        height = viewport?.height || innerHeight;
      const styles=getComputedStyle(el);
      const inset=(edge:string)=>Math.max(8,parseFloat(styles.getPropertyValue("--menu-safe-"+edge))||0);
      const l=inset("left"),r=inset("right"),t=inset("top"),b=inset("bottom");
      const available=height-t-b;
      el.style.maxHeight = Math.max(44,touch?Math.min(available,Math.max(230,height*0.68)):available)+"px";
      el.style.maxWidth = Math.max(44,width-l-r)+"px";
      const box = el.getBoundingClientRect();
      el.style.left =
        Math.max(left + l, Math.min(x, left + width - box.width - r)) + "px";
      el.style.top =
        Math.max(top + t, Math.min(y, top + height - box.height - b)) + "px";
    }
    position();
    (el.querySelector<HTMLButtonElement>("button:not(:disabled)") || el).focus({
      preventScroll: true,
    });
    viewport?.addEventListener("resize", position);
    viewport?.addEventListener("scroll", position);
    window.addEventListener("resize", position);
    let frame=0;
    const ro = new ResizeObserver(()=>{cancelAnimationFrame(frame);frame=requestAnimationFrame(position)});
    ro.observe(el);
    return () => {
      cancelAnimationFrame(frame);ro.disconnect();
      viewport?.removeEventListener("resize", position);
      viewport?.removeEventListener("scroll", position);
      window.removeEventListener("resize", position);
    };
  }, [x, y, touch, entries.length]);
  useEffect(() => {
    const away = (e: PointerEvent) => {
      if ((e.target as Element).closest(".menu-touch-shield")) return;
      if (!ref.current?.contains(e.target as Node)) onClose();
    };
    window.addEventListener("pointerdown", away, true);
    return () => window.removeEventListener("pointerdown", away, true);
  }, [onClose]);
  return (
    <>
      {touch && (
        <div
          className="menu-touch-shield"
          aria-hidden="true"
          onClick={onClose}
          onContextMenu={(e) => {
            e.preventDefault();
            onClose();
          }}
        />
      )}
      <div
        ref={ref}
        style={{ left: x, top: y }}
        className="finder-menu"
        role="menu"
        tabIndex={-1}
        onContextMenu={(e) => e.preventDefault()}
        onKeyDown={(e) => {
          if (e.key === "Escape") {
            e.preventDefault();
            onClose();
            return;
          }
          const buttons = [
            ...ref.current!.querySelectorAll<HTMLButtonElement>(
              "button:not(:disabled)",
            ),
          ];
          if (["ArrowDown", "ArrowUp"].includes(e.key)) {
            e.preventDefault();
            const i = buttons.indexOf(
              document.activeElement as HTMLButtonElement,
            );
            buttons[
              (i + (e.key === "ArrowDown" ? 1 : -1) + buttons.length) %
                buttons.length
            ]?.focus();
          }
        }}
      >
        {entries.map((v, i) =>
          v.separator ? (
            <hr key={i} />
          ) : v.colors ? (
            <div key={i} className="menu-colors">
              {Object.entries(tagColors).map(([name, color]) => (
                <button
                  key={name}
                  aria-label={name}
                  title={name}
                  style={{ backgroundColor: color }}
                  onClick={() => {
                    onClose();
                    tag?.(name);
                  }}
                />
              ))}
            </div>
          ) : (
            <button
              key={i}
              aria-label={v.label}
              disabled={v.disabled}
              onClick={() => {
                onClose();
                v.run?.();
              }}
            >
              {v.checked && <SymbolIcon name="check" size={13} />}
              <span>{v.label}</span>
              {v.shortcut && <kbd>{v.shortcut}</kbd>}
            </button>
          ),
        )}
      </div>
    </>
  );
}

export function FileContents({
  file,
  large = false,
  blocked = false,
  defer = false,
}: {
  file: FileRef;
  large?: boolean;
  blocked?: boolean;
  defer?: boolean;
}) {
  if (blocked)
    return (
      <div className="preview-loading" role="status" aria-label="正在重新整理預覽">
        <FileIcon item={file} size={large ? 100 : 56} />
      </div>
    );
  const type = previewType(file);
  async function viewURL(signal: AbortSignal) {
    const { viewToken } = await request<{ viewToken: string }>(
      "resources/view-token",
      { method: "POST", query: { source: file.source }, signal },
    );
    return endpoint(
      type === "audio" || type === "video" ? "media/stream" : "resources/view",
      { source: file.source, file: file.path, viewToken },
    );
  }
  const fallback = file.hasPreview
    ? endpoint("resources/preview", {
        source: file.source,
        path: file.path,
        size: "large",
      })
    : undefined;
  return (
    <PreviewContent
      key={JSON.stringify([itemKey(file), file.type, file.size, file.modified])}
      item={file}
      large={large}
      defer={defer}
      resolveURL={viewURL}
      fallbackImage={fallback}
    />
  );
}
function MetaLine({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="meta-line">
      <span>{label}</span>
      <strong>{children}</strong>
    </div>
  );
}
export function Details({
  file,
  mark,
  onTags,
  onMore,
}: {
  file: FileRef;
  mark?: Mark;
  onTags?: () => void;
  onMore?: (x: number, y: number) => void;
}) {
  return (
    <aside className="file-inspector">
      <div className="inspector-file">
        <FileIcon item={file} size={48} />
        <div>
          <strong>{file.name}</strong>
          <small>
            {kind(file)}
            {" – " + formatSize(file.size)}
          </small>
        </div>
      </div>
      <h3>資料</h3>
      {file.created && (
        <MetaLine label="製作日期">{dateText(file.created)}</MetaLine>
      )}
      <MetaLine label="修改日期">{dateText(file.modified)}</MetaLine>
      {!!mark?.opened && (
        <MetaLine label="上次開啟日期">
          {dateText(new Date(mark.opened).toISOString())}
        </MetaLine>
      )}
      <h3>標籤</h3>
      {onTags ? (
        <button className="tag-entry" onClick={onTags}>
          {mark?.tags.length ? mark.tags.join("、") : "加入標籤⋯"}
        </button>
      ) : (
        <span>{mark?.tags.join("、")}</span>
      )}
      {onMore && (
        <button
          className="inspector-more"
          aria-label="更多動作"
          onClick={(e) => {
            const r = e.currentTarget.getBoundingClientRect();
            onMore(r.left, r.top);
          }}
        >
          <span>
            <SymbolIcon name="action" size={12} />
          </span>
          更多⋯
        </button>
      )}
    </aside>
  );
}
export function QuickLook({
  file,
  mobile,
  index,
  total,
  close,
  step,
  share,
  download,
  openDocument,
}: {
  file: FileRef;
  mobile: boolean;
  index: number;
  total: number;
  close: () => void;
  step: (d: number) => void;
  share?: () => void;
  download: boolean;
  openDocument?: () => void;
}) {
  return (
    <PreviewWindow
      name={file.name}
      mobile={mobile}
      index={index}
      total={total}
      close={close}
      step={step}
      share={share}
      openDocument={openDocument}
      swipe={!["pdf", "audio", "video"].includes(previewType(file))}
      download={
        download && file.type !== "directory"
          ? endpoint("resources/download", {
              source: file.source,
              file: file.path,
            })
          : undefined
      }
    >
      <FileContents file={file} large />
    </PreviewWindow>
  );
}
export function Info({
  file,
  user,
  canWrite,
  mark,
  onTags,
  onRename,
  close,
}: {
  file: FileRef;
  user: string;
  canWrite: boolean;
  mark?: Mark;
  onTags: () => void;
  onRename: () => void;
  close: () => void;
}) {
  const [previewOpen, setPreviewOpen] = useState(false);
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (e.key === "Escape") close();
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [close]);
  return (
    <div
      className="panel-layer"
      onPointerDown={(e) => {
        if (e.target === e.currentTarget) close();
      }}
    >
      <section
        className="info-window"
        role="dialog"
        aria-label={"「" + file.name + "」資料"}
      >
        <header onPointerDown={movePanel}>
          <button aria-label="關閉資料" onClick={close}><SymbolIcon name="close" size={16}/></button>
          <FileIcon item={file} size={15} />「{file.name}」資料
        </header>
        <div className="info-summary">
          <FileIcon item={file} size={34} />
          <div>
            <b>{file.name}</b>
            <small>修改日期：{dateText(file.modified)}</small>
          </div>
          <span>{formatSize(file.size)}</span>
        </div>
        <button className="tag-entry" onClick={onTags}>
          {mark?.tags.join("、") || "加入標籤⋯"}
        </button>
        <details open>
          <summary>一般：</summary>
          <MetaLine label="種類">{kind(file)}</MetaLine>
          <MetaLine label="大小">{formatSize(file.size)}</MetaLine>
          <MetaLine label="位置">
            {[
              file.source,
              ...file.path.split("/").filter(Boolean).slice(0, -1),
            ].join(" ▸ ")}
          </MetaLine>
          {file.created && (
            <MetaLine label="製作日期">{dateText(file.created)}</MetaLine>
          )}
          <MetaLine label="修改日期">{dateText(file.modified)}</MetaLine>
        </details>
        {!!mark?.opened && (
          <details open>
            <summary>更多資料：</summary>
            <MetaLine label="上次開啟日期">
              {dateText(new Date(mark.opened).toISOString())}
            </MetaLine>
          </details>
        )}
        <details>
          <summary>名稱與副檔名：</summary>
          <button disabled={!canWrite} onClick={onRename}>
            {basename(file.path)}
          </button>
        </details>
        <details onToggle={(e) => setPreviewOpen(e.currentTarget.open)}>
          <summary>預覽：</summary>
          {previewOpen && <FileContents file={file} />}
        </details>
        <details open>
          <summary>共享與權限：</summary>
          <p className="info-permission">
            {canWrite ? "你可以讀取和寫入" : "你可以讀取"}
          </p>
          <div className="info-permissions">
            <div>
              <b>名稱</b>
              <b>權限</b>
            </div>
            <div>
              <span>{user}（本人）</span>
              <span>{canWrite ? "讀取和寫入" : "唯讀"}</span>
            </div>
          </div>
        </details>
      </section>
    </div>
  );
}
