import type { SettingHit } from "../settings-index";

/** Viewer sections: the server-wide watchlist rows are already in the built-in index; every other row edits one viewer. */
export function rows(): SettingHit[] {
  return [];
}
