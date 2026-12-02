import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type DragEvent,
  type ReactNode,
  type PointerEvent,
} from "react";
import { FileContents } from "./FinderPanels";
import { Artwork, FileIcon, SymbolIcon } from "./NativeIcon";
import { placeKey, type FileRef, type Place } from "./finder-data";

export type OpenDocument = { id: string; file: FileRef };

export function AccountSheet({
  close,
  children,
}: {
  close: () => void;
  children: ReactNode;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const el = dialog.current!;
    el.showModal();
    return () => el.close();
  }, []);
  return (
    <dialog
      ref={dialog}
      className="finder-account-sheet"
      aria-label="帳號"
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      onClick={(event) => {
        if (event.target === dialog.current) close();
      }}
    >
      <div>
        <header>
          <h2>帳號</h2>
          <button onClick={close} aria-label="關閉帳號">
            <SymbolIcon name="close" />
          </button>
        </header>
        {children}
      </div>
    </dialog>
  );
}

export function DocumentWindow({
  document: doc,
  active,
  close,
  inspect,
}: {
  document: OpenDocument;
  active: boolean;
  close: () => void;
  inspect: () => void;
}) {
  const panel = useRef<HTMLElement>(null);
  const drag = useRef<{ id: number; x: number; y: number } | null>(null);
  useLayoutEffect(() => {
    if (active) panel.current?.focus({ preventScroll: true });
  }, [active]);
  function start(event: PointerEvent<HTMLElement>) {
    if (
      event.button !== 0 ||
      !event.isPrimary ||
      (event.target as Element).closest("button,a")
    )
      return;
    const bounds = panel.current!.getBoundingClientRect();
    drag.current = {
      id: event.pointerId,
      x: event.clientX - bounds.left,
      y: event.clientY - bounds.top,
    };
    event.currentTarget.setPointerCapture(event.pointerId);
  }
  function move(event: PointerEvent<HTMLElement>) {
    const offset = drag.current;
    if (!offset || offset.id !== event.pointerId) return;
    const area = panel.current!.parentElement!.getBoundingClientRect();
    panel.current!.style.setProperty(
      "--doc-x",
      event.clientX - area.left - offset.x + "px",
    );
    panel.current!.style.setProperty(
      "--doc-y",
      event.clientY - area.top - offset.y + "px",
    );
  }
  return (
    <section
      id={doc.id}
      ref={panel}
      className="document-window quick-window"
      role="dialog"
      aria-label={"文件視窗 " + doc.file.name}
      data-minimized={!active}
      inert={!active}
      tabIndex={-1}
    >
      <header
        onPointerDown={start}
        onPointerMove={move}
        onLostPointerCapture={() => {
          drag.current = null;
        }}
      >
        <button
          className="document-control close-document"
          aria-label="關閉文件視窗"
          title="關閉文件視窗"
          onClick={close}
        >
          <SymbolIcon name="close" size={11} />
        </button>
        <strong>{doc.file.name}</strong>
        <i />
        <button aria-label="快速查看" title="快速查看" onClick={inspect}>
          <SymbolIcon name="quick" size={19} />
        </button>
      </header>
      <div className="quick-content">
        <FileContents file={doc.file} large />
      </div>
    </section>
  );
}

function DocumentThumbnail({
  doc,
  active,
}: {
  doc: OpenDocument;
  active: boolean;
}) {
  const ref = useRef<HTMLCanvasElement>(null);
  const [drawn, setDrawn] = useState(false);
  useEffect(() => {
    const content = document
      .getElementById(doc.id)
      ?.querySelector(".quick-content");
    const canvas = ref.current;
    const ctx = canvas?.getContext("2d");
    if (!content || !canvas || !ctx) return;
    let frame = 0;
    // Sample the mounted view. The Dock never opens another document or requests another view token.
    function paint() {
      if (!canvas || !ctx || !content) return;
      const pdf = content.querySelector<HTMLCanvasElement>(
        '.pdf-pages[aria-busy="false"] canvas',
      );
      const img = content.querySelector<HTMLImageElement>(
        "img.content-preview",
      );
      const pre = content.querySelector("pre");
      const source = pdf || (img?.complete && img.naturalWidth ? img : null);
      ctx.clearRect(0, 0, canvas.width, canvas.height);
      if (source) {
        const width = pdf?.width || img!.naturalWidth,
          height = pdf?.height || img!.naturalHeight;
        if (!width || !height) return;
        const scale = Math.min(canvas.width / width, canvas.height / height);
        ctx.drawImage(
          source,
          (canvas.width - width * scale) / 2,
          0,
          width * scale,
          height * scale,
        );
      } else if (pre) {
        ctx.fillStyle = "#fbfbfa";
        ctx.fillRect(0, 0, canvas.width, canvas.height);
        ctx.fillStyle = "#333";
        ctx.font = "7px monospace";
        const line = Math.floor(
          pre.scrollTop / (parseFloat(getComputedStyle(pre).lineHeight) || 18),
        );
        (pre.textContent || "")
          .split("\n")
          .slice(line, line + 7)
          .forEach((s, i) => ctx.fillText(s.slice(0, 45), 4, i * 8 + 9));
      }
      setDrawn(Boolean(source || pre));
    }
    function schedule() {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(paint);
    }
    const observer = new MutationObserver(schedule);
    observer.observe(content, {
      childList: true,
      subtree: true,
      attributes: true,
      attributeFilter: ["aria-busy", "src"],
    });
    content.addEventListener("load", schedule, true);
    content.addEventListener("scroll", schedule, true);
    schedule();
    return () => {
      observer.disconnect();
      cancelAnimationFrame(frame);
      content.removeEventListener("load", schedule, true);
      content.removeEventListener("scroll", schedule, true);
    };
  }, [doc.id, active]);
  return (
    <>
      <canvas ref={ref} width="100" height="56" hidden={!drawn} />
      {!drawn && <FileIcon item={doc.file} size={27} />}
    </>
  );
}

