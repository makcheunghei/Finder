import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type DragEvent,
  type MouseEvent,
  type PointerEvent,
  type ReactNode,
} from "react";
import { formatSize, parent } from "./api";
import { FileIcon, SymbolIcon } from "./NativeIcon";
import { FinderThumbnail } from "./FinderThumbnail";
import { Details, FileContents } from "./FinderPanels";
import { fileElements, useMarquee } from "./file-marquee";
import { nativeGestureTarget } from "./finder-input";
import {
  dateText,
  Directories,
  folder,
  itemKey,
  kind,
  order,
  tagColors,
  useDirectory,
  type FileRef,
  type Mark,
  type Place,
  type Sort,
} from "./finder-data";

export type ViewActions = {
  selected: FileRef[];
  selectedKeys: Set<string>;
  refreshing: boolean;
  originChanging: (file: FileRef) => boolean;
  touch: boolean;
  mobile: boolean;
  scope: string;
  tap: (file: FileRef, e: MouseEvent, selectOnly?: boolean) => boolean;
  rename: FileRef | null;
  commitName: (f: FileRef, s: string) => Promise<boolean>;
  cancelName: () => void;
  select: (f: FileRef, e: MouseEvent, group: FileRef[]) => void;
  choose: (files: FileRef[]) => void;
  open: (f: FileRef) => void;
  menu: (x: number, y: number, f?: FileRef) => void;
  prepareDrag: (file: FileRef, item: HTMLElement, pointer: globalThis.PointerEvent) => void;
  drop: (e: DragEvent, p: Place) => void;
  navigate: (p: Place, select?: FileRef[]) => void;
  tags: (f: FileRef) => void;
  marks: Map<string, Mark>;
};
type SortSettings = {
  sort: Sort;
  desc: boolean;
  group: string;
  changeSort: (s: Sort) => void;
};
function Renaming({ file, a }: { file: FileRef; a: ViewActions }) {
  const ref = useRef<HTMLInputElement>(null),
    ending = useRef(false);
  useLayoutEffect(() => {
    const input = ref.current;
    if (!input) return;
    input.focus();
    const ext = file.name.lastIndexOf(".");
    input.setSelectionRange(
      0,
      ext > 0 && file.type !== "directory" ? ext : file.name.length,
    );
  }, [file]);
  const commit = async () => {
    if (ending.current || !ref.current) return;
    ending.current = true;
    const ok = await a.commitName(file, ref.current.value);
    if (!ok) {
      ending.current = false;
      ref.current?.focus();
    }
  };
  return (
    <input
      ref={ref}
      className="inline-name"
      aria-label="名稱"
      defaultValue={file.name}
      onClick={(e) => e.stopPropagation()}
      onDoubleClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
      onBlur={() => void commit()}
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.nativeEvent.isComposing || e.keyCode === 229) return;
        if (e.key === "Enter") {
          e.preventDefault();
          void commit();
        }
        if (e.key === "Escape") {
          e.preventDefault();
          ending.current = true;
          a.cancelName();
        }
      }}
    />
  );
}
function Name({ file, a }: { file: FileRef; a: ViewActions }) {
  return a.rename && itemKey(a.rename) === itemKey(file) ? (
    <Renaming file={file} a={a} />
  ) : (
    <span className="filename">{file.name}</span>
  );
}
function Dots({ item, a }: { item: FileRef; a: ViewActions }) {
  const tags = a.marks.get(itemKey(item))?.tags || [];
  return tags.length ? (
    <span className="tag-dots" title={tags.join("、")}>
      {tags.slice(0, 3).map((t) => (
        <i key={t} style={{ background: tagColors[t] || "var(--muted)" }} />
      ))}
    </span>
  ) : null;
}
function nativeItemClick(e: MouseEvent) {
  return (e.target as Element).closest(nativeGestureTarget) ||
    // WebKit can emit a compatibility click after a Mac Control-click menu.
    (e.ctrlKey && !e.metaKey && navigator.platform.startsWith("Mac"));
}

