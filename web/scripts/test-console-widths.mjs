import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const [url, statePath] = process.argv.slice(2);
assert(url, "Usage: npm run test:console-widths -- <Integrations URL> [Playwright storage state]");
const cwd = mkdtempSync(join(tmpdir(), "ether-widths-"));
const session = "console-widths";
const env = { ...process.env, PWTEST_DAEMON_SESSION_DIR: join(cwd, "sessions") };

function browser(...args) {
  return execFileSync("playwright-cli", [`-s=${session}`, ...args], {
    cwd,
    env,
    encoding: "utf8",
    timeout: 25_000,
  });
}

let opened = false;
try {
  browser("open", "about:blank", "--browser", "chrome");
  opened = true;
  if (statePath) browser("state-load", resolve(statePath));
  browser("goto", url);
  for (const width of [390, 1280, 1440, 1920]) {
    browser("resize", String(width), "900");
    const output = browser(
      "eval",
      `async () => {
      const tabs = () => Array.from(document.querySelectorAll('main [role="tablist"][aria-label]'))
        .find((element) => !element.closest('[aria-hidden="true"]'));
      for (let i = 0; i < 60 && !tabs(); i++) await new Promise((done) => setTimeout(done, 100));
      if (!tabs()) return JSON.stringify({error: "Integrations tabs did not load"});
      await document.fonts.ready;
      await new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done)));
      const overflow = [];
      for (let element = tabs(); element; element = element.parentElement) {
        if (element.clientWidth > 0 && element.scrollWidth > element.clientWidth + 1) {
          overflow.push({tag: element.tagName, className: element.className,
            width: element.clientWidth, scrollWidth: element.scrollWidth});
        }
      }
      return JSON.stringify({viewport: innerWidth, overflow});
    }`,
    );
    const payload = output.match(/^### Result\n(.+)$/m)?.[1];
    assert(payload, output);
    const measured = JSON.parse(JSON.parse(payload));
    assert.equal(measured.viewport, width, measured.error);
    assert.deepEqual(measured.overflow, [], `Horizontal overflow at ${width}px`);
    console.log(`PASS: ${width}px`);
  }
} finally {
  try {
    if (opened) browser("close");
  } finally {
    rmSync(cwd, { recursive: true, force: true });
  }
}
