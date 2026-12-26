import {
  Badge,
  Button,
  Popover,
  Select,
  Skeleton,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { ArrowRight, ChevronRight, Plus, X } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { useViewers, viewerName } from "../../components/pickers";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import type { CollectionSpec, CollectionUse, RowPlacementMode } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import type { PageSummary } from "../../lib/pages";
import {
  designerAddCollectionHref,
  designerHref,
  pageFitsCollection,
  recommendationContext,
} from "../../lib/recommendations";

const PLACEMENT: Record<RowPlacementMode, () => string> = {
  pinned: () => t("Fixed spot"),
  auto: () => t("Ether places it"),
  hide: () => t("Hide"),
};

export function describeUse(u: CollectionUse): string {
  const where =
    u.placement === "pinned" && u.position
      ? t("Fixed at #{position}", { position: u.position })
      : (PLACEMENT[u.placement]?.() ?? u.placement);
  return u.schedule ? `${where} · ${u.schedule}` : where;
}

export function useCollectionUsage(id: string | undefined) {
  const state = useAsync(
    (signal) => (id ? api.collectionUsageDetails(id, signal) : Promise.resolve(null)),
    [id],
  );
  return {
    ...state,
    data: state.data === undefined ? undefined : (state.data?.uses ?? []),
    pickedOn: state.data?.pickedOn,
  };
}

export function automaticUseLabel(pages: string[] | undefined) {
  return pages?.length
    ? t("Picked by Ether can show this on {pages}", { pages: [...new Set(pages)].join(", ") })
    : undefined;
}

/**
 * Popover button that offers only Recommendations pages compatible with the
 * collection and jumps directly into that page's draft with the row added.
 */
export function AddToPageButton({
  spec,
  usedPages,
  variant = "link",
}: {
  spec: Partial<Pick<CollectionSpec, "id" | "name" | "mediaType" | "rowPluginId" | "sources">>;
  usedPages?: ReadonlySet<string>;
  variant?: "link" | "button";
}) {
  const [open, setOpen] = useState(false);
  const origin = recommendationContext()?.viewer;
  const [scope, setScope] = useState<string | null>(null);
  const { viewers } = useViewers();
  const viewer = viewers?.find((entry) => entry.id === origin);
  const editing = scope ?? (origin ? String(origin) : "everyone");
  const collectionId = spec.id;
  const target = useAsync(
    async (signal) => {
      if (!open || !collectionId) return null;
      const [rawPages, uses] = await Promise.all([
        api.pages(),
        usedPages ? Promise.resolve(null) : api.collectionUsage(collectionId, signal),
      ]);
      const list = (
        Array.isArray(rawPages) ? rawPages : ((rawPages as { pages?: PageSummary[] }).pages ?? [])
      ) as PageSummary[];
      return {
        pages: list.filter((p) => pageFitsCollection(p, spec)),
        used: usedPages ?? new Set((uses ?? []).map((u) => u.page)),
      };
    },
    [open, collectionId, spec.mediaType, spec.rowPluginId],
  );

  if (!collectionId) return null;

  return (
    <Popover
      open={open}
      onOpenChange={setOpen}
      align="start"
      side="bottom"
      className="w-80 max-w-[calc(100vw-1rem)] p-1.5"
      trigger={
        variant === "button" ? (
          <Button
            type="button"
            variant="outline"
            size="sm"
            aria-haspopup="menu"
            aria-expanded={open}
            onClick={() => setOpen((o) => !o)}
          >
            <Plus size={14} /> {t("Add to a page…")}
          </Button>
        ) : (
          <button
            type="button"
            aria-haspopup="menu"
            aria-expanded={open}
            onClick={() => setOpen((o) => !o)}
            className="inline-flex items-center gap-1.5 text-sm font-medium text-primary hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/60 max-md:min-h-10"
          >
            <Plus size={14} aria-hidden /> {t("Add to a page…")}
          </button>
        )
      }
    >
      <div role="menu" aria-label={t("Which page should the row go on?")} className="space-y-1">
        <p className="px-2.5 pb-1 pt-1.5 text-xs font-medium text-fg-muted">
          {t("Which page should the row go on?")}
        </p>
        {origin ? (
          <label className="flex flex-wrap items-center justify-between gap-2 px-2.5 py-1 text-xs">
            {t("Who sees this row?")}
            <Select
              aria-label={t("Who sees this row?")}
              value={editing}
              onChange={(event) => setScope(event.currentTarget.value)}
            >
              <option value={origin}>
                {t("Just for {viewer}", { viewer: viewer ? viewerName(viewer) : String(origin) })}
              </option>
              <option value="everyone">{t("Everyone")}</option>
            </Select>
          </label>
        ) : null}
        {target.error ? (
          <p className="px-2.5 py-2 text-xs text-danger">{errorMessage(target.error)}</p>
        ) : !target.data ? (
          <div className="grid place-items-center py-4">
            <Spinner size={16} label={t("Loading")} />
          </div>
        ) : (
          <div className="max-h-72 space-y-0.5 overflow-y-auto">
            {target.data.pages.map((p) => {
              const already = target.data?.used.has(p.key);
              return (
                <Link
                  key={p.key}
                  role="menuitem"
                  to={
                    editing === "everyone"
                      ? designerAddCollectionHref(p.key, collectionId)
                      : `${designerAddCollectionHref(p.key, collectionId)}&${new URLSearchParams({ editing })}`
                  }
                  onClick={() => setOpen(false)}
                  className="flex items-center justify-between gap-2 rounded-md px-2.5 py-2 text-sm text-fg transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 max-md:min-h-10"
                >
                  <span className="min-w-0 flex-1">
                    <span className="block truncate font-medium">{p.name}</span>
                    {already ? (
                      <span className="block truncate text-xs text-fg-subtle">
                        {t("Already on this page")}
                      </span>
                    ) : null}
                  </span>
                  <ChevronRight size={14} className="shrink-0 text-fg-subtle" aria-hidden />
                </Link>
              );
            })}
          </div>
        )}
      </div>
    </Popover>
  );
}

/**
 * "Used on": the Recommendations pages whose rows show this collection. Each
 * entry opens the designer at that row; placement is edited only there.
 */
export function UsedOn({
  collectionId,
  collectionName,
  spec,
  usage,
  originUse,
}: {
  collectionId?: string;
  originUse?: OriginUse;
  collectionName: string;
  spec?: Partial<Pick<CollectionSpec, "id" | "name" | "mediaType" | "rowPluginId" | "sources">>;
  usage: ReturnType<typeof useCollectionUsage>;
}) {
  const [removing, setRemoving] = useState(false);
  const remove = async (use: CollectionUse) => {
    setRemoving(true);
    try {
      const { page } = await api.page(use.page);
      // Confirm the row still uses this collection, including suggestions
      // whose built-in collection ID is implicit in the source.
      const latest = collectionId ? await api.collectionUsage(collectionId) : [];
      if (
        !latest.some(
          (row) =>
            row.page === use.page && row.rowId === use.rowId && row.parentRowId === use.parentRowId,
        )
      ) {
        await usage.reload();
        return;
      }
      const matches = (row: { id: string }) => row.id === use.rowId;
      if (use.parentRowId) {
        const row = page.rows.find((r) => r.id === use.parentRowId);
        if (row?.collectionPage?.rows.some(matches)) {
          row.collectionPage.rows = row.collectionPage.rows.filter((r) => !matches(r));
          await api.putPage(page);
        }
      } else if (page.rows.some(matches)) {
        await api.putPage({
          ...page,
          rows: page.rows.filter((r) => !matches(r)),
          variants: page.variants?.map((v) => ({
            ...v,
            rows: v.rows.filter((r) => r.row !== use.rowId),
          })),
        });
      }
      await usage.reload();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setRemoving(false);
    }
  };
  if (!collectionId)
    return (
      <p className="text-sm text-fg-muted">
        {t("Save the collection, then add it to Home or a library's Recommendations.")}
      </p>
    );
  if (usage.error) return <ErrorPanel error={usage.error} onRetry={() => void usage.reload()} />;
  if (!usage.data)
    return (
      <div role="status" aria-label={t("Loading where it's used")} className="space-y-2">
        <Skeleton className="h-10 w-full rounded-lg" />
        <Skeleton className="h-10 w-full rounded-lg" />
      </div>
    );
  return (
    <div className="space-y-2">
      {usage.data.length || originUse ? (
        <ul className="divide-y divide-border-subtle rounded-lg border border-border bg-surface">
          {usage.data.map((u) => (
            <li key={`${u.page}/${u.rowId}`} className="flex items-center gap-1 pe-2">
              <Link
                to={designerHref(u.page, u.parentRowId ?? u.rowId)}
                aria-label={t("Edit the {row} row on {page}", {
                  row: u.rowName || collectionName,
                  page: u.pageName,
                })}
                className="flex min-w-0 flex-1 items-center gap-3 px-3 py-2.5 text-sm hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/60 max-md:min-h-10"
              >
                <span className="min-w-0 flex-1">
                  <span className="block truncate font-medium text-fg">{u.pageName}</span>
                  <span className="block truncate text-xs text-fg-muted">
                    {u.rowName || collectionName} · {describeUse(u)}
                  </span>
                </span>
                {u.placement === "hide" ? <Badge variant="secondary">{t("Hidden")}</Badge> : null}
                <ArrowRight size={14} className="shrink-0 text-fg-subtle" aria-hidden />
              </Link>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="max-md:size-10"
                disabled={removing}
                aria-label={t("Remove row from {page}", { page: u.pageName })}
                title={t("Remove row from {page}", { page: u.pageName })}
                onClick={() => void remove(u)}
              >
                <X size={14} />
              </Button>
            </li>
          ))}
          {originUse ? (
            <li>
              <Link
                className="block px-3 py-2.5 text-sm text-primary underline max-md:flex max-md:min-h-10 max-md:items-center"
                to={originUse.href}
              >
                {originUseLabel(originUse)}
              </Link>
            </li>
          ) : null}
        </ul>
      ) : !usage.pickedOn?.length ? (
        <p className="text-sm text-fg-muted">
          {t("Not on any page yet. Add it as a row on Home or a library's Recommendations.")}
        </p>
      ) : null}
      {usage.pickedOn?.length ? (
        <p className="text-sm text-fg-muted">{automaticUseLabel(usage.pickedOn)}</p>
      ) : null}
      <AddToPageButton
        spec={spec ?? { id: collectionId, name: collectionName }}
        usedPages={new Set(usage.data.map((u) => u.page))}
        variant="link"
      />
    </div>
  );
}

export type OriginUse = { name: string; href: string; draft: boolean };

export function originUseLabel(use: OriginUse): string {
  return use.draft ? t("On {page} (not saved yet)", { page: use.name }) : use.name;
}

/** One line for read-only summaries: "Home · Movies › Recommendations". */
export function usedOnSummary(
  uses: CollectionUse[] | undefined,
  origin?: OriginUse,
  pickedOn?: string[],
): string {
  const pages = [
    ...(uses ?? []).map((u) => u.pageName),
    ...(origin ? [originUseLabel(origin)] : []),
    ...(pickedOn ?? []),
  ];
  if (!pages.length) return uses ? t("Not on any page") : "…";
  return [...new Set(pages)].join(" · ");
}
