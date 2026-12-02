import { APIError, join, request } from "./api";
import type { Place } from "./finder-data";
import type { CopyTarget } from "./CopyProgress";

export type UploadEntry = { path: string; file?: File };
export async function readUploadEntries(
  entries: FileSystemEntry[],
  dest: Place,
) {
  const files: UploadEntry[] = [];
  async function read(entry: FileSystemEntry, parent: string) {
    const path = join(parent, entry.name);
    if (entry.isFile) {
      const file = await new Promise<File>((resolve, reject) =>
        (entry as FileSystemFileEntry).file(resolve, reject),
      );
      files.push({ path, file });
      return;
    }
    files.push({ path });
    const reader = (entry as FileSystemDirectoryEntry).createReader();
    while (true) {
      const children = await new Promise<FileSystemEntry[]>((a, b) =>
        reader.readEntries(a, b),
      );
      if (!children.length) break;
      for (const child of children) await read(child, path);
    }
  }
  for (const entry of entries) await read(entry, dest.path);
  return files;
}
export const uploadTargets = (
  source: string,
  entries: UploadEntry[],
): CopyTarget[] =>
  entries.map((e) => ({
    toSource: source,
    toPath: e.path,
    directory: !e.file,
    size: e.file?.size || 0,
  }));
type Input = {
  ordinal: number;
  name: string;
  size: number;
  offset: number;
  ready: boolean;
  chunks?: string[];
};
export async function supplyFiles(
  id: string,
  entries: UploadEntry[] | File[],
  reattach = false,
) {
  const inputs = await request<Input[]>("finder/jobs/" + id + "/input", {
    query: { verify: String(reattach) },
  });
  const part = 4 * 1024 * 1024;
  for (const input of inputs.filter((x) => !x.ready)) {
    const matches = entries.filter((e) =>
      e instanceof File
        ? (e.webkitRelativePath
            ? input.name.endsWith("/" + e.webkitRelativePath)
            : input.name.split("/").pop() === e.name) && e.size === input.size
        : e.path === input.name && e.file?.size === input.size,
    );
    if (matches.length !== 1)
      throw Error("請選取相符的原檔；有同名檔案時請選取原資料夾。");
    const selected = matches[0],
      file = selected instanceof File ? selected : selected.file!;
    if (
      reattach &&
      !file.webkitRelativePath &&
      selected instanceof File &&
      inputs.filter(
        (v) =>
          !v.ready &&
          v.name.split("/").pop() === file.name &&
          v.size === file.size,
      ).length > 1
    )
      throw Error("有同名檔案，請選取原資料夾。");
    if (reattach) {
      for (let i = 0; i < (input.chunks || []).length; i++) {
        const block = await file
          .slice(i * part, Math.min(input.offset, (i + 1) * part))
          .arrayBuffer();
        const hash = await crypto.subtle.digest("SHA-256", block);
        const hex = Array.from(new Uint8Array(hash), (b) =>
          b.toString(16).padStart(2, "0"),
        ).join("");
        if (hex !== input.chunks![i])
          throw Error("所選檔案與已接收內容不符，請選取原檔。");
      }
    }
    let offset = input.offset;
    do {
      let response: Input;
      try {
        response = await request<Input>(
          "finder/jobs/" + id + "/input/" + input.ordinal,
          {
            method: "PUT",
            query: { offset: String(offset) },
            bytes: file.slice(offset, offset + part),
          },
        );
      } catch (e) {
        if (!(e instanceof APIError) || e.status !== 409) throw e;
        let job = await request<{ state: string }>("finder/jobs/" + id);
        if (
          ![
            "paused",
            "pausing",
            "cancelling",
            "cancelled",
            "completed",
          ].includes(job.state)
        )
          throw e;
        while (["paused", "pausing", "cancelling"].includes(job.state)) {
          await new Promise((resolve) => setTimeout(resolve, 450));
          job = await request<{ state: string }>("finder/jobs/" + id);
        }
        if (job.state === "cancelled" || job.state === "completed") return;
        if (job.state === "waiting") continue;
        throw e;
      }
      if (response.offset <= offset && !response.ready)
        throw Error("伺服器未接收這一段內容。");
      offset = response.offset;
    } while (offset < input.size);
  }
}
