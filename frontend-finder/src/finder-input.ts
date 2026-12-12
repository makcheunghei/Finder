import {
  useEffect,
  useRef,
  useState,
  type MouseEvent as ReactMouseEvent,
  type RefObject,
} from "react";

type Device = "phone" | "tablet" | "desktop";
function deviceType(): Device {
  const ua = navigator.userAgent;
  // iPadOS can request the desktop site and identify as Macintosh.
  if (
    /iPad/i.test(ua) ||
    (/Macintosh|MacIntel/i.test(ua + " " + navigator.platform) &&
      navigator.maxTouchPoints > 1)
  )
    return "tablet";
  if (/iPhone|iPod/i.test(ua)) return "phone";
  if (/Android/i.test(ua)) return /Mobile/i.test(ua) ? "phone" : "tablet";
  if (matchMedia("(pointer: coarse)").matches)
    return Math.min(screen.width, screen.height) < 600 ? "phone" : "tablet";
  return "desktop";
}

export function useFinderInput() {
  const [device, setDevice] = useState(deviceType);
  const [touch, setTouch] = useState(
    () =>
      matchMedia("(pointer: coarse)").matches ||
      (device !== "desktop" && !matchMedia("(hover: hover)").matches),
  );
  const last = useRef(touch);
  useEffect(() => {
    const coarse = matchMedia("(pointer: coarse)");
    function updateDevice() {
      setDevice(deviceType());
    }
    function input(e: PointerEvent) {
      const direct = e.pointerType === "touch" || e.pointerType === "pen";
      if (last.current !== direct) {
        last.current = direct;
        setTouch(direct);
      }
    }
    coarse.addEventListener("change", updateDevice);
    window.addEventListener("resize", updateDevice);
    window.addEventListener("pointerdown", input, true);
    return () => {
      coarse.removeEventListener("change", updateDevice);
      window.removeEventListener("resize", updateDevice);
      window.removeEventListener("pointerdown", input, true);
    };
  }, []);
  function isTouchClick(event: ReactMouseEvent) {
    // WebKit can label a finger-generated click as "mouse" after a real touch pointerdown.
    return event.detail !== 0 && last.current;
  }
  return { device, touch, isTouchClick };
}

// Wait for a second tap before presenting Quick Look over the original hit target.
export function useFileTaps(scope: string) {
  const pending = useRef<{
    key: string;
    target: Element;
    x: number;
    y: number;
    timer: number;
  } | null>(null);

  function cancel() {
    if (pending.current) window.clearTimeout(pending.current.timer);
    pending.current = null;
  }

  useEffect(() => {
    const controller = new AbortController();
    const options = { capture: true, signal: controller.signal };
    const down = (event: PointerEvent) => {
      const first = pending.current;
      if (!first) return;
      if (
        event.pointerType !== "touch" ||
        !event.isPrimary ||
        !first.target.contains(event.target as Node) ||
        Math.hypot(event.clientX - first.x, event.clientY - first.y) > 28
      ) {
        cancel();
        return;
      }
      // The second finger-down beats the single-tap deadline even if lift comes later.
      window.clearTimeout(first.timer);
      first.timer = window.setTimeout(cancel, 800);
    };
    document.addEventListener("pointerdown", down, options);
    for (const name of [
      "pointercancel",
      "contextmenu",
      "keydown",
      "visibilitychange",
    ])
      document.addEventListener(name, cancel, options);
    window.addEventListener("blur", cancel, { signal: controller.signal });
    return () => {
      controller.abort();
      cancel();
    };
  }, [scope]);

  return (
    event: ReactMouseEvent,
    key: string,
    single: () => void,
    double: () => void,
  ) => {
    const first = pending.current;
    const target = event.currentTarget;
    cancel();
    if (
      first?.key === key &&
      first.target === target &&
      Math.hypot(event.clientX - first.x, event.clientY - first.y) <= 28
    ) {
      double();
      return;
    }
    const { clientX: x, clientY: y } = event;
    pending.current = {
      key,
      target,
      x,
      y,
      timer: window.setTimeout(() => {
        pending.current = null;
        // A scroll or layout change may have moved the original item away.
        if (target.contains(document.elementFromPoint(x, y))) single();
      }, 340),
    };
  };
}

export const nativeGestureTarget =
  "button,a,input,select,textarea,summary,[contenteditable=true],audio,video,iframe,.file-inspector,.column-preview,.col-resize,.column-grip,thead,.copy-window,[data-preview-content]";

