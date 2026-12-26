import {
  Badge,
  Button,
  Checkbox,
  Select,
  Spinner,
  Switch,
  Textarea,
  cn,
} from "@braedonsaunders/appkit-ui";
import { AlertTriangle, ArrowLeft, RotateCcw, Search } from "lucide-react";
import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { ErrorPanel, MutationError } from "../../../components/feedback";
import { getLocale, t, tn } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { ApiError } from "../../../lib/api";
import { useAsync, useDebouncedValue } from "../../../lib/hooks";
import {
  ambiguousSetTypes,
  applicationSetKey,
  assetSlot,
  currentApplications,
  isPastedSet,
  mediuxApi,
  onePerSlot,
  parseSetFilter,
  type MediuxApplication,
  type MediuxAsset,
  type MediuxAssetKind,
  type MediuxAssetStatus,
  type MediuxConflict,
  type MediuxPreview,
  type MediuxSetCard,
  type MediuxSetType,
} from "../../../lib/mediux";
import {
  ArtworkGallery,
  ArtworkGalleryFilter,
  ArtworkGalleryFilters,
  ArtworkGalleryTile,
} from "./ArtworkGallery";
import { MediuxLibraryEntry } from "./MediuxLibrary";
import {
  MediuxThumbnail,
  MediuxThumbnailScope,
  type MediuxThumbnailDescriptor,
} from "./MediuxThumbnail";

/**
 * A card in the list. `viewKey` separates cards that share no MediUX set:
 * each pasted YAML preview and each pasted YAML application stands alone.
 */
type SetCard = MediuxSetCard & { viewKey?: string };

/** A set card's identity in the list: imported and browsed cards share it. */
const cardKey = (card: SetCard) => card.viewKey ?? `${card.setType}:${card.setId}`;

function setName(card: SetCard) {
  const title = card.title?.trim();
  return !title || title === `Set #${card.setId}` ? undefined : title;
}

function setContents(counts: MediuxSetCard["counts"], listFormat: Intl.ListFormat) {
  const details: string[] = [];
  if (counts.seasonPosters) {
    details.push(tn(counts.seasonPosters, "{count} season", "{count} seasons"));
  }
  if (counts.titleCards) {
    details.push(tn(counts.titleCards, "{count} episode card", "{count} episode cards"));
  }
  if (counts.backdrop) details.push(counts.backdrop === 1 ? t("Backdrop") : t("Backdrops"));
  if (counts.logo) details.push(t("Clearlogo"));
  if (!details.length && (counts.poster || counts.collectionPosters)) details.push(t("Poster"));
  return listFormat.format(details);
}

function setTypeLabel(type: MediuxSetType): string {
  return {
    movie: t("Movie set"),
    show: t("Show set"),
    collection: t("Collection set"),
    boxset: t("Boxset"),
  }[type];
}

function reasonLabel(reason: string | undefined): string {
  switch (reason) {
    case "not_in_library":
      return t("Not in your library");
    case "ambiguous_target":
      return t("Matches more than one item");
    case "edited_after":
      return t("Changed since this set was applied");
    case "pasted":
      return t("From pasted YAML");
    default:
      return t("Can't be applied here");
  }
}

