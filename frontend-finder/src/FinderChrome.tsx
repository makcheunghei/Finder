import {
  useEffect,
  useRef,
  useState,
  type DragEvent,
  type ReactNode,
} from "react";
import { Artwork, SymbolIcon, type Glyph } from "./NativeIcon";
import {
  colorTags,
  folder,
  tagColors,
  type FileRef,
  type Mark,
  type Place,
  type View,
} from "./finder-data";
import type { User } from "./api";
import { AccountAvatar } from "./AccountAvatar";

export const views: { view: View; label: string; glyph: Glyph }[] = [
  { view: "grid", label: "圖像顯示方式", glyph: "grid" },
  { view: "list", label: "列表顯示方式", glyph: "list" },
  { view: "columns", label: "直欄檢視", glyph: "columns" },
  { view: "gallery", label: "圖庫顯示方式", glyph: "gallery" },
];
type MenuPosition = (
  id: "actions" | "group" | "toolbar",
  x: number,
  y: number,
) => void;
function Tool({
  name,
  glyph,
  onClick,
  disabled,
  active,
  proofId,
}: {
  name: string;
  glyph: Glyph;
  onClick: (button: HTMLButtonElement) => void;
  disabled?: boolean;
  active?: boolean;
  proofId?: string;
}) {
  return (
    <button
      type="button"
      aria-label={name}
      aria-pressed={active}
      data-proof-id={proofId}
      title={name}
      disabled={disabled}
      onClick={(e) => onClick(e.currentTarget)}
    >
      <SymbolIcon name={glyph} size={23} />
    </button>
  );
}
function Cluster({
  name,
  children,
  css = "",
}: {
  name: string;
  children: ReactNode;
  css?: string;
}) {
  return (
    <div className={"tool-cluster " + css}>
      <div className="tool-capsule">{children}</div>
      <span aria-hidden="true">{name}</span>
    </div>
  );
}
export function Toolbar({
  transfers,
  account,
  title,
  view,
  changeView,
  back,
  forward,
  menu,
  share,
  tags,
  search,
  setSearch,
  activeSearch,
  closeSearch,
  openSearch,
  labels,
  toggleSidebar,
  trash,
}: {
  title: string;
  view: View;
  changeView: (v: View) => void;
  back?: () => void;
  forward?: () => void;
  menu: MenuPosition;
  share?: () => void;
  tags?: () => void;
  search: string;
  setSearch: (s: string) => void;
  activeSearch: boolean;
  closeSearch: () => void;
  openSearch: () => void;
  labels: boolean;
  toggleSidebar: () => void;
  trash: boolean;
  transfers: ReactNode;
  account: ReactNode;
}) {
  const setMenu =
    (type: "actions" | "group") => (button: HTMLButtonElement) => {
      const b = button.getBoundingClientRect();
      menu(type, b.left, b.bottom + 5);
    };
  return (
    <>
      <header
        className={"finder-bar " + (labels ? "with-labels" : "icons-only")}
        onContextMenu={(e) => {
          e.preventDefault();
          menu("toolbar", e.clientX, e.clientY);
        }}
      >
        <button
          className="compact-sidebar"
          title="側邊欄"
          aria-label="顯示側邊欄"
          onClick={toggleSidebar}
        >
          <SymbolIcon name="sidebar" size={21} />
        </button>
        <Cluster name="返回／前進" css="navigation-cluster">
          <Tool
            name="返回"
            glyph="back"
            onClick={() => back?.()}
            disabled={!back}
          />
          <Tool
            name="往前"
            glyph="next"
            onClick={() => forward?.()}
            disabled={!forward}
          />
        </Cluster>
        <h1>{title}</h1>
        <div className="toolbar-space" />
        <Cluster name="檔案工作" css="transfers-cluster">
          {transfers}
        </Cluster>
        {!trash && (
          <Cluster name="顯示方式" css="view-cluster">
            {views.map((v) => (
              <Tool
                key={v.view}
                name={v.label}
                glyph={v.glyph}
                active={view === v.view}
                proofId={"view-" + v.view}
                onClick={() => changeView(v.view)}
              />
            ))}
          </Cluster>
        )}
        {!trash && (
          <label className="compact-view-picker" title="顯示方式">
            <SymbolIcon
              name={views.find((v) => v.view === view)!.glyph}
              size={19}
            />
            <span>顯示方式</span>
            <select
              aria-label="顯示方式"
              value={view}
              onChange={(e) => changeView(e.target.value as View)}
            >
              {views.map((v) => (
                <option key={v.view} value={v.view}>
                  {v.label}
                </option>
              ))}
            </select>
          </label>
        )}
        {!trash && (
          <Cluster name="排序" css="group-cluster">
            <button
              aria-label="排序"
              title="排序及分組"
              onClick={(e) => setMenu("group")(e.currentTarget)}
            >
              <SymbolIcon name="group" size={22} />
              <SymbolIcon name="down" size={10} />
            </button>
          </Cluster>
        )}
        <Cluster name="分享" css="share-cluster">
          <Tool
            name="分享"
            glyph="share"
            disabled={!share}
            onClick={() => share?.()}
          />
        </Cluster>
        <Cluster name="標籤" css="tag-cluster">
          <Tool
            name="編輯標籤"
            glyph="tag"
            disabled={!tags}
            onClick={() => tags?.()}
          />
        </Cluster>
        <Cluster name="動作">
          <Tool name="動作" glyph="action" onClick={setMenu("actions")} />
        </Cluster>
        <Cluster name="搜尋">
          <Tool
            name="搜尋"
            glyph="search"
            active={activeSearch}
            onClick={activeSearch ? closeSearch : openSearch}
          />
        </Cluster>
        {account}
      </header>
      {activeSearch && (
        <div className="search-field finder-search-row">
          <SymbolIcon name="search" size={15} />
          <input
            autoFocus
            aria-label="搜尋"
            placeholder="搜尋"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape") {
                e.preventDefault();
                closeSearch();
              }
            }}
          />
          <button aria-label="結束搜尋" onClick={closeSearch}>
            <SymbolIcon name="stop" size={14} />
          </button>
        </div>
      )}
    </>
  );
}

