import {
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type DragEvent,
  type MouseEvent,
} from "react";
import {
  archiveSuffix,
  basename,
  endpoint,
  isArchive,
  join,
  parent,
  request,
  type Rights,
  type User,
} from "./api";
import {
  dateText,
  dirKey,
  Directories,
  folder,
  itemKey,
  kind,
  order,
  placeKey,
  titleFor,
  useDirectory,
  validName,
  uuid,
  type FileRef,
  type Place,
  type Sort,
} from "./finder-data";
import { AccountMenu, Sidebar, Toolbar, DropTab, views } from "./FinderChrome";
import { ContextMenu, Info, QuickLook, type MenuEntry } from "./FinderPanels";
import { ArchivePreview, ArchiveDestination } from "./ArchivePreview";
import { BatchRename } from "./BatchRename";
import { FinderDialog, type DialogSpec } from "./FinderDialog";
import {
  ColumnsView,
  GalleryView,
  IconView,
  ListView,
  type ViewActions,
} from "./FinderViews";
import { SymbolIcon } from "./NativeIcon";
import {
  homeRows,
  useLibrary,
  useSearch,
  useTabs,
  useTrash,
} from "./useFinderLocations";
import {
  readUploadEntries,
  uploadTargets,
  supplyFiles,
  type UploadEntry,
} from "./finder-upload";
import {
  nativeGestureTarget,
  useFinderInput,
  useFileTaps,
  useFolderLongPress,
} from "./finder-input";
import {
  CopyPanel,
  CopyButton,
  useCopies,
  type CopyTarget,
} from "./CopyProgress";
import {
  AccountSheet,
  DocumentWindow,
  FinderDock,
  type OpenDocument,
} from "./FinderDesktop";
import { FinderSettings } from "./FinderSettings";
import { WebAccountPanel } from "./WebAccountPanel";
import { trackFilePointer, type FileDropTarget } from "./file-pointer-drag";
import { flushSync } from "react-dom";
import { FileDragPreview, positionDragPreview, type DragArtwork } from "./FileDragPreview";
import "./finder.css";
import "./desktop.css";

