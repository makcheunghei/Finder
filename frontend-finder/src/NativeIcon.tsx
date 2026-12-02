import { useState } from "react";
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
import { asset, iconName, type Entry } from "./api";

declare const __FINDER_FILE_ICONS__: Record<string, { fallback: string; image?: string }>;

const symbols = {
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
} satisfies Record<string, LucideIcon>;

export type Glyph = keyof typeof symbols;

export function SymbolIcon({ name, size = 18 }: { name: Glyph; size?: number }) {
  const Icon = symbols[name];
  return <Icon aria-hidden="true" className="finder-symbol" size={size} />;
}

type ArtProps = { name: string; size: number; className?: string };

function IconImage({ name, size, className }: ArtProps) {
  const [failed, setFailed] = useState<string[]>([]);
  const art = Object.hasOwn(__FINDER_FILE_ICONS__, name)
    ? __FINDER_FILE_ICONS__[name]
    : __FINDER_FILE_ICONS__.document;
  const file = [art.image, art.fallback].find((path) => path && !failed.includes(path));
  if (!file) {
    const Icon = name === "folder" || name === "finder-folder" ? Folder : File;
    return <Icon aria-hidden="true" className={className} size={size} />;
  }
  return (
    <img
      key={file}
      alt=""
      width={size}
      height={size}
      className={className}
      draggable={false}
      src={asset(file)}
      onError={() => setFailed((previous) => [...previous, file])}
    />
  );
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
