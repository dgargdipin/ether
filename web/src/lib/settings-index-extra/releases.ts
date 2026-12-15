import type { SettingHit } from "../settings-index";

/**
 * Releases: every setting the built-in index can reach is already listed there
 * (Searching, Version menu, Blocklist, Pinned, Who gets what, Source order).
 * The profile, rule and import drawers edit one item each (object fields), so
 * none is listed here.
 */
export function rows(): SettingHit[] {
  return [];
}
