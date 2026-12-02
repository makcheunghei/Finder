import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  type ReactNode,
  type PointerEvent as ReactPointerEvent,
} from "react";
import { SymbolIcon } from "./NativeIcon";

export function movePanel(event: ReactPointerEvent<HTMLElement>) {
  if (
    event.button !== 0 ||
    (event.target as Element).closest("button,a")
  )
    return;
  const panel = event.currentTarget.parentElement!,
    bounds = panel.getBoundingClientRect(),
    x = event.clientX,
    y = event.clientY;
  panel.style.position = "fixed";
  panel.style.left = bounds.left + "px";
  panel.style.top = bounds.top + "px";
  const abort = new AbortController(),
    options = { signal: abort.signal };
  const move = (e: PointerEvent) => {
    if (e.pointerId !== event.pointerId) return;
    panel.style.left =
      Math.min(
        Math.max(0, bounds.left + e.clientX - x),
        Math.max(0, innerWidth - panel.offsetWidth),
      ) + "px";
    panel.style.top =
      Math.min(
        Math.max(0, bounds.top + e.clientY - y),
        Math.max(0, innerHeight - 34),
      ) + "px";
  };
  const end = (e: PointerEvent) => {
    if (e.pointerId === event.pointerId) abort.abort();
  };
  window.addEventListener("pointermove", move, options);
  window.addEventListener("pointerup", end, options);
  window.addEventListener("pointercancel", end, options);
}

type WindowProps = {
  name: string;
  mobile: boolean;
  close: () => void;
  step: (delta: number) => void;
  index: number;
  total: number;
  swipe: boolean;
  children: ReactNode;
  share?: () => void;
  openDocument?: () => void;
  download?: string | (() => void);
};
export function PreviewWindow({
  name,
  mobile,
  close,
  step,
  index,
  total,
  swipe,
  children,
  share,
  download,
  openDocument,
}: WindowProps) {
  const dialog = useRef<HTMLDialogElement>(null),
    origin = useRef<{ id: number; x: number; y: number } | null>(null);
  const canBack = index > 0,
    canNext = index >= 0 && index + 1 < total;
  const turn = useEffectEvent((d: number) => {
    if (d < 0 ? canBack : canNext) step(d);
  });
  const dismiss = useEffectEvent(close);
  useLayoutEffect(() => {
    const el = dialog.current!;
    const previous = document.activeElement;
    if (mobile) el.showModal();
    else el.show();
    el.focus({ preventScroll: true });
    return () => {
      el.close();
      if (previous instanceof HTMLElement && previous.isConnected)
        previous.focus({ preventScroll: true });
    };
  }, [mobile]);
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (e.isComposing || e.defaultPrevented) return;
      if (e.key === "Escape") {
        e.preventDefault();
        dismiss();
        return;
      }
      if (
        (e.target as Element)?.closest(
          "button,a,input,select,textarea,video,audio,iframe,[contenteditable=true]",
        )
      )
        return;
      if (e.key === " ") {
        e.preventDefault();
        dismiss();
      } else if (
        ["ArrowLeft", "ArrowRight", "ArrowDown", "ArrowUp"].includes(e.key)
      ) {
        e.preventDefault();
        turn(e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 1);
      }
    };
    window.addEventListener("keydown", key, true);
    return () => window.removeEventListener("keydown", key, true);
  }, []);
  function start(e: ReactPointerEvent) {
    if (
      !mobile ||
      !swipe ||
      e.pointerType !== "touch" ||
      !e.isPrimary ||
      (e.target as Element).closest(
        "button,a,input,video,audio,iframe,.pdf-preview",
      ) ||
      (window.visualViewport?.scale || 1) > 1.03
    ) {
      origin.current = null;
      return;
    }
    origin.current = { id: e.pointerId, x: e.clientX, y: e.clientY };
  }
  function end(e: ReactPointerEvent) {
    const from = origin.current;
    origin.current = null;
    if (
      !from ||
      from.id !== e.pointerId ||
      window.getSelection()?.toString() ||
      (window.visualViewport?.scale || 1) > 1.03
    )
      return;
    const x = e.clientX - from.x,
      y = e.clientY - from.y;
    if (Math.abs(x) >= 48 && Math.abs(x) > Math.abs(y) * 1.5) {
      if (x < 0 && canNext) step(1);
      if (x > 0 && canBack) step(-1);
    }
  }
  const link =
    typeof download === "string" ? (
      <a href={download} aria-label="下載檔案">
        下載
      </a>
    ) : download ? (
      <button onClick={download} aria-label="下載檔案">
        下載
      </button>
    ) : null;
  return (
    <div className="panel-layer">
      <dialog
        className={"quick-window" + (mobile ? " mobile-quick" : "")}
        aria-label={"快速查看 " + name}
        tabIndex={-1}
        ref={dialog}
        onCancel={(e) => {
          e.preventDefault();
          close();
        }}
      >
        <header onPointerDown={mobile ? undefined : movePanel}>
          <button
            className="quick-close"
            title="關閉"
            aria-label="關閉預覽"
            onClick={close}
          >
            {mobile ? "完成" : <SymbolIcon name="stop" size={15} />}
          </button>
          <strong title={name}>{name}</strong>
          <i />
          {openDocument && (
            <button
              onClick={openDocument}
              aria-label="在獨立視窗開啟"
              title="在獨立視窗開啟"
            >
              <SymbolIcon name="expand" size={18} />
            </button>
          )}
          {share && (
            <button aria-label="分享預覽項目" onClick={share}>
              <SymbolIcon name="share" size={19} />
            </button>
          )}
          {!mobile && link}
        </header>
        <div
          className={
            "quick-content" + (mobile && swipe ? " allows-preview-swipe" : "")
          }
          onPointerDown={start}
          onPointerCancel={() => {
            origin.current = null;
          }}
          onPointerUp={end}
        >
          {children}
        </div>
        {mobile && (
          <footer className="quick-navigation">
            <button
              aria-label="上一個項目"
              disabled={!canBack}
              onClick={() => step(-1)}
            >
              <SymbolIcon name="back" size={19} />
            </button>
            <span aria-live="polite">
              {index >= 0 && total > 0 ? index + 1 + " / " + total : ""}
            </span>
            <button
              aria-label="下一個項目"
              disabled={!canNext}
              onClick={() => step(1)}
            >
              <SymbolIcon name="next" size={19} />
            </button>
            {link}
          </footer>
        )}
      </dialog>
    </div>
  );
}