type Menu = {
  x: number;
  y: number;
  type: "item" | "background" | "actions" | "group" | "toolbar";
  files: FileRef[];
  destination?: Place;
};
const finderDragType = "application/x-finder-items";
const separator: MenuEntry = { label: "", separator: true };
function storedFlag(key: string, fallback: boolean) {
  const v = localStorage.getItem("finder-" + key);
  return v === null ? fallback : v === "true";
}
function useFlag(key: string, initial: boolean) {
  const [flag, set] = useState(() => storedFlag(key, initial));
  return [
    flag,
    () =>
      set((v) => {
        localStorage.setItem("finder-" + key, String(!v));
        return !v;
      }),
  ] as const;
}
function absolutePath(s: string) {
  return (
    s.startsWith("/") &&
    !s.split("/").some((t) => t === ".." || t === "." || t.includes("\\"))
  );
}
const errorText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export function FinderWindow({
  user,
  logout,
  onSessionChanged,
  switchAccount,
  openMCP = false,
}: {
  user: User;
  logout: () => Promise<void>;
  onSessionChanged: () => void | Promise<void>;
  switchAccount: (username: string) => Promise<void>;
  openMCP?: boolean;
}) {
  const {
    tabs,
    tab,
    place,
    choose: setSelection,
    go,
    step,
    openTab,
    activate,
    closeTab,
    changeView,
    setSearch,
    setSearchOpen,
    setAllSources,
  } = useTabs(user);
  const title = titleFor(place, user.username);
  const { device, touch, isTouchClick } = useFinderInput();
  const [touchSelecting, setTouchSelecting] = useState(false);
  const scopes = user.scopes || [],
    sources = scopes.map((s) => s.name),
    primary = sources[0] || "";
  const rights = (source: string): Rights =>
    scopes.find((s) => s.name === source)?.permissions || {};
  const [store] = useState(() => new Directories()),
    [revision, setRevision] = useState(0);
  const [batch, setBatch] = useState<FileRef[] | null>(null);
  const [menu, setMenu] = useState<Menu | null>(null),
    [dialog, setDialog] = useState<DialogSpec | { action: "extract"; file: FileRef } | null>(null);
  const [info, setInfo] = useState<FileRef | null>(null),
    [quick, setQuick] = useState<FileRef | null>(null),
    [rename, setRename] = useState<FileRef | null>(null);
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    operation = useRef(false);
  const { searchOpen, search, allSources } = tab;
  const [sort, setSort] = useState<Sort>("name"),
    [desc, setDesc] = useState(false),
    [group, setGroup] = useState("");
  const [labels, toggleLabels] = useFlag("toolbar-labels", true),
    [showPath, togglePath] = useFlag("path-bar", true),
    [showTabs, toggleTabBar] = useFlag("tab-bar", false);
  const [sidebar, setSidebar] = useState(() => innerWidth >= 720),
    [width, setWidth] = useState(() => {
      const saved = Number(localStorage.getItem("finder-sidebar-width"));
      return saved > 0 ? Math.min(330, Math.max(140, saved)) : null;
    });
  const [hidden, setHidden] = useState(!!user.showHidden);
  const [documents, setDocuments] = useState<OpenDocument[]>([]);
  const [activeDocument, setActiveDocument] = useState<string | null>(null);
  const [accountMenu, setAccountMenu] = useState(false);
  const [accountPanel, setAccountPanel] = useState<
    "帳號" | "設定" | "MCP" | null
  >(openMCP ? "MCP" : null);
  const [clipboard, setClipboard] = useState<FileRef[]>([]);
  const typed = useRef({ time: 0, text: "" });
  const cancelPointerDrag = useRef<(() => void) | null>(null);
  const dragPreview = useRef<HTMLDivElement>(null);
  const [artwork, setArtwork] = useState<DragArtwork | null>(null);
  const dragOrigin = useRef<{
    files: FileRef[];
    scope: string;
  } | null>(null);
  const dragging = useRef<{
      id: string;
      owner: string;
      files: readonly FileRef[];
    } | null>(null),
    uploadInput = useRef<HTMLInputElement>(null),
    anchor = useRef(""),
    browser = useRef<HTMLDivElement>(null);
  const uploadAt = useRef<Place | null>(null);
  const current = useDirectory(
    store,
    place.kind === "folder" ? place.source : "",
    place.path,
    revision,
  );
  const selected = tab.selection;
  const selectionNow = useRef(selected);
  selectionNow.current = selected;
  const inputScope = JSON.stringify([
    tab.id,
    placeKey(place),
    tab.view,
    search,
  ]);
  const fileTap = useFileTaps(inputScope);
  useFolderLongPress(
    browser, inputScope, !current.denied && !quick && !info && !dialog && !batch,
  );
  useEffect(() => {
    const wide = matchMedia("(min-width: 720px)");
    const update = () => setSidebar(wide.matches);
    wide.addEventListener("change", update);
    return () => wide.removeEventListener("change", update);
  }, []);
  const library = useLibrary(
      revision,
      place.kind === "recent" || place.kind === "tag",
    ),
    trash = useTrash(place.kind === "trash", revision);
  const home = useMemo(() => homeRows(user), [user]);
  const local = useMemo(() => {
    switch (place.kind) {
      case "trash":
        return trash.rows;
      case "home":
        return home;
      case "recent":
        return library.marks
          .filter((m) => m.opened)
          .sort((a, b) => b.opened - a.opened);
      case "tag":
        return library.marks.filter((m) => m.tags.includes(place.tag || ""));
      default:
        return current.rows;
    }
  }, [place.kind, place.tag, trash.rows, home, library.marks, current.rows]);
  const searching = searchOpen && !!search.trim() && place.kind !== "trash";
  const found = useSearch(
    searching ? search : "",
    place,
    allSources,
    sources.join(","),
    local,
    revision,
  );
  const rows = useMemo(() => {
    if (current.denied) return current.rows;
    const sorted =
      place.kind === "recent" && sort === "name" && !desc
        ? [...found.rows]
        : order(found.rows, sort, desc);
    const label = (f: FileRef) =>
      group === "kind"
        ? kind(f)
        : group === "source"
          ? f.source
          : dateText(f.modified).split(" ")[0];
    return group
      ? sorted.sort((a, b) => label(a).localeCompare(label(b), "zh-HK"))
      : sorted;
  }, [current.denied, current.rows, found.rows, sort, desc, group, place.kind]);
  const isTrash = place.kind === "trash",
    isFolder = place.kind === "folder",
    canCreate = isFolder && !current.denied && !!rights(place.source).create;
  const placeError = isTrash
    ? trash.error
    : current.denied
      ? current.error
      : searching
      ? found.error
      : place.kind === "tag" || place.kind === "recent"
        ? library.error
        : current.error;
  const first = selected[0],
    scopeRoot = first?.path === "/";
  const writable = (f: FileRef) =>
    !f.trashId && f.path !== "/" && !!rights(f.source).modify;
  const shareable = (f: FileRef | undefined) =>
    !!f && !f.trashId && !!user.permissions?.share;
  const showTags = (f: FileRef) => {
    if (writable(f)) setDialog({ action: "tags", file: f });
  };
  const refresh = () => {
    store.clear();
    setRevision((v) => v + 1);
  };
  const copies = useCopies(refresh, user.username);
  const lastTrash = useRef<ReturnType<typeof copies.submit> | null>(null);
  const undo = copies.jobs.find(
    (j) =>
      j.kind === "trash" &&
      (j.undoable || ["queued", "running", "preparing"].includes(j.state)),
  );
  function copyTarget(f: FileRef, dest: Place, name = f.name): CopyTarget {
    return {
      fromSource: f.source,
      fromPath: f.path,
      toSource: dest.source,
      toPath: join(dest.path, name),
    };
  }
  useEffect(() => {
    const focus = () => {
      if (document.visibilityState === "visible") {
        store.clear();
        setRevision((v) => v + 1);
      }
    };
    document.addEventListener("visibilitychange", focus);
    return () => document.removeEventListener("visibilitychange", focus);
  }, [store]);
  useEffect(() => {
    setError("");
    setMenu(null);
    setRename(null);
    setInfo(null);
    setQuick(null);
    anchor.current = "";
    setTouchSelecting(false);
  }, [tab.id, placeKey(place)]);
  useLayoutEffect(() => {
    if (!current.denied) return;
    choose([]);
    setMenu(null);
    setRename(null);
    setInfo(null);
    setQuick(null);
    setBatch(null);
    setDialog(null);
    setTouchSelecting(false);
    cancelPointerDrag.current?.();
    dragOrigin.current = null;
    dragging.current = null;
    setArtwork(null);
    if (browser.current) browser.current.draggable = false;
  }, [current.denied, tab.id]);
  useEffect(() => {
    function disarm() {
      dragOrigin.current = null;
      setArtwork(null);
      if (browser.current) browser.current.draggable = false;
    }
    const end = () => {
      dragging.current = null;
      disarm();
    };
    const events = new AbortController();
    const options = { signal: events.signal };
    window.addEventListener("pointerup", disarm, options);
    window.addEventListener(
      "pointercancel",
      () => {
        // Native dragstart itself cancels the original pointer stream.
        if (!dragging.current && !cancelPointerDrag.current) disarm();
      },
      options,
    );
    window.addEventListener("dragend", end, options);
    window.addEventListener("drop", end, options);
    window.addEventListener("blur", end, options);
    window.addEventListener("pagehide", end, options);
    return () => {
      cancelPointerDrag.current?.();
      events.abort();
    };
  }, []);
  function choose(files: FileRef[]) {
    const last = files.at(-1);
    anchor.current = last ? itemKey(last) : "";
    setSelection(files);
  }
  function navigate(p: Place, s: FileRef[] = []) {
    setMenu(null);
    setSearchOpen(false);
    if (innerWidth < 720) setSidebar(false);
    go(p, s);
  }
  function changeSort(s: Sort) {
    setDesc(sort === s ? !desc : s === "modified" || s === "size");
    setSort(s);
  }
  function select(f: FileRef, e: MouseEvent, ordered: FileRef[]) {
    if (quick && !f.trashId && !e.shiftKey && !e.metaKey && !e.ctrlKey)
      setQuick(f);
    const id = itemKey(f),
      at = ordered.findIndex((v) => itemKey(v) === id),
      start = ordered.findIndex((v) => itemKey(v) === anchor.current);
    if (e.shiftKey && start >= 0 && at >= 0) {
      const range = ordered.slice(Math.min(at, start), Math.max(at, start) + 1);
      setSelection(
        e.metaKey || e.ctrlKey
          ? [
              ...new Map(
                [...selected, ...range].map((v) => [itemKey(v), v]),
              ).values(),
            ]
          : range,
      );
    } else {
      anchor.current = id;
      setSelection(
        e.metaKey || e.ctrlKey
          ? selected.some((v) => itemKey(v) === id)
            ? selected.filter((v) => itemKey(v) !== id)
            : [...selected, f]
          : [f],
      );
    }
  }
  function openMenu(x: number, y: number, f?: FileRef, destination?: Place) {
    let files: FileRef[] = [];
    if (f) {
      if (selectedKeys.has(itemKey(f))) files = selected;
      else {
        files = [f];
        choose(files);
      }
    }
    setMenu({ x, y, type: f ? "item" : "background", files, destination });
  }
  function showQuick(f: FileRef) {
    if (f.trashId) return;
    if (isArchive(f) && !rights(f.source).download) {
      setQuick(null);
      setError("你沒有下載權限，無法預覽此壓縮檔。");
      return;
    }
    if (!selectedKeys.has(itemKey(f))) choose([f]);
    setQuick(f);
    if (f.type !== "directory")
      void library.edit(f, "opened").catch((e) => setError(errorText(e)));
  }
  function openDocument(f: FileRef) {
    const existing = documents.find((d) => itemKey(d.file) === itemKey(f));
    const doc = existing || { id: uuid(), file: f };
    if (!existing) setDocuments((all) => [...all, doc]);
    choose([f]);
    setQuick(null);
    setMenu(null);
    setActiveDocument(doc.id);
    void library.edit(f, "opened").catch((e) => setError(errorText(e)));
  }
  function minimizeDocument() {
    setActiveDocument(null);
    requestAnimationFrame(() =>
      browser.current?.focus({ preventScroll: true }),
    );
  }
  function closeDocument(id: string) {
    setDocuments((all) => all.filter((d) => d.id !== id));
    if (activeDocument === id) minimizeDocument();
  }
  function newFinderTab() {
    setActiveDocument(null);
    openTab();
  }
  function open(f: FileRef) {
    if (f.trashId) {
      setDialog({ action: "restore", file: f });
      return;
    }
    if (f.type === "directory") {
      navigate(folder(f.source, f.path));
      return;
    }
    if (isArchive(f)) {
      showQuick(f);
      return;
    }
    openDocument(f);
  }
  const needsSiblings =
    !!quick && !rows.some((f) => itemKey(f) === itemKey(quick));
  const nearby = useDirectory(
    store,
    needsSiblings ? quick!.source : "",
    quick ? parent(quick.path) : "/",
    revision,
  );
  const sequence = useMemo(() => {
    if (
      selected.length > 1 && quick &&
      selected.some((f) => itemKey(f) === itemKey(quick))
    ) return selected;
    return needsSiblings ? order(nearby.rows, sort, desc) : rows;
  }, [selected, quick, needsSiblings, nearby.rows, sort, desc, rows]);
  const previewIndex = quick
    ? sequence.findIndex((f) => itemKey(f) === itemKey(quick))
    : -1;
  function nextPreview(d: number) {
    if (!quick || previewIndex < 0) return;
    const f = sequence[previewIndex + d];
    if (f && itemKey(f) !== itemKey(quick)) showQuick(f);
  }
  async function run(job: () => Promise<void>) {
    if (operation.current) return;
    operation.current = true;
    setBusy(true);
    setError("");
    try {
      await job();
    } catch (e) {
      setError(errorText(e));
    } finally {
      operation.current = false;
      setBusy(false);
      refresh();
    }
  }
  async function newFolder(destination = place) {
    if (destination.kind !== "folder" || !rights(destination.source).create)
      return;
    if (placeKey(destination) !== placeKey(place)) navigate(destination);
    await run(async () => {
      const job = await copies.submit(
        "mkdir",
        [
          {
            toSource: destination.source,
            toPath: join(destination.path, "未命名資料夾"),
            directory: true,
          },
        ],
        { autoName: true },
      );
      await copies.waitForJob(job);
      const path = job.items![0].toPath!,
        name = basename(path);
      const f = {
        source: destination.source,
        path,
        name,
        type: "directory",
        size: 0,
      };
      choose([f]);
      setRename(f);
    });
  }
  async function commitName(f: FileRef, name: string) {
    if (!writable(f) || !validName(name)) {
      setError("請輸入有效名稱。");
      return false;
    }
    if (name === f.name) {
      setRename(null);
      return true;
    }
    try {
      await copies.waitForJob(
        await copies.submit("rename", [
          copyTarget(f, folder(f.source, parent(f.path)), name),
        ]),
      );
      setRename(null);
      setError("");
      if (
        selectionNow.current.length === 1 &&
        itemKey(selectionNow.current[0]) === itemKey(f)
      )
        choose([{ ...f, path: join(parent(f.path), name), name }]);
      refresh();
      return true;
    } catch (e) {
      setError(errorText(e));
      return false;
    }
  }
  function remove(items: FileRef[]) {
    if (
      !items.length ||
      !items.every(
        (f) => f.path !== "/" && rights(f.source).delete && !f.trashId,
      )
    )
      return;
    void run(async () => {
      const ticket = copies.submit(
        "trash",
        items.map((f) => ({ fromSource: f.source, fromPath: f.path })),
      );
      lastTrash.current = ticket;
      try {
        await ticket;
      } catch (e) {
        if (lastTrash.current === ticket) lastTrash.current = null;
        throw e;
      }
      choose([]);
    });
  }
  async function duplicate(items: FileRef[]) {
    await run(async () => {
      await copies.enqueue(
        items.map((f) => copyTarget(f, folder(f.source, parent(f.path)))),
      );
    });
  }
  async function extract(f: FileRef, destination: Place, name?: string) {
    if (!destinationSources([f], false).includes(destination.source))
      throw Error("你沒有權限解壓縮至此位置。");
    await copies.submit("extract", [{
      fromSource: f.source,
      fromPath: f.path,
      toSource: destination.source,
      toPath: name ? join(destination.path, name) : destination.path,
      directory: true,
      ...(!name && { existingDirectory: true }),
    }], name ? { autoName: true } : {});
  }
  function extractionActions(f: FileRef) {
    const destinations = destinationSources([f], false);
    const here = folder(f.source, parent(f.path));
    const base = f.name.replace(archiveSuffix, "").trim();
    const stem = validName(base) && !/\p{Cc}/u.test(base) ? base : "封存";
    const local = (name?: string) => {
      setQuick(null);
      void run(() => extract(f, here, name));
    };
    return [
      {
        label: "解壓縮至目前位置",
        disabled: busy || !destinations.includes(f.source),
        run: () => local(),
      },
      {
        label: "解壓縮至「" + stem + "」",
        disabled: busy || !destinations.includes(f.source),
        run: () => local(stem),
        primary: true,
      },
      {
        label: "選擇位置…",
        disabled: busy || !destinations.length,
        run: () => setDialog({ action: "extract", file: f }),
      },
    ];
  }
  function archive(items: FileRef[]) {
    const f = items[0],
      name = (items.length === 1 ? f.name : "封存") + ".zip";
    void run(async () => {
      await copies.submit(
        "archive",
        [
          {
            ...copyTarget(f, folder(f.source, parent(f.path)), name),
            paths: items.map((i) => i.path),
          },
        ],
        { autoName: true },
      );
    });
  }
  function copy(items: FileRef[]) {
    setClipboard(items.filter((f) => !f.trashId && f.path !== "/"));
  }
  function paste(items: readonly FileRef[], p: Place, move: boolean) {
    if (!items.length || p.kind !== "folder" || !rights(p.source).create)
      return;
    void run(async () => {
      const targets = items
        .filter(
          (f) => !move || f.source !== p.source || parent(f.path) !== p.path,
        )
        .map((f) => copyTarget(f, p));
      if (!targets.length) return;
      await copies.submit(move ? "move" : "copy", targets);
      if (move) setClipboard([]);
      choose([]);
    });
  }
  async function uploadBatch(entries: UploadEntry[], p: Place) {
    if (!entries.length) return;
    const job = await copies.submit("upload", uploadTargets(p.source, entries));
    void supplyFiles(job.id, entries).catch((e) => setError(errorText(e)));
  }
  async function upload(files: File[], p: Place) {
    if (p.kind === "folder" && rights(p.source).create)
      await run(() =>
        uploadBatch(
          files.map((file) => ({ path: join(p.path, file.name), file })),
          p,
        ),
      );
  }
  function dropEffect(e: DragEvent, p: Place) {
    const types = e.dataTransfer.types;
    const session = dragging.current;
    const internal = types.includes(finderDragType);
    // Browsers expose the types during hover, but allow the payload to be read only at drop.
    if (internal && session?.owner !== user.username) return null;
    if (!internal && !types.includes("Files")) return null;
    if (p.kind !== "folder" || !rights(p.source).create) return "none";
    return internal &&
      !e.altKey &&
      session?.files.every((f) => f.source === p.source)
      ? "move"
      : "copy";
  }
  function drop(e: DragEvent, p: Place) {
    e.preventDefault();
    e.stopPropagation();
    const effect = dropEffect(e, p);
    if (!effect || effect === "none") return;
    if (e.dataTransfer.types.includes(finderDragType)) {
      const session = dragging.current;
      if (!session || e.dataTransfer.getData(finderDragType) !== session.id)
        return;
      dragging.current = null;
      paste(session.files, p, effect === "move");
      return;
    }
    const entries = Array.from(e.dataTransfer.items).flatMap((it) => {
      const entry = it.webkitGetAsEntry?.();
      return entry ? [entry] : [];
    });
    if (entries.some((it) => it.isDirectory)) {
      void run(async () => uploadBatch(await readUploadEntries(entries, p), p));
      return;
    }
    const files = Array.from(e.dataTransfer.files);
    if (files.length) void upload(files, p);
  }
  function columnDestination(target: Element) {
    const column = target.closest<HTMLElement>("[data-column-path]");
    return column
      ? folder(column.dataset.columnSource!, column.dataset.columnPath!)
      : undefined;
  }
  function directTargetAt(x: number, y: number): FileDropTarget | null {
    const hit = document.elementFromPoint(x, y);
    const pane = browser.current;
    if (
      !pane ||
      !hit ||
      !pane.closest(".finder-desktop")?.contains(hit) ||
      hit.closest("[inert]")
    )
      return null;
    const dock = hit.closest<HTMLButtonElement>(".dock-folder[data-place]");
    if (dock) {
      const tab = tabs.find(
        (t) => placeKey(t.history[t.index]) === dock.dataset.place,
      );
      if (!tab) return null;
      const p = tab.history[tab.index];
      return {
        el: dock,
        place: p,
        writable: p.kind === "folder" && !!rights(p.source).create,
        spring: () => {
          if (dock.isConnected && dock.getAttribute("aria-current") !== "true")
            dock.click();
        },
      };
    }
    const dest = hit.closest<HTMLElement>("[data-drop-source][data-drop-path]");
    const col = hit.closest<HTMLElement>("[data-column-path]");
    if (!dest && (!pane.contains(hit) || hit.closest(nativeGestureTarget)))
      return null;
    const p = dest
      ? folder(dest.dataset.dropSource!, dest.dataset.dropPath!)
      : columnDestination(hit) ?? place;
    return {
      el: dest ?? col ?? pane,
      place: p,
      writable: p.kind === "folder" && !!rights(p.source).create,
    };
  }
  // Spring-loading can change the current tab during the gesture.
  const pointerTarget = useRef(directTargetAt);
  pointerTarget.current = directTargetAt;
  function prepareDrag(
    file: FileRef,
    item: HTMLElement,
    pointer: PointerEvent,
  ) {
    if (!browser.current) return;
    const files = selectedKeys.has(itemKey(file)) ? selected : [file];
    if (files.some((f) => f.trashId || f.path === "/")) return;
    const source =
      [...item.querySelectorAll("img")].find(
        (img) =>
          img.complete &&
          img.naturalWidth > 0 &&
          !img.hidden &&
          img.getClientRects().length > 0,
      ) ?? null;
    setArtwork({ file, count: files.length, source });
    dragOrigin.current = {
      files: files.map((f) => ({ ...f })),
      scope: inputScope,
    };
    if (pointer.pointerType === "mouse") {
      browser.current.draggable = true;
      return;
    }
    const sessionFiles = dragOrigin.current.files;
    cancelPointerDrag.current = trackFilePointer(
      pointer,
      browser.current,
      () => {
        // A stationary hold opens the item menu. A subsequent drag from the artwork
        // dismisses its hit shield before resolving the first destination.
        flushSync(() => {
          setMenu(null);
          choose(sessionFiles);
        });
        return dragPreview.current;
      },
      (x, y) => pointerTarget.current(x, y),
      (p, copy) =>
        paste(
          sessionFiles,
          p,
          !copy && sessionFiles.every((f) => f.source === p.source),
        ),
      () => {
        cancelPointerDrag.current = null;
        dragOrigin.current = null;
        setArtwork(null);
      },
    );
  }
  function drag(e: DragEvent<HTMLDivElement>) {
    // The pane outlives its rows during directory refresh and spring-loaded tab switches.
    const origin = dragOrigin.current;
    const image = dragPreview.current;
    if (!origin || origin.scope !== inputScope || !image) {
      e.preventDefault();
      return;
    }
    choose(origin.files);
    const id = uuid();
    dragging.current = { id, owner: user.username, files: origin.files };
    const [x, y] = positionDragPreview(image, e.clientX, e.clientY);
    e.dataTransfer.setDragImage(image, x, y);
    requestAnimationFrame(() => {
      image.style.visibility = "hidden";
    });
    e.dataTransfer.setData(finderDragType, id);
    e.dataTransfer.effectAllowed = "copyMove";
  }
  async function tagItems(items: FileRef[], tag: string) {
    const enabled = !items.every((f) =>
      library.map.get(itemKey(f))?.tags.includes(tag),
    );
    try {
      await copies.submit(
        "tag",
        items.map((f) => ({
          fromSource: f.source,
          fromPath: f.path,
          enabled,
          tag,
        })),
      );
    } catch (e) {
      setError(errorText(e));
    }
  }
  function destinationSources(items: readonly FileRef[], move: boolean) {
    return sources.filter((source) => {
      const target = rights(source);
      return !!target.view && !!target.create && items.length > 0 &&
        items.every((file) => {
          if (file.trashId || file.path === "/") return false;
          const origin = rights(file.source);
          return !!origin.view && (!move || !!origin.delete) &&
            (move && file.source === source || !!origin.download);
        });
    });
  }
  function openDestination(action: "copy" | "move", items: FileRef[]) {
    const files = items.map((file) => ({ ...file }));
    setDialog({ action, files, file: files.length === 1 ? files[0] : undefined });
  }
  async function submitDestination(
    action: "copy" | "move",
    files: FileRef[],
    source: string,
    value: string,
    requestId: string,
  ) {
    const move = action === "move";
    const multiple = files.length > 1;
    if (!absolutePath(value) || value.includes("\0"))
      throw Error("請輸入由 / 開始的目的路徑。");
    const path = "/" + value.split("/").filter(Boolean).join("/");
    const name = basename(path);
    if (!multiple && (path === "/" || value.endsWith("/") || !validName(name)))
      throw Error("請輸入包括檔名的完整目的路徑。");
    const destination = folder(source, multiple ? path : parent(path));
    if (!destinationSources(files, move).includes(source))
      throw Error("你沒有權限將所有已選項目傳送到此位置。");
    if (files.some((file) => file.source === source && file.type === "directory" &&
      (destination.path === file.path || destination.path.startsWith(file.path + "/"))
    )) throw Error("無法將資料夾放入自身或其子資料夾。");
    const targets = files
      .map((file) => copyTarget(file, destination, multiple ? file.name : name))
      .filter((target) => !move ||
        target.fromSource !== target.toSource || target.fromPath !== target.toPath);
    if (targets.length) await copies.submit(action, targets, { requestId });
  }
  async function execute(
    spec: DialogSpec,
    dest: string,
    val: string,
    id: string,
  ) {
    const f = spec.file;
    switch (spec.action) {
      case "file":
        await copies.submit(
          "create",
          [
            {
              toSource: spec.directory?.source || place.source,
              toPath: join(spec.directory?.path || place.path, val),
            },
          ],
          { requestId: id },
        );
        break;
      case "go":
        if (!absolutePath(val)) throw Error("請輸入由 / 開始的資料夾路徑。");
        {
          const p = "/" + val.split("/").filter(Boolean).join("/");
          await store.read(dest, p);
          navigate(folder(dest, p));
        }
        return;
      case "tags":
        if (f) {
          const desired = JSON.parse(val) as string[],
            old = library.map.get(itemKey(f))?.tags || [];
          const edits = [
            ...old
              .filter((t) => !desired.includes(t))
              .map((tag) => ({ tag, enabled: false })),
            ...desired
              .filter((t) => !old.includes(t))
              .map((tag) => ({ tag, enabled: true })),
          ];
          if (edits.length)
            await copies.submit(
              "tag",
              edits.map((e) => ({
                ...e,
                fromSource: f.source,
                fromPath: f.path,
              })),
              { requestId: id },
            );
        }
        return;
      case "restore":
        if (!f || !absolutePath(val) || val === "/")
          throw Error("請輸入包括檔名的完整目的路徑。");
        await copies.waitForJob(
          await copies.submit(
            "restore",
            [{ trashId: f.trashId, toPath: val }],
            { requestId: id },
          ),
        );
        break;
      case "empty":
        await copies.submit("empty", [], { confirmed: true, requestId: id });
        break;
      case "purge":
        if (f)
          await copies.submit("purge", [{ trashId: f.trashId }], {
            confirmed: true,
            requestId: id,
          });
        break;
      case "move":
      case "copy":
        await submitDestination(spec.action, spec.files ?? (f ? [f] : []), dest, val, id);
        refresh();
        return;
    }
    choose([]);
    refresh();
  }
  function undoLast() {
    const ticket = lastTrash.current ?? (undo ? Promise.resolve(undo) : null);
    if (!ticket) return;
    lastTrash.current = null;
    void ticket
      .then((j) => copies.submit("restore", [], { undoJob: j.id }))
      .catch((e) => setError(errorText(e)));
  }
  async function toggleHidden() {
    try {
      const next = !hidden;
      await request("users", {
        method: "PATCH",
        json: { which: ["showHidden"], data: { showHidden: next } },
      });
      setHidden(next);
      refresh();
    } catch (e) {
      setError(errorText(e));
    }
  }
  function closeAccountPanel() {
    setAccountPanel(null);
    requestAnimationFrame(() =>
      document
        .querySelector<HTMLButtonElement>(".account-avatar")
        ?.focus({ preventScroll: true }),
    );
  }
  function reveal(f: FileRef) {
    navigate(folder(f.source, parent(f.path)), [f]);
  }
  const selectedKeys = useMemo(
    () => new Set(selected.map(itemKey)),
    [selected],
  );
  const actions: ViewActions = {
    selected,
    selectedKeys,
    refreshing: current.refreshing,
    originChanging: (file) => {
      for (let p = file.path; p !== "/"; p = parent(p)) {
        if (copies.changing.has(dirKey(file.source, p))) return true;
      }
      return false;
    },
    touch,
    mobile: device !== "desktop",
    scope: inputScope,
    tap: (file, e, selectOnly = false) => {
      if (!isTouchClick(e) || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey)
        return false;
      if (touchSelecting) {
        choose(
          selectedKeys.has(itemKey(file))
            ? selected.filter((f) => itemKey(f) !== itemKey(file))
            : [...selected, file],
        );
        return true;
      }
      if (file.trashId || (selectOnly && file.type === "directory")) {
        choose([file]);
        return true;
      }
      if (file.type === "directory") navigate(folder(file.source, file.path));
      else {
        fileTap(
          e,
          itemKey(file),
          () => (selectOnly ? choose([file]) : showQuick(file)),
          () => open(file),
        );
      }
      return true;
    },
    rename,
    commitName,
    cancelName: () => setRename(null),
    select,
    choose,
    open,
    menu: openMenu,
    prepareDrag,
    drop,
    navigate,
    tags: showTags,
    marks: library.map,
  };
  const sorting = { sort, desc, group, changeSort };
  function menuEntries(m: Menu) {
    const list: MenuEntry[] = [],
      items = m.files,
      f = items[0],
      single = items.length === 1,
      allWrite = !!f && items.every(writable);
    const add = (
      label: string,
      run: () => void,
      shortcut?: string,
      checked?: boolean,
    ) => list.push({ label, run, shortcut, checked });
    const display = () => {
      for (const [index, v] of views.entries())
        add(
          v.label,
          () => changeView(v.view),
          "⌘" + (index + 1),
          tab.view === v.view,
        );
    };
    const options = () => {
      add(
        hidden ? "隱藏隱藏的檔案" : "顯示隱藏的檔案",
        () => void toggleHidden(),
        "⇧⌘.",
      );
      add(
        sidebar ? "隱藏側邊欄" : "顯示側邊欄",
        () => setSidebar(!sidebar),
        "⌃⌘S",
      );
      add(showPath ? "隱藏路徑列" : "顯示路徑列", togglePath, "⌥⌘P");
      add(showTabs ? "隱藏分頁列" : "顯示分頁列", toggleTabBar);
      add(labels ? "只顯示圖像" : "圖像和文字", toggleLabels);
    };
    if (m.type === "group") {
      for (const [g, l] of [
        ["", "無"],
        ["kind", "種類"],
        ["date", "修改日期"],
        ["source", "位置"],
      ])
        add(l, () => setGroup(g), undefined, g === group);
      list.push(separator);
      for (const [s, l] of [
        ["name", "名稱"],
        ["modified", "修改日期"],
        ["size", "大小"],
        ["kind", "種類"],
      ])
        add(
          "依" + l + "排序",
          () => changeSort(s as Sort),
          undefined,
          sort === s,
        );
      return list;
    }
    if (m.type === "toolbar") {
      options();
      return list;
    }
    if (f) {
      if (f.trashId) {
        if (single) {
          add("放回原處⋯", () => setDialog({ action: "restore", file: f }));
          add("永久清理…", () => setDialog({ action: "purge", file: f }));
        } else if (items.every((v) => v.trashId && rights(v.source).create)) {
          add(
            "將 " + items.length + " 個項目放回原處",
            () =>
              void run(async () => {
                await copies.submit(
                  "restore",
                  items.map((v) => ({ trashId: v.trashId })),
                );
                choose([]);
                copies.show();
              }),
          );
        }
        if (touch)
          add(touchSelecting ? "完成選取" : "選取項目", () => {
            choose(touchSelecting ? [] : [f]);
            setTouchSelecting(!touchSelecting);
          });
        return list;
      }
      add("開啟", () => open(f), "⌘O");
      if (single && touch && f.type !== "directory" && !isArchive(f))
        add("在獨立視窗開啟", () => openDocument(f));
      if (single && f.type === "directory")
        add("在新分頁開啟", () => openTab(folder(f.source, f.path)));
      if (items.every((v) => v.path !== "/" && rights(v.source).delete))
        add("移至垃圾桶", () => remove(items), "⌘⌫");
      list.push(separator);
      if (single) add("取得資料", () => setInfo(f), "⌘I");
      if (allWrite) {
        if (single) add("重新命名", () => setRename(f), "↩");
        else
          add("重新命名 " + items.length + " 個項目⋯", () =>
            setBatch([...items]),
          );
      }
      if (single && isArchive(f) && rights(f.source).download) {
        add("預覽壓縮檔", () => showQuick(f));
        list.push(...extractionActions(f));
      }
      if (
        items.every(
          (v) =>
            v.source === f.source &&
            v.path !== "/" &&
            rights(v.source).create &&
            rights(v.source).download,
        )
      )
        add(
          items.length === 1
            ? "壓縮「" + f.name + "」"
            : "壓縮 " + items.length + " 個項目",
          () => archive(items),
        );
      if (
        items.every(
          (v) =>
            v.path !== "/" &&
            rights(v.source).create &&
            rights(v.source).download,
        )
      )
        add("製作副本", () => void duplicate(items), "⌘D");
      add("快速查看", () => showQuick(f), "空白鍵");
      if (single && (searching || !isFolder) && f.path !== "/")
        add("在上層資料夾顯示", () => reveal(f));
      list.push(separator);
      if (f.path !== "/") add("複製", () => copy(items), "⌘C");
      if (destinationSources(items, false).length)
        add("複製至…", () => openDestination("copy", items));
      if (destinationSources(items, true).length)
        add("搬移至…", () => openDestination("move", items));
      if (single && f.type === "directory" && f.path !== "/") {
        const fav = !!library.map.get(itemKey(f))?.favorite;
        add(fav ? "從側邊欄移除" : "加入側邊欄", () => {
          void copies
            .submit(fav ? "unpin" : "pin", [
              { fromSource: f.source, fromPath: f.path },
            ])
            .catch((e) => setError(errorText(e)));
        });
      }
      if (allWrite) {
        list.push(separator, { label: "標籤顏色", colors: true });
        if (single) add("標籤⋯", () => showTags(f));
      }
      if (single && shareable(f))
        add("分享⋯", () => setDialog({ action: "share", file: f }));
      if (single && f.type !== "directory" && rights(f.source).download)
        add("下載", () => {
          const a = document.createElement("a");
          a.href = endpoint("resources/download", {
            source: f.source,
            file: f.path,
          });
          a.click();
        });
      if (m.type === "item") return list;
      list.push(separator);
    }
    if (undo || lastTrash.current) add("還原移至垃圾桶", undoLast, "⌘Z");
    if (isTrash && trash.rows.length)
      add(
        "清倒垃圾桶⋯",
        () => setDialog({ action: "empty", files: [...trash.rows] }),
        "⇧⌘⌫",
      );
    const destination = m.destination || place;
    if (touch)
      add(touchSelecting ? "完成選取" : "選取項目", () => {
        choose([]);
        setTouchSelecting(!touchSelecting);
      });
    if (destination.kind === "folder" && rights(destination.source).create) {
      add("新增資料夾", () => void newFolder(destination), "⇧⌘N");
      add("新增空白檔案", () =>
        setDialog({ action: "file", directory: destination }),
      );
      add("上傳檔案⋯", () => {
        uploadAt.current = destination;
        uploadInput.current?.click();
      });
      if (clipboard.length) {
        add("貼上項目", () => paste(clipboard, destination, false), "⌘V");
        add("搬移項目至此", () => paste(clipboard, destination, true), "⌥⌘V");
      }
      list.push(separator);
    }
    if (!isTrash) display();
    if (m.type === "background" && !isTrash) {
      list.push(separator);
      for (const [s, l] of [
        ["name", "名稱"],
        ["modified", "修改日期"],
        ["size", "大小"],
        ["kind", "種類"],
      ])
        add(
          "依" + l + "排序",
          () => changeSort(s as Sort),
          undefined,
          sort === s,
        );
    }
    list.push(separator);
    add("新增分頁", () => openTab(destination), "⌘T");
    add(
      "前往資料夾⋯",
      () =>
        setDialog({
          action: "go",
          path: destination.path,
          directory: destination,
        }),
      "⇧⌘G",
    );
    add("重新整理", refresh, "⌘R");
    if (m.type === "actions") {
      list.push(separator);
      options();
      list.push(separator);
      add("登出", () => void logout());
    }
    return list;
  }
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (
        e.defaultPrevented ||
        e.isComposing ||
        e.keyCode === 229 ||
        dialog ||
        batch ||
        quick ||
        info ||
        rename ||
        accountMenu ||
        accountPanel
      )
        return;
      const target = e.target as HTMLElement;
      if (menu) {
        if (e.key === "Escape") setMenu(null);
        return;
      }
      const mod = e.metaKey || e.ctrlKey,
        k = e.key.toLowerCase();
      if (mod && k === "t" && !e.shiftKey && !e.altKey) {
        e.preventDefault();
        if (!e.repeat) newFinderTab();
        return;
      }
      if (target?.closest("input,textarea,select,[contenteditable=true]"))
        return;
      if (activeDocument) {
        if (k === "escape" || (mod && k === "w")) {
          e.preventDefault();
          if (k === "escape") minimizeDocument();
          else closeDocument(activeDocument);
        }
        return;
      }
      if (
        !mod &&
        target?.closest(".finder-dock,.account-menu,.finder-tab-bar,button,a")
      )
        return;
      let action: (() => void) | undefined;
      if (mod && e.shiftKey && k === "n" && canCreate)
        action = () => void newFolder();
      else if (mod && e.shiftKey && (k === "." || k === ">"))
        action = () => void toggleHidden();
      else if (mod && k === "z" && !e.shiftKey && (undo || lastTrash.current))
        action = undoLast;
      else if (
        mod &&
        e.shiftKey &&
        k === "backspace" &&
        isTrash &&
        trash.rows.length
      )
        action = () => setDialog({ action: "empty", files: [...trash.rows] });
      else if (mod && e.shiftKey && k === "g")
        action = () => setDialog({ action: "go", path: place.path });
      else if (mod && k === "w")
        action = () => {
          if (tabs.length > 1) closeTab();
        };
      else if (mod && k === "f" && !isTrash) action = () => setSearchOpen(true);
      else if (mod && k === "r") action = refresh;
      else if (mod && k === "a") action = () => choose(rows);
      else if (mod && k === "c") action = () => copy(selected);
      else if (mod && k === "v" && canCreate)
        action = () => paste(clipboard, place, e.altKey);
      else if (mod && k === "i" && first && !isTrash)
        action = () => setInfo(first);
      else if (
        mod &&
        k === "d" &&
        first &&
        !scopeRoot &&
        !isTrash &&
        selected.every(
          (f) => rights(f.source).create && rights(f.source).download,
        )
      )
        action = () => void duplicate(selected);
      else if (mod && (k === "backspace" || k === "delete") && !isTrash)
        action = () => remove(selected);
      else if (mod && k === "arrowup" && isFolder)
        action = () =>
          navigate(
            place.path === "/"
              ? { ...place, kind: "home" }
              : folder(place.source, parent(place.path)),
          );
      else if (mod && (k === "arrowdown" || k === "o") && first)
        action = () => open(first);
      else if (mod && k === "[") action = () => step(-1);
      else if (mod && k === "]") action = () => step(1);
      else if (mod && /^[1-4]$/.test(k) && !isTrash)
        action = () => changeView(views[Number(k) - 1].view);
      else if (mod && e.altKey && k === "p") action = togglePath;
      else if (!mod && k === "enter" && first && writable(first))
        action = () =>
          selected.length === 1
            ? setRename(first)
            : selected.every(writable) && setBatch([...selected]);
      else if (
        !mod &&
        k === " " &&
        !isTrash &&
        (first || (tab.view === "gallery" && rows[0]))
      )
        action = () => showQuick(first || rows[0]);
      else if (k === "escape")
        action = () => {
          choose([]);
          setSearchOpen(false);
          setSearch("");
          setError("");
        };
      else if (!mod && k.startsWith("arrow") && rows.length) {
        action = () => {
          if (
            tab.view === "columns" &&
            first?.type === "directory" &&
            k === "arrowright"
          ) {
            open(first);
            return;
          }
          if (
            tab.view === "columns" &&
            isFolder &&
            k === "arrowleft" &&
            place.path !== "/"
          ) {
            navigate(folder(place.source, parent(place.path)));
            return;
          }
          if (
            tab.view === "list" &&
            first &&
            ["arrowright", "arrowleft"].includes(k)
          ) {
            const row = Array.from(
              browser.current?.querySelectorAll<HTMLElement>(
                "[data-finder-key]",
              ) || [],
            ).find((el) => el.dataset.finderKey === itemKey(first));
            row
              ?.querySelector<HTMLButtonElement>(
                k === "arrowright"
                  ? 'button[aria-label^="展開 "]'
                  : 'button[aria-label^="收合 "]',
              )
              ?.click();
            return;
          }
          const focus = selected.at(-1),
            index = focus
              ? rows.findIndex((v) => itemKey(v) === itemKey(focus))
              : -1,
            columns =
              tab.view === "grid"
                ? Math.max(
                    1,
                    Math.floor(
                      ((browser.current?.clientWidth || 800) - 24) / 112,
                    ),
                  )
                : 1;
          const delta =
            k === "arrowright"
              ? 1
              : k === "arrowleft"
                ? -1
                : k === "arrowdown"
                  ? columns
                  : -columns;
          const next =
            rows[
              Math.max(
                0,
                Math.min(rows.length - 1, index < 0 ? 0 : index + delta),
              )
            ];
          if (e.shiftKey) {
            const start = rows.findIndex((v) => itemKey(v) === anchor.current);
            if (start < 0) anchor.current = itemKey(focus ?? next);
            setSelection(
              start < 0
                ? [next]
                : rows.slice(
                    Math.min(start, rows.indexOf(next)),
                    Math.max(start, rows.indexOf(next)) + 1,
                  ),
            );
          } else {
            choose([next]);
            anchor.current = itemKey(next);
          }
          requestAnimationFrame(() =>
            Array.from(
              browser.current?.querySelectorAll<HTMLElement>(
                "[data-finder-key]",
              ) || [],
            )
              .find((el) => el.dataset.finderKey === itemKey(next))
              ?.scrollIntoView({ block: "nearest", inline: "nearest" }),
          );
        };
      }
      if (
        !action &&
        !mod &&
        !e.altKey &&
        k.length === 1 &&
        k !== " " &&
        rows.length
      ) {
        const now = performance.now();
        const text =
          now - typed.current.time < 800 ? typed.current.text + k : k;
        typed.current = { time: now, text };
        const match = rows.find((f) =>
          f.name.toLocaleLowerCase().startsWith(text),
        );
        if (match)
          action = () => {
            choose([match]);
            anchor.current = itemKey(match);
            const pane =
              browser.current?.querySelector<HTMLElement>(".scroll-pane");
            if (pane && rows.length > 250) {
              const i = rows.indexOf(match);
              pane.scrollTop =
                tab.view === "grid"
                  ? Math.floor(
                      i /
                        Math.max(1, Math.floor((pane.clientWidth - 24) / 112)),
                    ) * 98
                  : i * (device === "desktop" ? 20 : 44);
            }
            requestAnimationFrame(() =>
              Array.from(
                browser.current?.querySelectorAll<HTMLElement>(
                  "[data-finder-key]",
                ) || [],
              )
                .find((el) => el.dataset.finderKey === itemKey(match))
                ?.scrollIntoView({ block: "nearest" }),
            );
          };
      }
      if (action) {
        e.preventDefault();
        action();
      }
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  });
  function resizeSidebar(e: React.PointerEvent) {
    if (innerWidth < 720) return;
    e.preventDefault();
    const start = e.clientX;
    const startWidth = width ?? e.currentTarget.parentElement
      ?.querySelector(".finder-sidebar")?.getBoundingClientRect().width ?? 205;
    let w = startWidth;
    const move = (ev: globalThis.PointerEvent) => {
      w = Math.max(140, Math.min(330, startWidth + ev.clientX - start));
      setWidth(w);
    };
    const end = () => {
      window.removeEventListener("pointermove", move);
      localStorage.setItem("finder-sidebar-width", String(w));
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", end, { once: true });
  }
  return (
    <div
      className="finder-desktop"
      data-device={device}
      data-input={touch ? "touch" : "mouse"}
    >
      {artwork && <FileDragPreview artwork={artwork} node={dragPreview} />}
      <div
        className="finder-tab-bar"
        hidden={tabs.length === 1 && !showTabs}
        inert={!!activeDocument || !!accountPanel}
      >
        <div className="finder-tabs" role="tablist" aria-label="Finder 分頁">
          {tabs.map((t) => (
            <DropTab
              key={t.id}
              id={t.id}
              title={titleFor(t.history[t.index], user.username)}
              active={t.id === tab.id}
              select={() => activate(t)}
              close={() => closeTab(t.id)}
              canClose={tabs.length > 1 && t.id === tab.id}
              drop={(e) => drop(e, t.history[t.index])}
            />
          ))}
        </div>
      </div>
      <div
        className="desktop-workarea"
        style={width === null ? undefined : { "--side-width": width + "px" } as CSSProperties}
      >
        <div
          data-device={device}
          data-input={touch ? "touch" : "mouse"}
          className={"finder-window" + (sidebar ? " has-sidebar" : "")}
          inert={!!accountPanel || !!activeDocument}
        >
          {sidebar && (
            <>
              <Sidebar
                user={user}
                place={place}
                marks={library.marks}
                go={navigate}
                drop={drop}
                openMenu={(f, x, y) => openMenu(x, y, f)}
              />
              <div className="sidebar-splitter" onPointerDown={resizeSidebar} />
              <button
                className="sidebar-overlay"
                aria-label="收起側邊欄"
                onClick={() => setSidebar(false)}
              />
            </>
          )}
          <main className="finder-main">
            <Toolbar
              transfers={<CopyButton copies={copies} />}
              account={
                <AccountMenu
                  username={user.username}
                  open={accountMenu}
                  setOpen={setAccountMenu}
                  choose={(choice) => {
                    if (choice === "登出") {
                      void logout();
                    } else setAccountPanel(choice);
                  }}
                />
              }
              title={searching ? "搜尋「" + search + "」" : title}
              view={tab.view}
              changeView={changeView}
              back={tab.index > 0 ? () => step(-1) : undefined}
              forward={
                tab.index < tab.history.length - 1 ? () => step(1) : undefined
              }
              menu={(type, x, y) =>
                setMenu({
                  type,
                  x,
                  y,
                  files: type === "actions" ? selected : [],
                })
              }
              share={
                selected.length === 1 && shareable(first)
                  ? () => setDialog({ action: "share", file: first })
                  : undefined
              }
              tags={
                selected.length === 1 && writable(first)
                  ? () => showTags(first)
                  : undefined
              }
              search={search}
              setSearch={setSearch}
              activeSearch={searchOpen}
              openSearch={() => setSearchOpen(true)}
              closeSearch={() => {
                setSearchOpen(false);
                setSearch("");
              }}
              labels={labels}
              toggleSidebar={() => setSidebar(!sidebar)}
              trash={isTrash}
            />
            {touchSelecting && (
              <div className="scope-bar touch-selection">
                <span>
                  {selected.length
                    ? "已選取 " + selected.length + " 個項目"
                    : "選取項目"}
                </span>
                <button
                  onClick={() => {
                    setTouchSelecting(false);
                    choose([]);
                  }}
                >
                  完成選取
                </button>
              </div>
            )}
            {searchOpen && (
              <div className="scope-bar">
                <b>搜尋範圍</b>
                <button
                  aria-pressed={allSources}
                  onClick={() => setAllSources(true)}
                >
                  此伺服器
                </button>
                <button
                  aria-pressed={!allSources}
                  onClick={() => setAllSources(false)}
                >
                  「{title}」
                </button>
              </div>
            )}
            {(error || placeError) && (
              <div className="finder-notice" role="alert">
                {error || placeError}
                <button
                  onClick={() => {
                    setError("");
                    refresh();
                  }}
                  aria-label="關閉訊息"
                >
                  ×
                </button>
              </div>
            )}
            <div
              className="browser"
              role="tabpanel"
              id={"finder-panel-" + tab.id}
              ref={browser}
              tabIndex={-1}
              aria-label={title}
              aria-busy={busy || current.loading}
              onContextMenu={(e) => {
                const target = e.target as Element;
                if (target.closest(nativeGestureTarget)) return;
                e.preventDefault();
                if (current.denied) return;
                openMenu(
                  e.clientX, e.clientY, undefined, columnDestination(target),
                );
              }}
              onClick={(e) => {
                if (
                  !e.metaKey && !e.ctrlKey && !e.shiftKey &&
                  !(e.target as Element).closest(
                    "[data-finder-item]," + nativeGestureTarget,
                  )
                )
                  choose([]);
              }}
              onPointerDownCapture={(e) => {
                dragOrigin.current = null;
                e.currentTarget.draggable = false;
              }}
              onDragStart={(e) => {
                if (e.target === e.currentTarget) drag(e);
                else if (!(e.target as Element).closest(nativeGestureTarget))
                  e.preventDefault();
              }}
              onDragOver={(e) => {
                const effect = dropEffect(
                  e, columnDestination(e.target as Element) ?? place,
                );
                if (effect) {
                  e.preventDefault();
                  e.dataTransfer.dropEffect = effect;
                }
              }}
              onDrop={(e) =>
                drop(e, columnDestination(e.target as Element) ?? place)
              }
            >
              {current.denied ? (
                copies.open && <div className="copy-pane-alternate scroll-pane"><CopyPanel copies={copies} /></div>
              ) : isTrash ||
              searching ||
              tab.view === "list" ||
              (!isFolder && tab.view === "columns") ? (
                <ListView
                  key={tab.id + placeKey(place)}
                  rows={rows}
                  a={actions}
                  sorting={sorting}
                  store={store}
                  revision={revision}
                  trash={isTrash}
                  extraLocation={searching || (!isFolder && !isTrash)}
                  transfers={copies.open ? <CopyPanel copies={copies} /> : undefined}
                />
              ) : tab.view === "columns" ? (
                <>
                  {copies.open && <div className="copy-pane-alternate"><CopyPanel copies={copies} /></div>}
                  <ColumnsView
                    p={place}
                    rows={rows}
                    store={store}
                    revision={revision}
                    a={actions}
                    sorting={sorting}
                  />
                </>
              ) : tab.view === "gallery" ? (
                <>
                  {copies.open && <div className="copy-pane-alternate"><CopyPanel copies={copies} /></div>}
                  <GalleryView rows={rows} a={actions} />
                </>
              ) : (
                <IconView
                  key={tab.id + placeKey(place)}
                  rows={rows}
                  a={actions}
                  group={group}
                  transfers={copies.open ? <CopyPanel copies={copies} /> : undefined}
                />
              )}
            </div>
            <footer className="finder-footer">
              {showPath && isFolder && (
                <div className="finder-path" aria-label="路徑列">
                  {[place.source, ...place.path.split("/").filter(Boolean)].map(
                    (v, i, parts) => (
                      <span key={i}>
                        {i > 0 && <SymbolIcon name="next" size={10} />}
                        <button
                          onClick={() =>
                            navigate(
                              folder(
                                place.source,
                                "/" + parts.slice(1, i + 1).join("/"),
                              ),
                            )
                          }
                        >
                          {v}
                        </button>
                      </span>
                    ),
                  )}
                </div>
              )}
              <div className="finder-status" role="status">
                {busy
                  ? "處理中⋯"
                  : selected.length
                    ? "已選取 " +
                      selected.length +
                      " 個項目（共 " +
                      rows.length +
                      " 個）"
                    : rows.length + " 個項目"}
              </div>
            </footer>
          </main>
          <input
            hidden
            type="file"
            multiple
            ref={uploadInput}
            onChange={(e) => {
              void upload(
                Array.from(e.currentTarget.files || []),
                uploadAt.current || place,
              );
              uploadAt.current = null;
              e.currentTarget.value = "";
            }}
          />
          {menu && (
            <ContextMenu
              x={menu.x}
              y={menu.y}
              entries={menuEntries(menu)}
              touch={touch}
              onClose={() => setMenu(null)}
              tag={(tag) => void tagItems(menu.files, tag)}
            />
          )}
          {quick && isArchive(quick) ? (
            <ArchivePreview
              key={itemKey(quick)}
              file={quick}
              close={() => setQuick(null)}
              step={nextPreview}
              actions={extractionActions(quick)}
              allowed={!!rights(quick.source).download}
            />
          ) : quick && (
            <QuickLook
              file={quick}
              close={() => setQuick(null)}
              openDocument={
                quick.type !== "directory"
                  ? () => openDocument(quick)
                  : undefined
              }
              step={nextPreview}
              mobile={device !== "desktop" || touch}
              index={previewIndex}
              total={sequence.length}
              share={
                shareable(quick)
                  ? () => {
                      setDialog({ action: "share", file: quick });
                      setQuick(null);
                    }
                  : undefined
              }
              download={!!rights(quick.source).download}
            />
          )}
          {info && (
            <Info
              file={info}
              user={user.username}
              canWrite={writable(info)}
              mark={library.map.get(itemKey(info))}
              onTags={() => {
                setInfo(null);
                showTags(info);
              }}
              onRename={() => {
                setInfo(null);
                setRename(info);
              }}
              close={() => setInfo(null)}
            />
          )}
          {batch && (
            <BatchRename
              submit={async (items) => {
                await copies.submit("rename", items);
              }}
              files={batch}
              close={() => setBatch(null)}
              changed={() => {
                choose([]);
                refresh();
              }}
            />
          )}
          {dialog?.action === "extract" ? (
            <ArchiveDestination
              file={dialog.file}
              sources={destinationSources([dialog.file], false)}
              store={store}
              revision={revision}
              close={() => setDialog(null)}
              submit={async (destination) => {
                await extract(dialog.file, destination);
                setDialog(null);
                setQuick(null);
                refresh();
              }}
            />
          ) : dialog && (
            <FinderDialog
              key={dialog.action + dialog.file?.path}
              spec={dialog}
              sources={
                dialog.action === "go"
                  ? sources
                  : dialog.action === "copy" || dialog.action === "move"
                    ? destinationSources(dialog.files ?? [], dialog.action === "move")
                    : sources.filter((s) => rights(s).create)
              }
              source={dialog.directory?.source || place.source}
              initialTags={
                dialog.file
                  ? library.map.get(itemKey(dialog.file))?.tags || []
                  : []
              }
              canUpload={!!dialog.file && !!rights(dialog.file.source).create}
              close={() => setDialog(null)}
              execute={execute}
            />
          )}
        </div>
        {activeDocument && (
          <button
            className="document-background"
            tabIndex={-1}
            aria-label="返回 Finder"
            onClick={minimizeDocument}
          />
        )}
        {documents.map((doc) => (
          <DocumentWindow
            key={doc.id}
            document={doc}
            active={activeDocument === doc.id}
            close={() => closeDocument(doc.id)}
            inspect={() => {
              minimizeDocument();
              showQuick(doc.file);
            }}
          />
        ))}
        <FinderDock
          tabs={tabs.map((t) => ({
            id: t.id,
            title: titleFor(t.history[t.index], user.username),
            place: t.history[t.index],
          }))}
          newTab={newFinderTab}
          disabled={!!(quick || dialog || info || batch || accountPanel)}
          documents={documents}
          activeTab={tab.id}
          activeDocument={activeDocument}
          selectTab={(id, focus) => {
            const next = tabs.find((t) => t.id === id);
            if (!next) return;
            if (next.id !== tab.id) activate(next);
            setActiveDocument(null);
            if (focus)
              requestAnimationFrame(() =>
                browser.current?.focus({ preventScroll: true }),
              );
          }}
          dropEffect={dropEffect}
          drop={drop}
          restore={setActiveDocument}
          close={closeDocument}
        />
      </div>
      {accountPanel === "設定" && (
        <FinderSettings
          user={user}
          close={closeAccountPanel}
          hidden={hidden}
          toggleHidden={toggleHidden}
        />
      )}
      {(accountPanel === "帳號" || accountPanel === "MCP") && (
        <AccountSheet close={closeAccountPanel}>
          <WebAccountPanel
            user={user}
            openMCP={accountPanel === "MCP"}
            onSessionChanged={onSessionChanged}
            switchAccount={switchAccount}
          />
        </AccountSheet>
      )}
    </div>
  );
}
