import { apiFetch } from "../../lib/api";
import type { CollectionSpec } from "../../lib/contract";

export function editCollectionMembers(
  id: string,
  change: { add?: string[]; remove?: string[]; restore?: string[] },
) {
  return apiFetch<{
    collection: CollectionSpec;
    added: number;
    removed: number;
    restored: number;
    skipped: number;
  }>(`/collections/${encodeURIComponent(id)}/members`, {
    method: "POST",
    body: JSON.stringify(change),
  });
}
