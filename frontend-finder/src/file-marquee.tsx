import { useLayoutEffect, useRef, useState, type PointerEvent } from "react";
import { createPortal } from "react-dom";
import { nativeGestureTarget } from "./finder-input";
import { trackPointerGesture } from "./file-pointer-drag";
import { itemKey, type FileRef } from "./finder-data";

export const fileElements = new WeakMap<HTMLElement, FileRef>();

type Point = { x: number; y: number };
type Box = { left: number; top: number; right: number; bottom: number };
type VirtualItems = {
  rows: (FileRef | undefined)[];
  columns: number;
  rowHeight: number;
  rowGap?: number;
  columnGap?: number;
};
const fileSelector = "[data-finder-key]";
const viewportSelector = ".finder-column,.gallery-strip,.scroll-pane";
const clamp = (n: number, min: number, max: number) =>
  Math.max(min, Math.min(n, max));

function viewport(el: HTMLElement): Box {
  const { left, top } = el.getBoundingClientRect();
  const x = left + el.clientLeft;
  const y = top + el.clientTop;
  return {
    left: x,
    top: y,
    right: x + el.clientWidth,
    bottom: y + el.clientHeight,
  };
}

function intersect(a: Box, b: Box): Box {
  return {
    left: Math.max(a.left, b.left),
    top: Math.max(a.top, b.top),
    right: Math.min(a.right, b.right),
    bottom: Math.min(a.bottom, b.bottom),
  };
}

function hasArea(box: Box) {
  return box.left < box.right && box.top < box.bottom;
}

function edgeSpeed(point: number, start: number, end: number) {
  const margin = Math.min(24, (end - start) / 3);
  if (point < start + margin) return -clamp((start + margin - point) / 2, 1, 12);
  if (point > end - margin) return clamp((point - end + margin) / 2, 1, 12);
  return 0;
}

// The rendered sample anchors the same uniform rows used by virtualization.
// A scroll jump can cross items that were never mounted during the gesture.
function virtualHits(
  pane: HTMLElement,
  box: Box,
  { rows, columns, rowHeight, rowGap = 0, columnGap = 0 }: VirtualItems,
) {
  const sample = pane.querySelector<HTMLElement>("[data-marquee-index]");
  if (!sample || !hasArea(box)) return [];
  const index = Number(sample.dataset.marqueeIndex);
  const rect = sample.getBoundingClientRect();
  if (!rect.width) return [];
  const columnWidth = rect.width + columnGap;
  const left = rect.left - (index % columns) * columnWidth;
  const top = rect.top - Math.floor(index / columns) * rowHeight;
  const colStart = Math.max(0, Math.floor((box.left - left) / columnWidth));
  const colEnd = Math.min(columns, Math.ceil((box.right - left) / columnWidth));
  const start = Math.max(0, Math.floor((box.top - top) / rowHeight));
  const end = Math.min(
    Math.ceil(rows.length / columns),
    Math.ceil((box.bottom - top) / rowHeight),
  );
  const hits: FileRef[] = [];
  for (let row = start; row < end; row++) {
    if (rowGap && top + (row + 1) * rowHeight - rowGap <= box.top) continue;
    for (let col = colStart; col < colEnd; col++) {
      if (columnGap && left + (col + 1) * columnWidth - columnGap <= box.left) continue;
      const file = rows[row * columns + col];
      if (file) hits.push(file);
    }
  }
  return hits;
}

