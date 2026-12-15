/**
 * Plain-language explanations the console shows under settings and in the
 * "i" panel. One entry per setting, keyed by the stable setting key (the same
 * key `settingsIndex()` and `SettingAnchor` use). A key that several forms reuse
 * (`enabled`, `port`, ...) is keyed `"<scope>/<key>"` instead, e.g.
 * `"server/port"`; scope is the config section the form edits. Content is plain English
 * written from what the server code does. Translated text uses getters so it
 * follows the active language.
 *
 * Each console page has its own file in this folder (`playback.ts`,
 * `releases.ts`, ...) that exports `entries`. Every `*.ts` file here except
 * this one is merged automatically, so adding a page never edits this file.
 */
export interface Explain {
  /** The setting's name as shown. */
  label: string;
  /** One sentence, shown under the label on the page. */
  summary: string;
  /**
   * 2-4 sentences: what Ether does differently when this is on or changed.
   * Optional: the "i" button shows only when it is present.
   */
  what?: string;
  /**
   * How much of a page shows by default. Absent: "more" when `settingsIndex()`
   * lists the key behind a "More options" disclosure, else "essential"
   * (see `tierOf` in `setting-tiers.ts`).
   */
  tier?: "essential" | "more" | "expert";
  /**
   * Dot path(s) into the object `GET /api/config` returns under "config", e.g.
   * "cache.prefetchNextEpisode". Only for settings stored in that config.
   */
  config?: string | string[];
  /** Cost and side effects: server load, transcoding, bandwidth, disk, start time, who is affected. */
  impact?: string;
  /** Situations where turning it on or raising it is the right call. */
  bestFor?: string;
  /** Situations where it hurts or does nothing. */
  avoidWhen?: string;
  /** A concrete recommendation for a typical home server, with the value to pick. */
  suggestion?: string;
  /** The default value in plain words. */
  default?: string;
  /** Keys of settings that interact with this one (shown as links). */
  related?: string[];
  /** One short worked example. */
  example?: string;
  /**
   * Other words an owner might type to find this setting in search: synonyms,
   * abbreviations, the problem it solves. Lower case, not shown anywhere.
   */
  aliases?: string[];
}

const modules = import.meta.glob<{ entries: Record<string, Explain> }>(["./*.ts", "!./index.ts"], {
  eager: true,
});

const CATALOGUE: Record<string, Explain> = {};
for (const [path, mod] of Object.entries(modules)) {
  for (const [key, entry] of Object.entries(mod.entries ?? {})) {
    if (Object.hasOwn(CATALOGUE, key)) {
      throw new Error(`explain: duplicate key "${key}" (second one in ${path})`);
    }
    CATALOGUE[key] = entry;
  }
}

/**
 * The catalogue id to use for a setting. Several forms reuse a bare key such
 * as `enabled` or `port`, so an entry may be keyed `"<scope>/<key>"`, where
 * scope is the config section the form edits (`"server"`, `"plex"`, ...).
 * The qualified entry wins when `scope` is given and it exists; else the bare key.
 */
export function explainId(id: string | undefined, scope?: string): string | undefined {
  if (!id) return undefined;
  if (scope) {
    const q = `${scope}/${id}`;
    if (Object.hasOwn(CATALOGUE, q)) return q;
  }
  return id;
}

/** The explanation for a setting key (and its scope, for reused keys), if one has been written. */
export function explainEntry(id: string | undefined, scope?: string): Explain | undefined {
  const key = explainId(id, scope);
  if (!key || !Object.hasOwn(CATALOGUE, key)) return undefined;
  return CATALOGUE[key];
}

/** Splits `"scope/key"` into its parts; a bare key has no scope. */
export function splitExplainId(id: string): { scope?: string; key: string } {
  const i = id.indexOf("/");
  return i < 0 ? { key: id } : { scope: id.slice(0, i), key: id.slice(i + 1) };
}

/** Every id with an entry, bare or qualified. */
export function explainIds(): string[] {
  return Object.keys(CATALOGUE);
}

/** Test hook: add entries until the returned function is called. */
export function registerExplainForTest(entries: Record<string, Explain>): () => void {
  const keys = Object.keys(entries);
  for (const k of keys) CATALOGUE[k] = entries[k]!;
  return () => {
    for (const k of keys) delete CATALOGUE[k];
  };
}
