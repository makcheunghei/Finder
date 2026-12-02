import { useState, useSyncExternalStore, type CSSProperties } from "react";
import {
  AppWindow,
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  CircleArrowDown,
  CircleStop,
  Clipboard,
  Columns3,
  Copy,
  Download,
  Ellipsis,
  Eye,
  File,
  FileText,
  Folder,
  FolderPlus,
  GalleryHorizontalEnd,
  Group,
  HardDrive,
  History,
  House,
  Image as Picture,
  Info,
  LayoutGrid,
  List,
  Maximize2,
  Monitor,
  Music,
  PanelLeft,
  Pencil,
  Plus,
  Search,
  Share,
  Star,
  Tag,
  Trash2,
  Undo2,
  Upload,
  X,
  ZoomIn,
  type LucideIcon,
} from "lucide-react";
import symbols from "./symbols.json";
import { asset, iconName, type Entry } from "./api";

declare const __FINDER_ICON_SIZES__: Record<string, number[]>;
declare const __FINDER_SYMBOL_ATLAS__: boolean;

const glyphs = Object.keys(symbols).sort();
export type Glyph = keyof typeof symbols;
const fallbackSymbols: Record<Glyph, LucideIcon> = {
  action: Ellipsis,
  back: ChevronLeft,
  next: ChevronRight,
  down: ChevronDown,
  up: ChevronUp,
  list: List,
  grid: LayoutGrid,
  columns: Columns3,
  gallery: GalleryHorizontalEnd,
  group: Group,
  share: Share,
  tag: Tag,
  search: Search,
  recents: History,
  home: House,
  drive: HardDrive,
  trash: Trash2,
  folder: Folder,
  file: File,
  sidebar: PanelLeft,
  check: Check,
  plus: Plus,
  close: X,
  zoom: Maximize2,
  quick: Eye,
  info: Info,
  copy: Copy,
  paste: Clipboard,
  rename: Pencil,
  newfolder: FolderPlus,
  upload: Upload,
  download: Download,
  restore: Undo2,
  favorite: Star,
  desktop: Monitor,
  documents: FileText,
  pictures: Picture,
  downloads: CircleArrowDown,
  music: Music,
  applications: AppWindow,
  stop: CircleStop,
  expand: ZoomIn,
};

const atlasURL = asset("apple-icons/finder-symbols-v1.png");
let useAtlas = __FINDER_SYMBOL_ATLAS__;
let atlasProbe: HTMLImageElement | undefined;
const atlasListeners = new Set<() => void>();
const atlasSnapshot = () => useAtlas;

function observeAtlas(notify: () => void) {
  if (!useAtlas) return () => {};
  atlasListeners.add(notify);
  if (!atlasProbe) {
    const unavailable = () => {
      useAtlas = false;
      for (const listener of atlasListeners) listener();
    };
    atlasProbe = new Image();
    atlasProbe.onerror = unavailable;
    atlasProbe.onload = () => {
      if (
        atlasProbe!.naturalWidth !== 8 * 72 ||
        atlasProbe!.naturalHeight !== Math.ceil(glyphs.length / 8) * 72
      )
        unavailable();
    };
    atlasProbe.src = atlasURL;
  }
  return () => {
    atlasListeners.delete(notify);
  };
}

export function SymbolIcon({
  name,
  size = 18,
}: {
  name: Glyph;
  size?: number;
}) {
  if (!useSyncExternalStore(observeAtlas, atlasSnapshot)) {
    const Icon = fallbackSymbols[name];
    return (
      <Icon
        aria-hidden="true"
        className="sf-symbol"
        size={size}
        style={{ background: "none" }}
      />
    );
  }
  const index = glyphs.indexOf(name),
    columns = 8;
  const style: CSSProperties = {
    width: size,
    height: size,
    maskImage: "url(" + atlasURL + ")",
    maskSize:
      columns * size + "px " + Math.ceil(glyphs.length / columns) * size + "px",
    maskPosition:
      (-index % columns) * size +
      "px " +
      -Math.floor(index / columns) * size +
      "px",
  };
  return <span aria-hidden="true" className="sf-symbol" style={style} />;
}

type ArtProps = { name: string; size: number; className?: string };

function IconImage({ name, size, className }: ArtProps) {
  const [failed, setFailed] = useState<string[]>([]);
  const folder = name === "finder-folder" || name === "folder";
  const generic = folder
    ? "folder"
    : name === "finder" || name === "trash"
      ? name
      : "document";
  for (const family of new Set([name, generic])) {
    const widths = Object.hasOwn(__FINDER_ICON_SIZES__, family)
      ? __FINDER_ICON_SIZES__[family]
      : [];
    const available = widths
      .map((width) => ({
        width,
        url: asset(`apple-icons/${family}-${width}.png`),
      }))
      .filter((candidate) => !failed.includes(candidate.url));
    if (!available.length) continue;
    const primary =
      available.find((candidate) => candidate.width >= size) ||
      available.at(-1)!;
    const srcSet = available
      .map((candidate) => candidate.url + " " + candidate.width + "w")
      .join(", ");
    return (
      <img
        key={srcSet}
        alt=""
        className={className}
        width={size}
        height={size}
        draggable={false}
        sizes={size + "px"}
        srcSet={srcSet}
        src={primary.url}
        onError={(event) => {
          const url = event.currentTarget.currentSrc || primary.url;
          setFailed((previous) =>
            previous.includes(url) ? previous : [...previous, url],
          );
        }}
      />
    );
  }
  const Icon =
    folder || name === "finder" ? Folder : name === "trash" ? Trash2 : File;
  return <Icon aria-hidden="true" className={className} size={size} />;
}

export function Artwork(props: ArtProps) {
  return <IconImage key={props.name} {...props} />;
}

export function FileIcon({ item, size = 18 }: { item: Entry; size?: number }) {
  return (
    <Artwork
      key={item.name}
      name={item.type === "directory" ? "finder-folder" : iconName(item)}
      size={size}
      className="native-file-icon"
    />
  );
}
