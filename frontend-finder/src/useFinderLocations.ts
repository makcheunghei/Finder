import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { basename, request, type TrashEntry, type User } from "./api";
import {
  folder,
  itemKey,
  placeFromURL,
  placeKey,
  placeURL,
  uuid,
  type FileRef,
  type Mark,
  type Place,
  type View,
} from "./finder-data";

type Tab = {
  id: string;
  history: Place[];
  index: number;
  selection: FileRef[];
  view: View;
  search: string;
  searchOpen: boolean;
  allSources: boolean;
};
function savedView(): View {
  const v = localStorage.getItem("finder-view");
  return v === "list" || v === "gallery" || v === "columns" ? v : "grid";
}
function newTab(place: Place, view: View): Tab {
  return {
    id: uuid(),
    history: [place],
    index: 0,
    selection: [],
    view,
    search: "",
    searchOpen: false,
    allSources: false,
  };
}
export function useTabs(user: User) {
  const [tabs, setTabs] = useState(() => [
    newTab(
      history.state?.finderOwner && history.state.finderOwner !== user.username
        ? folder(user.scopes?.[0]?.name || "")
        : placeFromURL(user),
      savedView(),
    ),
  ]);
  const [active, setActive] = useState(tabs[0].id);
  const tab = tabs.find((t) => t.id === active) || tabs[0],
    place = tab.history[tab.index];
  const update = (cb: (t: Tab) => Tab, id = tab.id) =>
    setTabs((all) => all.map((t) => (t.id === id ? cb(t) : t)));
  const choose = (selection: FileRef[]) => update((t) => ({ ...t, selection }));
  function go(p: Place, selection: FileRef[] = []) {
    if (placeKey(p) === placeKey(place)) {
      choose(selection);
      return;
    }
    const at = tab.index + 1;
    history.pushState(
      { finderOwner: user.username, finderTab: tab.id, at },
      "",
      placeURL(p),
    );
    update((t) => ({
      ...t,
      search: "",
      searchOpen: false,
      history: [...t.history.slice(0, t.index + 1), p],
      index: at,
      selection,
    }));
  }
  function step(delta: number) {
    const at = tab.index + delta;
    if (at < 0 || at >= tab.history.length) return;
    update((t) => ({
      ...t,
      index: at,
      selection: [],
      search: "",
      searchOpen: false,
    }));
    history.replaceState(
      { finderOwner: user.username, finderTab: tab.id, at },
      "",
      placeURL(tab.history[at]),
    );
  }
  function openTab(p: Place = place) {
    const next = newTab(p, tab.view);
    setTabs((all) => [...all, next]);
    setActive(next.id);
    history.pushState(
      { finderOwner: user.username, finderTab: next.id, at: 0 },
      "",
      placeURL(p),
    );
  }
  function activate(t: Tab) {
    setActive(t.id);
    history.replaceState(
      { finderOwner: user.username, finderTab: t.id, at: t.index },
      "",
      placeURL(t.history[t.index]),
    );
  }
  function closeTab(id = tab.id) {
    if (tabs.length === 1) {
      const fresh = newTab(folder(user.scopes?.[0]?.name || ""), tab.view);
      setTabs([fresh]);
      activate(fresh);
      return false;
    }
    const i = tabs.findIndex((t) => t.id === id);
    if (tab.id === id) activate(tabs[i === 0 ? 1 : i - 1]);
    setTabs((all) => all.filter((t) => t.id !== id));
    return true;
  }
  function changeView(view: View) {
    localStorage.setItem("finder-view", view);
    update((t) => ({ ...t, view }));
  }
  const current = useRef({ tabs, tab });
  current.current = { tabs, tab };
  useEffect(() => {
    const initial = current.current.tab;
    history.replaceState(
      { finderOwner: user.username, finderTab: initial.id, at: initial.index },
      "",
      history.state?.finderOwner && history.state.finderOwner !== user.username
        ? placeURL(initial.history[initial.index])
        : location.href,
    );
    const pop = (e: PopStateEvent) => {
      if (e.state?.finderOwner && e.state.finderOwner !== user.username) {
        const t = current.current.tab;
        history.replaceState(
          { finderOwner: user.username, finderTab: t.id, at: t.index },
          "",
          placeURL(t.history[t.index]),
        );
        return;
      }
      const p = placeFromURL(user);
      const existing = current.current.tabs.find(
        (t) => t.id === e.state?.finderTab,
      );
      const at = e.state?.at;
      if (
        existing &&
        Number.isInteger(at) &&
        existing.history[at] &&
        placeKey(existing.history[at]) === placeKey(p)
      ) {
        setActive(existing.id);
        setTabs((all) =>
          all.map((t) =>
            t.id === existing.id
              ? {
                  ...t,
                  index: at,
                  selection: [],
                  search: "",
                  searchOpen: false,
                }
              : t,
          ),
        );
      } else {
        const id = current.current.tab.id;
        setTabs((all) =>
          all.map((t) =>
            t.id === id
              ? {
                  ...t,
                  history: [p],
                  index: 0,
                  selection: [],
                  search: "",
                  searchOpen: false,
                }
              : t,
          ),
        );
      }
    };
    window.addEventListener("popstate", pop);
    return () => window.removeEventListener("popstate", pop);
  }, [user]);
  return {
    tabs,
    tab,
    place,
    choose,
    go,
    step,
    openTab,
    activate,
    closeTab,
    changeView,
    setSearch: (search: string) => update((t) => ({ ...t, search })),
    setSearchOpen: (searchOpen: boolean) =>
      update((t) => ({ ...t, searchOpen, search: searchOpen ? t.search : "" })),
    setAllSources: (allSources: boolean) =>
      update((t) => ({ ...t, allSources })),
  };
}

