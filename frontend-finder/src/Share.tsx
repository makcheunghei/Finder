import { useEffect, useState } from "react";
import { Download, Folder, Upload } from "lucide-react";
import {
  request,
  APIError,
  endpoint,
  join,
  sorted,
  type Listing,
  type Entry,
  formatSize,
} from "./api";
import { PreviewContent, previewType } from "./PreviewContent";
import { PreviewWindow } from "./PreviewWindow";
import { useFinderInput } from "./finder-input";
type Info = {
  title?: string;
  description?: string;
  shareType: string;
  hasPassword?: boolean;
  disableDownload?: boolean;
  disableFileViewer?: boolean;
};
export function SharedPage({ hash }: { hash: string }) {
  const [preview, setPreview] = useState<Entry | null>(null);
  const { device, touch } = useFinderInput();
  const [info, setInfo] = useState<Info | null>(null),
    [path, setPath] = useState("/"),
    [data, setData] = useState<Listing | null>(null);
  const [typed, setTyped] = useState(""),
    [pass, setPass] = useState(""),
    [accepted, setAccepted] = useState(false);
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [rev, setRev] = useState(0);
  useEffect(() => {
    request<Info>("share/info", { public: true, query: { hash } })
      .then(setInfo)
      .catch((e) => setError(e.message));
  }, [hash]);
  const headers: Record<string, string> = pass
    ? { "X-SHARE-PASSWORD": encodeURIComponent(pass) }
    : {};
  useEffect(() => {
    if (!info || (info.hasPassword && !accepted) || info.shareType === "upload")
      return;
    const ab = new AbortController();
    setError("");
    setData(null);
    request<Listing>("resources", {
      public: true,
      query: { hash, path },
      headers,
      signal: ab.signal,
    })
      .then(setData)
      .catch((e) => {
        if (!ab.signal.aborted) {
          setError(e.message);
          if (info.hasPassword) setAccepted(false);
        }
      });
    return () => ab.abort();
  }, [hash, path, info, accepted, pass, rev]);
  async function upload(files: FileList | null) {
    if (!files) return;
    setBusy(true);
    setError("");
    try {
      for (const file of Array.from(files))
        await request("resources", {
          public: true,
          method: "POST",
          query: { hash, path: join(path, file.name) },
          headers,
          bytes: file,
        });
      setRev((n) => n + 1);
      setError("上傳完成。");
    } catch (e) {
      setError((e as Error).message);
      if (
        info?.hasPassword &&
        e instanceof APIError &&
        [401, 403].includes(e.status)
      )
        setAccepted(false);
    } finally {
      setBusy(false);
    }
  }
  const sharePath = (item: Entry) =>
    data?.type === "directory" ? join(path, item.name) : path;
  function open(item: Entry) {
    if (item.type === "directory") {
      setPath(join(path, item.name));
      return;
    }
    if (!info?.disableFileViewer) setPreview(item);
  }
  async function viewURL(item: Entry, signal: AbortSignal) {
    const token = await request<{ viewToken: string }>("resources/view-token", {
      method: "POST",
      public: true,
      query: { hash },
      headers,
      signal,
    });
    const type = previewType(item);
    return endpoint(
      type === "audio" || type === "video" ? "media/stream" : "resources/view",
      { hash, file: sharePath(item), viewToken: token.viewToken },
      true,
    );
  }
  async function download(p: string) {
    // Authenticate the recipient and obtain the share's HttpOnly cookie before navigating.
    try {
      await request("resources", {
        public: true,
        query: { hash, path: p },
        headers,
      });
      location.assign(endpoint("resources/download", { file: p, hash }, true));
    } catch (e) {
      setError((e as Error).message);
    }
  }
  const items = data ? (data.type === "directory" ? sorted(data) : [data]) : [];
  const files = items.filter((f) => f.type !== "directory");
  const index = preview ? files.findIndex((f) => f.name === preview.name) : -1;
  return (
    <div
      className="public-page"
      data-device={device}
      data-input={touch ? "touch" : "mouse"}
    >
      <header>
        <Folder size={21} />
        <strong>Finder</strong>
      </header>
      <section className="shared-card">
        <h1>{info?.title || "分享檔案"}</h1>
        {info?.description && <p>{info.description}</p>}
        {error && (
          <p role="status" className="message">
            {error}
          </p>
        )}
        {info?.hasPassword && !accepted ? (
          <form
            onSubmit={(e) => {
              e.preventDefault();
              setPass(typed);
              setAccepted(true);
              setError("");
            }}
          >
            <label>
              分享密碼
              <input
                type="password"
                autoComplete="current-password"
                value={typed}
                onChange={(e) => setTyped(e.target.value)}
                required
              />
            </label>
            <button className="primary">開啟分享</button>
          </form>
        ) : (
          <>
            {info?.shareType === "upload" ? (
              <label className="upload">
                <Upload size={18} />
                選擇檔案上傳
                <input
                  type="file"
                  multiple
                  disabled={busy}
                  onChange={(e) => void upload(e.target.files)}
                />
              </label>
            ) : (
              <>
                {path !== "/" && (
                  <button
                    onClick={() =>
                      setPath(path.slice(0, path.lastIndexOf("/")) || "/")
                    }
                  >
                    上一層
                  </button>
                )}
                {items.map((i) => (
                  <div className="shared-row" key={i.name}>
                    <button onClick={() => void open(i)}>{i.name}</button>
                    <small>
                      {i.type === "directory" ? "資料夾" : formatSize(i.size)}
                    </small>
                    {!info?.disableDownload && (
                      <button
                        aria-label={"下載 " + i.name}
                        onClick={() =>
                          void download(
                            data?.type === "directory"
                              ? join(path, i.name)
                              : path,
                          )
                        }
                      >
                        <Download size={16} />
                      </button>
                    )}
                  </div>
                ))}
                {data && !items.length && <p>資料夾沒有項目。</p>}
              </>
            )}
          </>
        )}
      </section>
      {preview && info && !info.disableFileViewer && (
        <PreviewWindow
          name={preview.name}
          mobile={device !== "desktop" || touch}
          index={index}
          total={files.length}
          close={() => setPreview(null)}
          step={(d) => {
            if (files[index + d]) setPreview(files[index + d]);
          }}
          swipe={!["pdf", "video", "audio"].includes(previewType(preview))}
          download={
            info.disableDownload
              ? undefined
              : () => {
                  void download(sharePath(preview));
                }
          }
        >
          <PreviewContent
            key={JSON.stringify([hash, path, preview.name, preview.modified])}
            item={preview}
            large
            resolveURL={(signal) => viewURL(preview, signal)}
            fallbackImage={
              preview.hasPreview
                ? endpoint(
                    "resources/preview",
                    { hash, path: sharePath(preview), size: "large" },
                    true,
                  )
                : undefined
            }
          />
        </PreviewWindow>
      )}
    </div>
  );
}
