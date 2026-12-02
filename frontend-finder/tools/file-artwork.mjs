import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import {
  AppWindow, Archive, AudioLines, CircleArrowDown, Disc, File, FileCode,
  FileText, Film, Folder, HardDrive, House, Image, Monitor, Music,
  PanelsTopLeft, SquareTerminal, Table, Trash2,
} from "lucide-react";

const blue = "#70c7ff";
const paper = "#d4deec";
const folder = [Folder, "#a6ddff", "#378fcc"];
const document = [File, paper, "#34445a"];
const picture = [Image, "#a9db96", "#274231"];
const movie = [Film, "#c7b6f2", "#3d3353"];
const text = [FileText, paper, "#34445a"];
const code = [FileCode, "#9fd9d6", "#244148"];
const disk = [HardDrive, "#c7d4df", "#384550"];

const families = {
  folder, "finder-folder": folder, finder: [PanelsTopLeft, blue, "#28537a"],
  document, txt: text, rtf: text, docx: [FileText, blue, "#234663"],
  pdf: [FileText, "#ffaaa5", "#573739"], zip: [Archive, "#f6dba0", "#51422b"],
  html: code, json: code, py: [SquareTerminal, "#a9d6fb", "#283d55"],
  md: text, xlsx: [Table, "#9edeb4", "#244c37"], png: picture, jpg: picture,
  heic: picture, mp4: movie, mov: movie, mp3: [AudioLines, "#f0b6d8", "#493448"],
  dmg: [Disc, paper, "#384550"], disk, drive: disk, trash: [Trash2, paper, "#384550"],
  desktop: [Monitor, blue], home: [House, blue], documents: text, pictures: picture,
  downloads: [CircleArrowDown, blue], music: [Music, "#f0b6d8"],
  applications: [AppWindow, blue],
};

export function fallbackArtwork(name) {
  const [Icon, color, fill = "none"] = families[name] || document;
  return renderToStaticMarkup(createElement(Icon, {
    width: 64, height: 64, color, fill, strokeWidth: 1.6,
  }));
}

export const artworkFamilies = Object.keys(families);
