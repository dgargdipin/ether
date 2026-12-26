import {
  Button,
  SearchSelect,
  Spinner,
  SubtabNav,
  cn,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { ChevronDown, ImageIcon, Pin, Puzzle, RotateCcw, Trash2, Upload } from "lucide-react";
import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../../app-context";
import { ActionMenu } from "../../../components/ActionMenu";
import { Artwork } from "../../../components/Artwork";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel, MutationError } from "../../../components/feedback";
import { ListInput } from "../../../components/fields";
import { TitleSearch } from "../../../components/pickers";
import { t } from "../../../i18n";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import { useLocale } from "../../../i18n/react";
import { API_BASE, CONFIG_SAVED, api, apiFetch } from "../../../lib/api";
import type { TitleCard } from "../../../lib/contract";
import { useAsync } from "../../../lib/hooks";
import { metadataSources } from "../../../lib/metadataSources";
import type { EtherConfig } from "../../../lib/types";
import { titleScheduleApi } from "../../libraries/browser/titleSchedule";
import {
  ArtworkGallery,
  ArtworkGalleryFilter,
  ArtworkGalleryFilters,
  ArtworkGalleryTile,
} from "./ArtworkGallery";
import { MediuxSets } from "./MediuxSets";

export type TitleArtworkTab = "mediux" | "tmdb" | "plugins" | "upload";

type Variant = { path: string; language?: string; tags?: string[] };
type Art = {
  posters?: Variant[];
  backdrops?: Variant[];
  stills?: Variant[];
  pinnedPoster?: string;
  pinnedBackdrop?: string;
  pinnedStill?: string;
};

/** The item a tab edits: the title itself, one of its seasons, or one episode. */
type Part = {
  key: string;
  type: "title" | "season" | "episode" | "collection";
  label: string;
};

export function useCanChangeArtwork() {
  const boot = useAppOptional()?.boot;
  return Boolean(boot?.authenticated && !boot.admins);
}

export function titleArtworkTarget(title: TitleCard): Part {
  const { type, key, title: label } = title;
  return { key, type: type === "season" || type === "episode" ? type : "title", label };
}

export function appendArtworkRevision(url: string | undefined, revision: number) {
  return url && revision ? url + (url.includes("?") ? "&" : "?") + "refresh=" + revision : url;
}

/** The actions for a season, episode or collection already in view. */
export function ArtworkActionsMenu({
  target,
  label,
  items = [],
  onSaved,
}: {
  target?: Part;
  label?: string;
  items?: ContextMenuEntry[];
  onSaved: () => void;
}) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  return (
    <>
      <ActionMenu
        triggerRef={trigger}
        label={label}
        variant="outline"
        scrollable
        items={[
          ...(target
            ? [
                {
                  key: "artwork",
                  label: t("Change artwork…"),
                  icon: ImageIcon,
                  onSelect: () => setOpen(true),
                },
              ]
            : []),
          ...items,
        ]}
      />
      {target ? (
        <TitleArtworkDrawer
          open={open}
          fixedTarget={target}
          restoreFocusTo={() => trigger.current}
          onClose={() => setOpen(false)}
          onSaved={onSaved}
        />
      ) : null}
    </>
  );
}

/** A collection the server can address with a rating key (not every collection has one). */
type CollectionTarget = { key: string; name: string };

const seasonLabel = (n: number) =>
  n === 0 ? t("Specials") : t("Season {number}", { number: String(n) });

/**
 * Seasons (with Specials) and, for a chosen season, its episodes. Only loaded
 * when a show's TMDB or Upload tab actually needs a part picker.
 */
function useShowParts(show: TitleCard | null, enabled: boolean, season: number | null) {
  const key = show?.type === "show" && enabled ? show.key : null;
  const schedule = useAsync(
    async (signal) => (key ? titleScheduleApi.show(key, signal) : null),
    [key],
    key ?? "",
  );
  const episodes = useAsync(
    async (signal) => (key && season != null ? titleScheduleApi.season(key, season, signal) : []),
    [key, season],
    `${key}:${season}`,
  );
  return { schedule, episodes };
}

