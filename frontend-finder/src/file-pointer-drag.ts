import { positionDragPreview } from "./FileDragPreview";
import type { Place } from "./finder-data";

export type FileDropTarget = {
  el: HTMLElement;
  place: Place;
  writable: boolean;
  spring?: () => void;
};

// Touch and Pencil can move an item by its artwork. A swipe elsewhere still scrolls the view.
export function trackFilePointer(
  down: PointerEvent,
  pane: HTMLElement,
  start: () => HTMLElement | null,
  targetAt: (x: number, y: number) => FileDropTarget | null,
  drop: (place: Place, copy: boolean) => void,
  finish: () => void,
) {
  const events = new AbortController();
  const options = { capture: true, signal: events.signal };
  let preview: HTMLElement | null = null;
  let hover: FileDropTarget | null = null;
  let springTimer: number | undefined;
  function leave() {
    clearTimeout(springTimer);
    if (hover) {
      delete hover.el.dataset.fileHover;
      hover.el.classList.remove("drop-target");
    }
    hover = null;
  }
  function cancel() {
    events.abort();
    leave();
    if (pane.hasPointerCapture(down.pointerId))
      pane.releasePointerCapture(down.pointerId);
    finish();
  }
  function move(e: PointerEvent) {
    if (e.pointerId !== down.pointerId) return;
    if (!preview) {
      if (Math.hypot(e.clientX - down.clientX, e.clientY - down.clientY) < 8)
        return;
      preview = start();
      if (!preview) return cancel();
      pane.setPointerCapture(e.pointerId);
    }
    positionDragPreview(preview, e.clientX, e.clientY);
    const next = targetAt(e.clientX, e.clientY);
    if (hover?.el === next?.el) return;
    leave();
    if (!next) return;
    hover = next;
    next.el.dataset.fileHover = next.writable ? "drop" : "inspect";
    if (!next.spring && next.writable && next.el !== pane)
      next.el.classList.add("drop-target");
    if (next.spring) springTimer = window.setTimeout(next.spring, 600);
  }
  function up(e: PointerEvent) {
    if (e.pointerId !== down.pointerId) return;
    const target = preview && targetAt(e.clientX, e.clientY);
    if (preview) {
      // Pointer capture retargets the compatibility click to the pane. Do not open a file after dropping.
      const swallow = (click: MouseEvent) => {
        click.preventDefault();
        click.stopImmediatePropagation();
      };
      window.addEventListener("click", swallow, { capture: true, once: true });
      setTimeout(() => window.removeEventListener("click", swallow, true), 0);
    }
    cancel();
    if (target?.writable) drop(target.place, e.altKey);
  }
  window.addEventListener("pointermove", move, options);
  window.addEventListener("pointerup", up, options);
  window.addEventListener(
    "pointercancel",
    (e) => {
      if (e.pointerId === down.pointerId) cancel();
    },
    options,
  );
  window.addEventListener(
    "pointerdown",
    (e) => {
      if (e.pointerId !== down.pointerId) cancel();
    },
    options,
  );
  window.addEventListener(
    "keydown",
    (e) => {
      if (e.key === "Escape") cancel();
    },
    options,
  );
  window.addEventListener("blur", cancel, { signal: events.signal });
  document.addEventListener("visibilitychange", cancel, options);
  return cancel;
}
