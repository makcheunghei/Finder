type Bootstrap = {
  finderUser?: User | null;
  baseURL: string;
  name: string;
  shareHash?: string;
  passwordAvailable: boolean;
  enableThumbs?: boolean;
  passkeyAvailable?: boolean;
};
export const config = JSON.parse(
  document.querySelector("#app-config")?.textContent || "{}",
) as Bootstrap;
export const base = new URL(config.baseURL || "/", window.location.origin);
export const asset = (path: string) =>
  new URL("public/static/" + path, base).href;
export const join = (p: string, name: string) =>
  p === "/" ? "/" + name : p + "/" + name;
export const parent = (p: string) => p.slice(0, p.lastIndexOf("/")) || "/";
export const basename = (p: string) =>
  p.split("/").filter(Boolean).pop() || "/";
export interface Rights {
  view?: boolean;
  create?: boolean;
  download?: boolean;
  modify?: boolean;
  delete?: boolean;
}
export interface User {
  username: string;
  showHidden?: boolean;
  loginMethod?: string;
  scopes?: { name: string; scope?: string; permissions: Rights }[];
  permissions?: {
    share?: boolean;
    admin?: boolean;
    api?: boolean;
    realtime?: boolean;
  };
}
export interface Entry {
  name: string;
  type: string;
  size: number;
  modified?: string;
  created?: string;
  viewToken?: string;
  hasPreview?: boolean;
}
export interface Listing extends Entry {
  folders?: Entry[];
  files?: Entry[];
  viewToken?: string;
}
export interface TrashEntry {
  trashId: string;
  source: string;
  originalPath: string;
  deletedAt: string;
  size: number;
  isDir: boolean;
}
export class APIError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}
type Options = {
  method?: string;
  query?: Record<string, string>;
  json?: unknown;
  bytes?: BodyInit;
  headers?: Record<string, string>;
  public?: boolean;
  omitCredentials?: boolean;
  signal?: AbortSignal;
};
export function endpoint(
  route: string,
  query: Record<string, string> = {},
  shared = false,
) {
  const u = new URL((shared ? "public/api/" : "api/") + route, base);
  for (const [key, value] of Object.entries(query))
    u.searchParams.set(key, value);
  return u.href;
}
export async function request<T = unknown>(
  route: string,
  o: Options = {},
): Promise<T> {
  const res = await fetch(endpoint(route, o.query, o.public), {
    method: o.method || "GET",
    credentials: o.omitCredentials ? "omit" : "same-origin",
    redirect: "error",
    cache: "no-store",
    signal: o.signal,
    headers: {
      ...(o.json !== undefined ? { "Content-Type": "application/json" } : {}),
      ...o.headers,
    },
    body: o.json !== undefined ? JSON.stringify(o.json) : o.bytes,
  });
  const type = res.headers.get("content-type") || "";
  const raw = await res.text();
  let value: any = raw;
  if (raw && type.includes("json")) value = JSON.parse(raw);
  if (!res.ok || (Array.isArray(value?.failed) && value.failed.length)) {
    if (
      res.status === 401 &&
      !o.public &&
      !route.startsWith("auth/") &&
      !(route === "users" && o.query?.username === "self")
    ) {
      // A refused administrator password does not invalidate the active cookie.
      const confirming =
        route.startsWith("finder/admin/") &&
        o.headers?.["X-Password"] !== undefined;
      if (
        !confirming ||
        (
          await fetch(endpoint("users", { username: "self" }), {
            credentials: "same-origin",
            cache: "no-store",
            redirect: "error",
          })
        ).status === 401
      ) {
        window.dispatchEvent(new Event("finder-session-expired"));
      }
    }
    const details = Array.isArray(value?.failed)
      ? value.failed
          .map((f: { path?: string; message?: string }) =>
            [f.path, f.message].filter(Boolean).join(" · "),
          )
          .join("\n")
      : "";
    throw new APIError(
      res.status,
      value?.message || details || "要求未完成 (" + res.status + ")",
    );
  }
  return value as T;
}
export function formatSize(n: number) {
  const units = ["byte", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1000 && i < units.length - 1) {
    n /= 1000;
    i++;
  }
  return (
    new Intl.NumberFormat("zh-HK", { maximumFractionDigits: i ? 1 : 0 }).format(
      n,
    ) +
    " " +
    units[i]
  );
}
export const archiveSuffix = /\.(?:zip|rar|7z|tar\.gz|tgz|tar)$/i;

export function isArchive(item: Entry) {
  return item.type !== "directory" && archiveSuffix.test(item.name);
}
export function iconName(item: Entry) {
  if (item.type === "directory") return "folder";
  if (isArchive(item)) return "zip";
  const ext = item.name.split(".").pop()?.toLowerCase() || "";
  return [
    "pdf",
    "mp4",
    "dmg",
    "py",
    "json",
    "md",
    "txt",
    "png",
    "jpg",
    "heic",
    "mp3",
    "mov",
    "docx",
    "xlsx",
    "rtf",
    "html",
  ].includes(ext)
    ? ext
    : "document";
}
const nameCollator = new Intl.Collator("zh-HK", {
  numeric: true,
  sensitivity: "base",
});
export function sorted(data: Listing) {
  const order = (a: Entry, b: Entry) => nameCollator.compare(a.name, b.name);
  return [
    ...[...(data.folders || [])].sort(order),
    ...[...(data.files || [])].sort(order),
  ];
}