export function useMarquee(
  selected: FileRef[],
  choose: (files: FileRef[]) => void,
  scope: string,
  virtual?: VirtualItems,
) {
  const cancel = useRef<((restore: boolean) => void) | null>(null);
  const virtualItems = useRef(virtual);
  const recheck = useRef<(() => void) | null>(null);
  const [overlay, setOverlay] = useState<{ root: HTMLElement; box: Box } | null>(null);
  useLayoutEffect(() => () => cancel.current?.(false), [scope]);
  useLayoutEffect(() => {
    virtualItems.current = virtual;
    recheck.current?.();
  }, [virtual]);

  function pointerDown(e: PointerEvent<HTMLDivElement>) {
    const pane = e.currentTarget;
    const target = e.target as Element;
    if (
      !e.isPrimary || e.pointerType !== "mouse" || e.button !== 0 ||
      target.closest(fileSelector + "," + nativeGestureTarget)
    ) return;
    const browser = pane.closest<HTMLElement>(".browser");
    if (!browser) return;
    const root = browser;
    const column = target.closest<HTMLElement>(".finder-column");
    const strip = pane.querySelector<HTMLElement>(".gallery-strip");
    const horizontal = strip ?? pane;
    const vertical = column ?? pane;
    const visible = () => {
      const bounds = intersect(viewport(root), viewport(pane));
      const header = pane.querySelector("thead");
      if (header) bounds.top = Math.max(bounds.top, header.getBoundingClientRect().bottom);
      return bounds;
    };
    const startBounds = visible();
    if (
      e.clientX < startBounds.left || e.clientX >= startBounds.right ||
      e.clientY < startBounds.top || e.clientY >= startBounds.bottom
    ) return; // A scrollbar or sticky header keeps its native gesture.
    e.preventDefault();
    root.focus({ preventScroll: true });
    cancel.current?.(true);

    const origin = {
      x: e.clientX + horizontal.scrollLeft,
      y: e.clientY + vertical.scrollTop,
    };
    const prior = new Map(selected.map((file) => [itemKey(file), file]));
    const toggle = (e.metaKey || e.ctrlKey) && !e.shiftKey;
    const additive = e.shiftKey || toggle;
    let frame = 0;
    let last = selected.map(itemKey);
    let restoreOnCancel = true;
    let point: Point = { x: e.clientX, y: e.clientY };
    let lastGeometry = "";
    const listeners = new AbortController();
    const contents = new MutationObserver(schedule);

    function paint() {
      const bounds = visible();
      const px = clamp(point.x, bounds.left, bounds.right);
      const py = clamp(point.y, bounds.top, bounds.bottom);
      const startX = origin.x - horizontal.scrollLeft;
      const startY = origin.y - vertical.scrollTop;
      const box = {
        left: Math.min(startX, px),
        top: Math.min(startY, py),
        right: Math.max(startX, px),
        bottom: Math.max(startY, py),
      };
      const rect = intersect(box, bounds);
      const rootBox = viewport(root);
      const relative = {
        left: rect.left - rootBox.left,
        top: rect.top - rootBox.top,
        right: rect.right - rootBox.left,
        bottom: rect.bottom - rootBox.top,
      };
      const geometry = Object.values(relative).join("/");
      if (geometry !== lastGeometry) {
        lastGeometry = geometry;
        setOverlay({ root, box: relative });
      }
      const selection = additive ? new Map(prior) : new Map<string, FileRef>();
      function add(file: FileRef) {
        const key = itemKey(file);
        if (toggle && prior.has(key)) selection.delete(key);
        else selection.set(key, file);
      }
      if (virtualItems.current) {
        for (const file of virtualHits(pane, box, virtualItems.current)) add(file);
      } else {
        for (const el of pane.querySelectorAll<HTMLElement>(fileSelector)) {
          const file = fileElements.get(el);
          if (!file) continue;
          const container = el.closest<HTMLElement>(viewportSelector) ?? pane;
          const area = el.getBoundingClientRect();
          let clip = box;
          if (container !== vertical) {
            const visible = viewport(container);
            clip = container === strip
              ? {
                  ...box,
                  top: Math.max(box.top, visible.top),
                  bottom: Math.min(box.bottom, visible.bottom),
                }
              : intersect(box, visible);
          }
          if (hasArea(intersect(area, clip))) add(file);
        }
      }
      const keys = [...selection.keys()];
      if (keys.length !== last.length || keys.some((key, i) => last[i] !== key)) {
        last = keys;
        choose([...selection.values()]);
      }
    }

    function schedule() {
      if (!frame) frame = requestAnimationFrame(tick);
    }
    function tick() {
      frame = 0;
      const bounds = visible();
      const yBounds = column ? intersect(bounds, viewport(column)) : bounds;
      const xBounds = strip ? intersect(bounds, viewport(strip)) : bounds;
      const left = horizontal.scrollLeft;
      const top = vertical.scrollTop;
      if (hasArea(xBounds))
        horizontal.scrollLeft += edgeSpeed(point.x, xBounds.left, xBounds.right);
      if (hasArea(yBounds))
        vertical.scrollTop += edgeSpeed(point.y, yBounds.top, yBounds.bottom);
      paint();
      if (left !== horizontal.scrollLeft || top !== vertical.scrollTop) schedule();
    }

    const stop = trackPointerGesture(
      e.nativeEvent, pane, 4,
      (event, first) => {
        point = { x: event.clientX, y: event.clientY };
        if (first) {
          const options = { signal: listeners.signal };
          pane.addEventListener("scroll", schedule, { ...options, capture: true });
          window.addEventListener("resize", schedule, options);
          contents.observe(pane, { childList: true, subtree: true });
          recheck.current = schedule;
        }
        schedule();
      },
      (up, started) => {
        listeners.abort();
        contents.disconnect();
        recheck.current = null;
        cancelAnimationFrame(frame);
        if (started && up) {
          point = { x: up.clientX, y: up.clientY };
          paint();
        } else if (started && restoreOnCancel) {
          choose(selected);
        }
        setOverlay(null);
        cancel.current = null;
      },
    );
    cancel.current = (restore) => {
      restoreOnCancel = restore;
      stop();
    };
  }

  return {
    pointerDown,
    marquee: overlay && createPortal(
      <div aria-hidden="true" className="marquee" style={{
        left: overlay.box.left, top: overlay.box.top,
        width: Math.max(0, overlay.box.right - overlay.box.left),
        height: Math.max(0, overlay.box.bottom - overlay.box.top),
      }} />,
      overlay.root,
    ),
  };
}