export type DockTab = {
  id: string;
  title: string;
  place: Place;
};
export function FinderDock({
  tabs,
  documents,
  activeTab,
  activeDocument,
  newTab,
  disabled,
  selectTab,
  dropEffect,
  drop,
  restore,
  close,
}: {
  tabs: DockTab[];
  documents: OpenDocument[];
  activeTab: string;
  activeDocument: string | null;
  newTab: () => void;
  disabled: boolean;
  selectTab: (id: string, focus: boolean) => void;
  dropEffect: (e: DragEvent, place: Place) => "move" | "copy" | "none" | null;
  drop: (e: DragEvent, place: Place) => void;
  restore: (id: string) => void;
  close: (id: string) => void;
}) {
  const rail = useRef<HTMLDivElement>(null);
  const hover = useRef<{
    button: HTMLButtonElement;
    place: string;
    timer?: number;
  } | null>(null);
  function leave() {
    if (!hover.current) return;
    clearTimeout(hover.current.timer);
    delete hover.current.button.dataset.fileHover;
    hover.current = null;
  }
  function over(e: DragEvent<HTMLButtonElement>, tab: DockTab) {
    const effect = dropEffect(e, tab.place);
    if (!effect || disabled) {
      leave();
      return;
    }
    e.preventDefault();
    e.dataTransfer.dropEffect = effect;
    const button = e.currentTarget;
    if (hover.current?.button === button) return;
    leave();
    button.dataset.fileHover = effect === "none" ? "inspect" : "drop";
    hover.current = { button, place: placeKey(tab.place) };
    if (activeDocument || activeTab !== tab.id)
      hover.current.timer = window.setTimeout(() => {
        if (
          hover.current?.button === button &&
          button.isConnected &&
          button.dataset.place === placeKey(tab.place)
        )
          selectTab(tab.id, false);
      }, 600);
  }

  useLayoutEffect(() => {
    const target = hover.current;
    if (
      target &&
      (!target.button.isConnected ||
        target.button.dataset.place !== target.place)
    )
      leave();
  });
  useLayoutEffect(() => leave, [activeTab, activeDocument, disabled]);
  useEffect(() => {
    const events = new AbortController();
    const options = { capture: true, signal: events.signal };
    for (const type of ["drop", "dragend", "dragstart", "pagehide"])
      window.addEventListener(type, leave, options);
    window.addEventListener("blur", leave, { signal: events.signal });
    document.addEventListener("visibilitychange", leave, options);
    window.addEventListener(
      "keydown",
      (event) => {
        if (event.key === "Escape") leave();
      },
      options,
    );
    return () => {
      events.abort();
      leave();
    };
  }, []);
  useEffect(() => {
    rail.current
      ?.querySelector('[aria-current="true"]')
      ?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [activeTab, activeDocument]);
  return (
    <div className="dock-anchor">
      <nav inert={disabled} className="finder-dock" aria-label="Dock">
        <div ref={rail} className="dock-strip">
          {tabs.map((t) => (
            <div className="dock-tile" key={t.id}>
              <button
                className="dock-folder"
                data-place={placeKey(t.place)}
                onClick={() => selectTab(t.id, true)}
                onDragOver={(e) => over(e, t)}
                onDragLeave={(e) => {
                  if (
                    hover.current?.button === e.currentTarget &&
                    !e.currentTarget.contains(e.relatedTarget as Node | null)
                  )
                    leave();
                }}
                onDrop={(e) => {
                  leave();
                  drop(e, t.place);
                }}
                aria-current={!activeDocument && t.id === activeTab}
                aria-label={"顯示分頁 " + t.title}
                title={t.title}
              >
                <Artwork
                  name="finder-folder"
                  size={32}
                  className="dock-folder-icon"
                />
                <span className="dock-caption">{t.title}</span>
              </button>
            </div>
          ))}
          {documents.map((doc, i) => (
            <div
              key={doc.id}
              className={
                "dock-tile dock-document" + (i === 0 ? " dock-divider" : "")
              }
            >
              <button
                aria-label={"還原文件視窗 " + doc.file.name}
                title={doc.file.name}
                aria-current={activeDocument === doc.id}
                onClick={() => restore(doc.id)}
              >
                <span className="dock-miniature" aria-hidden="true">
                  <DocumentThumbnail
                    doc={doc}
                    active={activeDocument === doc.id}
                  />
                </span>
                <span className="dock-caption">{doc.file.name}</span>
              </button>
              <button
                className="dock-close"
                aria-label={"關閉文件視窗 " + doc.file.name}
                onClick={() => close(doc.id)}
              >
                <SymbolIcon name="close" size={10} />
              </button>
            </div>
          ))}
        </div>
        <div className="dock-actions">
          <button aria-label="新增分頁" title="新增分頁（⌘T）" onClick={newTab}>
            <SymbolIcon name="plus" size={16} />
          </button>
        </div>
      </nav>
    </div>
  );
}
