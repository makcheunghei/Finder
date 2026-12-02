import { useEffect, useRef, useState } from "react";
import { endpoint, request } from "./api";
import { FileIcon } from "./NativeIcon";
import type { FileRef } from "./finder-data";

let active = 0;
const pending = new Set<() => void>();
function limited(task: () => Promise<void>, signal: AbortSignal) {
  const start = () => {
    if (signal.aborted) return;
    active++;
    task().finally(() => {
      active--;
      const next = pending.values().next().value;
      if (next) {
        pending.delete(next);
        next();
      }
    });
  };
  if (active < 3) start();
  else {
    pending.add(start);
    signal.addEventListener("abort", () => pending.delete(start), {
      once: true,
    });
  }
}
export function FinderThumbnail({
  file,
  size,
}: {
  file: FileRef;
  size: number;
}) {
  return (
    <Thumbnail
      key={JSON.stringify([
        file.source,
        file.path,
        file.modified,
        file.type,
        size,
      ])}
      file={file}
      size={size}
    />
  );
}

function Thumbnail({ file, size }: { file: FileRef; size: number }) {
  const ref = useRef<HTMLSpanElement>(null);
  const [text, setText] = useState(""),
    [failed, setFailed] = useState(false);
  const isText =
    file.type !== "directory" &&
    file.size <= 65536 &&
    (file.type.startsWith("text/") || /\.(txt|md|log|csv)$/i.test(file.name));
  // Fast directory listings skip extended attributes, including hasPreview.
  const image = file.type.startsWith("image/");
  useEffect(() => {
    if (!isText || size < 32 || !ref.current) return;
    const ab = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    const obs = new IntersectionObserver((entries) => {
      if (!entries.some((v) => v.isIntersecting)) return;
      obs.disconnect();
      timer = setTimeout(
        () =>
          limited(async () => {
            try {
              const record = await request<{ content?: string }>("resources", {
                query: {
                  source: file.source,
                  path: file.path,
                  content: "true",
                },
                signal: ab.signal,
              });
              if (!ab.signal.aborted)
                setText((record.content || "").slice(0, 520));
            } catch {
              if (!ab.signal.aborted) setFailed(true);
            }
          }, ab.signal),
        260,
      );
    });
    obs.observe(ref.current);
    return () => {
      obs.disconnect();
      clearTimeout(timer);
      ab.abort();
    };
  }, [file.source, file.path, file.modified, isText, size]);
  if (failed || size < 32 || (!isText && !image))
    return <FileIcon item={file} size={size} />;
  if (image)
    return (
      <img
        className="file-thumb-image"
        width={size}
        height={size}
        alt=""
        loading="lazy"
        draggable={false}
        src={endpoint("resources/preview", {
          source: file.source,
          path: file.path,
          size: "small",
          ...(file.modified ? { modified: file.modified } : {}),
        })}
        onError={() => setFailed(true)}
      />
    );
  return (
    <span
      ref={ref}
      className="text-thumbnail"
      style={{ width: size, height: size }}
      aria-hidden="true"
    >
      {text.trim() ? (
        <span
          style={{
            width: size * 0.66,
            height: size * 0.87,
            borderRadius: size * 0.065,
            fontSize: Math.max(1, size * 0.023),
            padding: size * 0.045,
          }}
        >
          {text}
        </span>
      ) : (
        <FileIcon item={file} size={size} />
      )}
    </span>
  );
}