function targetEvents(
  file: FileRef,
  a: ViewActions,
  group: FileRef[],
  selectOnly = false,
) {
  const editing = a.rename && itemKey(a.rename) === itemKey(file);
  return {
    ref: (el: HTMLElement | null) => {
      if (el) fileElements.set(el, file);
    },
    "data-finder-key": itemKey(file),
    "data-finder-item": file.name,
    "data-drop-source": !file.trashId && file.type === "directory" ? file.source : undefined,
    "data-drop-path": !file.trashId && file.type === "directory" ? file.path : undefined,
    "aria-selected": a.selectedKeys.has(itemKey(file)),
    tabIndex: -1,
    onPointerDown: (e: PointerEvent<HTMLElement>) => {
      if (
        !editing &&
        e.isPrimary &&
        (e.pointerType === "mouse" || (e.target as Element).closest("[data-drag-handle]")) &&
        e.button === 0 &&
        !(e.target as Element).closest(nativeGestureTarget)
      ) {
        a.prepareDrag(file, e.currentTarget, e.nativeEvent);
      }
    },
    onDragOver: (e: DragEvent) => {
      if (file.type === "directory" && !file.trashId) {
        e.preventDefault();
        e.stopPropagation();
        e.currentTarget.classList.add("drop-target");
      }
    },
    onDragLeave: (e: DragEvent) =>
      e.currentTarget.classList.remove("drop-target"),
    onDrop: (e: DragEvent) => {
      e.currentTarget.classList.remove("drop-target");
      if (file.type === "directory" && !file.trashId) {
        e.stopPropagation();
        a.drop(e, folder(file.source, file.path));
      }
    },
    onClick: (e: MouseEvent) => {
      if (!editing && !nativeItemClick(e) && !a.tap(file, e, selectOnly))
        a.select(file, e, group);
    },
    onDoubleClick: (e: MouseEvent) => {
      if (!editing && !a.touch && !e.metaKey && !e.ctrlKey && !e.shiftKey &&
          !(e.target as Element).closest(nativeGestureTarget)) {
        e.preventDefault();
        a.open(file);
      }
    },
    onContextMenu: (e: MouseEvent) => {
      if ((e.target as Element).closest(nativeGestureTarget)) return;
      e.preventDefault();
      e.stopPropagation();
      a.menu(e.clientX, e.clientY, file);
    },
  };
}
function groupName(file: FileRef, by: string) {
  if (by === "kind") return kind(file);
  if (by === "source") return file.source;
  if (by === "date") return dateText(file.modified).split(" ")[0];
  return "";
}
function useViewport(hasPrefix = false) {
  const ref = useRef<HTMLDivElement>(null);
  const prefixRef = useRef<HTMLDivElement>(null);
  const [size, setSize] = useState({ width: 800, height: 400, prefixHeight: 0 });
  useLayoutEffect(() => {
    if (!ref.current) return;
    const el = ref.current;
    let frame = 0;
    const sizeNow = () => {
      const width = el.clientWidth,
        height = el.clientHeight,
        prefixHeight = prefixRef.current?.offsetHeight ?? 0;
      setSize((old) =>
        old.width === width && old.height === height && old.prefixHeight === prefixHeight
          ? old : { width, height, prefixHeight },
      );
    };
    sizeNow();
    const obs = new ResizeObserver(() => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(sizeNow);
    });
    obs.observe(el);
    if (prefixRef.current) {
      obs.observe(prefixRef.current);
      el.scrollTop = 0;
    }
    return () => {
      cancelAnimationFrame(frame);
      obs.disconnect();
    };
  }, [hasPrefix]);
  return { ref, prefixRef, ...size };
}

