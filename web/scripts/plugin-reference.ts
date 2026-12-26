import { readFileSync } from "node:fs";
import type { Plugin } from "vite";

const FILE = "plugins/reference/llms-full.txt";

const read = (path: string) => readFileSync(new URL(`../${path}`, import.meta.url), "utf8");

/** The full plugin reference as one text file for AI assistants: the authored
 * guides, then every section the console's reference page shows. */
export function fullPluginReference(): string {
  const guides = JSON.parse(read("src/pages/plugins/reference-guides.json")) as {
    title: string;
    body: string;
  }[];
  const sections = JSON.parse(read("src/pages/plugins/developer-reference.json")) as {
    path: string;
    code: string;
  }[];
  const index = read("public/plugins/reference/llms.txt");
  // Both files open with the same introduction.
  let text = index.slice(0, index.indexOf("Full contract:"));
  for (const guide of guides) text += `## ${guide.title}\n\n${guide.body}\n\n`;
  for (const { path, code } of sections) {
    // A longer fence keeps embedded Markdown examples intact.
    const body = path.endsWith(".md") ? code : "``````\n" + code + "\n``````";
    text += `## Source: ${path}\n\n${body}\n\n`;
  }
  return text;
}

/** Writes the reference into the build and serves it from the dev server. */
export function pluginReference(): Plugin {
  return {
    name: "ether-plugin-reference",
    generateBundle() {
      this.emitFile({ type: "asset", fileName: FILE, source: fullPluginReference() });
    },
    configureServer(server) {
      server.middlewares.use(`${server.config.base}${FILE}`, (_req, res) => {
        res.setHeader("Content-Type", "text/plain; charset=utf-8");
        res.end(fullPluginReference());
      });
    },
  };
}