type AccountAction = "帳號" | "設定" | "登出";
const accountActions: AccountAction[] = ["帳號", "設定", "登出"];

export function AccountMenu({
  username,
  open,
  setOpen,
  choose,
}: {
  username: string;
  open: boolean;
  setOpen: (open: boolean) => void;
  choose: (action: AccountAction) => void;
}) {
  const area = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!open) return;
    area.current
      ?.querySelector<HTMLButtonElement>('[role="menuitem"]')
      ?.focus();
    const outside = (e: PointerEvent) => {
      if (!area.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", outside);
    return () => document.removeEventListener("pointerdown", outside);
  }, [open, setOpen]);
  return (
    <div
      className="account-menu"
      ref={area}
      onBlur={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget as Node)) setOpen(false);
      }}
    >
      <button
        ref={trigger}
        className="account-avatar"
        aria-label={"帳號選單 " + username}
        title={username}
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown") {
            e.preventDefault();
            setOpen(true);
          }
        }}
      >
        <AccountAvatar key={username} username={username} />
      </button>
      {open && (
        <div
          role="menu"
          aria-label="帳號選單"
          className="account-dropdown"
          onKeyDown={(e) => {
            const items = [...e.currentTarget.querySelectorAll("button")];
            const i = items.indexOf(
              document.activeElement as HTMLButtonElement,
            );
            if (e.key === "Escape") {
              e.preventDefault();
              setOpen(false);
              trigger.current?.focus();
            }
            if (["ArrowDown", "ArrowUp", "Home", "End"].includes(e.key)) {
              e.preventDefault();
              const index =
                e.key === "Home"
                  ? 0
                  : e.key === "End"
                    ? items.length - 1
                    : (i + (e.key === "ArrowDown" ? 1 : -1) + items.length) %
                      items.length;
              items[index].focus();
            }
          }}
        >
          {accountActions.map((action) => (
            <button
              key={action}
              role="menuitem"
              tabIndex={-1}
              onClick={() => {
                setOpen(false);
                trigger.current?.focus();
                choose(action);
              }}
            >
              {action}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

export function Sidebar({
  user,
  place,
  marks,
  go,
  drop,
  openMenu,
}: {
  user: User;
  place: Place;
  marks: Mark[];
  go: (p: Place) => void;
  drop: (e: DragEvent, p: Place) => void;
  openMenu: (f: FileRef, x: number, y: number) => void;
}) {
  const [collapsed, setCollapsed] = useState<string[]>([]);
  const primary = user.scopes?.[0]?.name || "";
  function section(name: string, body: ReactNode) {
    return (
      <section>
        <button
          className="sidebar-section"
          aria-expanded={!collapsed.includes(name)}
          onClick={() =>
            setCollapsed((s) =>
              s.includes(name) ? s.filter((v) => v !== name) : [...s, name],
            )
          }
        >
          {name}
          <SymbolIcon
            name={collapsed.includes(name) ? "next" : "down"}
            size={10}
          />
        </button>
        {!collapsed.includes(name) && body}
      </section>
    );
  }
  const row = (
    name: string,
    glyph: Glyph,
    p: Place,
    active: boolean,
    css = "",
    file?: FileRef,
    color?: string,
  ) => (
    <button
      key={p.kind + p.source + p.path + name}
      className={"side-row " + css}
      data-drop-source={p.kind === "folder" ? p.source : undefined}
      data-drop-path={p.kind === "folder" ? p.path : undefined}
      aria-current={active ? "page" : undefined}
      onClick={() => go(p)}
      onContextMenu={
        file
          ? (e) => {
              e.preventDefault();
              openMenu(file, e.clientX, e.clientY);
            }
          : undefined
      }
      onDragOver={(e) => {
        if (p.kind === "folder") {
          e.preventDefault();
          e.currentTarget.classList.add("drop-target");
        }
      }}
      onDragLeave={(e) => e.currentTarget.classList.remove("drop-target")}
      onDrop={(e) => {
        if (p.kind === "folder") {
          e.currentTarget.classList.remove("drop-target");
          drop(e, p);
        }
      }}
    >
      {color ? (
        <i className="side-tag" style={{ background: color }} />
      ) : (
        <SymbolIcon name={glyph} size={20} />
      )}
      <span>{name}</span>
    </button>
  );
  const fav = marks.filter((m) => m.favorite);
  return (
    <aside className="finder-sidebar">
      <header className="finder-sidebar-header">
        <Artwork name="finder" size={30} />
        <strong>Finder</strong>
      </header>
      <nav className="sidebar-items" aria-label="側邊欄">
        {row(
          "最近項目",
          "recents",
          { ...folder(primary), kind: "recent" },
          place.kind === "recent",
        )}
        {fav.length > 0 &&
          section(
            "喜好項目",
            <>
              {fav.map((f) =>
                row(
                  f.alias || f.name,
                  f.type === "directory" ? "folder" : "file",
                  folder(
                    f.source,
                    f.type === "directory"
                      ? f.path
                      : f.path.slice(0, f.path.lastIndexOf("/")) || "/",
                  ),
                  place.kind === "folder" &&
                    f.path === place.path &&
                    f.source === place.source,
                  "",
                  f,
                ),
              )}
            </>,
          )}
        {section(
          "位置",
          <>
            {user.scopes?.map((s) =>
              row(
                s.name,
                "drive",
                folder(s.name),
                place.kind === "folder" &&
                  place.source === s.name &&
                  place.path === "/",
                "volume-row",
              ),
            )}
            {row(
              "回收筒",
              "trash",
              { ...folder(primary), kind: "trash" },
              place.kind === "trash",
              "volume-row",
            )}
          </>,
        )}
        {section(
          "標籤",
          [...new Set([...colorTags, ...marks.flatMap((m) => m.tags)])].map(
            (t) =>
              row(
                t,
                "tag",
                { ...folder(primary), kind: "tag", tag: t },
                place.kind === "tag" && place.tag === t,
                "",
                undefined,
                tagColors[t] || "#999",
              ),
          ),
        )}
      </nav>
    </aside>
  );
}

export function DropTab({
  id,
  active,
  title,
  select,
  close,
  drop,
  canClose,
}: {
  active: boolean;
  title: string;
  select: () => void;
  close: () => void;
  drop: (e: DragEvent) => void;
  canClose: boolean;
  id: string;
}) {
  const hover = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const clear = () => {
    if (hover.current) clearTimeout(hover.current);
    hover.current = undefined;
  };
  useEffect(() => clear, []);
  const element = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (active)
      element.current?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [active]);
  return (
    <div
      ref={element}
      className="finder-tab"
      data-active={active}
      onAuxClick={(e) => {
        if (e.button === 1 && canClose) close();
      }}
      onDragOver={(e) => {
        e.preventDefault();
        if (!active && !hover.current) hover.current = setTimeout(select, 600);
      }}
      onDragLeave={clear}
      onDrop={(e) => {
        clear();
        drop(e);
      }}
    >
      <button
        role="tab"
        aria-controls={active ? "finder-panel-" + id : undefined}
        aria-label={title}
        aria-selected={active}
        tabIndex={active ? 0 : -1}
        onClick={select}
        onKeyDown={(e) => {
          if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(e.key))
            return;
          e.preventDefault();
          const list = Array.from(
            e.currentTarget
              .closest('[role="tablist"]')!
              .querySelectorAll<HTMLButtonElement>('[role="tab"]'),
          );
          const i = list.indexOf(e.currentTarget);
          const next =
            e.key === "Home"
              ? 0
              : e.key === "End"
                ? list.length - 1
                : (i + (e.key === "ArrowRight" ? 1 : -1) + list.length) %
                  list.length;
          list[next].focus();
          list[next].click();
        }}
      >
        <SymbolIcon name="folder" size={14} /> {title}
      </button>
      {canClose && (
        <button
          className="tab-close"
          aria-label={"關閉分頁 " + title}
          onClick={close}
        >
          <SymbolIcon name="close" size={11} />
        </button>
      )}
    </div>
  );
}
