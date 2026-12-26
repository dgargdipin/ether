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
  inline = false,
}: {
  viewers: Awaited<ReturnType<typeof api.viewers>>;
  targets: number[];
  onChange: (ids: number[]) => void;
  compact: boolean;
  inline?: boolean | "drawer";
}) {
  const [open, setOpen] = useState(false);
  const active = viewers.filter((v) => v.accessStatus !== "inactive");
  if (!active.length) return null;
  const hint = t("Plex watchlist changes stay in Ether. Plex sync may restore removed titles.");
  const checkboxes = active.map((v) => (
    <label key={v.id} className="flex items-center gap-2 max-md:min-h-10">
      <input
        type="checkbox"
        checked={targets.includes(v.id)}
        disabled={!targets.includes(v.id) && targets.length >= 10}
        onChange={(e) =>
          onChange(e.target.checked ? [...targets, v.id] : targets.filter((id) => id !== v.id))
        }
      />
      <span className="min-w-0 break-words">{v.title || v.username}</span>
    </label>
  ));
  if (inline) {
    const inDrawer = inline === "drawer";
    return (
      <div className="space-y-1.5">
        {inDrawer ? null : (
          <div className="text-xs font-medium text-fg-muted">{t("Watchlist viewers")}</div>
        )}
        <div
          className={
            inDrawer ? "grid gap-2 text-sm" : "grid max-h-48 gap-1 overflow-y-auto text-sm"
          }
        >
          {checkboxes}
        </div>
        {inDrawer ? <p className="text-xs text-fg-muted">{hint}</p> : null}
      </div>
    );
  }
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
      <div className="grid max-h-72 min-w-48 max-w-[calc(100vw-2rem)] gap-2 overflow-y-auto p-3 text-sm">
        {checkboxes}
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
  const watchlistPicker = (compact = false, inline: boolean | "drawer" = false) =>
    viewers.data?.some((viewer) => viewer.accessStatus !== "inactive") ? (
      <WatchlistViewerPicker
        viewers={viewers.data}
        targets={targets}
        onChange={setChosen}
        compact={compact}
        inline={inline}
      />
    ) : null;
  const watchlistAction = (key: string) => {
    const saved = allSaved(key);
    return {
      saved,
      label: saved ? t("Remove from Watchlist") : t("Add to Watchlist"),
      disabled: !targets.length || membership.loading || !!membership.error || writing,
      toggle: () => void toggleWatchlist(key),
    };
  };
  const watchButton = (key: string) => {
    const { saved, label, disabled, toggle } = watchlistAction(key);
    return (
      <div className="catalog-watchlist-action">
        <Button
          size="sm"
          variant="outline"
          disabled={disabled}
          aria-pressed={saved}
          onClick={toggle}
        >
          <Bookmark size={14} fill={saved ? "currentColor" : "none"} />
          <span>{label}</span>
        </Button>
        {targets.length > 1 && !membership.loading && !membership.error ? (
          <span>
            {t("Watchlist")} {targets.filter((id) => membership.data?.[id]?.[key]).length}/
            {targets.length}
          </span>
        ) : null}
      </div>
    );
  };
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
    watchlistAction,
    watchlistPicker,
    addBulkWatchlist: targets.length ? addBulkWatchlist : undefined,
  };
}
