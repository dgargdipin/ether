import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const [url, statePath] = process.argv.slice(2);
assert(url, "Usage: test:console-widths <Integrations or Problems URL> [Playwright storage state]");
const problems = /\/problems(?:\/(?:open|resolved))?\/?$/.test(new URL(url).pathname);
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
  const widths = problems ? [768, 1024, 1199, 1279, 1280, 1440] : [390, 1280, 1440, 1920];
  for (const width of widths) {
    browser("resize", String(width), "900");
    if (problems) {
      const output = browser(
        "eval",
        `async () => {
          const row = () => document.querySelector("main section table tbody tr");
          for (let i = 0; i < 60 && !row(); i++) await new Promise((done) => setTimeout(done, 100));
          if (!row()) throw new Error("Problems needs a populated list");
          await document.fonts.ready;
          await new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done)));
          const [severity, headline] = row().cells;
          const rem = parseFloat(getComputedStyle(document.documentElement).fontSize);
          const size = severity.getBoundingClientRect().width / rem;
          if (!(size > 0 && size <= 3 && headline.getBoundingClientRect().width > size * rem)) {
            throw new Error("Unexpected severity column width: " + size + "rem");
          }
          if (innerWidth < 1280 && headline.getBoundingClientRect().width < 16 * rem - 1) {
            throw new Error("Problems headline was squeezed below 16rem");
          }
          return innerWidth;
        }`,
      );
      assert.equal(Number(output.match(/^### Result\n(\d+)$/m)?.[1]), width, output);
      console.log(`PASS: Problems at ${width}px`);
      continue;
    }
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
