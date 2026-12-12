import { useEffect, useState } from "react";
import {
  APIError,
  base,
  basename,
  join,
  request,
  type Entry,
  type Listing,
  type User,
} from "./api";

export type View = "grid" | "list" | "columns" | "gallery";
export type Place = {
  source: string;
  path: string;
  kind: "folder" | "trash" | "recent" | "tag" | "home";
  tag?: string;
};
export type FileRef = Entry & {
  source: string;
  path: string;
  trashId?: string;
  deletedAt?: string;
};
export type Mark = FileRef & {
  tags: string[];
  alias?: string;
  favorite: boolean;
  opened: number;
};
export type Sort = "name" | "modified" | "size" | "kind";
export const colorTags = [
  "紅色",
  "橙色",
  "黃色",
  "綠色",
  "藍色",
  "紫色",
  "灰色",
];
export const tagColors: Record<string, string> = {
  紅色: "#ff625d",
  橙色: "#ffae39",
  黃色: "#f7d54a",
  綠色: "#62ce67",
  藍色: "#4aabf5",
  紫色: "#bb87e6",
  灰色: "#a3a3a5",
};
const collator = new Intl.Collator("zh-HK", {
  numeric: true,
  sensitivity: "base",
});
const dateFormat = new Intl.DateTimeFormat("zh-HK", {
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "numeric",
  minute: "2-digit",
});
const timeFormat = new Intl.DateTimeFormat("zh-HK", {
  hour: "numeric",
  minute: "2-digit",
});
export function dateText(value?: string) {
  if (!value) return "—";
  const d = new Date(value);
  if (Number.isNaN(+d)) return "—";
  return d.toDateString() === new Date().toDateString()
    ? "今日 " + timeFormat.format(d)
    : dateFormat.format(d);
}
export function kind(item: Entry) {
  if (item.type === "directory") return "資料夾";
  const ext = item.name.split(".").pop()?.toLowerCase() || "";
  const kinds: Record<string, string> = {
    txt: "純文字文件",
    md: "Markdown 文件",
    pdf: "PDF 文件",
    jpg: "JPEG 影像",
    jpeg: "JPEG 影像",
    png: "PNG 影像",
    heic: "HEIF 影像",
    zip: "ZIP 封存檔",
    dmg: "磁碟映像檔",
    json: "JSON 文件",
    py: "Python 程式碼",
    docx: "Word 文件",
    xlsx: "Excel 活頁簿",
    mp4: "MPEG-4 影片",
    mp3: "MP3 音訊",
  };
  return (
    kinds[ext] ||
    (item.type.startsWith("text/")
      ? "文字文件"
      : item.type.startsWith("image/")
        ? "影像"
        : item.type.startsWith("video/")
          ? "影片"
          : item.type.startsWith("audio/")
            ? "音訊"
            : "文件")
  );
}
export function order(items: FileRef[], sort: Sort, descending: boolean) {
  return [...items].sort((a, b) => {
    let result = 0;
    if (sort === "size") result = a.size - b.size;
    else if (sort === "modified")
      result =
        Date.parse(a.modified || "1970-01-01") -
        Date.parse(b.modified || "1970-01-01");
    else if (sort === "kind") result = collator.compare(kind(a), kind(b));
    else if ((a.type === "directory") !== (b.type === "directory"))
      result = a.type === "directory" ? -1 : 1;
    return (result || collator.compare(a.name, b.name)) * (descending ? -1 : 1);
  });
}
export const folder = (source: string, path = "/"): Place => ({
  source,
  path,
  kind: "folder",
});
export const itemKey = (r: FileRef) =>
  r.trashId || JSON.stringify([r.source, r.path]);
export const placeKey = (r: Place) =>
  JSON.stringify([r.kind, r.source, r.path, r.tag]);
export const titleFor = (p: Place, user: string) =>
  p.kind === "trash"
    ? "垃圾桶"
    : p.kind === "home"
      ? user
      : p.kind === "recent"
        ? "最近項目"
        : p.kind === "tag"
          ? p.tag || "標籤"
          : p.path === "/"
            ? p.source
            : basename(p.path);
export function placeFromURL(user: User): Place {
  const u = new URL(location.href),
    src =
      user.scopes?.find((s) => s.name === u.searchParams.get("source"))?.name ||
      user.scopes?.[0]?.name ||
      "";
  const route = u.pathname.slice(base.pathname.length).replace(/\/$/, "");
  return {
    ...folder(src, u.searchParams.get("path") || "/"),
    kind:
      route === "trash"
        ? "trash"
        : route === "recent"
          ? "recent"
          : route === "tag"
            ? "tag"
            : route === "locations"
              ? "home"
              : "folder",
    tag: u.searchParams.get("tag") || undefined,
  };
}
export function placeURL(p: Place) {
  const u = new URL(
    p.kind === "folder" ? "files/" : p.kind === "home" ? "locations" : p.kind,
    base,
  );
  if (p.kind === "folder") {
    u.searchParams.set("source", p.source);
    u.searchParams.set("path", p.path);
  } else if (p.tag) u.searchParams.set("tag", p.tag);
  return u;
}
export const dirKey = (source: string, p: string) =>
  JSON.stringify([source, p]);
