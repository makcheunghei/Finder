import { useEffect, useEffectEvent, useRef, useState } from "react";
import {
  getDocument,
  PDFWorker,
  version,
  type PDFDocumentProxy,
} from "pdfjs-dist";
import WorkerModule from "pdfjs-dist/build/pdf.worker.min.mjs?worker&inline";
import { asset } from "./api";
import { SymbolIcon } from "./NativeIcon";

export default function PdfPreview({
  url,
  name,
  onError,
}: {
  url: string;
  name: string;
  onError: () => void;
}) {
  const [doc, setDoc] = useState<PDFDocumentProxy | null>(null),
    [page, setPage] = useState(1),
    [zoom, setZoom] = useState(false),
    [width, setWidth] = useState(0);
  const [ready, setReady] = useState(false),
    [accessible, setAccessible] = useState(""),
    [password, setPassword] = useState(""),
    [prompt, setPrompt] = useState("");
  const unlock = useRef<((value: string) => void) | null>(null);
  const scroll = useRef<HTMLDivElement>(null),
    canvas = useRef<HTMLCanvasElement>(null);
  const reportError = useEffectEvent(onError);
  useEffect(() => {
    let active = true;
    let port: Worker | undefined;
    let worker: PDFWorker | undefined;
    let task: ReturnType<typeof getDocument> | undefined;
    try {
      port = new WorkerModule();
      worker = PDFWorker.create({ port });
      const root = asset("pdfjs/" + version + "/");
      task = getDocument({
        url,
        withCredentials: true,
        worker,
        cMapUrl: root + "cmaps/",
        cMapPacked: true,
        standardFontDataUrl: root + "standard_fonts/",
        wasmUrl: root + "wasm/",
        iccUrl: root + "iccs/",
        disableAutoFetch: true,
        disableStream: true,
        rangeChunkSize: 65536,
      });
      task.onPassword = (update: (s: string) => void, reason: number) => {
        if (active) {
          unlock.current = update;
          setPrompt(
            reason === 2 ? "密碼不正確，再試一次。" : "這份 PDF 需要密碼。",
          );
        }
      };
      task.promise
        .then((pdf) => {
          if (active) setDoc(pdf);
        })
        .catch(() => {
          if (active) reportError();
        });
    } catch {
      reportError();
    }
    return () => {
      active = false;
      unlock.current = null;
      const release = () => {
        worker?.destroy();
        port?.terminate();
      };
      if (task)
        void task
          .destroy()
          .catch(() => {})
          .finally(release);
      else release();
    };
  }, [url]);
  useEffect(() => {
    const el = scroll.current;
    if (!el) return;
    let frame = 0;
    const observer = new ResizeObserver(() => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(() => setWidth(el.clientWidth));
    });
    setWidth(el.clientWidth);
    observer.observe(el);
    return () => {
      cancelAnimationFrame(frame);
      observer.disconnect();
    };
  }, []);
  useEffect(() => {
    if (!doc || !width || !canvas.current) return;
    let active = true;
    let render:
      | ReturnType<Awaited<ReturnType<PDFDocumentProxy["getPage"]>>["render"]>
      | undefined;
    setReady(false);
    setAccessible("");
    const element = canvas.current;
    scroll.current?.scrollTo(0, 0);
    (async () => {
      const p = await doc.getPage(page);
      if (!active) return;
      const original = p.getViewport({ scale: 1 });
      const cssWidth = Math.max(1, (width - 16) * (zoom ? 1.65 : 1));
      const fit = p.getViewport({ scale: cssWidth / original.width });
      const density = Math.min(
        devicePixelRatio || 1,
        2,
        Math.sqrt(6_000_000 / (fit.width * fit.height)),
      );
      const viewport = p.getViewport({
        scale: (cssWidth / original.width) * density,
      });
      element.width = Math.max(1, Math.floor(viewport.width));
      element.height = Math.max(1, Math.floor(viewport.height));
      element.style.width = fit.width + "px";
      element.style.height = fit.height + "px";
      render = p.render({ canvas: element, viewport });
      await render.promise;
      if (!active) return;
      setReady(true);
      const text = await p.getTextContent();
      if (active)
        setAccessible(
          text.items.map((item) => ("str" in item ? item.str : "")).join(" "),
        );
    })().catch(() => {
      if (active) reportError();
    });
    return () => {
      active = false;
      render?.cancel();
    };
  }, [doc, page, width, zoom]);
  return (
    <section className="pdf-preview" data-preview-content aria-label={name}>
      {prompt && (
        <form
          className="pdf-password"
          onSubmit={(e) => {
            e.preventDefault();
            const submit = unlock.current;
            if (submit) {
              setPrompt("");
              submit(password);
              setPassword("");
            }
          }}
        >
          <label>
            {prompt}
            <input
              required
              type="password"
              aria-label="PDF 密碼"
              autoComplete="off"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
          </label>
          <button>開啟 PDF</button>
        </form>
      )}
      <div ref={scroll} className="pdf-pages" aria-busy={!ready}>
        <canvas
          key={[page, width, zoom].join("-")}
          ref={canvas}
          style={{ visibility: ready ? "visible" : "hidden" }}
          aria-label={"PDF 第 " + page + " 頁"}
        />
        {accessible && <span className="sr-only">{accessible}</span>}
        {!ready && !prompt && <span role="status">正在載入 PDF⋯</span>}
      </div>
      {doc && (
        <div className="pdf-tools">
          <button
            aria-label="PDF 上一頁"
            disabled={page === 1}
            onClick={() => setPage((n) => Math.max(1, n - 1))}
          >
            <SymbolIcon name="back" size={16} />
          </button>
          <span aria-live="polite">
            第 {page} / {doc.numPages} 頁
          </span>
          <button
            aria-label="PDF 下一頁"
            disabled={page === doc.numPages}
            onClick={() => setPage((n) => Math.min(doc.numPages, n + 1))}
          >
            <SymbolIcon name="next" size={16} />
          </button>
          <button aria-pressed={zoom} onClick={() => setZoom(!zoom)}>
            {zoom ? "符合寬度" : "放大"}
          </button>
        </div>
      )}
    </section>
  );
}
