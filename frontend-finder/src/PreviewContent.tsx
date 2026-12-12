import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from "react";
import { formatSize, isArchive, type Entry } from "./api";
import { kind } from "./finder-data";
import { FileIcon } from "./NativeIcon";

const textLimit = 128 * 1024;
export function previewType(item: Entry) {
  const mime = item.type.split(";")[0].toLowerCase(),
    ext = item.name.split(".").pop()?.toLowerCase();
  if (mime === "directory") return "folder";
  // Inline previews must not fetch an archive even if its MIME type is misleading.
  if (isArchive(item)) return "unknown";
  if (mime === "application/pdf" || ext === "pdf") return "pdf";
  if (mime.startsWith("video/")) return "video";
  if (mime.startsWith("audio/")) return "audio";
  if (/^image\/(png|jpe?g|gif|webp|avif|bmp|svg\+xml)$/.test(mime))
    return "image";
  if (mime.startsWith("image/")) return "other-image";
  if (
    mime.startsWith("text/") ||
    /\.(md|json|jsonl|txt|ya?ml|xml|toml|ini|py|js|tsx?|log|csv|sh|css|sql)$/i.test(
      item.name,
    )
  )
    return "text";
  return "unknown";
}
async function readTextPreview(
  url: string,
  signal: AbortSignal,
  knownSize: number,
) {
  const response = await fetch(url, {
    headers: knownSize > 0 ? { Range: "bytes=0-" + textLimit } : {},
    signal,
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  if (!response.ok || !response.body) throw Error("未能讀取文件。");
  const range = response.headers
    .get("Content-Range")
    ?.match(/^bytes (\d+)-(\d+)\/(\d+)$/i);
  if (range && Number(range[1]) !== 0) throw Error("未能讀取文件開首。");
  let truncated = !!range && Number(range[3]) > textLimit,
    used = 0;
  const bytes = new Uint8Array(textLimit),
    reader = response.body.getReader();
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      const take = Math.min(textLimit - used, value.length);
      bytes.set(value.subarray(0, take), used);
      used += take;
      if (take < value.length || (used === textLimit && truncated)) {
        truncated = true;
        await reader.cancel();
        break;
      }
    }
  } finally {
    reader.releaseLock();
  }
  const encoding =
    bytes[0] === 0xff && bytes[1] === 0xfe
      ? "utf-16le"
      : bytes[0] === 0xfe && bytes[1] === 0xff
        ? "utf-16be"
        : "utf-8";
  return {
    text: new TextDecoder(encoding).decode(bytes.subarray(0, used), {
      stream: truncated,
    }),
    truncated,
  };
}
type Result = {
  text?: string;
  truncated?: boolean;
  url?: string;
  Pdf?: (typeof import("./PdfPreview"))["default"];
  error?: string;
};
function detachPreviewImage(image: HTMLImageElement | null) {
  return () => image?.removeAttribute("src");
}
export function PreviewContent({
  item,
  resolveURL,
  fallbackImage,
  large = false,
  defer = false,
}: {
  item: Entry;
  resolveURL: (signal: AbortSignal) => Promise<string>;
  fallbackImage?: string;
  large?: boolean;
  defer?: boolean;
}) {
  const type = previewType(item);
  const [canLoad, setCanLoad] = useState(!defer);
  // Defer new previews from a retained listing without restarting an open preview.
  if (!canLoad && !defer) setCanLoad(true);
  const [result, setResult] = useState<Result>({}),
    [attempt, setAttempt] = useState(0),
    [converted, setConverted] = useState(false);
  const obtain = useEffectEvent(resolveURL);
  const pending = useRef<AbortController | null>(null);
  useLayoutEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    if (
      !canLoad ||
      type === "folder" ||
      type === "unknown" ||
      (type === "other-image" && fallbackImage)
    )
      return;
    const controller = new AbortController();
    pending.current = controller;
    async function load() {
      const url = await obtain(controller.signal);
      if (controller.signal.aborted) return;
      let value: Result = { url };
      if (type === "text")
        value = await readTextPreview(url, controller.signal, item.size);
      if (type === "pdf") value.Pdf = (await import("./PdfPreview")).default;
      if (!controller.signal.aborted) setResult(value);
    }
    load().catch(() => {
      if (!controller.signal.aborted) setResult({ error: "未能載入預覽。" });
    });
    return () => {
      controller.abort();
      pending.current = null;
    };
  }, [canLoad, type, item.size, attempt, fallbackImage]);
  const fail = (message: string) => setResult({ error: message });
  function retry() {
    setResult({});
    setConverted(false);
    setAttempt((n) => n + 1);
  }
  if (type === "folder")
    return (
      <div className="preview-icon" data-preview-content>
        <FileIcon item={item} size={large ? 218 : 120} />
      </div>
    );
  if (type === "unknown" || result.error)
    return (
      <div className="preview-fallback" data-preview-content>
        <FileIcon item={item} size={large ? 82 : 48} />
        <strong>{item.name}</strong>
        <span>
          {kind(item)} · {formatSize(item.size)}
        </span>
        {result.error ? (
          <>
            <p role="status">{result.error}</p>
            <button onClick={retry}>再試一次</button>
          </>
        ) : (
          <p>此格式暫未有預覽。</p>
        )}
      </div>
    );
  const url = !canLoad
    ? undefined
    : (converted || type === "other-image") && fallbackImage
      ? fallbackImage
      : result.url;
  if (result.text !== undefined)
    return (
      <div className="text-preview-frame" data-preview-content>
        {result.truncated && (
          <small className="preview-limit">顯示開首 128 KiB</small>
        )}
        {result.text ? (
          <pre className="preview-document">{result.text}</pre>
        ) : (
          <p className="empty-preview">空白文件</p>
        )}
      </div>
    );
  if (!url)
    return (
      <div
        className="preview-loading"
        data-preview-content
        role="status"
        aria-label="正在載入預覽"
      >
        <FileIcon item={item} size={large ? 100 : 56} />
      </div>
    );
  if (result.Pdf) {
    const Pdf = result.Pdf;
    return (
      <Pdf
        url={url}
        name={item.name}
        onError={() => fail("未能顯示此 PDF。")}
      />
    );
  }
  if (type === "image" || type === "other-image")
    return (
      <img
        ref={detachPreviewImage}
        data-preview-content
        alt={item.name}
        className="content-preview"
        src={url}
        draggable={false}
        onError={() => {
          if (type === "image" && fallbackImage && !converted)
            setConverted(true);
          else fail("未能顯示此影像。");
        }}
      />
    );
  return (
    <MediaPreview
      type={type === "video" ? "video" : "audio"}
      url={url}
      onError={() => fail("此瀏覽器未能播放這個檔案。")}
    />
  );
}
function MediaPreview({
  type,
  url,
  onError,
}: {
  type: "video" | "audio";
  url: string;
  onError: () => void;
}) {
  const ref = useRef<HTMLMediaElement | null>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    return () => {
      if (el) {
        el.pause();
        el.removeAttribute("src");
        el.load();
      }
    };
  }, [url]);
  const attrs = {
    className: "content-preview",
    controls: true,
    preload: "metadata",
    src: url,
    onError,
    "data-preview-content": true,
  };
  return type === "video" ? (
    <video
      {...attrs}
      playsInline
      ref={(el) => {
        ref.current = el;
      }}
    />
  ) : (
    <audio
      {...attrs}
      ref={(el) => {
        ref.current = el;
      }}
    />
  );
}