type Cached = { rows: FileRef[]; time: number };
declare global {
  interface Window {
    finderFirstDirectory?: {
      source: string;
      path: string;
      response: Promise<Response>;
    };
  }
}
export class Directories {
  private cache = new Map<string, Cached>();
  private pending = new Map<string, Promise<FileRef[]>>();
  private generation = 0;
  peek(source: string, p: string) {
    return this.cache.get(dirKey(source, p))?.rows;
  }
  clear() {
    this.generation++;
    this.cache.clear();
    this.pending.clear();
  }
  read(source: string, p: string): Promise<FileRef[]> {
    const key = dirKey(source, p),
      cached = this.cache.get(key);
    if (cached && performance.now() - cached.time < 4000)
      return Promise.resolve(cached.rows);
    const active = this.pending.get(key);
    if (active) return active;
    const generation = this.generation,
      early = window.finderFirstDirectory;
    let listing: Promise<Listing>;
    if (early?.source === source && early.path === p) {
      delete window.finderFirstDirectory;
      listing = early.response.then(async (response) => {
        if (!response.ok)
          throw new APIError(response.status, "無法讀取資料夾。");
        return response.json();
      });
    } else
      listing = request<Listing>("resources", {
        query: {
          source,
          path: p,
          skipExtendedAttrs: "true",
          viewTokens: "false",
        },
      });
    const operation = listing
      .then((data) => {
        if (data.type !== "directory") throw new Error("請選擇資料夾。");
        const rows = [...(data.folders || []), ...(data.files || [])].map(
          (item) => ({ ...item, source, path: join(p, item.name) }),
        );
        if (generation === this.generation) {
          this.cache.delete(key);
          this.cache.set(key, { rows, time: performance.now() });
          if (this.cache.size > 24)
            this.cache.delete(this.cache.keys().next().value!);
        }
        return rows;
      })
      .catch((error) => {
        if (generation === this.generation) this.cache.delete(key);
        throw error;
      })
      .finally(() => {
        if (this.pending.get(key) === operation) this.pending.delete(key);
      });
    this.pending.set(key, operation);
    return operation;
  }
}
const noRows: FileRef[] = [];
type DirectoryView = {
  visit: { store: Directories; key: string };
  revision: number;
  rows: FileRef[];
  error: string;
  denied: boolean;
};
export function useDirectory(
  store: Directories,
  source: string,
  path: string,
  revision: number,
) {
  const key = dirKey(source, path);
  function enter(): DirectoryView {
    return {
      visit: { store, key },
      revision: -1,
      rows: source ? store.peek(source, path) ?? noRows : noRows,
      error: "",
      denied: false,
    };
  }
  const [state, setState] = useState(enter);
  let view = state;
  if (view.visit.store !== store || view.visit.key !== key) {
    view = enter();
    setState(view);
  }
  const { visit } = view;
  useEffect(() => {
    if (!source) return;
    let current = true;
    store
      .read(source, path)
      .then((rows) => {
        if (current)
          setState((previous) =>
            previous.visit === visit && previous.revision <= revision
              ? { visit, revision, rows, error: "", denied: false }
              : previous,
          );
      })
      .catch((e) => {
        const denied =
          e instanceof APIError && [401, 403, 404].includes(e.status);
        if (!current && !denied) return;
        // A denial can arrive while a newer refresh of this visit is pending.
        setState((previous) =>
          previous.visit === visit && previous.revision <= revision
            ? {
                visit, revision, rows: noRows, error: e.message,
                denied: denied || previous.denied,
              }
            : previous,
        );
      });
    return () => {
      current = false;
    };
  }, [store, source, path, visit, revision]);
  const settled = view.revision === revision;
  return {
    rows: view.rows,
    error: settled || view.denied ? view.error : "",
    denied: view.denied,
    refreshing: !!source && !settled,
    loading: !!source && !settled && view.rows === noRows,
  };
}
export function validName(name: string) {
  return (
    !!name.trim() && name !== "." && name !== ".." && !/[\\/\x00]/.test(name)
  );
}
export function uuid() {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  const b = crypto.getRandomValues(new Uint8Array(16));
  b[6] = (b[6] & 15) | 64;
  b[8] = (b[8] & 63) | 128;
  const h = Array.from(b, (v) => v.toString(16).padStart(2, "0")).join("");
  return [
    h.slice(0, 8),
    h.slice(8, 12),
    h.slice(12, 16),
    h.slice(16, 20),
    h.slice(20),
  ].join("-");
}
