import { Button, Input, Popover, Spinner, cn } from "@braedonsaunders/appkit-ui";
import { Check, ChevronDown, Film, Search, Shuffle, X } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { Artwork } from "../../../components/Artwork";
import { t } from "../../../i18n";
import { api, errorMessage, isAbort } from "../../../lib/api";
import type { TitleCard } from "../../../lib/contract";

export type PosterSubjectPickerProps = {
  value: TitleCard | null;
  quickPicks: TitleCard[];
  loading?: boolean;
  onSelect: (card: TitleCard) => void;
  onShuffle: () => void;
  canShuffle?: boolean;
  showShuffle?: boolean;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
};

function kindLabel(card: TitleCard): string {
  if (card.type === "movie") return t("Movie");
  if (card.type === "show") return t("Show");
  return card.kindLabel ?? "";
}

export function PosterSubjectPicker({
  value,
  quickPicks,
  loading = false,
  onSelect,
  onShuffle,
  canShuffle = false,
  showShuffle = true,
  open: controlledOpen,
  onOpenChange,
}: PosterSubjectPickerProps) {
  const [internalOpen, setInternalOpen] = useState(false);
  const open = controlledOpen ?? internalOpen;
  const setOpen = (next: boolean | ((prev: boolean) => boolean)) => {
    const resolved = typeof next === "function" ? next(open) : next;
    setInternalOpen(resolved);
    onOpenChange?.(resolved);
  };
  const [query, setQuery] = useState("");
  const [searching, setSearching] = useState(false);
  const [results, setResults] = useState<TitleCard[]>([]);
  const [searchError, setSearchError] = useState<string | null>(null);
  const inputRef = useRef<HTMLInputElement>(null);

  const needle = query.trim().replace(/\s+/g, " ");

  useEffect(() => {
    if (!open) return;
    const frame = requestAnimationFrame(() => inputRef.current?.focus());
    return () => cancelAnimationFrame(frame);
  }, [open]);

  useEffect(() => {
    if (!open || !needle) {
      setSearching(false);
      setResults([]);
      setSearchError(null);
      return;
    }

    setSearching(true);
    setSearchError(null);
    const ctl = new AbortController();
    const timer = window.setTimeout(() => {
      api
        .searchCatalog(needle, undefined, 16, ctl.signal, true)
        .then((items) => {
          if (ctl.signal.aborted) return;
          const deduped = [...new Map(items.map((item) => [item.key, item])).values()];
          const preferred = deduped.filter((item) => item.type === "movie" || item.type === "show");
          setResults(preferred.length > 0 ? preferred : deduped);
          setSearching(false);
        })
        .catch((err) => {
          if (ctl.signal.aborted || isAbort(err)) return;
          setSearchError(errorMessage(err));
          setResults([]);
          setSearching(false);
        });
    }, 220);

    return () => {
      window.clearTimeout(timer);
      ctl.abort();
    };
  }, [open, needle]);

  const picks = useMemo(() => {
    const map = new Map<string, TitleCard>();
    if (value) map.set(value.key, value);
    for (const card of quickPicks) {
      if (!map.has(card.key)) map.set(card.key, card);
      if (map.size >= 16) break;
    }
    return [...map.values()];
  }, [value, quickPicks]);

  const pick = (card: TitleCard) => {
    onSelect(card);
    setOpen(false);
    setQuery("");
  };

  const triggerLabel = value
    ? value.year
      ? `${value.title} (${value.year})`
      : value.title
    : loading
      ? t("Loading…")
      : t("Pick a title");

  const renderList = (items: TitleCard[]) => (
    <ul className="app-scroll max-h-72 space-y-0.5 overflow-y-auto" role="listbox">
      {items.map((card) => {
        const selected = value?.key === card.key;
        const meta = [card.year ? String(card.year) : "", kindLabel(card)]
          .filter(Boolean)
          .join(" · ");
        return (
          <li key={card.key} role="option" aria-selected={selected}>
            <button
              type="button"
              onClick={() => pick(card)}
              className={cn(
                "flex w-full items-center gap-2.5 rounded-md px-1.5 py-1 text-left transition-colors",
                selected ? "bg-primary-subtle text-primary" : "hover:bg-surface-hover text-fg",
              )}
            >
              <Artwork
                src={card.poster}
                mediaClass={card.mediaClass}
                alt=""
                title=""
                className="h-9 w-6 shrink-0 rounded-sm"
                icon={<Film size={11} />}
              />
              <span className="min-w-0 flex-1">
                <span className="block truncate text-xs font-medium text-fg">{card.title}</span>
                {meta ? (
                  <span className="block truncate text-[11px] text-fg-muted">{meta}</span>
                ) : null}
              </span>
              {selected ? <Check size={14} className="shrink-0 text-primary" /> : null}
            </button>
          </li>
        );
      })}
    </ul>
  );

  return (
    <div className="flex min-w-0 items-center gap-1.5">
      <Popover
        open={open}
        onOpenChange={(nextOpen) => {
          setOpen(nextOpen);
          if (!nextOpen) setQuery("");
        }}
        align="start"
        className="z-[80] w-80 max-w-[calc(100vw-2rem)] p-2.5"
        trigger={
          <button
            type="button"
            aria-label={t("Preview title")}
            title={triggerLabel}
            aria-haspopup="listbox"
            aria-expanded={open}
            onClick={() => setOpen((o) => !o)}
            className={cn(
              "inline-flex h-8 w-[176px] max-w-full items-center gap-1.5 rounded-lg border border-border bg-surface px-2 text-xs font-medium text-fg shadow-xs transition-colors hover:border-border-strong hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
              open && "border-primary/40 bg-primary-subtle",
            )}
          >
            {value?.poster ? (
              <Artwork
                src={value.poster}
                mediaClass={value.mediaClass}
                alt=""
                title=""
                className="h-5 w-[14px] shrink-0 rounded-[2px]"
                icon={<Film size={10} />}
              />
            ) : (
              <span className="grid h-5 w-[14px] shrink-0 place-items-center rounded-[2px] bg-bg-subtle text-fg-subtle">
                <Film size={10} />
              </span>
            )}
            <span className="min-w-0 flex-1 truncate text-left">{triggerLabel}</span>
            <ChevronDown size={13} className="shrink-0 text-fg-subtle" />
          </button>
        }
      >
        <div className="relative">
          <Search
            size={13}
            className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            ref={inputRef}
            value={query}
            onChange={(e) => setQuery(e.currentTarget.value)}
            placeholder={t("Search movies & shows…")}
            aria-label={t("Search movies & shows…")}
            className="h-8 pl-8 pr-7 text-xs"
          />
          {query ? (
            <button
              type="button"
              aria-label={t("Clear search")}
              onClick={() => {
                setQuery("");
                inputRef.current?.focus();
              }}
              className="absolute right-1.5 top-1/2 -translate-y-1/2 rounded p-0.5 text-fg-subtle hover:bg-surface-hover hover:text-fg"
            >
              <X size={13} />
            </button>
          ) : null}
        </div>

        {!needle ? (
          <div className="mt-2">
            <div className="mb-1 px-1.5 text-[10px] font-semibold uppercase tracking-wider text-fg-subtle">
              {t("Quick picks")}
            </div>
            {picks.length > 0 ? (
              renderList(picks)
            ) : (
              <p className="px-2 py-5 text-center text-xs text-fg-muted">
                {loading ? t("Loading…") : t("No catalogue artwork yet")}
              </p>
            )}
          </div>
        ) : searching ? (
          <div className="flex items-center justify-center gap-2 py-6 text-xs text-fg-muted">
            <Spinner size={14} />
            <span>{t("Searching…")}</span>
          </div>
        ) : searchError ? (
          <p className="px-2 py-5 text-center text-xs text-danger">{searchError}</p>
        ) : results.length === 0 ? (
          <p className="px-2 py-5 text-center text-xs text-fg-muted">{t("No matching titles")}</p>
        ) : (
          <div className="mt-2">{renderList(results)}</div>
        )}
      </Popover>

      {showShuffle ? (
        <Button
          size="icon"
          variant="outline"
          className="h-8 w-8 shrink-0"
          aria-label={t("Try another artwork")}
          title={t("Try another artwork")}
          disabled={!canShuffle || loading}
          onClick={onShuffle}
        >
          <Shuffle size={14} />
        </Button>
      ) : null}
    </div>
  );
}