export function useLibrary(revision: number, urgent: boolean) {
  const [marks, setMarks] = useState<Mark[]>([]),
    [error, setError] = useState("");
  const editGeneration = useRef(0),
    [edited, setEdited] = useState(0);
  useEffect(() => {
    const ab = new AbortController(),
      gen = editGeneration.current;
    const timer = setTimeout(
      () =>
        request<Mark[]>("finder/library", { signal: ab.signal })
          .then((items) => {
            if (!ab.signal.aborted && gen === editGeneration.current) {
              setMarks(items || []);
              setError("");
            }
          })
          .catch((e) => {
            if (!ab.signal.aborted) setError(e.message);
          }),
      urgent ? 0 : 240,
    );
    return () => {
      clearTimeout(timer);
      ab.abort();
    };
  }, [revision, urgent, edited]);
  const edit = useCallback(
    async (
      f: FileRef,
      field: "favorite" | "tag" | "opened",
      enabled = true,
      tag = "",
    ) => {
      const m = await request<Mark>("finder/library", {
        method: "PATCH",
        json: { source: f.source, path: f.path, field, tag, enabled },
      });
      editGeneration.current++;
      setEdited((v) => v + 1);
      setMarks((old) =>
        [...old.filter((i) => itemKey(i) !== itemKey(m)), m].filter(
          (i) => i.favorite || i.opened || i.tags.length,
        ),
      );
    },
    [],
  );
  const map = useMemo(
    () => new Map(marks.map((m) => [itemKey(m), m])),
    [marks],
  );
  return { marks, map, edit, error };
}
export function useTrash(on: boolean, revision: number) {
  const [result, setResult] = useState<{ rows: FileRef[]; error: string }>({
    rows: [],
    error: "",
  });
  useEffect(() => {
    if (!on) return;
    const abort = new AbortController();
    (async () => {
      const rows: FileRef[] = [];
      let cursor = "";
      do {
        const page = await request<{
          items: TrashEntry[];
          nextCursor?: string;
        }>("trash", { query: cursor ? { cursor } : {}, signal: abort.signal });
        for (const r of page.items)
          rows.push({
            source: r.source,
            path: r.originalPath,
            name: basename(r.originalPath),
            size: r.size,
            type: r.isDir ? "directory" : "application/octet-stream",
            trashId: r.trashId,
            deletedAt: r.deletedAt,
          });
        cursor = page.nextCursor || "";
      } while (cursor);
      if (!abort.signal.aborted) setResult({ rows, error: "" });
    })().catch((e) => {
      if (!abort.signal.aborted) setResult({ rows: [], error: e.message });
    });
    return () => abort.abort();
  }, [on, revision]);
  return result;
}
export function useSearch(
  term: string,
  place: Place,
  allSources: boolean,
  sources: string,
  local: FileRef[],
  revision: number,
) {
  const [result, setResult] = useState<{
    key: string;
    rows: FileRef[];
    error: string;
  }>();
  const [session] = useState(uuid);
  const query = term.trim();
  const key = JSON.stringify([
    query,
    place.source,
    place.path,
    allSources,
    revision,
  ]);
  useEffect(() => {
    if (!query) return;
    const ab = new AbortController();
    const timer = setTimeout(async () => {
      try {
        const args: Record<string, string> = { terms: query, limit: "1000" };
        if (allSources || place.kind !== "folder") args.sources = sources;
        else args.scope = place.source + ":" + place.path;
        const hits = await request<FileRef[]>("tools/search", {
          query: args,
          headers: { SessionId: session },
          signal: ab.signal,
        });
        const rows = (hits || []).map((h) => {
          const path = "/" + h.path.split("/").filter(Boolean).join("/");
          const scoped =
            !allSources &&
            place.kind === "folder" &&
            place.path !== "/" &&
            path !== place.path &&
            !path.startsWith(place.path + "/");
          const resolved = scoped ? place.path + path : path;
          return { ...h, path: resolved, name: basename(resolved) };
        });
        if (!ab.signal.aborted) setResult({ key, rows, error: "" });
      } catch (e) {
        if (!ab.signal.aborted)
          setResult({ key, rows: [], error: (e as Error).message });
      }
    }, 180);
    return () => {
      clearTimeout(timer);
      ab.abort();
    };
  }, [key, query, allSources, place.source, place.path, place.kind, sources]);
  const filtered = useMemo(
    () =>
      local.filter((f) =>
        f.name.toLocaleLowerCase().includes(query.toLocaleLowerCase()),
      ),
    [local, query],
  );
  if (!query) return { rows: local, error: "" };
  if (result?.key !== key || result.error)
    return { rows: filtered, error: result?.key === key ? result.error : "" };
  return { rows: result.rows, error: "" };
}
export function homeRows(user: User): FileRef[] {
  return (user.scopes || []).map((s) => ({
    ...folder(s.name),
    name: s.name,
    type: "directory",
    size: 0,
  }));
}