export function ListView({
  rows,
  a,
  sorting,
  store,
  revision,
  trash = false,
  extraLocation = false,
  transfers,
}: {
  rows: FileRef[];
  a: ViewActions;
  sorting: SortSettings;
  store: Directories;
  revision: number;
  trash?: boolean;
  extraLocation?: boolean;
  transfers?: ReactNode;
}) {
  const { ref, prefixRef, width, height, prefixHeight } = useViewport(!!transfers),
    [top, setTop] = useState(0),
    [expanded, setExpanded] = useState(new Map<string, FileRef[]>()),
    [treeError, setTreeError] = useState("");
  const [widths, setWidths] = useState<number[] | null>(null);
  const visible = useMemo(() => {
    const out: { file?: FileRef; depth: number; group?: string }[] = [];
    let last = "";
    function append(items: FileRef[], depth: number) {
      for (const f of items) {
        const label = depth === 0 ? groupName(f, sorting.group) : "";
        if (label && label !== last) {
          last = label;
          out.push({ depth: 0, group: label });
        }
        out.push({ file: f, depth });
        const kids = expanded.get(itemKey(f));
        if (kids) append(order(kids, sorting.sort, sorting.desc), depth + 1);
      }
    }
    append(rows, 0);
    return out;
  }, [rows, expanded, sorting.sort, sorting.desc, sorting.group]);
  const openFolders = useEffectEvent(() => Array.from(expanded.keys()));
  useEffect(() => {
    let live = true;
    for (const key of openFolders()) {
      const [source, path] = JSON.parse(key) as [string, string];
      store
        .read(source, path)
        .then((kids) => {
          if (live)
            setExpanded((current) =>
              current.has(key) ? new Map(current).set(key, kids) : current,
            );
        })
        .catch(() => {
          if (live)
            setExpanded((current) => {
              const next = new Map(current);
              next.delete(key);
              return next;
            });
        });
    }
    return () => {
      live = false;
    };
  }, [revision, store]);
  const all = useMemo(
    () => visible.flatMap((r) => (r.file ? [r.file] : [])),
    [visible],
  );
  const cols = trash
    ? ["名稱", "原位置", "刪除日期", "大小"]
    : ["名稱", "修改日期", "大小", extraLocation ? "位置" : "種類"];
  const sortKeys: Sort[] = ["name", "modified", "size", "kind"];
  const rowHeight = a.mobile ? 44 : 40;
  const headerHeight = trash ? 32 : 29.5;
  const headerOffset = 20 + prefixHeight + headerHeight;
  const kindWidth = Math.max(90, Math.min(200, (width - 40) * .23));
  const limited = visible.length > 250,
    first = limited ? Math.max(0, Math.floor((top - headerOffset) / rowHeight) - 10) : 0,
    last = limited
      ? Math.min(visible.length, first + Math.ceil(height / rowHeight) + 23)
      : visible.length;
  const marqueeItems = useMemo(() =>
    limited ? { rows: visible.map((entry) => entry.file), columns: 1, rowHeight } : undefined,
    [limited, visible, rowHeight],
  );
  const { pointerDown, marquee } = useMarquee(a.selected, a.choose, a.scope, marqueeItems);
  const blanks = Math.max(
    0,
    Math.ceil((height - 28) / rowHeight) - visible.length,
  );
  async function expand(file: FileRef) {
    const key = itemKey(file);
    if (expanded.has(key)) {
      setExpanded((m) => {
        const n = new Map(m);
        n.delete(key);
        return n;
      });
      return;
    }
    try {
      const kids = await store.read(file.source, file.path);
      setExpanded((m) => new Map(m).set(key, kids));
      setTreeError("");
    } catch (e) {
      setTreeError((e as Error).message);
    }
  }
  function resize(e: PointerEvent, i: number) {
    e.preventDefault();
    e.stopPropagation();
    const th = e.currentTarget.closest("tr")!;
    const sizes = [...th.children].map((c) => c.getBoundingClientRect().width);
    const start = e.clientX;
    const move = (ev: globalThis.PointerEvent) => {
      const updated = [...sizes];
      const next = Math.max(
        58,
        Math.min(sizes[i] + sizes[i + 1] - 58, sizes[i] + ev.clientX - start),
      );
      updated[i] = next;
      updated[i + 1] = sizes[i] + sizes[i + 1] - next;
      setWidths(updated);
    };
    const stop = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", stop);
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", stop, { once: true });
  }
  return (
    <div
      className={"finder-list scroll-pane" + (trash ? "" : " standard-list")}
      ref={ref}
      onPointerDown={pointerDown}
      onScroll={(e) => {
        if (limited) setTop(e.currentTarget.scrollTop);
      }}
    >
      {transfers && <div className="copy-pane-prefix" ref={prefixRef}>{transfers}</div>}
      {treeError && <p role="alert">{treeError}</p>}
      <table>
        <colgroup>
          {cols.map((c, i) => (
            <col
              key={c}
              style={{
                width: widths ? widths[i] : (trash
                  ? ["46%", "24.5%", "13%", "16.5%"]
                  : [undefined, 160, 92, kindWidth + 8])[i],
              }}
            />
          ))}
        </colgroup>
        <thead>
          <tr>
            {cols.map((c, i) => (
              <th
                key={c}
                aria-sort={
                  !trash && sorting.sort === sortKeys[i]
                    ? sorting.desc
                      ? "descending"
                      : "ascending"
                    : undefined
                }
              >
                <button
                  onClick={() => !trash && sorting.changeSort(sortKeys[i])}
                >
                  <span data-proof-id={i === 0 ? "list-header-name" : c === "種類" ? "list-header-kind" : undefined}>{c}</span>
                  {!trash && sorting.sort === sortKeys[i] && (
                    <SymbolIcon name={sorting.desc ? "down" : "up"} size={10} />
                  )}
                </button>
                {i < 3 && (
                  <i
                    className="column-grip"
                    onPointerDown={(e) => resize(e, i)}
                  />
                )}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {first > 0 && (
            <tr className="virtual-space" aria-hidden="true">
              <td colSpan={4} style={{ height: first * rowHeight }} />
            </tr>
          )}
          {visible.slice(first, last).map((r, i) => {
            if (!r.file)
              return (
                <tr key={"group" + i} className="group-row">
                  <td colSpan={4}>{r.group}</td>
                </tr>
              );
            const f = r.file;
            return (
              <tr
                key={itemKey(f)}
                {...targetEvents(f, a, all)}
                data-marquee-index={limited ? first + i : undefined}
                className={(first + i) % 2 ? "alternate" : ""}
              >
                <td>
                  <div
                    className="list-name"
                    style={{ "--list-indent": 8 + r.depth * 15 + "px" } as CSSProperties}
                  >
                    {f.type === "directory" && !trash ? (
                      <button
                        className="disclosure"
                        aria-label={
                          (expanded.has(itemKey(f)) ? "收合 " : "展開 ") +
                          f.name
                        }
                        onClick={(e) => {
                          e.stopPropagation();
                          void expand(f);
                        }}
                      >
                        <SymbolIcon
                          name={expanded.has(itemKey(f)) ? "down" : "next"}
                          size={11}
                        />
                      </button>
                    ) : (
                      <span className="twisty-gap" />
                    )}
                    <span data-drag-handle><FinderThumbnail file={f} size={26} /></span>
                    <Name file={f} a={a} />
                    <Dots item={f} a={a} />
                  </div>
                </td>
                <td>{trash ? f.source + f.path : dateText(f.modified)}</td>
                <td className="size-cell">
                  {trash
                    ? dateText(f.deletedAt)
                    : f.type === "directory"
                      ? "--"
                      : formatSize(f.size)}
                </td>
                <td>
                  {trash
                    ? formatSize(f.size)
                    : extraLocation
                      ? f.source + parent(f.path)
                      : kind(f)}
                </td>
              </tr>
            );
          })}
          {last < visible.length && (
            <tr className="virtual-space" aria-hidden="true">
              <td
                colSpan={4}
                style={{ height: (visible.length - last) * rowHeight }}
              />
            </tr>
          )}
          {Array.from({ length: blanks }, (_, i) => (
            <tr
              key={"blank" + i}
              aria-hidden="true"
              className={
                "blank " + ((i + visible.length) % 2 ? "alternate" : "")
              }
            >
              <td colSpan={4} />
            </tr>
          ))}
        </tbody>
      </table>
      {marquee}
    </div>
  );
}

export function IconView({
  rows,
  a,
  group,
  transfers,
}: {
  rows: FileRef[];
  a: ViewActions;
  group: string;
  transfers?: ReactNode;
}) {
  const { ref, prefixRef, width, height, prefixHeight } = useViewport(!!transfers);
  const [top, setTop] = useState(0);
  const gap = 12;
  const rowHeight = 107 + gap;
  const cols = Math.max(1, Math.min(8, Math.floor((width - 40 + gap) / (118 + gap))));
  const limited = !group && rows.length > 250;
  const first = limited ? Math.max(0, Math.floor((top - 20 - prefixHeight) / rowHeight) - 2) * cols : 0,
    last = limited
      ? Math.min(rows.length, first + (Math.ceil(height / rowHeight) + 5) * cols)
      : rows.length;
  const marqueeItems = useMemo(() =>
    limited ? { rows, columns: cols, rowHeight, rowGap: gap, columnGap: gap } : undefined,
    [limited, rows, cols, rowHeight],
  );
  const { pointerDown, marquee } = useMarquee(a.selected, a.choose, a.scope, marqueeItems);
  const groups = useMemo(() => {
    if (!group) return [["", rows.slice(first, last)]] as [string, FileRef[]][];
    const map = new Map<string, FileRef[]>();
    for (const f of rows) {
      const label = groupName(f, group);
      if (!map.has(label)) map.set(label, []);
      map.get(label)!.push(f);
    }
    return [...map];
  }, [rows, group, first, last]);
  return (
    <div
      className="finder-icons scroll-pane"
      ref={ref}
      onScroll={(e) => {
        if (limited) setTop(e.currentTarget.scrollTop);
      }}
      onPointerDown={pointerDown}
    >
      {transfers && <div className="copy-pane-prefix" ref={prefixRef}>{transfers}</div>}
      {limited && <div style={{ height: Math.floor(first / cols) * rowHeight }} />}
      {groups.map(([label, files]) => (
        <section key={label}>
          {label && <h3>{label}</h3>}
          <div className="icon-cells" style={{ gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}>
            {files.map((f, i) => (
              <div
                key={itemKey(f)}
                role="button"
                aria-label={f.name}
                {...targetEvents(f, a, rows)}
                data-marquee-index={limited ? first + i : undefined}
                className="icon-cell"
              >
                <span className="icon-back" data-drag-handle>
                  <FinderThumbnail
                    file={f}
                    size={64}
                    suspended={a.refreshing || a.originChanging(f)}
                  />
                </span>
                <span className="icon-title">
                  <Name file={f} a={a} />
                  <Dots item={f} a={a} />
                </span>
              </div>
            ))}
          </div>
        </section>
      ))}
      {limited && (
        <div style={{ height: Math.ceil((rows.length - last) / cols) * rowHeight }} />
      )}
      {marquee}
    </div>
  );
}
function Column({
  p,
  child,
  store,
  revision,
  a,
  sorting,
  width,
}: {
  p: Place;
  child?: string;
  store: Directories;
  revision: number;
  a: ViewActions;
  sorting: SortSettings;
  width: number;
}) {
  const { rows, error } = useDirectory(store, p.source, p.path, revision),
    list = useMemo(
      () => order(rows, sorting.sort, sorting.desc),
      [rows, sorting.sort, sorting.desc],
    );
  return (
    <section
      className="finder-column"
      data-column-source={p.source}
      data-column-path={p.path}
      style={{ width }}
      aria-label={p.source + p.path}
    >
      {error && <p role="alert">{error}</p>}
      {list.map((f) => {
        const events = targetEvents(f, a, list);
        return (
          <div
            key={itemKey(f)}
            role="option"
            {...events}
            className={"column-row" + (child === f.path ? " ancestor" : "")}
            onClick={(e) => {
              if (
                nativeItemClick(e) ||
                (a.rename && itemKey(a.rename) === itemKey(f)) ||
                a.tap(f, e)
              ) return;
              if (e.metaKey || e.ctrlKey || e.shiftKey) {
                a.select(f, e, list);
                return;
              }
              if (f.type === "directory") {
                a.navigate(folder(f.source, f.path), [f]);
              } else if (child) {
                a.navigate(p, [f]);
              } else a.choose([f]);
            }}
          >
            <span data-drag-handle><FileIcon item={f} size={16} /></span>
            <Name file={f} a={a} />
            <Dots item={f} a={a} />
            {f.type === "directory" && <SymbolIcon name="next" size={10} />}
          </div>
        );
      })}
    </section>
  );
}
export function ColumnsView({
  p,
  rows,
  store,
  revision,
  a,
  sorting,
}: {
  p: Place;
  rows: FileRef[];
  store: Directories;
  revision: number;
  a: ViewActions;
  sorting: SortSettings;
}) {
  const container = useRef<HTMLDivElement>(null),
    [width, setWidth] = useState(245);
  const { pointerDown, marquee } = useMarquee(a.selected, a.choose, a.scope);
  const paths = ["/"];
  for (const seg of p.path.split("/").filter(Boolean))
    paths.push(paths.at(-1) === "/" ? "/" + seg : paths.at(-1) + "/" + seg);
  const selected = a.selected.length === 1 ? a.selected[0] : undefined;
  const preview = selected && rows.find(
    (file) => file.type !== "directory" && itemKey(file) === itemKey(selected),
  );
  useLayoutEffect(() => {
    const c = container.current;
    if (c && !marquee) c.scrollLeft = c.scrollWidth - c.clientWidth;
  }, [p.path, p.source, preview?.path]);
  return (
    <div ref={container} className="finder-columns" onPointerDown={pointerDown}>
      {paths.map((path, i) => (
        <div key={p.source + path} className="column-wrap">
          <Column
            p={folder(p.source, path)}
            child={paths[i + 1]}
            store={store}
            revision={revision}
            a={a}
            sorting={sorting}
            width={width}
          />
          <i
            className="col-resize"
            onPointerDown={(e) => {
              const x = e.clientX;
              const change = (ev: globalThis.PointerEvent) =>
                setWidth(Math.max(145, Math.min(480, width + ev.clientX - x)));
              window.addEventListener("pointermove", change);
              window.addEventListener(
                "pointerup",
                () => window.removeEventListener("pointermove", change),
                { once: true },
              );
            }}
          />
        </div>
      ))}
      {preview && (
        <div className="column-preview">
          <div>
            <FileContents
              file={preview}
              blocked={a.originChanging(preview)}
              defer={a.refreshing}
            />
          </div>
          <Details
            file={preview}
            mark={a.marks.get(itemKey(preview))}
            onTags={() => a.tags(preview)}
          />
        </div>
      )}
      {marquee}
    </div>
  );
}
export function GalleryView({ rows, a }: { rows: FileRef[]; a: ViewActions }) {
  const selected = a.selected[0];
  const file =
    (selected && rows.find((row) => itemKey(row) === itemKey(selected))) ?? rows[0];
  const strip = useRef<HTMLDivElement>(null);
  const { pointerDown, marquee } = useMarquee(a.selected, a.choose, a.scope);
  useEffect(() => {
    if (!marquee && a.selected.length === 1)
      strip.current?.querySelector('[aria-selected="true"]')
        ?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [file?.path, a.selected.length]);
  if (!file)
    return <div className="blank-gallery" onPointerDown={pointerDown}>{marquee}</div>;
  const blocked = a.originChanging(file);
  return (
    <div className="finder-gallery" onPointerDown={pointerDown}>
      <div
        className="gallery-stage"
        onDoubleClick={() => {
          if (!a.touch && !blocked) a.open(file);
        }}
        onClick={(e) => {
          if (
            !blocked && !(e.target as Element).closest("button,a,audio,video,iframe") &&
            (e.target as Element).closest("[data-preview-content]")
          )
            a.tap(file, e);
        }}
      >
        <FileContents file={file} large blocked={blocked} defer={a.refreshing} />
      </div>
      <div className="gallery-strip" ref={strip}>
        {rows.map((f) => (
          <div
            key={itemKey(f)}
            title={f.name}
            aria-label={f.name}
            role="option"
            {...targetEvents(f, a, rows, true)}
          >
            <span data-drag-handle>
              <FinderThumbnail
                file={f}
                size={f.type.startsWith("image/") ? 50 : 48}
                suspended={a.refreshing || a.originChanging(f)}
              />
            </span>
          </div>
        ))}
      </div>
      {marquee}
      <Details
        file={file}
        mark={a.marks.get(itemKey(file))}
        onTags={blocked ? undefined : () => a.tags(file)}
        onMore={blocked ? undefined : (x, y) => a.menu(x, y, file)}
      />
    </div>
  );
}
