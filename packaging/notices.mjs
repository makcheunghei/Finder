// Usage inside the build stages: node notices.mjs web|go OUTPUT_DIRECTORY
import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";

const [, , mode, destination] = process.argv;
const legalName = /^(?:licen[cs]es?|copying|copyright|notice|patents)(?:[._ -][\w .-]+)?$/i;
const records = [];
function copyNotices(root, directory, relativeTarget, recursive = false) {
  const copied = [];
  for (const entry of fs.readdirSync(directory, {withFileTypes:true})) {
    const file = path.join(directory, entry.name);
    if (entry.isDirectory() && recursive && entry.name !== "node_modules") {
      copied.push(...copyNotices(root, file, relativeTarget, true));
    }
    if (!entry.isFile() || !legalName.test(entry.name) || /\.(?:map|js|ts)$/i.test(entry.name)) continue;
    const relative = path.relative(root, file);
    const target = path.join(destination, mode, relativeTarget, relative);
    fs.mkdirSync(path.dirname(target), {recursive:true});
    fs.copyFileSync(file, target);
    copied.push(relative);
  }
  return copied;
}
if (mode === "web") {
  // PDF.js also supplies copied fonts, CMaps, ICC profiles and WASM outside
  // the bundler graph. Include their own license files recursively.
  const roots = new Set(JSON.parse(fs.readFileSync("/tmp/finder-browser-packages.json")));
  const project = JSON.parse(fs.readFileSync("package.json"));
  for (const name of Object.keys(project.dependencies)) roots.add(fs.realpathSync(path.join("node_modules", name)));
  for (const root of [...roots].sort()) {
    const {name, version} = JSON.parse(fs.readFileSync(path.join(root, "package.json")));
    const notices = copyNotices(root, root, name, true).sort();
    if (!notices.length) throw new Error("No license texts for browser package " + name);
    records.push({name, version, notices});
  }
} else if (mode === "go") {
  const template = "{{.Dir}}|{{if .Module}}{{.Module.Path}}|{{.Module.Version}}|{{.Module.Dir}}|{{.Module.Main}}{{end}}";
  const output = execFileSync("go", ["list", "-mod=readonly", "-deps", "-f", template, "."], {encoding:"utf8"});
  const stdlib = execFileSync("go", ["env", "GOROOT"], {encoding:"utf8"}).trim();
  const modules = new Map();
  for (const entry of output.trimEnd().split("\n")) {
    const [directory, name, version, moduleRoot, main] = entry.split("|");
    if (main === "true") continue;
    const root = moduleRoot || stdlib;
    const id = name || "toolchain";
    if (!modules.has(id)) modules.set(id, {name:id, version:version || fs.readFileSync(path.join(stdlib,"VERSION"),"utf8").split("\n")[0], directories:new Set(), root});
    for (let parent = directory; parent === root || parent.startsWith(root + path.sep); parent = path.dirname(parent)) {
      modules.get(id).directories.add(parent);
    }
  }
  // The Swagger UI browser code ships inside this Go dependency, outside Vite.
  // Its matching upstream notices live in packaging/swagger-ui.
  if (modules.get("github.com/swaggo/files")?.version !== "v1.0.1") {
    throw new Error("Update the embedded Swagger UI notice inventory for this module graph");
  }
  for (const [name, {root, version, directories}] of modules) {
    const notices = [...directories].sort().flatMap(directory => copyNotices(root, directory, name)).sort();
    if (!notices.length) throw new Error("No license texts for linked module " + name);
    records.push({name, version, notices});
  }
  // These four upstream files also accompany the public source at pinned versions.
  // Compare their content to the actual module bytes, including package-level notices.
  const pinned = "/source/docs/third-party";
  for (const record of records) {
    const external = path.join(pinned, record.name);
    if (!fs.existsSync(external)) continue;
    for (const file of fs.readdirSync(external, {recursive:true})) {
      const original = path.join(external,file);
      if (!fs.statSync(original).isFile() || !legalName.test(path.basename(file))) continue;
      const included = path.join(destination,"go",record.name,file);
      if (!fs.existsSync(included) || !fs.readFileSync(included).equals(fs.readFileSync(original))) {
        throw new Error("Package notice does not match public source: " + path.join(record.name,file));
      }
    }
  }
} else {
  throw new Error("Expected web or go");
}
fs.mkdirSync(destination, {recursive:true});
records.sort((a,b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
fs.writeFileSync(path.join(destination,mode+"-components.json"), JSON.stringify(records,null,2)+"\n");
