import { confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { t, tn } from "../../i18n";
import { api, ApiError, MAX_BULK_COLLECTIONS, type CollectionBulkAction } from "../../lib/api";
import type { CollectionSpec } from "../../lib/contract";

export async function confirmCollectionDeletion(selected: CollectionSpec[]) {
  const uses = await Promise.all(
    selected.flatMap((c) => (c.id ? [api.collectionUsage(c.id)] : [])),
  );
  const pages = [...new Set(uses.flat().map((u) => u.pageName))];
  const pageList = new Intl.ListFormat(document.documentElement.lang || undefined).format(pages);
  const imported = selected.filter((c) => c.addonSync);
  return confirmDialog({
    title: tn(selected.length, "Delete {count} collection?", "Delete {count} collections?"),
    confirmLabel: t("Delete"),
    tone: "danger",
    message: (
      <div className="space-y-3">
        <p>
          {selected.length === 1
            ? t("Delete “{name}” for everyone? This can’t be undone.", { name: selected[0]!.name })
            : t("These collections will be deleted for everyone. This can’t be undone.")}
        </p>
        {pages.length > 0 && (
          <p>
            {selected.length === 1 && uses.flat().length === 1
              ? t("Also removes its row from {pages}.", { pages: pageList })
              : t("Also removes their rows from {pages}.", { pages: pageList })}
          </p>
        )}
        {imported.length > 0 && (
          <div>
            <p>{t("Collections imported from an add-on may return on the next add-on sync.")}</p>
            <ul className="mt-2 max-h-36 list-disc space-y-1 overflow-y-auto ps-5">
              {imported.map((c) => (
                <li key={c.id} className="break-words">
                  {c.name}
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    ),
  });
}

function failureReason(reason: string, action: CollectionBulkAction) {
  switch (reason) {
    case "not_found":
      return t("Collection not found.");
    case "conflict":
      return action === "delete"
        ? t("Built-in collections can’t be deleted.")
        : t("The collection changed. Try again.");
    case "validation":
      return t("The collection is invalid. Open it to review its settings.");
    case "timeout":
      return t("That took too long. Try again.");
    case "unauthorized":
      return t("Your session has expired. Sign in again.");
    default:
      return t("That didn't work");
  }
}

export async function runCollectionBulkAction(
  selected: CollectionSpec[],
  action: CollectionBulkAction,
) {
  const failures = new Map<string, string>();
  for (let i = 0; i < selected.length; i += MAX_BULK_COLLECTIONS) {
    const ids = selected.slice(i, i + MAX_BULK_COLLECTIONS).map((c) => c.id!);
    try {
      const { results } = await api.bulkCollections(ids, action);
      for (const result of results) {
        if (!result.ok) failures.set(result.id, result.reason);
      }
    } catch (error) {
      const reason =
        error instanceof ApiError && error.status === 401 ? "unauthorized" : "internal";
      for (const id of ids) failures.set(id, reason);
    }
  }

  const count = selected.length - failures.size;
  const title = {
    delete: t("{count} deleted", { count }),
    rebuild: t("{count} queued for rebuild", { count }),
  }[action];
  if (failures.size === 0) {
    toast.success(title);
  } else {
    toast.warning(title, {
      duration: Infinity,
      description: (
        <details>
          <summary className="cursor-pointer">
            {t("{count} failed, see details", { count: failures.size })}
          </summary>
          <ul className="mt-2 max-h-36 list-disc space-y-1 overflow-y-auto ps-5">
            {selected
              .filter((c) => failures.has(c.id!))
              .map((c) => (
                <li key={c.id} className="break-words">
                  {t("{name}: {reason}", {
                    name: c.name,
                    reason: failureReason(failures.get(c.id!)!, action),
                  })}
                </li>
              ))}
          </ul>
        </details>
      ),
    });
  }
  return new Set(failures.keys());
}