/** One title's artwork: MediUX sets, TMDB choices, plugin art and uploads, edited in a drawer. */
export function TitleArtworkDrawer({
  open,
  title = null,
  fixedTarget,
  lang = "en",
  initialTab = "mediux",
  onPickTitle,
  onClose,
  onSaved,
  restoreFocusTo,
}: {
  open: boolean;
  title?: TitleCard | null;
  fixedTarget?: Part;
  lang?: string;
  initialTab?: TitleArtworkTab;
  onPickTitle?: (card: TitleCard) => void;
  onClose: () => void;
  onSaved: () => void;
  restoreFocusTo?: () => HTMLElement | null;
}) {
  const { locale } = useLocale();
  const [requestedTab, setTab] = useState<TitleArtworkTab>(initialTab);
  const [importOpen, setImportOpen] = useState(false);
  const [pickerOpen, setPickerOpen] = useState(false);
  const pickerId = useId();
  const [footerEl, setFooterEl] = useState<HTMLDivElement | null>(null);
  const [part, setPart] = useState<Part | null>(null);
  const [season, setSeason] = useState<number | null>(null);
  const [collection, setCollection] = useState<CollectionTarget | null>(null);

  useEffect(() => {
    if (open) {
      setTab(initialTab);
    } else {
      setImportOpen(false);
      setPickerOpen(false);
      setPart(null);
      setSeason(null);
      setCollection(null);
    }
  }, [open, initialTab]);
  useEffect(() => {
    setPart(null);
    setSeason(null);
  }, [title?.key]);
  const collections = useAsync(
    async () =>
      pickerOpen
        ? (await api.collections())
            .map((c) => ({ key: c.key ?? "", name: c.name }))
            .filter((c) => c.key)
        : null,
    [pickerOpen],
  );

  const mediuxSettings = useAsync(
    async (signal) =>
      open
        ? (
            await apiFetch<{ value: NonNullable<EtherConfig["mediux"]> }>("/config/mediux", {
              signal,
            })
          ).value
        : undefined,
    [],
    open ? "open" : "closed",
  );
  const reloadMediuxSettings = mediuxSettings.reload;
  useEffect(() => {
    if (!open) return;
    window.addEventListener(CONFIG_SAVED, reloadMediuxSettings);
    return () => window.removeEventListener(CONFIG_SAVED, reloadMediuxSettings);
  }, [open, reloadMediuxSettings]);
  const checkingMediux = mediuxSettings.loading && !mediuxSettings.data;
  const mediuxEnabled = mediuxSettings.data?.disabled === false;
  const tab = requestedTab === "mediux" && !mediuxEnabled ? "tmdb" : requestedTab;
  const sources = useAsync(
    (signal) => (open ? metadataSources(signal) : Promise.resolve([])),
    [open],
  );
  const fanartConfigured = sources.data?.some(
    ({ id, configured }) => id === "fanart" && configured,
  );

  const tabs = useMemo(
    () => [
      ...(mediuxEnabled ? [{ key: "mediux", label: t("MediUX Sets") }] : []),
      {
        key: "tmdb",
        label: fanartConfigured
          ? t("{first} & {second}", { first: "TMDB", second: "Fanart.tv" })
          : t("TMDB"),
      },
      { key: "plugins", label: t("Plugins") },
      { key: "upload", label: t("Upload") },
    ],
    [locale, mediuxEnabled, fanartConfigured],
  );

  const target =
    fixedTarget ??
    (collection
      ? { key: collection.key, type: "collection" as const, label: collection.name }
      : title
        ? (part ?? titleArtworkTarget(title))
        : null);
  const usesParts =
    !checkingMediux && !fixedTarget && !collection && (tab === "tmdb" || tab === "upload");
  const parts = useShowParts(title, open && usesParts, season);

  const subtitle = collection
    ? t("{name} (collection)", { name: collection.name })
    : title
      ? title.year
        ? t("{title} ({year})", { title: title.title, year: String(title.year) })
        : title.title
      : t("Choose a title");

  const titlePickerButton = (
    <button
      type="button"
      aria-expanded={pickerOpen}
      aria-controls={pickerId}
      aria-label={t("Change title: {title}", { title: subtitle })}
      onClick={() => setPickerOpen((v) => !v)}
      className="inline-flex max-w-full items-center gap-1 rounded text-sm text-fg-muted hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
    >
      <span className="truncate">{subtitle}</span>
      <ChevronDown
        size={13}
        aria-hidden="true"
        className={cn("shrink-0 transition-transform", pickerOpen && "rotate-180")}
      />
    </button>
  );

  // The chooser opens in the drawer body: a popover inside the drawer header
  // would sit outside the dialog's focus trap.
  const titlePicker = pickerOpen ? (
    <div id={pickerId} className="space-y-2 rounded-xl border border-border bg-bg-subtle p-3">
      <TitleSearch
        autoFocus
        placeholder={t("Find another movie or show…")}
        onPick={(picked) => {
          setPickerOpen(false);
          setCollection(null);
          onPickTitle?.(picked);
        }}
      />
      {collections.data?.length ? (
        <div className="border-t border-border pt-2">
          <p className="px-1 pb-1 text-[11px] font-semibold uppercase tracking-wide text-fg-subtle">
            {t("Collections")}
          </p>
          <ul className="app-scroll max-h-48 space-y-0.5 overflow-y-auto">
            {collections.data.map((c) => (
              <li key={c.key}>
                <button
                  type="button"
                  aria-pressed={collection?.key === c.key}
                  onClick={() => {
                    setPickerOpen(false);
                    setCollection(c);
                  }}
                  className={cn(
                    "w-full truncate rounded-md px-2 py-1.5 text-left text-sm hover:bg-surface-hover",
                    collection?.key === c.key ? "bg-primary-subtle text-primary" : "text-fg",
                  )}
                >
                  {c.name}
                </button>
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </div>
  ) : null;

  function onDrawerKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (!open || event.defaultPrevented || !(event.target instanceof HTMLElement)) return;
    const dialog = event.target.closest<HTMLElement>('[role="dialog"]');
    if (!dialog || document.querySelector("[data-ui-overlay]")) return;
    if (event.key === "Escape") {
      event.stopPropagation();
      onClose();
    }
    // Episode details can already be stacked over a title inspector. When the
    // artwork drawer is third, its Tab handling must take precedence over both.
    if (event.key === "Tab" && document.querySelectorAll("[data-drawer-layer]").length > 2) {
      event.stopPropagation();
      const focusable = Array.from(
        dialog.querySelectorAll<HTMLElement>(
          'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href], [tabindex="0"]',
        ),
      ).filter((el) => el.offsetParent !== null && el.tabIndex >= 0);
      const index = focusable.indexOf(event.target);
      const next = event.shiftKey
        ? (focusable[index - 1] ?? focusable.at(-1))
        : (focusable[index + 1] ?? focusable[0]);
      event.preventDefault();
      next?.focus();
    }
  }

  const drawer = (
    <Drawer
      open={open}
      onClose={onClose}
      onExitComplete={() => restoreFocusTo?.()?.focus({ preventScroll: true })}
      title={t("Title artwork")}
      description={fixedTarget ? fixedTarget.label : titlePickerButton}
      documentTitle={target?.label}
      size="lg"
      bodyClassName="artwork-drawer-scroll overflow-y-auto px-4 py-4 sm:px-6 sm:py-5"
      headerActions={
        target && mediuxEnabled ? (
          <Button
            size="sm"
            variant="outline"
            aria-pressed={importOpen}
            onClick={() => {
              setTab("mediux");
              setImportOpen((v) => !v);
            }}
          >
            {t("Import URL / YAML")}
          </Button>
        ) : null
      }
      subtabs={
        checkingMediux ? undefined : (
          <SubtabNav
            tabs={tabs}
            active={tab}
            onSelect={(key) => setTab(key as TitleArtworkTab)}
            ariaLabel={t("Artwork sources")}
          />
        )
      }
      footer={<div ref={setFooterEl} className="flex w-full" />}
    >
      {titlePicker ? <div className="mb-4">{titlePicker}</div> : null}
      {mediuxSettings.error ? (
        <ErrorPanel error={mediuxSettings.error} onRetry={reloadMediuxSettings} />
      ) : null}
      {checkingMediux ? (
        <div className="py-8 text-center">
          <Spinner size={20} label={t("Loading artwork choices")} />
        </div>
      ) : !target ? (
        <div className="space-y-4">
          <TitleSearch
            placeholder={t("Find a movie or show…")}
            onPick={(picked) => onPickTitle?.(picked)}
          />
          <p className="py-6 text-center text-sm text-fg-muted">
            {t("Search for a movie or show to choose its artwork.")}
          </p>
        </div>
      ) : (
        <div className="space-y-4">
          {usesParts && title?.type === "show" ? (
            <PartPicker
              part={target!}
              season={season}
              parts={parts}
              onSeason={(n) => {
                setSeason(n);
                setPart(
                  n == null
                    ? null
                    : (() => {
                        const s = parts.schedule.data?.seasons?.find((x) => x.season === n);
                        return s?.key
                          ? { key: s.key, type: "season" as const, label: seasonLabel(n) }
                          : null;
                      })(),
                );
              }}
              onPart={setPart}
            />
          ) : null}
          {tab === "mediux" ? (
            <MediuxSets
              targetKey={target.key}
              targetLabel={target.label}
              importOpen={importOpen}
              onImportOpenChange={setImportOpen}
              footer={footerEl}
              onApplied={onSaved}
            />
          ) : tab === "tmdb" && target.type === "collection" ? (
            <p className="py-8 text-center text-sm text-fg-muted">
              {mediuxEnabled
                ? t(
                    "TMDB alternates are chosen per movie. Use MediUX Sets or Upload for a collection.",
                  )
                : t("TMDB alternates are chosen per movie. Use Upload for a collection.")}
            </p>
          ) : tab === "tmdb" ? (
            <CatalogueChoices
              target={target}
              lang={lang}
              footer={footerEl}
              onCancel={onClose}
              onSaved={() => {
                onSaved();
                onClose();
              }}
            />
          ) : tab === "plugins" ? (
            <PluginArtwork />
          ) : (
            <UploadArtwork target={target} onSaved={onSaved} />
          )}
        </div>
      )}
    </Drawer>
  );

  return (
    <div className="contents" onKeyDown={onDrawerKeyDown}>
      {drawer}
    </div>
  );
}

function PartPicker({
  part,
  season,
  parts,
  onSeason,
  onPart,
}: {
  part: Part;
  season: number | null;
  parts: ReturnType<typeof useShowParts>;
  onSeason: (n: number | null) => void;
  onPart: (part: Part | null) => void;
}) {
  const seasonId = useId();
  const episodeId = useId();
  const seasons = parts.schedule.data?.seasons ?? [];
  const episodes = parts.episodes.data ?? [];
  return (
    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
      <div className="space-y-1">
        <label htmlFor={seasonId} className="block text-xs font-medium text-fg-muted">
          {t("Artwork for")}
        </label>
        <SearchSelect
          id={seasonId}
          ariaLabel={t("Artwork for")}
          value={season == null ? "" : String(season)}
          options={[
            { value: "", label: t("Whole show") },
            ...[...seasons]
              .sort((a, b) => a.season - b.season)
              .map((s) => ({ value: String(s.season), label: seasonLabel(s.season) })),
          ]}
          onChange={(v) => onSeason(v === "" ? null : Number(v))}
          {...searchSelectLabels()}
        />
      </div>
      {season != null ? (
        <div className="space-y-1">
          <label htmlFor={episodeId} className="block text-xs font-medium text-fg-muted">
            {t("Episode")}
          </label>
          <SearchSelect
            id={episodeId}
            ariaLabel={t("Episode")}
            value={part.type === "episode" ? part.key : ""}
            options={[
              { value: "", label: t("Season poster") },
              ...episodes.map((e) => ({
                value: e.key,
                label: t("E{number} · {title}", { number: String(e.episode), title: e.title }),
              })),
            ]}
            onChange={(v) => {
              const ep = episodes.find((e) => e.key === v);
              if (!ep) {
                onSeason(season);
                return;
              }
              onPart({
                key: ep.key,
                type: "episode",
                label: t("S{season}E{episode} · {title}", {
                  season: String(ep.season).padStart(2, "0"),
                  episode: String(ep.episode).padStart(2, "0"),
                  title: ep.title,
                }),
              });
            }}
            {...searchSelectLabels()}
          />
        </div>
      ) : null}
    </div>
  );
}

const FANART_IMAGES = "https://assets.fanart.tv/fanart/";

function variantThumbSrc(path: string, tmdbSize: string): string {
  if (isFanartVariant(path)) {
    const size = tmdbSize === "w185" ? "preview" : "bigpreview";
    return `https://assets.fanart.tv/${size}/${path.slice(FANART_IMAGES.length)}`;
  }
  return path.startsWith("https://artworks.thetvdb.com/")
    ? path
    : `https://image.tmdb.org/t/p/${tmdbSize}${path}`;
}

function isFanartVariant(path: string): boolean {
  return path.startsWith(FANART_IMAGES);
}

function variantSource(path: string) {
  if (isFanartVariant(path)) return "Fanart.tv";
  if (path.startsWith("https://artworks.thetvdb.com/")) return "TVDB";
  return "TMDB";
}

function VariantLabels({
  variant,
  unknownLanguage,
}: {
  variant: Variant;
  unknownLanguage?: boolean;
}) {
  return (
    <span className="pointer-events-none absolute inset-x-1.5 bottom-1.5 z-10 flex flex-wrap gap-1 text-[10px] font-medium text-white">
      {!variant.language && !unknownLanguage ? (
        <span className="rounded bg-black/70 px-1.5 py-0.5">{t("Textless")}</span>
      ) : null}
      <span className="ml-auto rounded bg-black/70 px-1.5 py-0.5">
        {variantSource(variant.path)}
      </span>
    </span>
  );
}

const MAX_SAVED_VARIANTS = 50;

function savedVariants(
  saved: Variant[] | undefined,
  discovered: Variant[] | undefined,
  pinned: string | undefined,
) {
  // Discovery can return only the providers that answered. Keep saved
  // variants and tags, using an untagged alternative's slot for a new pin.
  const variants = [...(saved ?? [])];
  const newPin = discovered?.find(
    (variant) => variant.path === pinned && !variants.some((saved) => saved.path === pinned),
  );
  const limit = MAX_SAVED_VARIANTS - (newPin ? 1 : 0);
  while (variants.length > limit) {
    const alternative = variants.findLastIndex(
      (variant) => variant.path !== pinned && !variant.tags?.length,
    );
    if (alternative < 0) return null;
    variants.splice(alternative, 1);
  }

  const paths = new Set(variants.map((variant) => variant.path));
  for (const variant of discovered ?? []) {
    if (variants.length >= MAX_SAVED_VARIANTS) break;
    const reserve = newPin && variant.path !== newPin.path && !paths.has(newPin.path) ? 1 : 0;
    if (variants.length + reserve >= MAX_SAVED_VARIANTS || paths.has(variant.path)) continue;
    if (isFanartVariant(variant.path) && variant.path !== pinned) continue;
    variants.push(variant);
    paths.add(variant.path);
  }
  return variants;
}

/** Catalogue alternates for a title, season poster or episode still. */
function CatalogueChoices({
  target,
  lang,
  footer,
  onCancel,
  onSaved,
}: {
  target: Part;
  lang: string;
  footer: HTMLElement | null;
  onCancel: () => void;
  onSaved: () => void;
}) {
  const tagsInputId = useId();
  const [art, setArt] = useState<Art>({ posters: [], backdrops: [] });
  const [choices, setChoices] = useState<Art | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [sourceFilter, setSourceFilter] = useState("all");
  const [textlessOnly, setTextlessOnly] = useState(false);

  useEffect(() => {
    setSourceFilter("all");
    setTextlessOnly(false);
  }, [target.key]);

  useEffect(() => {
    const ctl = new AbortController();
    setChoices(null);
    setLoadError(null);
    setSaveError(null);
    void Promise.all([
      apiFetch<Art>(`/discovery/overlays/artwork/${target.key}`, { signal: ctl.signal }),
      apiFetch<Art>(`/discovery/overlays/variants/${target.key}?lang=${encodeURIComponent(lang)}`, {
        signal: ctl.signal,
      }),
    ])
      .then(([current, loaded]) => {
        if (ctl.signal.aborted) return;
        setChoices(loaded);
        setArt(current);
      })
      .catch((e) => {
        if (!ctl.signal.aborted) setLoadError(e);
      });
    return () => ctl.abort();
  }, [target.key, lang]);

  const save = async () => {
    setSaving(true);
    setSaveError(null);
    try {
      // Seasons and episodes patch their one slot so other choices stay untouched.
      let body: Art;
      if (target.type === "season") {
        body = { pinnedPoster: art.pinnedPoster ?? "" };
      } else if (target.type === "episode") {
        body = { pinnedStill: art.pinnedStill ?? "" };
      } else {
        const posters = savedVariants(art.posters, choices?.posters, art.pinnedPoster);
        const backdrops = savedVariants(art.backdrops, choices?.backdrops, art.pinnedBackdrop);
        if (!posters || !backdrops) {
          throw new Error(
            t(
              "You can save tags on up to {count} posters. Clear the tags on one saved poster to make room.",
              { count: MAX_SAVED_VARIANTS },
            ),
          );
        }
        body = { ...art, posters, backdrops };
      }
      await apiFetch(`/discovery/overlays/artwork/${target.key}`, {
        method: "PUT",
        body: JSON.stringify(body),
      });
      toast.success(t("Artwork saved"), { description: target.label });
      onSaved();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  const actions = (
    <div className="w-full space-y-2">
      {saveError ? <MutationError error={saveError} /> : null}
      <div className="flex w-full flex-wrap items-center justify-between gap-2">
        <Button
          variant="ghost"
          disabled={!choices}
          onClick={() => setArt({ ...art, pinnedPoster: "", pinnedBackdrop: "", pinnedStill: "" })}
        >
          <RotateCcw size={14} /> {t("Use automatic choices")}
        </Button>
        <div className="flex flex-wrap gap-2">
          <Button variant="outline" onClick={onCancel}>
            {t("Cancel")}
          </Button>
          <Button disabled={!choices || saving} onClick={() => void save()}>
            {saving ? t("Saving…") : t("Save title artwork")}
          </Button>
        </div>
      </div>
    </div>
  );
  if (loadError) return <ErrorPanel error={loadError} />;
  if (!choices)
    return (
      <div className="py-10 text-center">
        <Spinner size={20} label={t("Loading artwork choices")} />
        <FooterPortal target={footer}>{actions}</FooterPortal>
      </div>
    );

  const stills = target.type === "episode";
  const posterList = stills ? (choices.stills ?? []) : (choices.posters ?? []);
  const pinnedKey: "pinnedPoster" | "pinnedStill" = stills ? "pinnedStill" : "pinnedPoster";
  const counts = new Map<string, number>();
  for (const variant of posterList) {
    const name = variantSource(variant.path);
    counts.set(name, (counts.get(name) ?? 0) + 1);
  }
  const textlessCount = posterList.filter((variant) => !variant.language).length;
  const showSourceFilters = !stills && counts.size > 1;
  const showTextlessFilter = !stills && textlessCount > 0 && textlessCount < posterList.length;
  const visiblePosters = stills
    ? posterList
    : posterList.filter(
        (variant) =>
          (sourceFilter === "all" || sourceFilter === variantSource(variant.path)) &&
          (!textlessOnly || !variant.language),
      );
  const availableBackdrops = choices.backdrops ?? [];
  const savedBackdrop = art.pinnedBackdrop;
  const unavailableBackdrop =
    savedBackdrop && !availableBackdrops.some((variant) => variant.path === savedBackdrop)
      ? { path: savedBackdrop }
      : null;
  const backdrops: Variant[] = unavailableBackdrop
    ? [unavailableBackdrop, ...availableBackdrops]
    : availableBackdrops;
  const pinMarker = (
    <>
      <Pin size={11} aria-hidden /> {t("Pinned")}
    </>
  );

  return (
    <div className="space-y-6">
      <section className="space-y-3" aria-label={stills ? t("Episode stills") : t("Posters")}>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-semibold text-fg">
            {stills ? t("Episode still") : t("Poster")}
          </h3>
          {showSourceFilters || showTextlessFilter ? (
            <ArtworkGalleryFilters label={t("Filter by source")}>
              {showSourceFilters ? (
                <>
                  <ArtworkGalleryFilter
                    active={sourceFilter === "all"}
                    onClick={() => setSourceFilter("all")}
                  >
                    {t("All ({count})", { count: posterList.length })}
                  </ArtworkGalleryFilter>
                  {[...counts].map(([source, count]) => (
                    <ArtworkGalleryFilter
                      key={source}
                      active={sourceFilter === source}
                      onClick={() => setSourceFilter(source)}
                    >
                      {t("{source} ({count})", { source, count })}
                    </ArtworkGalleryFilter>
                  ))}
                </>
              ) : null}
              {showTextlessFilter ? (
                <ArtworkGalleryFilter
                  active={textlessOnly}
                  onClick={() => setTextlessOnly((on) => !on)}
                >
                  {t("{source} ({count})", { source: t("Textless"), count: textlessCount })}
                </ArtworkGalleryFilter>
              ) : null}
            </ArtworkGalleryFilters>
          ) : null}
        </div>
        {visiblePosters.length ? (
          <ArtworkGallery columns={stills ? 2 : 4}>
            {visiblePosters.map((variant) => {
              const pinned = art[pinnedKey] === variant.path;
              const description = stills
                ? t("Episode still")
                : variant.language
                  ? t("Poster ({language})", { language: variant.language })
                  : t("Poster (textless)");
              return (
                <ArtworkGalleryTile
                  key={variant.path}
                  selected={pinned}
                  marker={pinned ? pinMarker : undefined}
                  action={{
                    "aria-pressed": pinned,
                    "aria-label": stills
                      ? t("Pin still {path}", { path: variant.path })
                      : variant.language
                        ? t("Pin poster ({language})", { language: variant.language })
                        : t("Pin poster (textless)"),
                    onClick: () => setArt({ ...art, [pinnedKey]: pinned ? "" : variant.path }),
                  }}
                  image={
                    <>
                      <Artwork
                        src={variantThumbSrc(variant.path, stills ? "w300" : "w185")}
                        fallbackSrc={isFanartVariant(variant.path) ? variant.path : undefined}
                        alt={description}
                        className={stills ? "aspect-video" : "aspect-[2/3]"}
                      />
                      {!stills ? <VariantLabels variant={variant} /> : null}
                    </>
                  }
                  caption={
                    pinned && target.type === "title" ? (
                      <div className="space-y-1.5">
                        <label htmlFor={tagsInputId} className="block text-xs font-medium text-fg">
                          {t("Tags")}
                        </label>
                        <ListInput
                          id={tagsInputId}
                          placeholder={t("Drama, actor name")}
                          value={art.posters?.find((p) => p.path === variant.path)?.tags ?? []}
                          onChange={(tags) =>
                            setArt((current) => {
                              const posters = current.posters ?? [];
                              const values = tags.map(String);
                              return {
                                ...current,
                                posters: posters.some((poster) => poster.path === variant.path)
                                  ? posters.map((poster) =>
                                      poster.path === variant.path
                                        ? { ...poster, tags: values }
                                        : poster,
                                    )
                                  : [...posters, { ...variant, tags: values }],
                              };
                            })
                          }
                        />
                      </div>
                    ) : null
                  }
                />
              );
            })}
          </ArtworkGallery>
        ) : posterList.length > 0 ? (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border bg-bg-subtle px-3 py-2.5 text-xs text-fg-muted">
            <span>{t("No posters match the current filters.")}</span>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => {
                setSourceFilter("all");
                setTextlessOnly(false);
              }}
            >
              {t("Show all")}
            </Button>
          </div>
        ) : (
          <p className="flex items-center gap-2 text-sm text-fg-muted">
            <ImageIcon size={14} />{" "}
            {stills
              ? t("TMDB has no alternate stills for this episode.")
              : t("TMDB has no alternate posters for this title.")}
          </p>
        )}
      </section>
      {target.type === "title" ? (
        <section className="space-y-3" aria-label={t("Backdrop")}>
          <h3 className="text-sm font-semibold text-fg">{t("Backdrop")}</h3>
          <ArtworkGallery columns={3}>
            <ArtworkGalleryTile
              selected={!savedBackdrop}
              action={{
                "aria-label": t("Automatic textless backdrop"),
                "aria-pressed": !savedBackdrop,
                onClick: () => setArt({ ...art, pinnedBackdrop: "" }),
              }}
              image={
                <span className="grid aspect-video place-content-center gap-2 bg-bg-subtle text-center text-xs font-medium text-fg">
                  <ImageIcon size={18} aria-hidden className="mx-auto text-fg-muted" />
                  {t("Automatic")}
                </span>
              }
            />
            {backdrops.map((variant, index) => {
              const pinned = savedBackdrop === variant.path;
              return (
                <ArtworkGalleryTile
                  key={variant.path}
                  selected={pinned}
                  marker={pinned ? pinMarker : undefined}
                  action={{
                    "aria-label":
                      unavailableBackdrop === variant
                        ? t("Pinned")
                        : variant.language
                          ? t("Pin backdrop {number} ({language})", {
                              number: index + 1,
                              language: variant.language,
                            })
                          : t("Pin backdrop {number} (textless)", { number: index + 1 }),
                    "aria-pressed": pinned,
                    onClick: () => setArt({ ...art, pinnedBackdrop: variant.path }),
                  }}
                  image={
                    <>
                      <Artwork
                        src={variantThumbSrc(variant.path, "w300")}
                        fallbackSrc={isFanartVariant(variant.path) ? variant.path : undefined}
                        alt={t("Backdrop {number}", { number: index + 1 })}
                        className="aspect-video"
                      />
                      <VariantLabels
                        variant={variant}
                        unknownLanguage={unavailableBackdrop === variant}
                      />
                    </>
                  }
                />
              );
            })}
          </ArtworkGallery>
        </section>
      ) : null}
      <FooterPortal target={footer}>{actions}</FooterPortal>
    </div>
  );
}

function FooterPortal({ target, children }: { target: HTMLElement | null; children: ReactNode }) {
  return target ? createPortal(children, target) : null;
}

/** Plugin artwork is per plugin-owned item today; regular titles have no plugin art route. */
function PluginArtwork() {
  return (
    <div className="flex flex-col items-center gap-3 px-6 py-10 text-center">
      <span className="grid h-10 w-10 place-items-center rounded-full bg-bg-subtle text-fg-muted">
        <Puzzle size={18} aria-hidden="true" />
      </span>
      <p className="max-w-sm text-sm text-fg-muted">
        {t("No installed plugin offers artwork for this title.")}
      </p>
      <Button asChild size="sm" variant="outline">
        <Link to="/plugins">{t("Browse plugins")}</Link>
      </Button>
    </div>
  );
}

type UploadKind = "poster" | "backdrop" | "logo" | "still";

function uploadKinds(target: Part): UploadKind[] {
  if (target.type === "episode") return ["still"];
  if (target.type === "season") return ["poster"];
  if (target.type === "collection") return ["poster", "backdrop"];
  return ["poster", "backdrop", "logo"];
}

function uploadLabel(kind: UploadKind) {
  return {
    poster: t("Poster"),
    backdrop: t("Backdrop"),
    logo: t("ClearLogo"),
    still: t("Episode title card"),
  }[kind];
}

/** Owner uploads, stored with the title so every cluster node serves the same image. */
function UploadArtwork({ target, onSaved }: { target: Part; onSaved: () => void }) {
  return (
    <ul className="space-y-3" aria-label={t("Uploaded artwork")}>
      {uploadKinds(target).map((kind) => (
        <UploadRow key={`${target.key}:${kind}`} target={target} kind={kind} onSaved={onSaved} />
      ))}
    </ul>
  );
}

function UploadRow({
  target,
  kind,
  onSaved,
}: {
  target: Part;
  kind: UploadKind;
  onSaved: () => void;
}) {
  const inputId = useId();
  const input = useRef<HTMLInputElement>(null);
  const [version, setVersion] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const path = `/catalog/title/${encodeURIComponent(target.key)}/manual-artwork/${kind}`;
  const landscape = kind === "backdrop" || kind === "still";

  const upload = async (file: File) => {
    setBusy(true);
    setError(null);
    try {
      const form = new FormData();
      form.append("file", file);
      await apiFetch(path, { method: "POST", body: form });
      setVersion((v) => v + 1);
      toast.success(t("Artwork uploaded"), { description: target.label });
      onSaved();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
      if (input.current) input.current.value = "";
    }
  };
  const remove = async () => {
    setBusy(true);
    setError(null);
    try {
      await apiFetch(path, { method: "DELETE" });
      setVersion((v) => v + 1);
      toast.success(t("Uploaded artwork removed"), { description: target.label });
      onSaved();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <li className="flex items-center gap-3 rounded-xl border border-border bg-surface p-3">
      <div
        className={cn(
          "shrink-0 overflow-hidden rounded-md",
          landscape || kind === "logo" ? "w-32" : "w-20",
        )}
      >
        <Artwork
          src={`${API_BASE}${path}?v=${version}`}
          alt={t("Uploaded {kind}", { kind: uploadLabel(kind) })}
          title={t("No upload")}
          className={landscape ? "aspect-video" : kind === "logo" ? "aspect-[2/1]" : "aspect-[2/3]"}
          imgClassName="object-contain"
        />
      </div>
      <div className="min-w-0 flex-1 space-y-1">
        <p className="text-sm font-medium text-fg">{uploadLabel(kind)}</p>
        <p className="truncate text-xs text-fg-muted">{target.label}</p>
        {error ? <MutationError error={error} /> : null}
      </div>
      <div className="flex shrink-0 flex-wrap justify-end gap-2">
        <input
          ref={input}
          id={inputId}
          type="file"
          accept="image/jpeg,image/png,image/webp"
          className="sr-only"
          onChange={(e) => {
            const file = e.currentTarget.files?.[0];
            if (file) void upload(file);
          }}
        />
        <Button
          size="sm"
          variant="outline"
          disabled={busy}
          onClick={() => input.current?.click()}
          aria-label={t("Upload {kind}", { kind: uploadLabel(kind) })}
        >
          <Upload size={14} aria-hidden="true" />
          {busy ? t("Uploading…") : t("Upload")}
        </Button>
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onClick={() => void remove()}
          aria-label={t("Remove uploaded {kind}", { kind: uploadLabel(kind) })}
        >
          <Trash2 size={14} aria-hidden="true" />
        </Button>
      </div>
    </li>
  );
}
