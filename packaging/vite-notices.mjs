// Build with the application's original Vite options and record the npm packages
// that contributed modules to output chunks. This plugin emits no browser assets.
import { realpathSync, existsSync, writeFileSync } from "node:fs";
import path from "node:path";
import applicationConfig from "./vite.application.mjs";

export default async function (environment) {
  const config = typeof applicationConfig === "function"
    ? await applicationConfig(environment) : await applicationConfig;
  const packages = new Set();
  return {
    ...config,
    plugins: [...(config.plugins ?? []), {
      name: "collect-browser-package-notices",
      generateBundle(options, bundle) {
        for (const output of Object.values(bundle)) {
          if (output.type !== "chunk") continue;
          for (const id of Object.keys(output.modules)) {
            const modulePath = id.replace(/^\0/, "").split("?")[0];
            const match = modulePath.match(/^(.*\/node_modules\/(?:@[^/]+\/)?[^/]+)\//);
            if (match && existsSync(path.join(match[1], "package.json"))) {
              packages.add(realpathSync(match[1]));
            }
          }
        }
        writeFileSync("/tmp/finder-browser-packages.json", JSON.stringify([...packages].sort()));
      }
    }]
  };
}
