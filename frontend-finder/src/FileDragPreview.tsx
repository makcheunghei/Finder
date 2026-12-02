import { useLayoutEffect, useRef, type RefObject } from "react";
import { File, Folder } from "lucide-react";
import { FileIcon } from "./NativeIcon";
import type { FileRef } from "./finder-data";
import "./file-drag.css";

export type DragArtwork = {
  file: FileRef;
  count: number;
  source: HTMLImageElement | null;
};

export function FileDragPreview({
  artwork,
  node,
}: {
  artwork: DragArtwork;
  node: RefObject<HTMLDivElement | null>;
}) {
  const canvas = useRef<HTMLCanvasElement>(null);
  const loader = useRef<HTMLSpanElement>(null);
  function copyImage() {
    const el = node.current;
    if (!el || el.dataset.started || el.dataset.art === "bitmap") return;
    const img = artwork.source ?? loader.current?.querySelector("img");
    const bitmap = canvas.current;
    if (!img?.complete || !img.naturalWidth || !img.naturalHeight || !bitmap)
      return;
    const ctx = bitmap.getContext("2d");
    if (!ctx) return;
    const scale = Math.min(
      bitmap.width / img.naturalWidth,
      bitmap.height / img.naturalHeight,
    );
    const w = img.naturalWidth * scale,
      h = img.naturalHeight * scale;
    ctx.drawImage(img, (bitmap.width - w) / 2, (bitmap.height - h) / 2, w, h);
    el.dataset.art = "bitmap";
  }
  useLayoutEffect(() => {
    const el = node.current!;
    delete el.dataset.started;
    el.dataset.art = "glyph";
    canvas.current?.getContext("2d")?.clearRect(0, 0, 64, 64);
    copyImage();
  }, [artwork]);
  return (
    <div className="file-drag-preview" ref={node} aria-hidden="true">
      <canvas ref={canvas} width={64} height={64} />
      {artwork.file.type === "directory" ? (
        <Folder size={28} />
      ) : (
        <File size={28} />
      )}
      {!artwork.source && (
        <span hidden ref={loader} onLoadCapture={copyImage}>
          <FileIcon item={artwork.file} size={32} />
        </span>
      )}
      <span className="file-drag-name" dir="auto">
        {artwork.file.name}
      </span>
      {artwork.count > 1 && (
        <span className="file-drag-count">{artwork.count}</span>
      )}
    </div>
  );
}

// A DOM drag image needs a painted box inside the viewport when the browser takes its snapshot.
export function positionDragPreview(el: HTMLElement, x: number, y: number) {
  const left = Math.max(0, Math.min(innerWidth - el.offsetWidth, x - 12));
  const top = Math.max(0, Math.min(innerHeight - el.offsetHeight, y - 16));
  el.style.left = left + "px";
  el.style.top = top + "px";
  el.dataset.started = "true";
  el.style.visibility = "visible";
  return [x - left, y - top] as const;
}
