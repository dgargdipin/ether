import {
  Badge,
  Button,
  Popover,
  SearchSelect,
  Spinner,
  cn,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  Bookmark,
  Check,
  ChevronDown,
  Download,
  Eye,
  Film,
  Folder,
  Frame,
  Globe,
  ImageIcon,
  LayoutGrid,
  Plus,
  Redo2,
  RotateCcw,
  Save,
  Scan,
  Shield,
  Shuffle,
  Sparkles,
  Square,
  Star,
  Tv,
  Type,
  Undo2,
  Upload,
  X,
  ZoomIn,
  ZoomOut,
} from "lucide-react";
import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { useDraft, useUnsavedGuard } from "../../components/SaveBar";
import {
  StudioLayers,
  ToolButton,
  ZoomControls,
  useStudioHistory,
  type StudioLayerNode,
} from "../../components/studio";
import { t, tn } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { api, apiFetch } from "../../lib/api";
import { setSaveBarDirty } from "../../lib/console-editing";
import type { TitleCard } from "../../lib/contract";
import { isPluginDescriptor, textOf, useRegistry } from "../../lib/extend";
import { useAsync, useDebouncedValue } from "../../lib/hooks";
import { blankSpec } from "../../lib/rules";
import { LANGUAGE_TAGS } from "../libraries/browser/CatalogPickers";
import { normalizePosters, posterPayload } from "../settings/PosterAccounts";
import { MetadataWorkspace } from "./MetadataWorkspace";
import {
  CLIENT_OPTIONS,
  applyPresetById,
  availableBuiltinPresets,
  clientLabel,
  detectPresetId,
  explanationURL,
  inferOverlaysEnabled,
  normalizeOverlays,
  resolveRuleSettings,
  snapshotAsStyleOverride,
  type AgeStylePreviews,
  type ArtworkExplanation,
  type BuiltinLayerId,
  type CanvasElementKind,
  type CanvasLayer,
  type Overlays,
  type StudioPreset,
  type StyleRule,
} from "./model";
import { PosterCanvas, type PreviewMode } from "./PosterCanvas";
import { PosterFolder } from "./PosterFolder";
import { StyleRuleDrawer, ruleDisplayName } from "./StyleRuleDrawer";
import { ElementPalette } from "./studio/ElementPalette";
import {
  addPosterElement,
  clearAllOverlays,
  duplicatePosterElement,
  isBuiltinLayerId,
  listPosterLayers,
  removePosterElement,
  reorderPosterLayers,
  updateCustomElement,
  updateObjectPlacement,
} from "./studio/elements";
import { PresetsPopover } from "./studio/PresetsPopover";
import { PosterEditorCanvas } from "./studio/PosterEditorCanvas";
import { PosterInspector } from "./studio/PosterInspector";
import {
  DesignImportDrawer,
  downloadStudioDesign,
  importStudioDraft,
  type DesignImportFormat,
} from "./studio/DesignTransfer";
import { titleScheduleApi } from "../libraries/browser/titleSchedule";
import { PosterSubjectPicker } from "./studio/PosterSubjectPicker";
import { TitleArtworkDrawer, useCanChangeArtwork } from "./studio/TitleArtworkDrawer";
import type { AddElementOptions, LiveLayerTransform, PluginBadgeSetItem } from "./studio/types";

type MobilePanel = "elements" | "canvas" | "inspector";
type LeftRailTab = "add" | "layers";

const EMPTY_OVERLAYS = normalizeOverlays({});

function withInferredEnabled(next: Overlays): Overlays {
  const enabled = inferOverlaysEnabled(next);
  return next.enabled === enabled ? next : { ...next, enabled };
}

function displayLanguage(locale: string, code: string) {
  try {
    return new Intl.DisplayNames([locale], { type: "language" }).of(code) || code;
  } catch {
    return code;
  }
}

function layerIcon(kind: BuiltinLayerId | CanvasElementKind) {
  switch (kind) {
    case "credits":
      return Film;
    case "landscape-shade":
    case "vignette":
      return Sparkles;
    case "logo":
    case "text":
      return Type;
    case "ribbon":
      return Bookmark;
    case "network":
    case "marks":
      return Tv;
    case "age":
      return Shield;
    case "ratings":
      return Star;
    case "shape":
    default:
      return Square;
  }
}

function layerSubtitle(
  layer: ReturnType<typeof listPosterLayers>[number],
  settings: Overlays,
): string | undefined {
  switch (layer.kind) {
    case "vignette":
      return settings.vignette === "tinted" ? t("Poster tint") : t("Dark scrim");
    case "logo":
      return settings.logoSize === "small"
        ? t("Small")
        : settings.logoSize === "large"
          ? t("Large")
          : t("Medium");
    case "ribbon":
      return settings.ribbonTrigger === "custom" && settings.ribbonText.trim()
        ? settings.ribbonText.trim()
        : settings.ribbonShape.replace(/_/g, " ");
    case "marks":
      return settings.qualityStyle.replace(/_/g, " ");
    case "age":
      if (settings.ageRatingFormat === "badge") return t("Official mark");
      switch (settings.ageStyle) {
        case "pill":
          return t("Pill");
        case "minimal":
          return t("Minimal");
        default:
          return t("Shield");
      }
    case "ratings":
      return settings.ratingLayout.replace(/_/g, " ");
    case "text":
      return layer.custom?.text?.trim() || t("Custom text");
    case "shape":
      return layer.custom?.shape || t("Shape");
    default:
      return undefined;
  }
}

const SUBJECT_STORAGE_PREFIX = "ether:poster-studio:subject:";

function readStoredSubject(storageKey: string): TitleCard | null {
  try {
    const raw = window.localStorage.getItem(storageKey);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Partial<TitleCard> | null;
    if (!parsed || typeof parsed.key !== "string" || typeof parsed.title !== "string") {
      return null;
    }
    return parsed as TitleCard;
  } catch {
    return null;
  }
}

function writeStoredSubject(storageKey: string, card: TitleCard): void {
  try {
    window.localStorage.setItem(storageKey, JSON.stringify(card));
  } catch {
    // Ignore private-mode or quota storage errors.
  }
}

type PosterBadgeMeta = {
  key?: string;
  layerKey?: string;
  pluginName?: string;
};

function badgeSetAliases(pluginId: string, setKey: string): string[] {
  return [
    `${pluginId}:${setKey}`,
    `plugin:${pluginId}:${setKey}`,
    `${pluginId}/${setKey}`,
    `plugin:${pluginId}/${setKey}`,
  ];
}

function isBadgeSetDisabled(
  disabled: readonly string[] | undefined,
  pluginId: string,
  setKey: string,
): boolean {
  if (!disabled?.length) return false;
  const aliases = badgeSetAliases(pluginId, setKey);
  return disabled.some((entry) => aliases.includes(entry));
}

type ScopeOption = {
  value: string;
  label: string;
  hint?: string;
  library: string;
  client: string;
};

type ToolbarSlotKey = "presets" | "format" | "zoom" | "undoRedo";

/** What the canvas previews: the title poster, a season poster, an episode title card or a backdrop. */
type ArtworkFormat = "poster" | "season" | "still" | "backdrop";

type OpenToolbarMenu = null | "title" | "scope" | "presets" | "context";

const TOOLBAR_SLOT_PRIORITY: readonly ToolbarSlotKey[] = ["presets", "format", "zoom", "undoRedo"];

const FALLBACK_SLOT_WIDTH: Record<ToolbarSlotKey, number> = {
  presets: 96,
  format: 250,
  zoom: 120,
  undoRedo: 68,
};

const TOOLBAR_SLOT_GAP = 6;
const TOOLBAR_SAFETY_PAD = 12;

