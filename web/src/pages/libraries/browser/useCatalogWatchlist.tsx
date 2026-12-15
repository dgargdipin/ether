import { Button, Popover, toast } from "@braedonsaunders/appkit-ui";
import { Bookmark, ChevronDown, Users } from "lucide-react";
import { useState } from "react";
import { t } from "../../../i18n";
import { api, apiFetch } from "../../../lib/api";
import { useAsync } from "../../../lib/hooks";
import { CatalogToolbarAction } from "./CatalogToolbarTooltip";

function WatchlistViewerPicker({
  viewers,
  targets,
  onChange,
  compact,
}: {
  viewers: Awaited<ReturnType<typeof api.viewers>>;
  targets: number[];
  onChange: (ids: number[]) => void;
  compact: boolean;
}) {
  const [open, setOpen] = useState(false);
  const active = viewers.filter((v) => v.accessStatus !== "inactive");
  if (!active.length) return null;
  const hint = t("Plex watchlist changes stay in Ether. Plex sync may restore removed titles.");
  return (
    <Popover
      open={open}
      onOpenChange={setOpen}
      trigger={
        compact ? (
          <CatalogToolbarAction
            collapse="viewers"
            variant="outline"
            label={t("Viewers")}
            icon={<Users size={14} />}
            aria-expanded={open}
            onClick={() => setOpen(!open)}
          >
            {t("Viewers")} <ChevronDown size={14} />
          </CatalogToolbarAction>
        ) : (
          <Button
            size="sm"
            variant="outline"
            aria-expanded={open}
            title={hint}
            onClick={() => setOpen(!open)}
          >
            {t("Watchlist viewers")} <ChevronDown size={14} />
          </Button>
        )
      }
    >
      <div className="grid max-h-72 min-w-48 gap-2 overflow-y-auto p-3 text-sm">
        {active.map((v) => (
          <label key={v.id} className="flex items-center gap-2">
            <input
              type="checkbox"
              checked={targets.includes(v.id)}
              disabled={!targets.includes(v.id) && targets.length >= 10}
              onChange={(e) =>
                onChange(
                  e.target.checked ? [...targets, v.id] : targets.filter((id) => id !== v.id),
                )
              }
            />
            {v.title || v.username}
          </label>
        ))}
        {compact && <p className="max-w-64 text-xs text-fg-muted">{hint}</p>}
      </div>
    </Popover>
  );
}

export function useCatalogWatchlist(keys: string[]) {
  const viewers = useAsync(() => api.viewers(), []);
  const [chosen, setChosen] = useState<number[] | null>(null);
  const targets =
    chosen ??
    viewers.data
      ?.filter((v) => v.isOwner)
      .map((v) => v.id)
      .slice(0, 1) ??
    [];
  const membership = useAsync(
    async (signal) => {
      const pairs = await Promise.all(
        targets.map(
          async (id) =>
            [
              id,
              await apiFetch<Record<string, boolean>>(`/discovery/users/${id}/membership`, {
                method: "POST",
                body: JSON.stringify({ keys }),
                signal,
              }),
            ] as const,
        ),
      );
      return Object.fromEntries(pairs);
    },
    [targets.join(","), keys.join(",")],
  );
  const [writing, setWriting] = useState(false);
  const allSaved = (key: string) =>
    targets.length > 0 && targets.every((id) => membership.data?.[id]?.[key]);
  const toggleWatchlist = async (key: string) => {
    const add = !allSaved(key);
    setWriting(true);
    try {
      const responses = await Promise.allSettled(
        targets.map((id) =>
          apiFetch<{ traktPending: boolean }>(`/discovery/users/${id}/catalog/${key}`, {
            method: add ? "PUT" : "DELETE",
          }),
        ),
      );
      if (responses.some((r) => r.status === "rejected"))
        toast.error(t("Some watchlists could not be updated. Try again."));
      if (responses.some((r) => r.status === "fulfilled" && r.value.traktPending))
        toast.info(t("Changed in Ether. Ether will try Trakt again."));
      await membership.reload();
    } finally {
      setWriting(false);
    }
  };
  const watchlistPicker = (compact = false) => (
    <WatchlistViewerPicker
      viewers={viewers.data ?? []}
      targets={targets}
      onChange={setChosen}
      compact={compact}
    />
  );
  const watchButton = (key: string) => (
    <div className="catalog-watchlist-action">
      <Button
        size="sm"
        variant="outline"
        disabled={!targets.length || membership.loading || !!membership.error || writing}
        aria-pressed={allSaved(key)}
        onClick={() => void toggleWatchlist(key)}
      >
        <Bookmark size={14} fill={allSaved(key) ? "currentColor" : "none"} />
        {allSaved(key) ? t("Remove from Watchlist") : t("Add to Watchlist")}
      </Button>
      {targets.length > 1 && !membership.loading && !membership.error ? (
        <span>
          {t("Watchlist")} {targets.filter((id) => membership.data?.[id]?.[key]).length}/
          {targets.length}
        </span>
      ) : null}
    </div>
  );
  const addBulkWatchlist = async (titleKeys: string[]) => {
    setWriting(true);
    let failed = false;
    let traktPending = false;
    try {
      // Bound write concurrency to the selected viewer count (at most ten).
      for (const key of titleKeys) {
        const responses = await Promise.allSettled(
          targets.map((id) =>
            apiFetch<{ traktPending: boolean }>(`/discovery/users/${id}/catalog/${key}`, {
              method: "PUT",
            }),
          ),
        );
        failed ||= responses.some((response) => response.status === "rejected");
        traktPending ||= responses.some(
          (response) => response.status === "fulfilled" && response.value.traktPending,
        );
      }
      await membership.reload();
      if (traktPending) toast.info(t("Changed in Ether. Ether will try Trakt again."));
      if (failed) throw new Error("Watchlist update failed");
    } finally {
      setWriting(false);
    }
  };
  return {
    viewers: viewers.data,
    error: viewers.error || membership.error,
    watchButton,
    watchlistPicker,
    addBulkWatchlist: targets.length ? addBulkWatchlist : undefined,
  };
}
