import { Badge, Button, toast } from "@braedonsaunders/appkit-ui";
import { Check, LoaderCircle, Plus } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel } from "../../../components/feedback";
import { TitleSearch } from "../../../components/pickers";
import { t, tn } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import type { TitleCard } from "../../../lib/contract";

export type PickableLibrary = {
  id: number;
  name: string;
  mediaType: string;
  itemCount?: number;
  included?: boolean;
};

export type MainLibraryOption = {
  label: string;
  description: string;
  included: boolean;
  onAdd: () => Promise<void>;
  onRemove: () => Promise<void>;
};

export function pickableLibraries(signal: AbortSignal, titleKey?: string) {
  const query = titleKey ? `?title=${encodeURIComponent(titleKey)}` : "";
  return apiFetch<PickableLibrary[]>(`/libraries/pickable${query}`, { signal });
}

function mediaTypeLabel(mediaType: string): string {
  if (mediaType === "show") return t("TV shows");
  if (mediaType === "movie") return t("Movies");
  return t("Movies & TV shows");
}

export function LibraryPicks({
  target,
  existingKeys,
  titleKey,
  choices,
  mainLibrary,
  onCreateTitle,
  onClose,
  onAdded,
}: {
  target?: PickableLibrary;
  existingKeys?: string[];
  titleKey?: string;
  choices?: PickableLibrary[];
  mainLibrary?: MainLibraryOption;
  onCreateTitle?: () => void;
  onClose: () => void;
  onAdded: () => void;
}) {
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [addedKeys, setAddedKeys] = useState<Set<string>>(() => new Set(existingKeys));
  const [addedLibraries, setAddedLibraries] = useState<Set<number>>(
    () =>
      new Set((choices ?? []).filter((library) => library.included).map((library) => library.id)),
  );
  const [countDelta, setCountDelta] = useState<Record<number, number>>({});
  const [mainAdded, setMainAdded] = useState<boolean>(mainLibrary?.included ?? false);
  const membershipAbort = useRef<AbortController | null>(null);

  useEffect(() => {
    setMainAdded(mainLibrary?.included ?? false);
  }, [mainLibrary?.included]);

  useEffect(() => {
    if (!choices) return;
    setAddedLibraries((previous) => {
      const next = new Set(previous);
      for (const library of choices) {
        if (library.included) next.add(library.id);
      }
      return next;
    });
  }, [choices]);

  useEffect(() => {
    if (!existingKeys?.length) return;
    setAddedKeys((previous) => {
      const next = new Set(previous);
      for (const key of existingKeys) next.add(key);
      return next;
    });
  }, [existingKeys]);

  useEffect(() => () => membershipAbort.current?.abort(), []);

  const checkSearchResults = useCallback(
    (items: TitleCard[]) => {
      if (!target || items.length === 0) return;
      membershipAbort.current?.abort();
      const ctl = new AbortController();
      membershipAbort.current = ctl;
      void apiFetch<Record<string, boolean>>(`/libraries/${target.id}/titles/membership`, {
        method: "POST",
        body: JSON.stringify({ keys: items.map((item) => item.key) }),
        signal: ctl.signal,
      })
        .then((membership) => {
          if (ctl.signal.aborted || !membership) return;
          setAddedKeys((previous) => {
            const next = new Set(previous);
            for (const item of items) {
              if (membership[item.key]) next.add(item.key);
              else next.delete(item.key);
            }
            return next;
          });
        })
        .catch(() => {
          /* Keep optimistic/initial state if membership check is unavailable. */
        });
    },
    [target],
  );

  const busy = busyKey !== null;

  async function addTitleToTarget(title: TitleCard) {
    if (!target || busy) return;
    setBusyKey(title.key);
    setError(null);
    try {
      await apiFetch(`/libraries/${target.id}/titles/${encodeURIComponent(title.key)}`, {
        method: "PUT",
      });
      setAddedKeys((previous) => new Set(previous).add(title.key));
      toast.success(t("Added to library"));
      onAdded();
    } catch (e) {
      setError(e);
    } finally {
      setBusyKey(null);
    }
  }

  async function removeTitleFromTarget(title: TitleCard) {
    if (!target || busy) return;
    setBusyKey(title.key);
    setError(null);
    try {
      await apiFetch(`/libraries/${target.id}/titles/${encodeURIComponent(title.key)}`, {
        method: "DELETE",
      });
      setAddedKeys((previous) => {
        const next = new Set(previous);
        next.delete(title.key);
        return next;
      });
      toast.success(t("Removed from library"));
      onAdded();
    } catch (e) {
      setError(e);
    } finally {
      setBusyKey(null);
    }
  }

  async function toggleLibrary(library: PickableLibrary) {
    if (!titleKey || busy) return;
    const isAdded = addedLibraries.has(library.id);
    setBusyKey(`lib:${library.id}`);
    setError(null);
    try {
      await apiFetch(`/libraries/${library.id}/titles/${encodeURIComponent(titleKey)}`, {
        method: isAdded ? "DELETE" : "PUT",
      });
      setAddedLibraries((previous) => {
        const next = new Set(previous);
        if (isAdded) next.delete(library.id);
        else next.add(library.id);
        return next;
      });
      setCountDelta((previous) => ({
        ...previous,
        [library.id]: (previous[library.id] ?? 0) + (isAdded ? -1 : 1),
      }));
      toast.success(
        isAdded
          ? t("Removed from {name}", { name: library.name })
          : t("Added to {name}", { name: library.name }),
      );
      onAdded();
    } catch (e) {
      setError(e);
    } finally {
      setBusyKey(null);
    }
  }

  async function toggleMainLibrary() {
    if (!mainLibrary || busy) return;
    setBusyKey("main");
    setError(null);
    try {
      if (mainAdded) {
        await mainLibrary.onRemove();
        setMainAdded(false);
        toast.success(t("Removed from library"));
      } else {
        await mainLibrary.onAdd();
        setMainAdded(true);
        toast.success(t("Added to library"));
      }
      onAdded();
    } catch (e) {
      setError(e);
    } finally {
      setBusyKey(null);
    }
  }

  return (
    <Drawer
      open
      title={target ? t("Add to {name}", { name: target.name }) : t("Add to library")}
      onClose={() => !busy && onClose()}
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          {target && onCreateTitle ? (
            <Button
              size="sm"
              variant="ghost"
              disabled={busy}
              onClick={() => {
                onClose();
                onCreateTitle();
              }}
            >
              {t("Create custom title")}
            </Button>
          ) : (
            <span />
          )}
          <Button size="sm" disabled={busy} onClick={() => !busy && onClose()}>
            {t("Done")}
          </Button>
        </div>
      }
    >
      <div className="space-y-3">
        {target ? (
          <TitleSearch
            type={target.mediaType}
            includeUnbrowsable
            autoFocus
            excludeKeys={addedKeys}
            action="add"
            disabled={busy}
            busyKey={busyKey ?? undefined}
            onResults={checkSearchResults}
            onPick={(title) => void addTitleToTarget(title)}
            onRemove={(title) => void removeTitleFromTarget(title)}
          />
        ) : (
          <div className="divide-y divide-border overflow-hidden rounded-lg border border-border">
            {mainLibrary ? (
              <button
                type="button"
                disabled={busy}
                aria-pressed={mainAdded}
                onClick={() => void toggleMainLibrary()}
                className="flex w-full items-center justify-between gap-3 bg-surface px-3.5 py-3 text-left transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50 disabled:opacity-60"
              >
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-sm font-medium text-fg">
                    {mainLibrary.label}
                  </span>
                  <span className="block text-xs text-fg-muted">{mainLibrary.description}</span>
                </span>
                {busyKey === "main" ? (
                  <LoaderCircle
                    size={14}
                    className="shrink-0 animate-spin text-fg-subtle"
                    aria-hidden
                  />
                ) : mainAdded ? (
                  <Badge variant="success" className="shrink-0 gap-1">
                    <Check size={12} aria-hidden />
                    {t("Added")}
                  </Badge>
                ) : (
                  <span className="inline-flex shrink-0 items-center gap-1 text-xs font-medium text-fg-muted">
                    {t("Add")}
                    <Plus size={14} aria-hidden />
                  </span>
                )}
              </button>
            ) : null}
            {choices?.map((library) => {
              const isAdded = addedLibraries.has(library.id);
              const rowBusy = busyKey === `lib:${library.id}`;
              const count =
                library.itemCount !== undefined
                  ? Math.max(0, library.itemCount + (countDelta[library.id] ?? 0))
                  : undefined;
              const subtitle = [
                mediaTypeLabel(library.mediaType),
                count !== undefined ? tn(count, "{count} title", "{count} titles") : undefined,
              ]
                .filter(Boolean)
                .join(" · ");
              return (
                <button
                  key={library.id}
                  type="button"
                  disabled={busy}
                  aria-pressed={isAdded}
                  onClick={() => void toggleLibrary(library)}
                  className="flex w-full items-center justify-between gap-3 bg-surface px-3.5 py-3 text-left transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50 disabled:opacity-60"
                >
                  <span className="min-w-0 flex-1">
                    <span className="block truncate text-sm font-medium text-fg">
                      {library.name}
                    </span>
                    <span className="block text-xs text-fg-muted">{subtitle}</span>
                  </span>
                  {rowBusy ? (
                    <LoaderCircle
                      size={14}
                      className="shrink-0 animate-spin text-fg-subtle"
                      aria-hidden
                    />
                  ) : isAdded ? (
                    <Badge variant="success" className="shrink-0 gap-1">
                      <Check size={12} aria-hidden />
                      {t("Added")}
                    </Badge>
                  ) : (
                    <span className="inline-flex shrink-0 items-center gap-1 text-xs font-medium text-fg-muted">
                      {t("Add")}
                      <Plus size={14} aria-hidden />
                    </span>
                  )}
                </button>
              );
            })}
          </div>
        )}
        {error ? <ErrorPanel error={error} /> : null}
      </div>
    </Drawer>
  );
}