export function ArtworkSettings() {
  const canChangeArtwork = useCanChangeArtwork();
  const { locale } = useLocale();
  const doc = useAsync(
    async () => normalizeOverlays(await apiFetch<Overlays>("/discovery/overlays/settings")),
    [],
  );
  const libraries = useAsync(async () => {
    try {
      const res = await apiFetch<{ libraries?: { id: string; name: string }[] }>(
        "/libraries/list",
        { method: "POST", body: "{}" },
      );
      return (res.libraries ?? []).map((l) => l.name).filter(Boolean);
    } catch {
      return [] as string[];
    }
  }, []);
  const users = useAsync(() => api.users(), []);
  const posterBadgesRegistry = useRegistry<PosterBadgeMeta>("posterBadge");
  const docDesign = useMemo(() => {
    if (!doc.data) return null;
    const { customPresets: _cp, ...rest } = doc.data;
    return rest as Overlays;
  }, [doc.data]);
  const { draft, setDraft, dirty, reset } = useDraft(docDesign);
  const [customPresets, setCustomPresets] = useState<StudioPreset[]>([]);
  const [savingPresets, setSavingPresets] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const dirtyId = useId();
  const saveRef = useRef<() => Promise<void>>(async () => {});
  const toolbarRef = useRef<HTMLDivElement>(null);
  const titlePickerRef = useRef<HTMLDivElement>(null);
  const rightPinnedRef = useRef<HTMLDivElement>(null);
  const slotRefs = useRef<Partial<Record<ToolbarSlotKey, HTMLDivElement | null>>>({});
  const slotWidthsRef = useRef<Partial<Record<ToolbarSlotKey, number>>>({});
  const [visibleSlots, setVisibleSlots] = useState<ReadonlySet<ToolbarSlotKey>>(
    () => new Set(TOOLBAR_SLOT_PRIORITY),
  );
  const [openMenu, setOpenMenu] = useState<OpenToolbarMenu>(null);

  const setSlotRef = useCallback(
    (key: ToolbarSlotKey) => (el: HTMLDivElement | null) => {
      slotRefs.current[key] = el;
    },
    [],
  );

  useEffect(() => {
    if (!doc.data) return;
    setCustomPresets(doc.data.customPresets ?? []);
  }, [doc.data]);

  useUnsavedGuard(dirty);

  useEffect(() => {
    if (!dirty) return;
    return setSaveBarDirty(dirtyId);
  }, [dirty, dirtyId]);

  useEffect(() => {
    if (!dirty) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (
        event.defaultPrevented ||
        event.altKey ||
        event.shiftKey ||
        !(event.metaKey || event.ctrlKey) ||
        event.key.toLowerCase() !== "s" ||
        document.querySelector('[aria-modal="true"], [data-ui-overlay], #appkit-confirm-title')
      ) {
        return;
      }
      event.preventDefault();
      if (!saving && !event.repeat) void saveRef.current();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [dirty, saving]);

  useEffect(() => {
    if (!dirty) return;
    const onDocumentClick = (event: MouseEvent) => {
      if (
        event.defaultPrevented ||
        event.button !== 0 ||
        event.metaKey ||
        event.ctrlKey ||
        event.shiftKey ||
        event.altKey
      ) {
        return;
      }
      const targetEl =
        event.target instanceof Element
          ? event.target
          : event.target instanceof Node
            ? event.target.parentElement
            : null;
      const anchor = targetEl?.closest("a[href]");
      if (!(anchor instanceof HTMLAnchorElement)) return;
      if (anchor.target && anchor.target !== "_self") return;
      if (anchor.hasAttribute("download")) return;
      let dest: URL;
      try {
        dest = new URL(anchor.href, window.location.href);
      } catch {
        return;
      }
      if (dest.origin !== window.location.origin) return;
      if (dest.pathname === window.location.pathname && dest.search === window.location.search) {
        return;
      }
      if (!window.confirm(t("Discard unsaved changes?"))) {
        event.preventDefault();
        event.stopPropagation();
      }
    };
    document.addEventListener("click", onDocumentClick, true);
    return () => document.removeEventListener("click", onDocumentClick, true);
  }, [dirty]);

  // Studio UI state
  const [mobilePanel, setMobilePanel] = useState<MobilePanel>("canvas");
  const [leftTab, setLeftTab] = useState<LeftRailTab>("add");
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [measuredLayers, setMeasuredLayers] = useState<CanvasLayer[]>([]);
  const [ageStylePreviews, setAgeStylePreviews] = useState<{
    key: string;
    previews?: AgeStylePreviews;
  }>();
  const [liveTransform, setLiveTransform] = useState<LiveLayerTransform | null>(null);
  const [zoom, setZoom] = useState(1);
  const [safeGuides, setSafeGuides] = useState(false);
  const lastActiveDraftRef = useRef<Overlays | null>(null);

  // Drawers (records & rare actions)
  const [pinDrawerOpen, setPinDrawerOpen] = useState(false);
  const artworkOpener = useRef<HTMLElement | null>(null);
  const [importFormat, setImportFormat] = useState<DesignImportFormat | null>(null);
  const [pinning, setPinning] = useState<TitleCard | null>(null);
  const [folderDrawerOpen, setFolderDrawerOpen] = useState(false);
  const [ruleDrawerOpen, setRuleDrawerOpen] = useState(false);
  const [editingRule, setEditingRule] = useState<StyleRule | null>(null);

  const history = useStudioHistory<Overlays>(draft ?? EMPTY_OVERLAYS, (next) => setDraft(next), {
    enabled:
      Boolean(draft) &&
      !saving &&
      !pinDrawerOpen &&
      !folderDrawerOpen &&
      !ruleDrawerOpen &&
      !importFormat,
  });

  // Use the same catalogue and image pipeline as the Collection Studio.
  // Deterministic ordering ensures the first visit always lands on a strong showcase title.
  const samples = useAsync(async (signal) => {
    const result = await api.previewCollection(
      { ...blankSpec("mixed"), name: "Artwork preview", limit: 60 },
      signal,
    );
    const titles = [
      ...new Map(
        (result.items ?? [])
          .filter((card) => card.poster && (card.type === "movie" || card.type === "show"))
          .map((card) => [card.key, card]),
      ).values(),
    ];
    titles.sort((a, b) => {
      const scoreA = (a.rating ?? 0) * 10 + (a.year ?? 0) * 0.01;
      const scoreB = (b.rating ?? 0) * 10 + (b.year ?? 0) * 0.01;
      if (scoreB !== scoreA) return scoreB - scoreA;
      return a.key.localeCompare(b.key);
    });
    return titles;
  }, []);

  const ownerRecord = users.data?.find((u) => u.isOwner) ?? users.data?.[0];
  const ownerStorageKey =
    ownerRecord?.id != null
      ? `${SUBJECT_STORAGE_PREFIX}${ownerRecord.id}`
      : `${SUBJECT_STORAGE_PREFIX}default`;

  const [pickedTitle, setPickedTitle] = useState<TitleCard | null>(null);
  const [hydratedOwnerKey, setHydratedOwnerKey] = useState<string | null>(null);

  useEffect(() => {
    if (users.loading) return;
    if (hydratedOwnerKey === ownerStorageKey) return;
    const saved = readStoredSubject(ownerStorageKey);
    if (saved) {
      const fresh = samples.data?.find((card) => card.key === saved.key);
      setPickedTitle(fresh ?? saved);
    }
    setHydratedOwnerKey(ownerStorageKey);
  }, [users.loading, ownerStorageKey, hydratedOwnerKey, samples.data]);

  // Refresh metadata on a restored subject once the catalogue sample pool arrives.
  useEffect(() => {
    if (!pickedTitle || !samples.data?.length) return;
    const fresh = samples.data.find((card) => card.key === pickedTitle.key);
    if (fresh && fresh !== pickedTitle && fresh.poster !== pickedTitle.poster) {
      setPickedTitle(fresh);
    }
  }, [pickedTitle, samples.data]);

  const selectSubject = (card: TitleCard) => {
    setPickedTitle(card);
    setLiveTransform(null);
    writeStoredSubject(ownerStorageKey, card);
  };

  const title = pickedTitle ?? samples.data?.[0] ?? null;
  const alternatives = (samples.data ?? []).filter((card) => card.key !== title?.key);
  const refreshTitle = () => {
    if (alternatives.length) {
      const next = alternatives[Math.floor(Math.random() * alternatives.length)]!;
      selectSubject(next);
    }
  };

  const [lang, setLang] = useState("en");
  const languages = useMemo(() => {
    const options = [...new Set(LANGUAGE_TAGS.map((tag) => tag.split("-")[0]!))]
      .map((value) => ({ value, label: displayLanguage(locale, value) }))
      .sort((a, b) => a.label.localeCompare(b.label, locale));
    if (lang && !options.some((o) => o.value === lang)) {
      options.unshift({ value: lang, label: displayLanguage(locale, lang) });
    }
    return options;
  }, [locale, lang]);

  const [viewer, setViewer] = useState<number | null>(null);
  const [nonce, setNonce] = useState(0);
  const [mode, setMode] = useState<PreviewMode>("single");
  const [format, setFormat] = useState<ArtworkFormat>("poster");

  // Season and Title Card formats preview the show's first season / episode.
  const isShow = title?.type === "show";
  const partsShowKey = isShow && (format === "season" || format === "still") ? title.key : null;
  const formatSchedule = useAsync(
    async (signal) => (partsShowKey ? titleScheduleApi.show(partsShowKey, signal) : null),
    [partsShowKey],
    partsShowKey ?? "",
  );
  const formatSeason = useMemo(() => {
    const seasons = [...(formatSchedule.data?.seasons ?? [])].sort((a, b) => a.season - b.season);
    return seasons.find((s) => s.season >= 1) ?? seasons[0] ?? null;
  }, [formatSchedule.data]);
  const episodeSeason =
    format === "still" && partsShowKey && formatSeason ? formatSeason.season : null;
  const formatEpisodes = useAsync(
    async (signal) =>
      partsShowKey && episodeSeason != null
        ? titleScheduleApi.season(partsShowKey, episodeSeason, signal)
        : [],
    [partsShowKey, episodeSeason],
    `${partsShowKey}:${episodeSeason}`,
  );
  useEffect(() => {
    if (!isShow && (format === "season" || format === "still")) setFormat("poster");
  }, [isShow, format]);
  const subject: TitleCard | null = useMemo(() => {
    if (!title) return null;
    if (format === "season") {
      const key = formatSeason?.key;
      return key && formatSeason
        ? {
            ...title,
            key,
            type: "season",
            season: formatSeason.season,
            title: t("{title} · {season}", {
              title: title.title,
              season:
                formatSeason.season === 0
                  ? t("Specials")
                  : t("Season {number}", { number: String(formatSeason.season) }),
            }),
          }
        : null;
    }
    if (format === "still") {
      const ep = formatEpisodes.data?.[0];
      return ep
        ? {
            ...title,
            key: ep.key,
            type: "episode",
            season: ep.season,
            episode: ep.episode,
            showTitle: title.title,
            title: t("{title} · S{season}E{episode}", {
              title: title.title,
              season: String(ep.season).padStart(2, "0"),
              episode: String(ep.episode).padStart(2, "0"),
            }),
          }
        : null;
    }
    return title;
  }, [title, format, formatSeason, formatEpisodes.data, locale]);
  const subjectLoading =
    (format === "season" || format === "still") &&
    (formatSchedule.loading || formatEpisodes.loading);
  const landscapeFormat = format === "backdrop" || format === "still";
  const [scopeKey, setScopeKey] = useState("default");

  const scopeOptions = useMemo<ScopeOption[]>(() => {
    const list: ScopeOption[] = [
      {
        value: "default",
        label: t("All libraries"),
        hint: t("Applies to all libraries"),
        library: "",
        client: "",
      },
    ];
    const seen = new Set<string>(["|"]);
    for (const r of draft?.rules ?? []) {
      const lib = r.library?.trim() ?? "";
      const cli = r.client?.trim() ?? "";
      const key = `${lib}|${cli}`;
      if (seen.has(key)) continue;
      seen.add(key);
      const label = lib
        ? t("Only {library}", { library: lib })
        : cli
          ? t("Only {scope}", { scope: clientLabel(cli) })
          : ruleDisplayName(r);
      const hint = lib && cli ? clientLabel(cli) : r.name?.trim() || t("Custom override");
      list.push({
        value: `rule:${r.id}`,
        label,
        hint,
        library: lib,
        client: cli,
      });
    }
    for (const lib of libraries.data ?? []) {
      const key = `${lib}|`;
      if (seen.has(key)) continue;
      seen.add(key);
      list.push({
        value: `lib:${lib}`,
        label: t("Only {library}", { library: lib }),
        hint: t("Uses all libraries design"),
        library: lib,
        client: "",
      });
    }
    for (const cli of CLIENT_OPTIONS) {
      if (!cli.value) continue;
      const key = `|${cli.value}`;
      if (seen.has(key)) continue;
      seen.add(key);
      list.push({
        value: `cli:${cli.value}`,
        label: t("Only {scope}", { scope: cli.label }),
        hint: t("Uses all libraries design"),
        library: "",
        client: cli.value,
      });
    }
    return list;
  }, [draft?.rules, libraries.data, locale]);

  const activeScope = scopeOptions.find((o) => o.value === scopeKey) ?? scopeOptions[0]!;

  const preview = useDebouncedValue(draft, 180);
  const previewUser = viewer ?? (users.data?.find((u) => u.isOwner) ?? users.data?.[0])?.id ?? null;

  const explanationRequest =
    subject && preview && previewUser != null
      ? explanationURL(preview, subject.key, previewUser, lang, nonce, {
          library: activeScope.library || undefined,
          client: activeScope.client || undefined,
          aspect:
            landscapeFormat || (format === "poster" && preview.canvas?.landscapeLook)
              ? "landscape"
              : undefined,
        })
      : null;

  const explanation = useAsync(
    async (signal) => {
      if (!explanationRequest) return null;
      const report = await apiFetch<ArtworkExplanation>(explanationRequest, { signal });
      return { request: explanationRequest, report };
    },
    [explanationRequest],
  );

  // useAsync keeps old data during reloads. Never attribute a previous title's
  // or viewer's evidence to the newly selected preview, even before effects run.
  const explanationData =
    !explanation.loading && !explanation.error && explanation.data?.request === explanationRequest
      ? explanation.data?.report
      : null;

  const recomputeVisibleSlots = useCallback(() => {
    const bar = toolbarRef.current;
    if (!bar) return;
    const containerW = bar.getBoundingClientRect().width;
    // In jsdom / SSR layout width is 0; keep all controls mounted for tests.
    if (containerW <= 0) return;

    const titleW = titlePickerRef.current?.getBoundingClientRect().width ?? 176;
    const rightW = rightPinnedRef.current?.getBoundingClientRect().width ?? 200;

    for (const key of TOOLBAR_SLOT_PRIORITY) {
      const el = slotRefs.current[key];
      if (el) {
        const w = Math.ceil(el.getBoundingClientRect().width);
        if (w > 0) slotWidthsRef.current[key] = w;
      }
    }

    const available = Math.max(0, containerW - titleW - rightW - TOOLBAR_SAFETY_PAD);
    const next = new Set<ToolbarSlotKey>();
    let used = 0;

    for (const key of TOOLBAR_SLOT_PRIORITY) {
      const w = slotWidthsRef.current[key] ?? FALLBACK_SLOT_WIDTH[key];
      const needed = w + TOOLBAR_SLOT_GAP;
      if (used + needed <= available) {
        next.add(key);
        used += needed;
      } else {
        break;
      }
    }

    setVisibleSlots((prev) => {
      if (prev.size === next.size && [...prev].every((k) => next.has(k))) return prev;
      return next;
    });
  }, []);

  const hasToolbar = Boolean(draft && preview && !doc.error);

  useLayoutEffect(() => {
    if (!hasToolbar) return;
    recomputeVisibleSlots();
  }, [hasToolbar, visibleSlots, activeScope.label, locale, recomputeVisibleSlots]);

  useEffect(() => {
    if (!hasToolbar || typeof ResizeObserver === "undefined") return;
    const bar = toolbarRef.current;
    if (!bar) return;
    const observer = new ResizeObserver(() => {
      recomputeVisibleSlots();
    });
    observer.observe(bar);
    if (titlePickerRef.current) observer.observe(titlePickerRef.current);
    if (rightPinnedRef.current) observer.observe(rightPinnedRef.current);
    return () => observer.disconnect();
  }, [hasToolbar, recomputeVisibleSlots]);

  if (doc.error) {
    return (
      <MetadataWorkspace
        fullBleed
        main={
          <div className="p-6">
            <ErrorPanel error={doc.error} onRetry={() => void doc.reload()} />
          </div>
        }
      />
    );
  }
  if (!draft || !preview) {
    return (
      <MetadataWorkspace
        fullBleed
        main={
          <div className="flex flex-1 items-center justify-center p-6">
            <Spinner size={20} label={t("Loading artwork settings")} />
          </div>
        }
      />
    );
  }

  const commitDraft = (next: Overlays) => {
    const normalized = withInferredEnabled(next);
    if (JSON.stringify(normalized) === JSON.stringify(draft)) return;
    history.commit(normalized);
    return normalized;
  };
  const allPresets = [...customPresets, ...availableBuiltinPresets(customPresets)];
  const overlaysActive = inferOverlaysEnabled(draft);
  const draftPresetId = detectPresetId(draft, allPresets);
  const draftLookName =
    draftPresetId && draftPresetId !== "clean_posters"
      ? allPresets.find((p) => p.id === draftPresetId)?.name
      : undefined;
  const effectiveDraft = resolveRuleSettings(
    draft,
    activeScope.library,
    activeScope.client,
    customPresets,
  );
  const effectiveDraftActive = inferOverlaysEnabled(effectiveDraft);
  const effectiveDraftPresetId = detectPresetId(effectiveDraft, allPresets);
  const effectiveDraftLookName =
    effectiveDraftPresetId && effectiveDraftPresetId !== "clean_posters"
      ? allPresets.find((p) => p.id === effectiveDraftPresetId)?.name
      : undefined;
  const effectivePreview = resolveRuleSettings(
    preview,
    activeScope.library,
    activeScope.client,
    customPresets,
  );
  const effectivePreviewActive = inferOverlaysEnabled(effectivePreview);
  const shelfCount = Math.min(
    6,
    title ? 1 + alternatives.length : (samples.data ?? []).length || 1,
  );

  const layers = listPosterLayers(draft);
  const effectiveSelectedId =
    selectedId && layers.some((layer) => layer.id === selectedId) ? selectedId : null;

  // Only the server knows when custom art suppressed a layer; never guess it here.
  const skippedLayers = new Set(
    (explanationData?.layers ?? []).filter((l) => l.state === "skipped").map((l) => l.key),
  );
  const measuredById = new Map(measuredLayers.map((ml) => [ml.id, ml]));
  const layerNodes: StudioLayerNode[] = layers.map((layer) => {
    const measured = measuredById.get(layer.id);
    const Icon = layerIcon(layer.kind);
    return {
      id: layer.id,
      label: layer.name,
      subtitle: layerSubtitle(layer, draft),
      kind: layer.kind,
      icon: Icon,
      thumbnail: measured?.src ? (
        <div className="flex h-full w-full items-center justify-center bg-[#0d1420] p-0.5">
          <img
            src={measured.src}
            alt=""
            aria-hidden="true"
            draggable={false}
            className="max-h-full max-w-full object-contain"
          />
        </div>
      ) : (
        <Icon size={14} />
      ),
      hidden: layer.hidden,
      locked: layer.locked,
      status: skippedLayers.has(layer.id)
        ? {
            label: t("Auto-skipped"),
            hint: t("Skipped because this artwork already shows the title"),
          }
        : undefined,
      canRename: !isBuiltinLayerId(layer.id),
      canDuplicate: !isBuiltinLayerId(layer.id),
      canDelete: true,
    };
  });

  const pluginBadgeSets: PluginBadgeSetItem[] = posterBadgesRegistry.descriptors
    .filter(isPluginDescriptor)
    .map((d) => {
      const pluginId = d.owner;
      const setKey = d.meta?.key || (d.id.includes("/") ? d.id.slice(d.id.indexOf("/") + 1) : d.id);
      const entryKey = `${pluginId}:${setKey}`;
      const layerKey = d.meta?.layerKey || `plugin:${pluginId}:${setKey}`;
      const setLabel = textOf(d.label) || setKey;
      const pluginName = d.meta?.pluginName || d.group || pluginId;
      return {
        pluginId,
        setKey,
        entryKey,
        layerKey,
        fullLabel: `${setLabel} · ${pluginName}`,
        hint: textOf(d.hint),
        enabled: !isBadgeSetDisabled(draft.disabledBadgeSets, pluginId, setKey),
      };
    });

  const handleAddElement = (kind: BuiltinLayerId | CanvasElementKind, opts?: AddElementOptions) => {
    const { next, addedId } = addPosterElement(draft, kind, opts);
    commitDraft(next);
    setSelectedId(addedId);
    setMode("single");
  };

  const handleDuplicateLayer = (id: string) => {
    if (isBuiltinLayerId(id)) return;
    const { next, duplicatedId } = duplicatePosterElement(draft, id);
    commitDraft(next);
    if (duplicatedId) {
      setSelectedId(duplicatedId);
      setMode("single");
    }
  };

  const handleDeleteLayer = (id: string) => {
    commitDraft(removePosterElement(draft, id));
    if (effectiveSelectedId === id) setSelectedId(null);
  };

  const handleReorderLayers = (
    dragId: string,
    _targetId: string,
    opts: { parentId?: string; index: number; intoGroup?: boolean },
  ) => {
    const ids = layers.map((layer) => layer.id);
    if (!ids.includes(dragId)) return;
    const nextOrder = ids.filter((id) => id !== dragId);
    const clampedIndex = Math.max(0, Math.min(nextOrder.length, opts.index));
    nextOrder.splice(clampedIndex, 0, dragId);
    if (nextOrder.every((id, i) => id === ids[i])) return;
    commitDraft(reorderPosterLayers(draft, nextOrder));
  };

  const toggleBadgeSet = (pluginId: string, setKey: string, checked: boolean) => {
    const aliases = new Set(badgeSetAliases(pluginId, setKey));
    const kept = (draft.disabledBadgeSets ?? []).filter((entry) => !aliases.has(entry));
    const nextDisabled = checked ? kept : [...kept, `${pluginId}:${setKey}`];
    commitDraft({ ...draft, disabledBadgeSets: nextDisabled });
  };

  const upsertRule = (rule: StyleRule) => {
    const exists = draft.rules.some((r) => r.id === rule.id);
    const nextRules = exists
      ? draft.rules.map((r) => (r.id === rule.id ? rule : r))
      : [...draft.rules, rule];
    commitDraft({ ...draft, rules: nextRules });
  };

  const deleteRule = (id: string) => {
    commitDraft({ ...draft, rules: draft.rules.filter((r) => r.id !== id) });
    if (scopeKey === `rule:${id}`) setScopeKey("default");
  };

  const persistCustomPresets = async (next: StudioPreset[], message: string) => {
    setSavingPresets(true);
    setError(null);
    try {
      const res = await apiFetch<{ customPresets?: StudioPreset[] }>(
        "/discovery/overlays/presets",
        {
          method: "PUT",
          body: JSON.stringify({ customPresets: next }),
        },
      );
      setCustomPresets(res.customPresets ?? next);
      toast.success(message);
    } catch (e) {
      setError(e);
    } finally {
      setSavingPresets(false);
    }
  };

  const handleSaveCustomPreset = async (name: string) => {
    const id = `custom_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 7)}`;
    const created: StudioPreset = {
      id,
      name: name.trim(),
      description: "",
      override: snapshotAsStyleOverride(draft),
    };
    await persistCustomPresets([...customPresets, created], t("Preset saved"));
  };

  const handleRenameCustomPreset = async (id: string, name: string) => {
    const trimmed = name.trim();
    if (!trimmed) return;
    const next = customPresets.map((p) => (p.id === id ? { ...p, name: trimmed } : p));
    await persistCustomPresets(next, t("Preset renamed"));
  };

  const handleDeleteCustomPreset = async (id: string) => {
    const next = customPresets.filter((p) => p.id !== id);
    await persistCustomPresets(next, t("Preset deleted"));
  };

  const save = async () => {
    setSaving(true);
    setError(null);
    try {
      const payload: Overlays = {
        ...withInferredEnabled(draft),
        ...(customPresets.length > 0 ? { customPresets } : {}),
      };
      const next = await apiFetch<Overlays>("/discovery/overlays/settings", {
        method: "PUT",
        body: JSON.stringify(payload),
      });
      const normalized = normalizeOverlays(next);
      doc.setData(normalized);
      setCustomPresets(normalized.customPresets ?? customPresets);
      lastActiveDraftRef.current = null;
      history.clear();
      setNonce((n) => n + 1);
      toast.success(t("Artwork settings saved"), {
        description: t("Clients pick up the new artwork automatically on next browse."),
      });
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };
  saveRef.current = save;

  const discard = () => {
    reset();
    lastActiveDraftRef.current = null;
    history.clear();
    setSelectedId(null);
    setLiveTransform(null);
    setError(null);
  };

  const toggleOverlays = () => {
    if (overlaysActive) {
      lastActiveDraftRef.current = draft;
      commitDraft(clearAllOverlays(draft));
      setSelectedId(null);
    } else {
      const restored = lastActiveDraftRef.current;
      const next =
        restored && inferOverlaysEnabled(restored)
          ? {
              ...restored,
              rules: draft.rules,
              disabledBadgeSets: draft.disabledBadgeSets,
            }
          : applyPresetById(draft, "frosted_notch", allPresets);
      commitDraft(next);
    }
  };

  // Measured priority overflow: calm Figma-style top bar; secondary controls live in ⋯.
  const showPresets = visibleSlots.has("presets");
  const showFormatSwitch = visibleSlots.has("format");
  const showZoom = visibleSlots.has("zoom");
  const showUndoRedo = visibleSlots.has("undoRedo");

  const primaryViewModes = [
    ["single", t("Single")],
    ["compare", t("Compare")],
    ["shelf", t("Shelf")],
  ] as const;

  const formatModes = [
    ["poster", t("Poster")],
    ["season", t("Season")],
    ["still", t("Title Card")],
    ["backdrop", t("Backdrop")],
  ] as const;
  const formatDisabled = (key: ArtworkFormat) => (key === "season" || key === "still") && !isShow;
  const chooseFormat = (key: ArtworkFormat) => {
    if (formatDisabled(key)) return;
    setFormat(key);
    if ((key === "season" || key === "still") && mode === "shelf") setMode("single");
    setLiveTransform(null);
  };
  const viewDisabled = (key: PreviewMode) =>
    key === "shelf" && (format === "season" || format === "still");

  const foldedItems: ContextMenuEntry[] = [];
  if (!showPresets) {
    foldedItems.push({
      key: "open-presets",
      label: t("Presets…"),
      icon: LayoutGrid,
      onSelect: () => setOpenMenu("presets"),
    });
  }
  if (!showFormatSwitch) {
    for (const [key, label] of formatModes) {
      foldedItems.push({
        key: `format:${key}`,
        label,
        icon: format === key ? Check : undefined,
        disabled: formatDisabled(key),
        onSelect: () => chooseFormat(key),
      });
    }
  }
  if (!showZoom && mode === "single") {
    foldedItems.push(
      {
        key: "zoom-in",
        label: t("Zoom in"),
        icon: ZoomIn,
        onSelect: () => setZoom((z) => Math.min(2, Number((z + 0.1).toFixed(2)))),
      },
      {
        key: "zoom-out",
        label: t("Zoom out"),
        icon: ZoomOut,
        onSelect: () => setZoom((z) => Math.max(0.5, Number((z - 0.1).toFixed(2)))),
      },
      {
        key: "fit-viewport",
        label: t("Fit to viewport"),
        icon: Scan,
        onSelect: () => setZoom(1),
      },
    );
  }
  if (!showUndoRedo) {
    foldedItems.push(
      {
        key: "undo",
        label: t("Undo"),
        icon: Undo2,
        disabled: !history.canUndo || saving,
        onSelect: history.undo,
      },
      {
        key: "redo",
        label: t("Redo"),
        icon: Redo2,
        disabled: !history.canRedo || saving,
        onSelect: history.redo,
      },
    );
  }

  const menuItems: ContextMenuEntry[] = [
    ...foldedItems,
    ...(foldedItems.length > 0 ? [{ key: "sep-overflow", separator: true as const }] : []),
    {
      key: "safe-guides",
      label: t("Safe guides"),
      icon: safeGuides ? Check : Frame,
      disabled: mode !== "single",
      onSelect: () => setSafeGuides((v) => !v),
    },
    {
      key: "preview-context",
      label: t("Preview context…"),
      icon: Globe,
      onSelect: () => setOpenMenu("context"),
    },
    {
      key: "shuffle-title",
      label: t("Try another artwork"),
      icon: Shuffle,
      disabled: alternatives.length === 0 || samples.loading,
      onSelect: refreshTitle,
    },
    {
      key: "toggle-overlays",
      label: overlaysActive ? t("Turn off all overlays") : t("Enable poster overlays"),
      icon: Eye,
      disabled: saving,
      onSelect: toggleOverlays,
    },
    { key: "sep-transfer", separator: true as const },
    {
      key: "import-kometa",
      label: t("Import from Kometa…"),
      icon: Upload,
      disabled: saving,
      onSelect: () => setImportFormat("kometa"),
    },
    {
      key: "import-postersplus",
      label: t("Import from PostersPlus…"),
      icon: Upload,
      disabled: saving,
      onSelect: () => setImportFormat("postersplus"),
    },
    {
      key: "import-ether",
      label: t("Import Ether preset…"),
      icon: Upload,
      disabled: saving,
      onSelect: () => setImportFormat("ether"),
    },
    {
      key: "export-ether",
      label: t("Export current design"),
      icon: Download,
      onSelect: () => downloadStudioDesign(draft, draftLookName || t("Poster design")),
    },
    { key: "sep-actions", separator: true as const },
    ...(canChangeArtwork
      ? [
          {
            key: "pin-artwork",
            label: t("Title artwork…"),
            icon: ImageIcon,
            onSelect: () => {
              artworkOpener.current =
                document.activeElement instanceof HTMLElement ? document.activeElement : null;
              setPinning(title);
              setPinDrawerOpen(true);
            },
          },
        ]
      : []),
    {
      key: "poster-folder",
      label: t("Poster folder…"),
      icon: Folder,
      onSelect: () => setFolderDrawerOpen(true),
    },
    {
      key: "add-rule",
      label: t("Add style rule…"),
      icon: Plus,
      disabled: saving,
      onSelect: () => {
        setEditingRule(null);
        setRuleDrawerOpen(true);
      },
    },
    {
      key: "reset-defaults",
      label: t("Reset to defaults"),
      icon: RotateCcw,
      disabled: saving,
      onSelect: () => {
        commitDraft(applyPresetById(draft, "frosted_notch", allPresets));
        setSelectedId(null);
      },
    },
  ];

  const previewContextPopover = (
    <Popover
      open={openMenu === "context"}
      onOpenChange={(next) => setOpenMenu(next ? "context" : null)}
      align="end"
      className="z-[80] w-72 max-w-[calc(100vw-2rem)] space-y-3 p-3"
      trigger={<span className="pointer-events-none block h-0 w-0" aria-hidden="true" />}
    >
      <div className="space-y-1.5">
        <label htmlFor="overlay-preview-viewer" className="block text-xs font-medium text-fg">
          {t("Preview as")}
        </label>
        <SearchSelect
          className="w-full"
          id="overlay-preview-viewer"
          ariaLabel={t("Preview as")}
          value={previewUser != null ? String(previewUser) : ""}
          options={(users.data ?? []).map((u) => ({
            value: String(u.id),
            label: u.title || u.username,
          }))}
          onChange={(v) => setViewer(Number(v))}
          {...searchSelectLabels()}
          placeholder={t("Select a viewer")}
        />
      </div>
      <div className="space-y-1.5">
        <label htmlFor="overlay-preview-language" className="block text-xs font-medium text-fg">
          {t("Preview language")}
        </label>
        <SearchSelect
          className="w-full"
          id="overlay-preview-language"
          ariaLabel={t("Preview language")}
          value={lang}
          options={languages}
          onChange={setLang}
          searchable
          {...searchSelectLabels()}
        />
      </div>
      {users.error ? <ErrorPanel error={users.error} onRetry={() => void users.reload()} /> : null}
    </Popover>
  );

  const presetsControl = (hideTrigger: boolean) => (
    <PresetsPopover
      settings={draft}
      customPresets={customPresets}
      title={title}
      user={previewUser}
      lang={lang}
      nonce={nonce}
      scopeLibrary={activeScope.library}
      scopeClient={activeScope.client}
      disabled={saving}
      savingPresets={savingPresets}
      open={openMenu === "presets"}
      onOpenChange={(next) => setOpenMenu(next ? "presets" : null)}
      hideTrigger={hideTrigger}
      onApplyPreset={(id) => {
        commitDraft(applyPresetById(draft, id, allPresets));
        setSelectedId(null);
      }}
      onSaveCustomPreset={handleSaveCustomPreset}
      onRenameCustomPreset={handleRenameCustomPreset}
      onDeleteCustomPreset={handleDeleteCustomPreset}
    />
  );

  const scopeControl = (
    <Popover
      open={openMenu === "scope"}
      onOpenChange={(next) => setOpenMenu(next ? "scope" : null)}
      align="start"
      side="top"
      className="z-[80] max-h-[60dvh] w-60 max-w-[calc(100vw-2rem)] overflow-y-auto p-1"
      trigger={
        <button
          type="button"
          aria-label={t("Applies to")}
          aria-description={activeScope.label}
          title={activeScope.label}
          aria-haspopup="listbox"
          aria-expanded={openMenu === "scope"}
          onClick={() => setOpenMenu((m) => (m === "scope" ? null : "scope"))}
          className={cn(
            "inline-flex h-8 min-w-0 max-w-full shrink-0 items-center gap-1.5 whitespace-nowrap rounded-lg border border-border bg-surface px-2.5 text-xs font-medium text-fg shadow-xs transition-colors hover:border-border-strong hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
            openMenu === "scope" && "border-primary/40 bg-primary-subtle",
          )}
        >
          <span className="truncate">{activeScope.label}</span>
          <ChevronDown size={13} className="shrink-0 text-fg-subtle" aria-hidden="true" />
        </button>
      }
    >
      <div role="listbox" aria-label={t("Applies to")} className="space-y-0.5">
        {scopeOptions.map((opt) => {
          const selected = opt.value === activeScope.value;
          return (
            <button
              key={opt.value}
              type="button"
              role="option"
              aria-selected={selected}
              onClick={() => {
                setScopeKey(opt.value);
                setOpenMenu(null);
              }}
              className={cn(
                "flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-left text-xs transition-colors",
                selected
                  ? "bg-primary-subtle font-medium text-primary"
                  : "text-fg hover:bg-surface-hover",
              )}
            >
              <span className="min-w-0 flex-1">
                <span className="block [overflow-wrap:anywhere]">{opt.label}</span>
                {opt.hint ? (
                  <span className="block truncate text-[11px] font-normal text-fg-subtle">
                    {opt.hint}
                  </span>
                ) : null}
              </span>
              {selected ? <Check size={14} className="shrink-0 text-primary" /> : null}
            </button>
          );
        })}
      </div>
    </Popover>
  );

  const viewControl = (
    <div className="metadata-view-switch shrink-0" role="group" aria-label={t("Preview view")}>
      {primaryViewModes.map(([key, label]) => (
        <button
          type="button"
          aria-pressed={mode === key}
          key={key}
          disabled={viewDisabled(key)}
          title={viewDisabled(key) ? t("Shelf previews posters and backdrops") : undefined}
          onClick={() => {
            setMode(key);
            setLiveTransform(null);
          }}
        >
          {label}
        </button>
      ))}
    </div>
  );

  const studioToolbar = (
    <div
      ref={toolbarRef}
      className="flex min-w-0 flex-1 flex-nowrap items-center justify-between gap-2"
    >
      <div className="flex min-w-0 flex-1 flex-nowrap items-center gap-1.5 overflow-hidden">
        <div ref={titlePickerRef} className="flex min-w-0 max-w-full shrink-0 items-center gap-1.5">
          <PosterSubjectPicker
            value={title}
            quickPicks={samples.data ?? []}
            loading={samples.loading}
            onSelect={selectSubject}
            onShuffle={refreshTitle}
            canShuffle={alternatives.length > 0}
            showShuffle={false}
            open={openMenu === "title"}
            onOpenChange={(next) => setOpenMenu(next ? "title" : null)}
          />
          {canChangeArtwork ? (
            <Button
              size="sm"
              variant="outline"
              aria-haspopup="dialog"
              className="shrink-0 max-sm:gap-1 max-sm:px-2 max-sm:text-xs"
              onClick={(event) => {
                artworkOpener.current = event.currentTarget;
                setOpenMenu(null);
                setPinning(subject ?? title);
                setPinDrawerOpen(true);
              }}
            >
              <ImageIcon size={14} aria-hidden />
              {t("Artwork")}
            </Button>
          ) : null}
        </div>

        {showFormatSwitch ? (
          <div
            ref={setSlotRef("format")}
            className="metadata-view-switch shrink-0"
            role="group"
            aria-label={t("Artwork format")}
          >
            {formatModes.map(([key, label]) => (
              <button
                type="button"
                aria-pressed={format === key}
                key={key}
                disabled={formatDisabled(key)}
                title={
                  formatDisabled(key) ? t("Pick a show to preview seasons and episodes") : undefined
                }
                onClick={() => chooseFormat(key)}
              >
                {label}
              </button>
            ))}
          </div>
        ) : null}

        {showZoom ? (
          <div
            ref={setSlotRef("zoom")}
            className="flex shrink-0 flex-nowrap items-center gap-0.5 border-l border-border pl-1"
          >
            <ZoomControls
              zoom={zoom}
              onZoom={setZoom}
              onFit={() => setZoom(1)}
              disabled={mode !== "single"}
            />
          </div>
        ) : null}

        {showPresets ? (
          <div ref={setSlotRef("presets")} className="shrink-0">
            {presetsControl(false)}
          </div>
        ) : null}

        {showUndoRedo ? (
          <div
            ref={setSlotRef("undoRedo")}
            className="flex shrink-0 flex-nowrap items-center gap-0.5 border-l border-border pl-1"
          >
            <ToolButton
              label={t("Undo")}
              shortcut="⌘Z"
              disabled={!history.canUndo || saving}
              onClick={history.undo}
            >
              <Undo2 size={15} />
            </ToolButton>
            <ToolButton
              label={t("Redo")}
              shortcut="⇧⌘Z"
              disabled={!history.canRedo || saving}
              onClick={history.redo}
            >
              <Redo2 size={15} />
            </ToolButton>
          </div>
        ) : null}
      </div>

      <div ref={rightPinnedRef} className="flex shrink-0 flex-nowrap items-center gap-1.5">
        <div className="relative flex shrink-0 items-center" onMouseDown={() => setOpenMenu(null)}>
          <ActionMenu
            items={menuItems}
            variant="outline"
            scrollable
            label={t("Poster studio actions")}
          />
          <div className="pointer-events-none absolute right-0 top-full h-0 w-0">
            {!showPresets ? presetsControl(true) : null}
            {previewContextPopover}
          </div>
        </div>

        <div className="flex shrink-0 flex-nowrap items-center gap-1.5 border-l border-border pl-2">
          <Button
            size="sm"
            variant="ghost"
            className="h-8 shrink-0 px-2 text-xs max-sm:size-10 max-sm:px-0"
            disabled={!dirty || saving}
            aria-label={t("Discard")}
            onClick={discard}
          >
            <RotateCcw size={14} className="sm:hidden" aria-hidden />
            <span className="hidden sm:inline">{t("Discard")}</span>
          </Button>
          <span
            aria-hidden="true"
            title={dirty ? t("Unsaved changes") : undefined}
            className={cn(
              "h-2 w-2 shrink-0 rounded-full bg-amber-400 transition-opacity",
              dirty ? "opacity-100" : "opacity-0",
            )}
          />
          <Button
            size="sm"
            className="h-8 shrink-0 px-2.5 text-xs max-sm:size-10 max-sm:px-0"
            disabled={!dirty || saving}
            aria-label={saving ? t("Saving…") : t("Save")}
            onClick={() => void save()}
          >
            <Save size={14} className="shrink-0" aria-hidden="true" />
            <span className="hidden sm:inline-grid">
              <span className={cn("col-start-1 row-start-1", saving && "invisible")}>
                {t("Save")}
              </span>
              <span
                aria-hidden={!saving}
                className={cn("col-start-1 row-start-1", !saving && "invisible")}
              >
                {t("Saving…")}
              </span>
            </span>
          </Button>
        </div>
      </div>
    </div>
  );

  return (
    <>
      <MetadataWorkspace
        fullBleed
        toolbar={studioToolbar}
        onBeforeNavigate={() => !dirty || window.confirm(t("Discard unsaved changes?"))}
        main={
          <>
            {/* Mobile compact panel switcher */}
            <div
              className="flex shrink-0 items-center gap-1 border-b border-border bg-surface px-3 py-1.5 lg:hidden"
              role="tablist"
              aria-label={t("Studio panels")}
            >
              {(
                [
                  ["elements", t("Elements")],
                  ["canvas", t("Canvas")],
                  ["inspector", t("Inspector")],
                ] as const
              ).map(([key, label]) => (
                <button
                  key={key}
                  type="button"
                  role="tab"
                  aria-selected={mobilePanel === key}
                  onClick={() => setMobilePanel(key)}
                  className={cn(
                    "flex-1 rounded-md px-2.5 py-1.5 text-xs font-medium transition-colors",
                    mobilePanel === key
                      ? "bg-primary-subtle text-primary"
                      : "text-fg-muted hover:bg-surface-hover hover:text-fg",
                  )}
                >
                  {label}
                </button>
              ))}
            </div>

            {/* 3-Column Studio Body */}
            <div className="flex min-h-0 flex-1 overflow-hidden">
              {/* Left Rail: Add Palette & Layers */}
              <section
                aria-label={t("Poster elements and layers")}
                className={cn(
                  "flex min-h-0 shrink-0 flex-col overflow-hidden border-border bg-surface/50 lg:w-64 lg:border-r xl:w-[272px]",
                  mobilePanel === "elements" ? "flex-1 lg:flex-none" : "hidden lg:flex",
                )}
              >
                <div
                  className="metadata-studio-rail-tabs flex shrink-0 items-center gap-1 border-b border-border p-1.5"
                  role="tablist"
                  aria-label={t("Left panel")}
                >
                  <button
                    type="button"
                    role="tab"
                    aria-selected={leftTab === "add"}
                    onClick={() => setLeftTab("add")}
                    className={cn(
                      "flex-1 rounded-md px-2.5 py-1.5 text-xs font-medium transition-colors",
                      leftTab === "add"
                        ? "bg-surface text-fg shadow-xs"
                        : "text-fg-muted hover:bg-surface-hover hover:text-fg",
                    )}
                  >
                    {t("Add")}
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={leftTab === "layers"}
                    onClick={() => setLeftTab("layers")}
                    className={cn(
                      "inline-flex flex-1 items-center justify-center gap-1.5 rounded-md px-2.5 py-1.5 text-xs font-medium transition-colors",
                      leftTab === "layers"
                        ? "bg-surface text-fg shadow-xs"
                        : "text-fg-muted hover:bg-surface-hover hover:text-fg",
                    )}
                  >
                    <span>{t("Layers")}</span>
                    <Badge variant="outline" className="h-4 px-1 text-[10px] leading-none">
                      {layers.length}
                    </Badge>
                  </button>
                </div>

                {leftTab === "add" ? (
                  <div className="app-scroll min-h-0 flex-1 overflow-y-auto p-3">
                    <ElementPalette
                      settings={draft}
                      disabled={saving}
                      onAddElement={handleAddElement}
                      onSelectElement={(id) => {
                        setSelectedId(id);
                        setMode("single");
                      }}
                    />
                  </div>
                ) : (
                  <div className="app-scroll min-h-0 flex-1 overflow-y-auto p-3">
                    <StudioLayers
                      title=""
                      ariaLabel={t("Layers")}
                      nodes={layerNodes}
                      selected={effectiveSelectedId ? [effectiveSelectedId] : []}
                      onSelect={(ids) => {
                        const nextId = ids[0] ?? null;
                        setSelectedId(nextId);
                        if (nextId) setMode("single");
                      }}
                      onToggleHidden={(id) => {
                        const target = layers.find((l) => l.id === id);
                        if (!target) return;
                        commitDraft(updateObjectPlacement(draft, id, { hidden: !target.hidden }));
                      }}
                      onToggleLocked={(id) => {
                        const target = layers.find((l) => l.id === id);
                        if (!target) return;
                        commitDraft(updateObjectPlacement(draft, id, { locked: !target.locked }));
                      }}
                      onRename={(id, name) => {
                        if (isBuiltinLayerId(id)) return;
                        commitDraft(updateCustomElement(draft, id, { name }));
                      }}
                      onDuplicate={handleDuplicateLayer}
                      onDelete={handleDeleteLayer}
                      onReorder={handleReorderLayers}
                      emptyState={
                        <p className="rounded-lg border border-dashed border-border px-3 py-5 text-center text-xs text-fg-muted">
                          {t("No active layers yet.")}
                        </p>
                      }
                    />
                  </div>
                )}
              </section>

              {/* Center Stage */}
              <main
                aria-label={t("Metadata preview")}
                className={cn(
                  "min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-bg",
                  mobilePanel === "canvas" ? "flex" : "hidden lg:flex",
                )}
              >
                {/* Main Stage Area */}
                <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden">
                  {error ? (
                    <div className="pointer-events-none absolute inset-x-4 top-3 z-30 flex justify-center">
                      <div className="pointer-events-auto relative w-full max-w-lg rounded-lg shadow-lg">
                        <MutationError error={error} />
                        <button
                          type="button"
                          aria-label={t("Close")}
                          onClick={() => setError(null)}
                          className="absolute right-2 top-2 inline-flex h-6 w-6 items-center justify-center rounded text-fg-muted transition-colors hover:bg-surface-hover hover:text-fg"
                        >
                          <X size={13} />
                        </button>
                      </div>
                    </div>
                  ) : null}
                  {title && !subject ? (
                    <div className="metadata-artwork-empty flex flex-1 p-6">
                      {subjectLoading ? (
                        <Spinner size={22} label={t("Loading seasons and episodes")} />
                      ) : (
                        <>
                          <ImageIcon size={28} />
                          <h2>
                            {format === "season"
                              ? t("No season artwork to preview")
                              : t("No episode to preview")}
                          </h2>
                          <p>{t("This show has no seasons or episodes in the catalogue yet.")}</p>
                        </>
                      )}
                    </div>
                  ) : title && subject ? (
                    mode === "single" && !landscapeFormat ? (
                      <PosterEditorCanvas
                        key={subject.key}
                        title={subject}
                        settings={draft}
                        effectiveSettings={effectiveDraft}
                        selectedId={effectiveSelectedId}
                        onSelect={setSelectedId}
                        onChange={commitDraft}
                        onBeginGesture={history.beginGesture}
                        onEndGesture={history.endGesture}
                        onLiveTransformChange={setLiveTransform}
                        user={previewUser}
                        lang={lang}
                        nonce={nonce}
                        scopeLibrary={activeScope.library}
                        scopeClient={activeScope.client}
                        zoom={zoom}
                        onZoomChange={setZoom}
                        safeGuides={safeGuides}
                        disabled={saving}
                        onLayersMeasured={(layers, previews) => {
                          setMeasuredLayers(layers);
                          setAgeStylePreviews({ key: subject.key, previews });
                        }}
                      />
                    ) : (
                      <div className="metadata-studio-stage-wrap app-scroll flex min-h-0 flex-1 flex-col overflow-y-auto">
                        <PosterCanvas
                          title={subject}
                          neighbours={alternatives}
                          mode={mode === "single" && landscapeFormat ? "landscape" : mode}
                          aspect={landscapeFormat ? "landscape" : "portrait"}
                          settings={preview}
                          user={previewUser}
                          lang={lang}
                          nonce={nonce}
                          scopeLibrary={activeScope.library}
                          scopeClient={activeScope.client}
                          onSelectTitle={selectSubject}
                        />
                      </div>
                    )
                  ) : (
                    <div className="metadata-artwork-empty flex flex-1 p-6">
                      {samples.loading ? (
                        <Spinner size={22} label={t("Loading catalogue artwork")} />
                      ) : samples.error ? (
                        <ErrorPanel error={samples.error} onRetry={() => void samples.reload()} />
                      ) : (
                        <>
                          <ImageIcon size={28} />
                          <h2>{t("No catalogue artwork yet")}</h2>
                          <p>
                            {t(
                              "Refresh after your catalogue has synced to preview posters on real movies and shows.",
                            )}
                          </p>
                          <Button size="sm" variant="outline" onClick={() => void samples.reload()}>
                            {t("Reload catalogue artwork")}
                          </Button>
                        </>
                      )}
                    </div>
                  )}
                </div>

                {/* Compact Bottom Status Bar */}
                <div className="metadata-preview-caption shrink-0 flex-wrap border-t border-border bg-surface/60 px-3 py-1.5">
                  {scopeControl}
                  {viewControl}
                  <div className="flex min-w-0 flex-[1_1_9rem] items-center gap-2">
                    {((explanation.error && !explanation.loading) ||
                      mode === "shelf" ||
                      (explanationData && effectivePreviewActive)) && (
                      <span className="metadata-live-dot" />
                    )}
                    {explanation.error && !explanation.loading ? (
                      <span>
                        {t("Preview data unavailable.")}{" "}
                        <button
                          type="button"
                          className="underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                          onClick={() => void explanation.reload()}
                        >
                          {t("Retry title data")}
                        </button>
                      </span>
                    ) : mode === "shelf" ? (
                      <span>
                        {tn(
                          shelfCount,
                          "Shelf preview · {count} title",
                          "Shelf preview · {count} titles",
                        )}
                      </span>
                    ) : explanationData &&
                      effectivePreviewActive &&
                      explanationData.labels.length > 0 ? (
                      <span className="truncate" title={explanationData.labels.join(" · ")}>
                        {[
                          ...explanationData.labels,
                          ...(skippedLayers.has("logo")
                            ? [t("Title logo skipped on custom art")]
                            : []),
                        ].join(" · ")}
                      </span>
                    ) : !explanation.loading &&
                      explanationData &&
                      effectivePreviewActive &&
                      explanationData.labels.length === 0 ? (
                      <span>{t("No selected badges available for this title")}</span>
                    ) : null}
                  </div>
                  <Badge variant="outline" className="shrink-0">
                    {effectiveDraftActive
                      ? (effectiveDraftLookName ?? t("Ether design"))
                      : t("Original artwork")}
                  </Badge>
                </div>
              </main>

              {/* Right Inspector Rail */}
              <section
                aria-label={t("Poster inspector")}
                className={cn(
                  "app-scroll min-h-0 shrink-0 overflow-y-auto border-border bg-surface/50 px-3.5 py-2 pb-4 [scrollbar-gutter:stable] lg:w-80 lg:border-l xl:w-[336px]",
                  mobilePanel === "inspector" ? "flex-1 lg:flex-none" : "hidden lg:block",
                )}
              >
                <div className="mb-2 flex items-center justify-between gap-2 border-b border-border/70 pb-2">
                  <Button
                    size="sm"
                    variant={overlaysActive ? "secondary" : "outline"}
                    className="h-8 w-full justify-start gap-2 px-2.5 text-xs"
                    aria-pressed={overlaysActive}
                    disabled={saving}
                    title={
                      overlaysActive ? t("Turn off all overlays") : t("Enable poster overlays")
                    }
                    onClick={toggleOverlays}
                  >
                    <span
                      aria-hidden="true"
                      className={cn(
                        "h-2 w-2 shrink-0 rounded-full",
                        overlaysActive ? "bg-emerald-500" : "bg-fg-muted/50",
                      )}
                    />
                    <span className="truncate">
                      {overlaysActive
                        ? draftLookName
                          ? t("Overlays: {look}", { look: draftLookName })
                          : t("Overlays: Custom")
                        : t("Overlays off")}
                    </span>
                  </Button>
                </div>
                <PosterInspector
                  settings={draft}
                  customPresets={customPresets}
                  selectedId={effectiveSelectedId}
                  measuredLayers={measuredLayers}
                  ageStylePreviews={
                    ageStylePreviews?.key === subject?.key ? ageStylePreviews?.previews : undefined
                  }
                  liveTransform={liveTransform}
                  explanation={explanationData}
                  explanationLoading={explanation.loading}
                  pluginBadgeSets={pluginBadgeSets}
                  disabled={saving}
                  onChange={commitDraft}
                  onSelect={(id) => {
                    setSelectedId(id);
                    if (id) setMode("single");
                  }}
                  onDuplicate={handleDuplicateLayer}
                  onRemove={handleDeleteLayer}
                  onToggleBadgeSet={toggleBadgeSet}
                  onAddRule={() => {
                    setEditingRule(null);
                    setRuleDrawerOpen(true);
                  }}
                  onEditRule={(rule) => {
                    setEditingRule(rule);
                    setRuleDrawerOpen(true);
                  }}
                  onProvidersSaved={() => setNonce((n) => n + 1)}
                />
              </section>
            </div>
          </>
        }
      />

      {importFormat ? (
        <DesignImportDrawer
          format={importFormat}
          onClose={() => setImportFormat(null)}
          onApply={(result) => {
            const applied = commitDraft(importStudioDraft(draft, importFormat, result));
            if (applied) {
              toast.success(t("Design added"), {
                action: { label: t("Undo"), onClick: () => history.undoIfCurrent(applied) },
              });
            }
            setSelectedId(null);
            setImportFormat(null);
          }}
        />
      ) : null}

      <StyleRuleDrawer
        open={ruleDrawerOpen}
        rule={editingRule}
        libraries={libraries.data ?? []}
        customPresets={customPresets}
        onClose={() => setRuleDrawerOpen(false)}
        onSave={upsertRule}
        onDelete={deleteRule}
      />

      <TitleArtworkDrawer
        open={pinDrawerOpen}
        title={pinning}
        lang={lang}
        onPickTitle={setPinning}
        restoreFocusTo={() => artworkOpener.current}
        onClose={() => setPinDrawerOpen(false)}
        onSaved={() => setNonce((n) => n + 1)}
      />

      <PosterFolderDrawer
        open={folderDrawerOpen}
        onClose={() => setFolderDrawerOpen(false)}
        onSaved={() => setNonce((n) => n + 1)}
      />
    </>
  );
}

/** Poster folder rare action drawer: reuses PosterFolder + /config/posters. */
function PosterFolderDrawer({
  open,
  onClose,
  onSaved,
}: {
  open: boolean;
  onClose: () => void;
  onSaved: () => void;
}) {
  const config = useAsync(
    async () => (open ? normalizePosters((await api.getConfig()).posters) : null),
    [open],
  );
  return (
    <Drawer open={open} onClose={onClose} title={t("Poster folder")} size="md">
      {config.error ? (
        <ErrorPanel error={config.error} onRetry={() => void config.reload()} />
      ) : !config.data ? (
        <div className="py-8 text-center">
          <Spinner size={20} label={t("Loading poster folder")} />
        </div>
      ) : (
        <div className="space-y-4">
          <p className="text-sm text-fg-muted">
            {t(
              "Local artwork overrides matching {id}.jpg or Title (Year)/poster.jpg are served before TMDB.",
              { id: "{tmdb_id}" },
            )}
          </p>
          <PosterFolder
            value={config.data.assetFolder ?? ""}
            save={async (assetFolder) => {
              const latest = normalizePosters((await api.getConfig()).posters);
              const result = await apiFetch<{ value: typeof latest }>("/config/posters", {
                method: "PUT",
                body: JSON.stringify(posterPayload({ ...latest, assetFolder })),
              });
              config.setData(normalizePosters(result.value));
              onSaved();
              toast.success(t("Poster folder saved"));
            }}
          />
        </div>
      )}
    </Drawer>
  );
}