function MediuxLoadError({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const unreachable = error instanceof ApiError && error.code === "upstream_unavailable";
  return (
    <ErrorPanel
      error={error}
      messageAsTitle={unreachable}
      retryLabel={unreachable ? t("Retry") : undefined}
      onRetry={onRetry}
    />
  );
}

const absentFromCatalogue = (asset: MediuxAsset) => asset.reason === "not_in_library";

type GalleryKind = "poster" | "backdrop" | "season_poster" | "title_card";

const galleryKinds: GalleryKind[] = ["poster", "backdrop", "season_poster", "title_card"];

function galleryLabel(kind: GalleryKind) {
  switch (kind) {
    case "poster":
      return t("Posters");
    case "backdrop":
      return t("Backdrops");
    case "season_poster":
      return t("Season Posters");
    case "title_card":
      return t("Episode Title Cards");
  }
}

/**
 * Default picks for a fresh preview: every eligible image except the
 * ClearLogo, one per slot, so two images never race for the same place.
 */
function defaultSelection(preview: MediuxPreview, app?: MediuxApplication): Set<string> {
  if (app) {
    const selected = appliedSelection(preview, app);
    if (selected.size) return selected;
  }
  return onePerSlot(
    preview.assets,
    preview.assets.filter((a) => a.allowed && a.kind !== "logo").map((a) => a.id),
  );
}

function appliedSelection(preview: MediuxPreview, app: MediuxApplication): Set<string> {
  const applied = new Set(app.assets.filter((a) => a.status === "applied").map((a) => a.assetId));
  return onePerSlot(
    preview.assets,
    preview.assets.filter((a) => a.allowed && applied.has(a.id)).map((a) => a.id),
  );
}

/** The owner's choices carried onto a newer preview of the same set. */
function keepSelection(preview: MediuxPreview, selected: Set<string>): Set<string> {
  return new Set(preview.assets.filter((a) => a.allowed && selected.has(a.id)).map((a) => a.id));
}

/** A pasted-YAML application can't be previewed again; show what it applied. */
function assetsFromApplication(app: MediuxApplication): MediuxAsset[] {
  return app.assets.map((a) => ({
    id: a.assetId,
    setId: app.setId,
    kind: a.kind,
    creator: a.creator,
    mediuxAttribution: a.mediuxAttribution,
    targetKey: a.targetKey,
    targetLabel: a.targetLabel,
    imageUrl: a.imageUrl,
    allowed: false,
    reason: "pasted",
    applied: a.status === "applied",
  }));
}

function cardFromApplication(app: MediuxApplication): SetCard {
  return {
    viewKey: isPastedSet(app.setId) ? applicationSetKey(app) : undefined,
    setId: app.setId,
    setType: app.setType,
    title: app.title,
    creator: app.creator,
    dateUpdated: app.dateUpdated,
    counts: {},
    application: { id: app.id, autoSync: app.autoSync, skipTitleOverlays: app.skipTitleOverlays },
  };
}

type Expanded = {
  key: string;
  card: SetCard;
  preview: MediuxPreview | null;
  /**
   * The preview can't be applied any more: it was used, or the artwork it was
   * checked against has changed. It stays on screen until a fresh one loads.
   */
  stale?: boolean;
  error: unknown;
  loading: boolean;
  selected: Set<string>;
  skipTitleOverlays: boolean;
};

/**
 * MediUX Sets tab of the Title artwork drawer: browse or import a set, choose
 * the images to apply, and restore what was there before. Footer actions are
 * portalled into the drawer footer so they sit where every drawer's actions do.
 */
export function MediuxSets({
  targetKey,
  targetLabel,
  importOpen,
  onImportOpenChange,
  footer,
  onApplied,
}: {
  targetKey: string;
  targetLabel: string;
  importOpen: boolean;
  onImportOpenChange: (open: boolean) => void;
  footer: HTMLElement | null;
  onApplied: () => void;
}) {
  const filterId = useId();
  const locale = getLocale();
  const contentsFormat = useMemo(
    () => new Intl.ListFormat(locale, { type: "unit", style: "short" }),
    [locale],
  );
  const [filter, setFilter] = useState("");
  const [galleryKind, setGalleryKind] = useState<GalleryKind>("poster");
  const [missingThumbs, setMissingThumbs] = useState<Set<string>>(() => new Set());
  const [descriptors, setDescriptors] = useState<Record<string, MediuxThumbnailDescriptor>>({});
  const root = useRef<HTMLDivElement>(null);
  const back = useRef<HTMLButtonElement>(null);
  const previousTile = useRef<HTMLElement | null>(null);
  const galleryScroll = useRef(0);

  const debounced = useDebouncedValue(filter, 250);
  const query = useMemo(() => parseSetFilter(debounced), [debounced]);
  const [extra, setExtra] = useState<MediuxSetCard[]>([]);
  const [cursor, setCursor] = useState<string | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const [expanded, setExpanded] = useState<Expanded | null>(null);
  const [busy, setBusy] = useState<null | "apply" | "revert" | "sync">(null);
  const [actionError, setActionError] = useState<unknown>(null);
  const [notice, setNotice] = useState<{ message: string; detail?: string } | null>(null);
  const [conflicts, setConflicts] = useState<MediuxConflict[]>([]);
  const [imported, setImported] = useState<SetCard[]>([]);

  const sets = useAsync(
    async (signal) => {
      const res = await mediuxApi.sets({ targetKey, sort: "popular", ...query }, signal);
      return res;
    },
    [targetKey, query.q, query.creator, query.language],
    targetKey,
  );
  const apps = useAsync(
    async (signal) => (await mediuxApi.applications(targetKey, signal)) ?? [],
    [targetKey],
    targetKey,
  );

  useEffect(() => {
    setExtra([]);
    setCursor(sets.data?.nextCursor ?? null);
  }, [sets.data]);

  useEffect(() => {
    setExpanded(null);
    galleryScroll.current = 0;
    previousTile.current = null;
    setGalleryKind("poster");
    setMissingThumbs(new Set());
    setDescriptors({});
    setImported([]);
    setActionError(null);
    setNotice(null);
    setConflicts([]);
  }, [targetKey]);

  // One current record per set: reapplying creates newer records, and fully
  // restored ones must not read as Applied.
  const appBySet = useMemo(() => currentApplications(apps.data ?? []), [apps.data]);

  // Applied sets first (they are this title's state), then imports, then browse results.
  const cards = useMemo(() => {
    const seen = new Set<string>();
    const out: MediuxSetCard[] = [];
    const push = (card: SetCard) => {
      const key = cardKey(card);
      if (seen.has(key)) return;
      seen.add(key);
      const app = appBySet.get(key);
      // The current record decides; a browse result's own flag may be stale.
      out.push({
        ...card,
        application: app
          ? { id: app.id, autoSync: app.autoSync, skipTitleOverlays: app.skipTitleOverlays }
          : undefined,
      });
    };
    for (const app of appBySet.values()) {
      const browsed = [...imported, ...(sets.data?.sets ?? []), ...extra].find(
        (c) => cardKey(c) === applicationSetKey(app),
      );
      push(browsed ?? cardFromApplication(app));
    }
    for (const card of imported) push(card);
    for (const card of sets.data?.sets ?? []) push(card);
    for (const card of extra) push(card);
    return out;
  }, [apps.data, appBySet, imported, sets.data, extra]);

  const previewCtl = useRef<AbortController | null>(null);
  const openCard = (
    card: SetCard,
    input?: { input: string; setType?: MediuxSetType },
    known?: MediuxPreview,
  ) => {
    const key = cardKey(card);
    setNotice(null);
    previewCtl.current?.abort();
    if (!expanded) {
      galleryScroll.current = root.current?.closest(".artwork-drawer-scroll")?.scrollTop ?? 0;
      previousTile.current =
        document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
    const app = appBySet.get(key);
    setActionError(null);
    setConflicts([]);
    const base: Expanded = {
      key,
      card,
      preview: known ?? null,
      error: null,
      loading: !known,
      selected: known ? defaultSelection(known, app) : new Set(),
      skipTitleOverlays: app ? app.skipTitleOverlays : true,
    };
    // Pasted YAML isn't stored: there is no set to preview again ("0" is not a set).
    const pasted = isPastedSet(card.setId) && !input;
    if (pasted) {
      base.loading = false;
    }
    setExpanded(base);
    if (known || pasted) return;
    loadPreview(
      key,
      { input: input?.input ?? card.setId, setType: input?.setType ?? card.setType },
      (preview) => defaultSelection(preview, app),
    );
  };
  const loadPreview = (
    key: string,
    source: { input: string; setType?: MediuxSetType },
    select: (preview: MediuxPreview, selected: Set<string>) => Set<string>,
  ) => {
    previewCtl.current?.abort();
    const ctl = new AbortController();
    previewCtl.current = ctl;
    mediuxApi
      .preview({ targetKey, ...source }, ctl.signal)
      .then((preview) => {
        if (ctl.signal.aborted) return;
        setExpanded((cur) =>
          cur?.key === key
            ? {
                ...cur,
                preview,
                stale: false,
                loading: false,
                selected: select(preview, cur.selected),
              }
            : cur,
        );
      })
      .catch((error) => {
        if (ctl.signal.aborted) return;
        setExpanded((cur) => (cur?.key === key ? { ...cur, error, loading: false } : cur));
      });
  };
  useEffect(() => () => previewCtl.current?.abort(), []);

  // The card open right now, for actions that finish after it changed.
  const openKey = useRef<string | null>(null);
  openKey.current = expanded?.key ?? null;

  const detailOpen = expanded !== null;
  useLayoutEffect(() => {
    const scroll = root.current?.closest(".artwork-drawer-scroll");
    if (scroll) scroll.scrollTop = detailOpen ? 0 : galleryScroll.current;
    if (detailOpen) back.current?.focus({ preventScroll: true });
    else previousTile.current?.focus({ preventScroll: true });
  }, [detailOpen]);

  const closeDetail = () => {
    previewCtl.current?.abort();
    setExpanded(null);
    setNotice(null);
    setActionError(null);
    setConflicts([]);
  };

  /**
   * A preview ID is good for one apply, and only while the artwork it was
   * checked against stands. After either changes, get a new one for the set
   * and reconcile the picks for the action. A pasted YAML card becomes a
   * record of the applied images.
   */
  const renewPreview = (
    { key, card }: Expanded,
    select: (preview: MediuxPreview, selected: Set<string>) => Set<string> = keepSelection,
  ) => {
    if (isPastedSet(card.setId) || openKey.current !== key) return;
    setExpanded((cur) =>
      cur?.key === key
        ? {
            ...cur,
            stale: true,
            selected: cur.preview ? select(cur.preview, cur.selected) : cur.selected,
          }
        : cur,
    );
    loadPreview(key, { input: card.setId, setType: card.setType }, select);
  };

  const loadMore = async () => {
    if (!cursor) return;
    setLoadingMore(true);
    try {
      const res = await mediuxApi.sets({ targetKey, sort: "popular", ...query, cursor });
      setExtra((cur) => [...cur, ...(res.sets ?? [])]);
      setCursor(res.nextCursor ?? null);
    } catch (e) {
      setActionError(e);
    } finally {
      setLoadingMore(false);
    }
  };

  const expandedApp = expanded ? appBySet.get(expanded.key) : undefined;

  const refreshAfter = (app: MediuxApplication) => {
    // A pasted preview becomes its application's own card once applied.
    if (expanded?.preview && isPastedSet(expanded.card.setId)) {
      const viewKey = applicationSetKey(app);
      setImported((cur) => cur.filter((c) => cardKey(c) !== expanded.key));
      setExpanded((cur) =>
        cur?.key === expanded.key
          ? { ...cur, key: viewKey, card: { ...cur.card, viewKey }, preview: null }
          : cur,
      );
    }
    // Newest first, as the server lists them.
    apps.setData((prev) =>
      prev?.some((a) => a.id === app.id)
        ? prev.map((a) => (a.id === app.id ? app : a))
        : [app, ...(prev ?? [])],
    );
    void apps.reload();
    onApplied();
  };

  const apply = async (assetIds: Iterable<string> = expanded?.selected ?? []) => {
    if (!expanded?.preview || expanded.stale || busy) return;
    setBusy("apply");
    setActionError(null);
    setNotice(null);
    setConflicts([]);
    try {
      const res = await mediuxApi.apply({
        previewId: expanded.preview.previewId,
        assetIds: [...assetIds],
        autoSync: false,
        skipTitleOverlays: expanded.skipTitleOverlays,
      });
      refreshAfter(res.application);
      renewPreview(expanded, (preview) => keepSelection(preview, new Set(assetIds)));
      setNotice({
        message: t("MediUX set applied"),
        detail: t("by {creator}", { creator: expanded.card.creator.username }),
      });
    } catch (e) {
      const list = conflictList(e);
      if (list.length) {
        setConflicts(list);
        // Leave changed images unticked: replacing them takes a deliberate choice.
        const changed = new Set(list.map((c) => c.assetId));
        renewPreview(
          expanded,
          (preview, selected) =>
            new Set([...keepSelection(preview, selected)].filter((id) => !changed.has(id))),
        );
      }
      setActionError(e);
    } finally {
      setBusy(null);
    }
  };

  const revert = async (assetIds?: string[]) => {
    if (!expandedApp) return;
    setBusy("revert");
    setActionError(null);
    setNotice(null);
    try {
      const res = await mediuxApi.revert(expandedApp.id, assetIds);
      setConflicts(res.conflicts ?? []);
      refreshAfter(res.application);
      if (expanded) {
        const select = assetIds?.length
          ? (preview: MediuxPreview) => appliedSelection(preview, res.application)
          : keepSelection;
        renewPreview(expanded, select);
      }
      setNotice({
        message: tn(res.restored, "Restored {count} image", "Restored {count} images"),
        detail: res.conflicts?.length
          ? tn(
              res.conflicts.length,
              "{count} image changed since and was kept",
              "{count} images changed since and were kept",
            )
          : undefined,
      });
    } catch (e) {
      setActionError(e);
    } finally {
      setBusy(null);
    }
  };

  const checkForUpdates = async () => {
    if (!expandedApp || !expanded || busy) return;
    setBusy("sync");
    setActionError(null);
    setNotice(null);
    setConflicts([]);
    try {
      const res = await mediuxApi.sync(expandedApp.id);
      if (openKey.current !== expanded.key) return;
      if (res.preview) {
        const preview = res.preview;
        previewCtl.current?.abort();
        setExpanded((cur) =>
          cur?.key === expanded.key
            ? {
                ...cur,
                preview,
                selected: onePerSlot(
                  preview.assets,
                  keepSelection(preview, new Set(res.changedAssetIds)),
                ),
                loading: false,
                stale: false,
                error: null,
              }
            : cur,
        );
      }
      setConflicts(res.conflicts ?? []);
      setNotice({
        message: res.changed
          ? tn(res.changed, "{count} new image from MediUX", "{count} new images from MediUX")
          : t("Already up to date"),
      });
    } catch (e) {
      setActionError(e);
    } finally {
      setBusy(null);
    }
  };

  const updateApp = async (skipTitleOverlays: boolean) => {
    setExpanded((cur) => (cur ? { ...cur, skipTitleOverlays } : cur));
    if (!expandedApp) return;
    try {
      const res = await mediuxApi.update(expandedApp.id, { skipTitleOverlays });
      refreshAfter(res.application);
    } catch (e) {
      setExpanded((cur) =>
        cur ? { ...cur, skipTitleOverlays: expandedApp.skipTitleOverlays } : cur,
      );
      setActionError(e);
    }
  };

  const posterOnly = new Set<string>();
  const galleryCards = cards.flatMap((card) => {
    const key = cardKey(card);
    const app = appBySet.get(key);
    const matchesKind = (kind: MediuxAssetKind) =>
      kind === galleryKind || (galleryKind === "poster" && kind === "collection_poster");
    const thumb = card.thumbs?.find((image) => matchesKind(image.kind));
    const stored = app?.assets.find(
      (asset) => asset.status === "applied" && matchesKind(asset.kind),
    );
    const identity = `${key}:${galleryKind}`;
    const descriptor = descriptors[identity];
    const storedCreator = stored?.mediuxAttribution?.creatorUsername ?? stored?.creator?.username;
    const useStored = Boolean(stored?.imageUrl && storedCreator);
    const initialCreator = thumb?.creatorUsername ?? card.creator.username;
    const describeSrc = useStored ? undefined : thumb?.describeUrl;
    const imageUrl = useStored
      ? stored?.imageUrl
      : !missingThumbs.has(identity) && (initialCreator || describeSrc)
        ? thumb?.imageUrl
        : undefined;
    if (!imageUrl && !app) return [];
    const creator = useStored ? storedCreator : (descriptor?.creatorUsername ?? initialCreator);
    const counts = descriptor?.counts ?? card.counts;
    if (
      galleryKind === "poster" &&
      descriptor?.artworkId &&
      descriptor.counts &&
      creator &&
      (counts.poster ?? 0) + (counts.collectionPosters ?? 0) === 1 &&
      Object.values(counts).reduce((total, count) => total + count, 0) === 1
    ) {
      const artwork = JSON.stringify([creator, descriptor.artworkId]);
      if (posterOnly.has(artwork) && !app) return [];
      posterOnly.add(artwork);
    }
    return [
      {
        card,
        title: setName(card) ?? targetLabel,
        identity,
        imageUrl,
        creator,
        contents: setContents(counts, contentsFormat),
        describeSrc,
        placeholderSrc: useStored ? undefined : thumb?.placeholderUrl,
      },
    ];
  });
  const landscape = galleryKind === "backdrop" || galleryKind === "title_card";

  const content = (
    <div ref={root} className="space-y-3">
      {importOpen ? (
        <ImportPanel
          targetKey={targetKey}
          onCancel={() => onImportOpenChange(false)}
          onPreview={(preview, input) => {
            onImportOpenChange(false);
            const card: SetCard = {
              ...preview.set,
              thumbs: galleryKinds.flatMap((kind) => {
                const asset = preview.assets.find((entry) => entry.kind === kind && entry.allowed);
                const creatorUsername =
                  asset?.mediuxAttribution?.creatorUsername ?? asset?.creator?.username;
                return asset && creatorUsername
                  ? [
                      {
                        kind,
                        label: asset.targetLabel,
                        imageUrl: asset.imageUrl,
                        placeholderUrl: asset.placeholderUrl,
                        creatorUsername,
                      },
                    ]
                  : [];
              }),
              viewKey: isPastedSet(preview.set.setId)
                ? `yaml:preview:${preview.previewId}`
                : undefined,
            };
            setImported((cur) => [card, ...cur.filter((c) => cardKey(c) !== cardKey(card))]);
            openCard(card, input, preview);
          }}
        />
      ) : null}

      {actionError && !(actionError instanceof ApiError && actionError.code === "edited_after") ? (
        <MutationError error={actionError} />
      ) : null}
      {conflicts.length ? (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-fg"
        >
          <AlertTriangle size={14} className="mt-0.5 shrink-0 text-amber-500" aria-hidden="true" />
          {tn(
            conflicts.length,
            "{count} image changed after you previewed it. Nothing was overwritten; review the marked image and try again.",
            "{count} images changed after you previewed them. Nothing was overwritten; review the marked images and try again.",
          )}
        </p>
      ) : null}

      <div hidden={detailOpen} className="space-y-3">
        <div className="flex flex-wrap items-center gap-2">
          <ArtworkGalleryFilters className="min-w-0 flex-[1_1_30rem] flex-nowrap gap-2">
            <div className="w-1/2 min-w-0 shrink-0 sm:hidden">
              <Select
                id={`${filterId}-kind`}
                aria-label={t("Artwork type")}
                sheetTitle={t("Artwork type")}
                value={galleryKind}
                onChange={(event) => setGalleryKind(event.currentTarget.value as GalleryKind)}
                searchable={false}
                triggerClassName="h-9"
              >
                {galleryKinds.map((kind) => (
                  <option key={kind} value={kind}>
                    {galleryLabel(kind)}
                  </option>
                ))}
              </Select>
            </div>
            <ArtworkGalleryFilters
              label={t("Artwork type")}
              className="app-scroll hidden min-w-0 flex-initial flex-nowrap overflow-x-auto p-0.5 sm:flex [&_button]:shrink-0 [&_button]:whitespace-nowrap"
            >
              {galleryKinds.map((kind) => (
                <ArtworkGalleryFilter
                  key={kind}
                  active={kind === galleryKind}
                  onClick={() => setGalleryKind(kind)}
                >
                  {galleryLabel(kind)}
                </ArtworkGalleryFilter>
              ))}
            </ArtworkGalleryFilters>
            <div className="relative min-w-0 flex-1 sm:min-w-36">
              <label htmlFor={filterId} className="sr-only">
                {t("Filter MediUX sets")}
              </label>
              <Search
                size={14}
                aria-hidden="true"
                className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
              />
              <input
                id={filterId}
                type="search"
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder={t("Filter MediUX sets")}
                title={t("Filter by creator, language, textless…")}
                className="h-9 w-full rounded-lg border border-border bg-surface pl-8 pr-3 text-sm text-fg shadow-xs placeholder:text-fg-subtle focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
              />
            </div>
          </ArtworkGalleryFilters>
          <MediuxLibraryEntry
            knownCreators={cards.map((card) => card.creator.username).filter(Boolean)}
          />
        </div>
        {sets.error && !cards.length ? (
          <MediuxLoadError error={sets.error} onRetry={() => void sets.reload()} />
        ) : sets.loading && !galleryCards.length ? (
          <div className="py-10 text-center">
            <Spinner size={20} label={t("Loading MediUX sets")} />
          </div>
        ) : !galleryCards.length ? (
          <p className="py-8 text-center text-sm text-fg-muted">
            {debounced.trim()
              ? t("No MediUX sets match this filter.")
              : cards.length
                ? t("No artwork of this type.")
                : t("MediUX has no sets for this title yet.")}
          </p>
        ) : (
          <ArtworkGallery columns={landscape ? 2 : 4} label={t("MediUX sets")}>
            {galleryCards.map(
              ({
                card,
                title,
                identity,
                imageUrl,
                creator,
                contents,
                describeSrc,
                placeholderSrc,
              }) => (
                <ArtworkGalleryTile
                  key={identity}
                  action={{
                    "aria-label": creator ? t("{title} by {creator}", { title, creator }) : title,
                    "aria-describedby": contents ? `${filterId}-contents-${identity}` : undefined,
                    onClick: (event) => {
                      event.currentTarget.focus({ preventScroll: true });
                      openCard(card);
                    },
                  }}
                  selected={Boolean(card.application)}
                  marker={card.application ? t("Applied") : null}
                  image={
                    imageUrl ? (
                      <MediuxThumbnail
                        src={imageUrl}
                        identity={`${identity}:${imageUrl}`}
                        alt={title}
                        describeSrc={describeSrc}
                        placeholderSrc={placeholderSrc}
                        requireCreator={Boolean(describeSrc && !creator)}
                        onDescribe={(value) =>
                          setDescriptors((previous) =>
                            previous[identity] === value
                              ? previous
                              : { ...previous, [identity]: value },
                          )
                        }
                        className={landscape ? "aspect-video" : "aspect-[2/3]"}
                        onMissing={() =>
                          setMissingThumbs((current) => new Set(current).add(identity))
                        }
                      />
                    ) : (
                      <div
                        className={cn(
                          "grid place-items-center bg-bg-subtle p-2 text-center text-sm font-medium",
                          landscape ? "aspect-video" : "aspect-[2/3]",
                        )}
                      >
                        {title}
                      </div>
                    )
                  }
                  caption={
                    creator || contents ? (
                      <div className="space-y-0.5 px-0.5 text-xs break-words text-fg-muted">
                        {creator ? <p>{t("by {creator}", { creator })}</p> : null}
                        {contents ? (
                          <p id={`${filterId}-contents-${identity}`} className="text-fg-subtle">
                            {contents}
                          </p>
                        ) : null}
                      </div>
                    ) : null
                  }
                />
              ),
            )}
          </ArtworkGallery>
        )}
        {cursor ? (
          <div className="flex justify-center">
            <Button
              variant="ghost"
              size="sm"
              disabled={loadingMore}
              onClick={() => void loadMore()}
            >
              {loadingMore ? t("Loading…") : t("Show more sets")}
            </Button>
          </div>
        ) : null}
      </div>
      {expanded ? (
        <>
          <Button
            ref={back}
            variant="ghost"
            size="sm"
            disabled={busy != null}
            onClick={closeDetail}
          >
            <ArrowLeft size={14} aria-hidden="true" />
            {t("Back to gallery")}
          </Button>
          <SetDetail
            state={expanded}
            targetLabel={targetLabel}
            app={expandedApp}
            conflicts={conflicts}
            busy={busy != null}
            onRetry={() => {
              setExpanded({ ...expanded, error: null, loading: true });
              loadPreview(
                expanded.key,
                { input: expanded.card.setId, setType: expanded.card.setType },
                expanded.preview
                  ? keepSelection
                  : (preview) => defaultSelection(preview, expandedApp),
              );
            }}
            onSelect={(selected) => setExpanded((cur) => (cur ? { ...cur, selected } : cur))}
            onSkipTitles={(skip) => void updateApp(skip)}
            onRevertAsset={(id) => void revert([id])}
            onApplyOnly={(id) => void apply([id])}
          />
          {footer
            ? createPortal(
                <div className="w-full space-y-2">
                  <div role="status" aria-atomic="true" className="text-xs text-fg-muted">
                    {notice ? (
                      <p>
                        <span className="font-medium text-fg">{notice.message}</span>
                        {notice.detail ? <span> · {notice.detail}</span> : null}
                      </p>
                    ) : null}
                  </div>
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    {expandedApp ? (
                      <div className="flex flex-wrap gap-2">
                        <Button
                          size="sm"
                          variant="outline"
                          disabled={busy != null}
                          onClick={() => void revert()}
                        >
                          <RotateCcw size={14} aria-hidden="true" />
                          {busy === "revert" ? t("Restoring…") : t("Restore previous artwork")}
                        </Button>
                        {expandedApp.syncAvailable ? (
                          <Button
                            size="sm"
                            variant="outline"
                            disabled={busy != null}
                            onClick={() => void checkForUpdates()}
                          >
                            {busy === "sync" ? t("Checking…") : t("Check for updates")}
                          </Button>
                        ) : null}
                      </div>
                    ) : null}
                    <Button
                      className="ml-auto"
                      disabled={
                        !expanded.preview ||
                        expanded.stale ||
                        expanded.error != null ||
                        expanded.selected.size === 0 ||
                        busy != null
                      }
                      onClick={() => void apply()}
                    >
                      {busy === "apply" ? t("Applying…") : t("Apply set")}
                    </Button>
                  </div>
                </div>,
                footer,
              )
            : null}
        </>
      ) : null}
    </div>
  );
  return <MediuxThumbnailScope>{content}</MediuxThumbnailScope>;
}

function conflictList(e: unknown): MediuxConflict[] {
  if (!(e instanceof ApiError) || e.status !== 409) return [];
  const details = (e.body as { error?: { details?: { conflicts?: unknown } } } | null)?.error
    ?.details?.conflicts;
  return Array.isArray(details)
    ? details.filter(
        (c): c is MediuxConflict =>
          typeof c === "object" && c !== null && typeof (c as MediuxConflict).assetId === "string",
      )
    : [{ assetId: "", reason: "edited_after" }];
}

function SetDetail({
  state,
  targetLabel,
  app,
  conflicts,
  busy,
  onRetry,
  onSelect,
  onSkipTitles,
  onRevertAsset,
  onApplyOnly,
}: {
  state: Expanded;
  targetLabel: string;
  app: MediuxApplication | undefined;
  conflicts: MediuxConflict[];
  busy: boolean;
  onRetry: () => void;
  onSelect: (selected: Set<string>) => void;
  onSkipTitles: (on: boolean) => void;
  onRevertAsset: (assetId: string) => void;
  onApplyOnly: (assetId: string) => void;
}) {
  const { card, preview } = state;
  const name = setName(card);
  const creator = card.creator.username;
  const headingId = useId();
  const pasted = isPastedSet(card.setId);
  const assets = preview?.assets ?? (app ? assetsFromApplication(app) : []);
  const statusById = new Map(app?.assets.map((a) => [a.assetId, a.status]) ?? []);
  const conflictIds = new Set(conflicts.map((c) => c.assetId));

  return (
    <section aria-labelledby={headingId} className="space-y-4">
      <header className="flex flex-wrap items-center gap-2">
        <div className="min-w-0">
          <h3 id={headingId} className="break-words text-base font-semibold text-fg">
            {name ??
              (creator ? t("{title} by {creator}", { title: targetLabel, creator }) : targetLabel)}
          </h3>
          {name && creator ? (
            <p className="text-sm text-fg-muted">{t("by {creator}", { creator })}</p>
          ) : null}
        </div>
        {app ? <Badge variant="success">{t("Applied")}</Badge> : null}
      </header>

      {state.error ? <MediuxLoadError error={state.error} onRetry={onRetry} /> : null}
      {state.loading && !preview ? (
        <div className="py-10 text-center">
          <Spinner size={18} label={t("Loading set images")} />
        </div>
      ) : null}
      {pasted && !preview && app ? (
        <p className="text-xs text-fg-muted">
          {t("Pasted YAML isn't kept. Paste it again to change which images are applied.")}
        </p>
      ) : null}
      {assets.length ? (
        <>
          {preview ? (
            <p className="text-sm text-fg-muted">
              {t("Choose images ({selected} of {total})", {
                selected: String(state.selected.size),
                total: String(assets.filter((a) => a.allowed).length),
              })}
            </p>
          ) : null}
          <AssetChooser
            assets={assets}
            selected={state.selected}
            statusById={statusById}
            conflictIds={conflictIds}
            busy={busy}
            canApply={Boolean(preview && !state.stale && !state.error)}
            canRevert={Boolean(app)}
            onSelect={onSelect}
            onRevert={onRevertAsset}
            onApplyOnly={onApplyOnly}
          />
          <div className="flex items-center justify-between gap-3 border-t border-border pt-3 text-sm text-fg">
            <label htmlFor={`${headingId}-skip`} className="cursor-pointer">
              {t("Skip title/logo overlays on MediUX art")}
            </label>
            <Switch
              id={`${headingId}-skip`}
              checked={state.skipTitleOverlays}
              disabled={busy}
              onChange={(e) => onSkipTitles(e.currentTarget.checked)}
            />
          </div>
        </>
      ) : null}
    </section>
  );
}

/** Per-image choice, grouped by catalogue subject. */
function AssetChooser({
  assets,
  selected,
  statusById,
  conflictIds,
  busy,
  canApply,
  canRevert,
  onSelect,
  onRevert,
  onApplyOnly,
}: {
  assets: MediuxAsset[];
  selected: Set<string>;
  statusById: Map<string, MediuxAssetStatus>;
  conflictIds: Set<string>;
  busy: boolean;
  canApply: boolean;
  canRevert: boolean;
  onSelect: (selected: Set<string>) => void;
  onRevert: (assetId: string) => void;
  onApplyOnly: (assetId: string) => void;
}) {
  const { locale } = useLocale();
  const [showMissing, setShowMissing] = useState<Set<string>>(new Set());
  const panelId = useId();
  const sections = useMemo(() => {
    const out: { key: string; label: string; items: MediuxAsset[]; missing: MediuxAsset[] }[] = [];
    const add = (key: string, label: string, item: MediuxAsset) => {
      let s = out.find((x) => x.key === key);
      if (!s) out.push((s = { key, label, items: [], missing: [] }));
      (absentFromCatalogue(item) ? s.missing : s.items).push(item);
    };
    const sorted = [...assets].sort(
      (a, b) =>
        (a.seasonNumber ?? -1) - (b.seasonNumber ?? -1) ||
        (a.episodeNumber ?? -1) - (b.episodeNumber ?? -1),
    );
    for (const a of sorted) {
      if (a.kind === "season_poster" || a.kind === "title_card") {
        const n = a.seasonNumber ?? 0;
        add(`s${n}`, n === 0 ? t("Specials") : t("Season {number}", { number: String(n) }), a);
      } else if (a.kind === "collection_poster") add("movies", t("Movies"), a);
      else add("title", t("Title"), a);
    }
    return out;
  }, [assets, locale]);
  // Choosing an image replaces any other choice for the same slot.
  const toggle = (id: string) => {
    const next = new Set(selected);
    if (next.has(id)) next.delete(id);
    else {
      const asset = assets.find((a) => a.id === id);
      if (asset) {
        const slot = assetSlot(asset);
        for (const other of assets) if (assetSlot(other) === slot) next.delete(other.id);
      }
      next.add(id);
    }
    onSelect(next);
  };
  return (
    <div className="space-y-5">
      {sections.map((section) => {
        const missingOpen = showMissing.has(section.key);
        const missingId = `${panelId}-${section.key}-missing`;
        const tiles = (items: MediuxAsset[]) => (
          <ul className="grid grid-cols-2 gap-3 sm:grid-cols-3">
            {items.map((asset) => (
              <AssetTile
                key={asset.id}
                asset={asset}
                selected={selected.has(asset.id)}
                status={statusById.get(asset.id)}
                conflict={conflictIds.has(asset.id)}
                busy={busy}
                canApply={canApply}
                canRevert={canRevert}
                onToggle={() => toggle(asset.id)}
                onRevert={() => onRevert(asset.id)}
                onApplyOnly={() => onApplyOnly(asset.id)}
              />
            ))}
          </ul>
        );
        return (
          <section key={section.key} aria-label={section.label} className="space-y-2">
            <h4 className="text-xs font-semibold uppercase tracking-wide text-fg-muted">
              {section.label}
            </h4>
            {section.items.length ? tiles(section.items) : null}
            {section.missing.length ? (
              <>
                <button
                  type="button"
                  aria-expanded={missingOpen}
                  aria-controls={missingId}
                  className="rounded text-left text-xs text-primary hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
                  onClick={() =>
                    setShowMissing((prev) => {
                      const next = new Set(prev);
                      if (next.has(section.key)) next.delete(section.key);
                      else next.add(section.key);
                      return next;
                    })
                  }
                >
                  {missingOpen
                    ? t("Hide {count} not in your library", {
                        count: String(section.missing.length),
                      })
                    : t("Show {count} not in your library", {
                        count: String(section.missing.length),
                      })}
                </button>
                <div id={missingId} hidden={!missingOpen}>
                  {missingOpen ? tiles(section.missing) : null}
                </div>
              </>
            ) : null}
          </section>
        );
      })}
    </div>
  );
}

function AssetTile({
  asset,
  selected,
  status,
  conflict,
  busy,
  canApply,
  canRevert,
  onToggle,
  onRevert,
  onApplyOnly,
}: {
  asset: MediuxAsset;
  selected: boolean;
  status?: MediuxAssetStatus;
  conflict: boolean;
  busy: boolean;
  canApply: boolean;
  canRevert: boolean;
  onToggle: () => void;
  onRevert: () => void;
  onApplyOnly: () => void;
}) {
  const landscape =
    asset.kind === "title_card" || asset.kind === "backdrop" || asset.kind === "logo";
  const edited = conflict || status === "edited_after";
  const applied = status === undefined ? asset.applied : status === "applied";
  // Images of a pasted-YAML record: shown for restoring, not for choosing.
  const record = asset.reason === "pasted";
  const creator = asset.mediuxAttribution?.creatorUsername ?? asset.creator?.username;
  return (
    <li className={cn("min-w-0 space-y-1", landscape && "col-span-2")}>
      <div
        className={cn(
          "relative block overflow-hidden rounded-lg border-2",
          record
            ? "border-transparent"
            : !asset.allowed
              ? "border-transparent opacity-60"
              : selected
                ? "border-primary"
                : "border-transparent",
          edited && "border-amber-500",
        )}
        title={
          record
            ? undefined
            : !asset.allowed
              ? reasonLabel(asset.reason)
              : edited
                ? reasonLabel("edited_after")
                : undefined
        }
      >
        {creator ? (
          <MediuxThumbnail
            src={asset.imageUrl}
            placeholderSrc={asset.placeholderUrl}
            identity={asset.id}
            alt={asset.targetLabel}
            className={landscape ? "aspect-video" : "aspect-[2/3]"}
          />
        ) : (
          <div
            className={cn(
              "grid place-items-center bg-bg-subtle p-5 text-center text-xs text-fg-muted",
              landscape ? "aspect-video" : "aspect-[2/3]",
            )}
          >
            {t("Artwork preview unavailable")}
          </div>
        )}
        {record ? null : (
          <label className="pointer-events-none absolute inset-0">
            <Checkbox
              className="pointer-events-auto absolute left-1.5 top-1.5"
              checked={selected}
              disabled={!asset.allowed || busy || !canApply}
              aria-label={t("Apply {image}", { image: asset.targetLabel })}
              onChange={onToggle}
            />
          </label>
        )}
      </div>
      <div className="min-w-0 break-words text-xs text-fg-muted">
        <p className="font-medium text-fg">{asset.targetLabel}</p>
        {creator ? <p>{t("by {creator}", { creator })}</p> : null}
        {applied ? <p>{t("Current artwork")}</p> : null}
      </div>
      {record ? (
        status === "reverted" ? (
          <p className="text-[11px] text-fg-subtle">{t("Restored")}</p>
        ) : null
      ) : !asset.allowed ? (
        <p className="text-[11px] text-fg-subtle">{reasonLabel(asset.reason)}</p>
      ) : edited ? (
        <p className="text-[11px] text-amber-600 dark:text-amber-400">
          {reasonLabel("edited_after")}
        </p>
      ) : null}
      {asset.allowed && canApply && !applied ? (
        <button
          type="button"
          disabled={busy}
          onClick={onApplyOnly}
          className="rounded text-left text-xs font-medium text-primary hover:underline disabled:opacity-50"
        >
          {t("Use only this image")}
        </button>
      ) : null}
      {canRevert && status === "applied" ? (
        <button
          type="button"
          disabled={busy}
          onClick={onRevert}
          className="inline-flex items-center gap-1 rounded text-[11px] font-medium text-primary hover:underline disabled:opacity-50"
          aria-label={t("Restore previous {image}", { image: asset.targetLabel })}
        >
          <RotateCcw size={11} aria-hidden="true" />
          {t("Restore")}
        </button>
      ) : null}
    </li>
  );
}

/** "Import URL / YAML": a MediUX link, set or boxset ID, or a Kometa YAML export. */
function ImportPanel({
  targetKey,
  onCancel,
  onPreview,
}: {
  targetKey: string;
  onCancel: () => void;
  onPreview: (preview: MediuxPreview, input: { input: string; setType?: MediuxSetType }) => void;
}) {
  const id = useId();
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [choices, setChoices] = useState<MediuxSetType[] | null>(null);
  const submit = async (setType?: MediuxSetType) => {
    const input = value.trim();
    if (!input) return;
    setBusy(true);
    setError(null);
    try {
      const preview = await mediuxApi.preview({ targetKey, input, setType });
      setChoices(null);
      onPreview(preview, { input, setType });
    } catch (e) {
      const ambiguous = ambiguousSetTypes(e);
      if (ambiguous) setChoices(ambiguous);
      else setError(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form
      className="space-y-2 rounded-xl border border-border bg-bg-subtle p-3"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <label htmlFor={id} className="block text-sm font-medium text-fg">
        {t("MediUX link, set ID, boxset ID or YAML")}
      </label>
      <Textarea
        id={id}
        autoFocus
        rows={3}
        value={value}
        onChange={(e) => {
          setValue(e.target.value);
          setChoices(null);
        }}
        placeholder="https://mediux.io/show-set/18492"
        className="font-mono text-xs"
      />
      {error ? <MutationError error={error} /> : null}
      {choices ? (
        <div role="group" aria-label={t("Which kind of set is this?")} className="space-y-1.5">
          <p className="text-xs text-fg-muted">
            {t("This ID matches more than one set. Pick one:")}
          </p>
          <div className="flex flex-wrap gap-2">
            {choices.map((type) => (
              <Button
                key={type}
                type="button"
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => void submit(type)}
              >
                {setTypeLabel(type)}
              </Button>
            ))}
          </div>
        </div>
      ) : null}
      <div className="flex justify-end gap-2">
        <Button type="button" size="sm" variant="ghost" onClick={onCancel}>
          {t("Cancel")}
        </Button>
        <Button type="submit" size="sm" disabled={!value.trim() || busy}>
          {busy ? t("Loading…") : t("Preview set")}
        </Button>
      </div>
    </form>
  );
}
