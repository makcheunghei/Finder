import { useState } from "react";
import { endpoint, isArchive } from "./api";
import { FileIcon } from "./NativeIcon";
import type { FileRef } from "./finder-data";

function detachThumbnail(image: HTMLImageElement | null) {
  return () => image?.removeAttribute("src");
}
export function FinderThumbnail({
  file,
  size,
  suspended = false,
}: {
  file: FileRef;
  size: number;
  suspended?: boolean;
}) {
  // Match native Finder: only images use a preview in file views.
  if (size < 32 || !file.type.startsWith("image/") || isArchive(file))
    return <FileIcon item={file} size={size} />;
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
      suspended={suspended}
    />
  );
}

function Thumbnail({
  file,
  size,
  suspended,
}: { file: FileRef; size: number; suspended: boolean }) {
  const [imageLoaded, setImageLoaded] = useState(false);
  const [failed, setFailed] = useState(false);
  if (failed || (suspended && !imageLoaded))
    return <FileIcon item={file} size={size} />;
  return (
    <img
      ref={detachThumbnail}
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
      onLoad={() => setImageLoaded(true)}
      onError={() => setFailed(true)}
    />
  );
}