// Dispatch the same contextmenu that the mouse uses, on the original file or background.
// The timer never prevents native scrolling or pinch zoom.
export function useFolderLongPress(
  pane: RefObject<HTMLDivElement | null>,
  scope: string,
  enabled: boolean,
) {
  useEffect(() => {
    const root = pane.current;
    if (!root || !enabled) return;
    let hold:
      | {
          id: number;
          x: number;
          y: number;
          target: Element;
          key: string | undefined;
          opened: boolean;
          cancelled: boolean;
        }
      | undefined;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let suppressUntil = 0,
      dispatching = false;
    const contacts = new Set<number>();
    function cancel() {
      clearTimeout(timer);
      if (hold) hold.cancelled = true;
    }
    function show() {
      if (
        !hold ||
        hold.opened ||
        hold.cancelled ||
        contacts.size !== 1 ||
        !root?.contains(hold.target)
      )
        return;
      const key =
        hold.target.closest<HTMLElement>("[data-finder-key]")?.dataset
          .finderKey;
      if (key !== hold.key) return;
      hold.opened = true;
      dispatching = true;
      try {
        hold.target.dispatchEvent(
          new MouseEvent("contextmenu", {
            bubbles: true,
            cancelable: true,
            clientX: hold.x,
            clientY: hold.y,
            button: 2,
          }),
        );
      } finally {
        dispatching = false;
      }
    }
    function down(e: PointerEvent) {
      suppressUntil = 0;
      if (e.pointerType !== "touch") {
        reset();
        return;
      }
      contacts.add(e.pointerId);
      if (contacts.size > 1 || !e.isPrimary) {
        cancel();
        return;
      }
      const target = e.target;
      if (
        e.button !== 0 ||
        !(target instanceof Element) ||
        !root?.contains(target) ||
        target.closest(nativeGestureTarget) ||
        document.querySelector(".finder-menu")
      )
        return;
      hold = {
        id: e.pointerId,
        x: e.clientX,
        y: e.clientY,
        target,
        key: target.closest<HTMLElement>("[data-finder-key]")?.dataset
          .finderKey,
        opened: false,
        cancelled: false,
      };
      timer = setTimeout(show, 500);
    }
    function move(e: PointerEvent) {
      if (
        hold?.id === e.pointerId &&
        Math.hypot(e.clientX - hold.x, e.clientY - hold.y) > 10
      )
        cancel();
    }
    function end(e: PointerEvent) {
      contacts.delete(e.pointerId);
      if (hold?.id !== e.pointerId) return;
      if (hold.opened) suppressUntil = performance.now() + 750;
      clearTimeout(timer);
      hold = undefined;
    }
    function lostCapture(e: PointerEvent) {
      if (hold?.id === e.pointerId && !hold.opened) cancel();
    }
    function reset() {
      cancel();
      hold = undefined;
      contacts.clear();
      suppressUntil = 0;
    }
    function scroll(e: Event) {
      if (
        hold &&
        !hold.opened &&
        e.target instanceof Node &&
        root?.contains(e.target) &&
        e.target.contains(hold.target)
      )
        cancel();
    }
    function nativeMenu(e: MouseEvent) {
      if (dispatching) return;
      if (hold || performance.now() < suppressUntil) {
        if (hold) show();
        e.preventDefault();
        e.stopImmediatePropagation();
      }
    }
    function click(e: MouseEvent) {
      if (e.detail > 0 && (hold?.opened || performance.now() < suppressUntil)) {
        e.preventDefault();
        e.stopImmediatePropagation();
        suppressUntil = 0;
      }
    }
    const listeners = new AbortController(),
      options = { capture: true, signal: listeners.signal };
    document.addEventListener("pointerdown", down, options);
    document.addEventListener("pointermove", move, options);
    document.addEventListener("pointerup", end, options);
    document.addEventListener("pointercancel", end, options);
    document.addEventListener("lostpointercapture", lostCapture, options);
    document.addEventListener("scroll", scroll, options);
    document.addEventListener("dragstart", cancel, options);
    document.addEventListener("contextmenu", nativeMenu, options);
    document.addEventListener("click", click, options);
    document.addEventListener("visibilitychange", reset, options);
    window.addEventListener("blur", reset, { signal: listeners.signal });
    return () => {
      reset();
      listeners.abort();
    };
  }, [pane, scope, enabled]);
}
