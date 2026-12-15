import { PluginFailureDetails } from "../../components/PluginFailure";
import { LibrarySourceIcon, sourceLabel } from "./CatalogueSources";
import {
  Badge,
  Button,
  Input,
  SearchSelect,
  SettingsSection,
  Switch,
  buttonVariants,
  cn,
  toast,
} from "@braedonsaunders/appkit-ui";
import { ArrowRight, Globe, Home, Pencil, Plug, Plus, RefreshCw } from "lucide-react";
import { useMemo, useState, type ComponentProps } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useApp } from "../../app-context";
import { SettingsRow } from "../../components/SettingsRow";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { LevelBadge } from "../../components/status";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { api, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { ruleHasLimits, ruleTitle, type FallbackRow, type RuleRef } from "../../lib/qualityRules";
import { RuleDrawer, localizedRule, useRuleNames } from "../releases/RuleDrawer";
import {
  LimitBadges,
  SummaryCellView,
  createRuleResolver,
  summaryKindLabel,
} from "../releases/qualitySummaryUi";
import { useQuality } from "../releases/useQuality";
import {
  librariesApi,
  appTitle,
  publishedTo,
  type AppSwitchPatch,
  type Library,
  type LibraryCardShape,
  type LibrarySyncRequest,
  type PresentationAppKey,
  type Presentations,
  type ResolvedAppPresentation,
  type ResolvedPresentations,
} from "./api";
import { LibraryMetadataSource } from "./LibraryMetadataSource";
import { LibraryCacheCard } from "./LibraryCache";
import { TitlesComeFrom } from "./TitlesComeFrom";
import { NarrowingEditor } from "./NarrowingEditor";
import {
  DeleteGuardChoice,
  formatCatalogueHierarchy,
  formatItemStorageSummary,
  formatStoredCapSummary,
  formatSyncStatusLine,
  notifySyncError,
  notifySyncResponse,
  resolveDeleteGuard,
} from "./syncStatus";

function presentationHint(value: string): string {
  const hints: Record<string, string> = {
    movie: t("Shown as a movie library"),
    movies: t("Shown as a movie library"),
    Movie: t("Shown as a movie library"),
    show: t("Shown as a show library with seasons"),
    shows: t("Shown as a show library with seasons"),
    series: t("Shown as a show library with seasons"),
    tvshows: t("Shown as a show library with seasons"),
    Series: t("Shown as a show library with seasons"),
    Season: t("Shown as a show library with seasons"),
    Episode: t("Shown as a show library with seasons"),
    artist: t("Shown as a music library"),
    music: t("Shown as a music library"),
    MusicAlbum: t("Shown as a music library"),
    Audio: t("Shown as a music library"),
    photo: t("Shown as a photo library"),
    photos: t("Shown as a photo library"),
    PhotoAlbum: t("Shown as a photo library"),
    Photo: t("Shown as a photo library"),
    audiobooks: t("Shown as an audiobook library"),
    books: t("Shown as a book library"),
    Book: t("Shown as a book library"),
    homevideos: t("Shown as a home video library"),
    channel: t("Shown as a channel library"),
    live: t("Shown as a live TV library"),
    tv: t("Shown as a live TV library"),
  };
  return hints[value] ?? value;
}

function unavailableReason(reason?: string): string {
  if (!reason) return t("Not available for this library type.");
  const localized: Record<string, string> = {
    "Plex does not have a book library type.": t("Plex does not have a book library type."),
    "Plex does not have an audiobook library type.": t(
      "Plex does not have an audiobook library type.",
    ),
    "Plex does not have a podcast library type.": t("Plex does not have a podcast library type."),
    "Stremio only supports movies, shows, and channels.": t(
      "Stremio only supports movies, shows, and channels.",
    ),
    "Xtream only supports movies, series, and live TV.": t(
      "Xtream only supports movies, series, and live TV.",
    ),
    "Silo only supports movie and TV show libraries.": t(
      "Silo only supports movie and TV show libraries.",
    ),
  };
  return localized[reason] ?? reason;
}

const APP_ORDER: PresentationAppKey[] = [
  "vela",
  "plex",
  "mediaBrowser",
  "stremio",
  "xtream",
  "silo",
];

function initialAppSwitches(library: Library): AppSwitchPatch {
  const resolved = library.presentations;
  const out: AppSwitchPatch = {
    adapterOnly: Boolean(resolved.adapterOnly),
    adapters: Object.fromEntries((library.adapterApps ?? []).map((app) => [app.id, app.visible])),
  };
  for (const app of resolved.apps) {
    out[app.app] = app.available ? app.enabled : false;
  }
  return out;
}

function previewPresent(resolved: ResolvedPresentations, switches: AppSwitchPatch): Presentations {
  if (switches.adapterOnly) return { adapterOnly: true };
  const next: Presentations = {};
  for (const app of resolved.apps) {
    if (app.available && switches[app.app]) {
      const avail = resolved.available[app.app];
      if (avail) (next as Record<string, unknown>)[app.app] = avail;
    }
  }
  return next;
}

function libraryKindValue(lib: Library): string {
  if (lib.source === "local-folders") return t("Local folders");
  if (lib.pluginId && lib.kindKey) {
    const kind = lib.kind?.label?.trim() || lib.kindKey || lib.name;
    const plugin = lib.pluginName?.trim() || lib.pluginId?.trim() || "";
    return plugin && kind.toLocaleLowerCase() !== plugin.toLocaleLowerCase()
      ? t("{kind} from {plugin}", { kind, plugin })
      : kind;
  }
  return lib.mediaType === "show" ? t("TV shows") : t("Movies");
}

function cardShapeLabel(shape?: string): string {
  switch (shape) {
    case "landscape":
      return t("Wide");
    case "square":
      return t("Square");
    default:
      return t("Poster");
  }
}

function CardShapeRow({
  library,
  value,
  onChange,
}: {
  library: Library;
  value: "" | LibraryCardShape;
  onChange: (value: "" | LibraryCardShape) => void;
}) {
  const isPlugin = library.source === "plugin";
  const pluginDefault = library.kind?.library?.card ?? "poster";
  const choices: { value: "" | LibraryCardShape; label: string }[] = [
    ...(isPlugin
      ? [
          {
            value: "" as const,
            label: t("Plugin default ({shape})", { shape: cardShapeLabel(pluginDefault) }),
          },
        ]
      : []),
    { value: "poster", label: t("Poster") },
    { value: "landscape", label: t("Wide") },
    { value: "square", label: t("Square") },
  ];
  const current: "" | LibraryCardShape =
    value === "poster" || value === "landscape" || value === "square"
      ? value
      : isPlugin
        ? ""
        : "poster";

  return (
    <SettingsRow
      setting="library-card-shape"
      title={t("Card shape")}

      control={
        <div className="w-56">
          <SearchSelect
            value={current}
            onChange={(next) => onChange(next as "" | LibraryCardShape)}
            options={choices}
            ariaLabel={t("Card shape")}
            searchable={false}
          />
        </div>
      }
    />
  );
}

/** "Show in apps", per protocol (spec §6.2, §15.3). Builtins are synthesised. */
function PresentationsEditor({
  library,
  resolved,
  switches,
  setupBlocked,
  onChange,
}: {
  library: Library;
  resolved: ResolvedPresentations;
  switches: AppSwitchPatch;
  setupBlocked: boolean;
  onChange: (value: AppSwitchPatch) => void;
}) {
  const adapterOnly = Boolean(switches.adapterOnly);
  const byApp = new Map<PresentationAppKey, ResolvedAppPresentation>(
    resolved.apps.map((a) => [a.app, a]),
  );

  const appDescription = (info: ResolvedAppPresentation): string => {
    if (!info.available) return unavailableReason(info.reason);
    const hint = presentationHint(info.hintValue ?? "");
    if (library.source === "plugin") {
      if (info.source === "plugin") return t("{hint} (from plugin)", { hint });
      if (info.source === "inferred") return t("{hint} (inferred)", { hint });
    }
    return hint;
  };

  return (
    <SettingsSection
      title={t("Show in apps")}
      description={
        setupBlocked
          ? t("This library stays hidden in apps until you finish plugin setup.")
          : adapterOnly
            ? t("This library is served only through the plugin’s own app.")
            : undefined
      }
    >
      {setupBlocked && library.pluginId ? (
        <SettingsRow
          setting="library-plugin-setup"
          title={t("Plugin setup")}
          control={
            <Link
              className={buttonVariants({ variant: "outline", size: "sm" })}
              to={`/plugins/installed?plugin=${encodeURIComponent(library.pluginId)}&tab=setup`}
            >
              {t("Open plugin settings")}
            </Link>
          }
        />
      ) : null}
      <SettingsRow
        setting="library-kind"
        title={t("Kind")}
        control={<span className="text-sm font-medium text-fg">{libraryKindValue(library)}</span>}
      />
      {!adapterOnly &&
        APP_ORDER.map((key) => {
          const info = byApp.get(key);
          if (!info) return null;
          const title = appTitle(key);
          const disabled = !info.available;
          const checked = !disabled && Boolean(switches[key]);
          return (
            <SettingsRow
              key={key}
              title={title}
              description={appDescription(info)}
              control={
                <Switch
                  aria-label={t("Show in {app}", { app: title })}
                  checked={checked}
                  disabled={disabled}
                  onChange={(e) => onChange({ ...switches, [key]: e.target.checked })}
                />
              }
            />
          );
        })}
      {library.source === "plugin" ? (
        <SettingsRow
          setting="library-own-app-only"
          title={t("Only in its own app")}
          description={
            adapterOnly
              ? undefined
              : t("The plugin serves this library itself instead of through the apps above.")
          }
          control={
            <Switch
              aria-label={t("Only in its own app")}
              checked={adapterOnly}
              onChange={(e) => onChange({ ...switches, adapterOnly: e.target.checked })}
            />
          }
        />
      ) : null}
      {library.adapterApps?.map((app) => (
        <SettingsRow
          key={app.id}
          title={app.label}
          control={
            <Switch
              aria-label={t("Show in {app}", { app: app.label })}
              checked={switches.adapters?.[app.id] ?? app.visible}
              onChange={(e) =>
                onChange({
                  ...switches,
                  adapters: { ...switches.adapters, [app.id]: e.target.checked },
                })
              }
            />
          }
        />
      ))}
    </SettingsSection>
  );
}

/**
 * Library › Settings › Releases: shows what plays at home and away for this
 * library, lists every rule from `quality.rules` that applies here, and opens
 * `RuleDrawer` in place locked to this library.
 */
function LibraryReleasesSection({ library }: { library: Library }) {
  const { locale } = useLocale();
  const { config, quality, refresh } = useQuality();
  const names = useRuleNames();
  const summary = useAsync((signal) => api.qualitySummary({}, signal), [library.id]);
  const [drawer, setDrawer] = useState<{
    open: boolean;
    ruleId?: string;
    fallback?: FallbackRow;
  }>({ open: false });
  const openRule = (ref: RuleRef) =>
    setDrawer({
      open: true,
      ...("rule" in ref ? { ruleId: ref.rule } : {}),
      ...("fallback" in ref ? { fallback: ref.fallback } : {}),
    });

  const row = summary.data?.rows.find((r) => r.libraryId === library.id);
  const chosenByPlugin = row?.chosenByPlugin ?? library.source === "plugin";
  const pluginLabel =
    row?.plugin || library.pluginName?.trim() || library.pluginId?.trim() || t("plugin");

  const resolveRule = useMemo(
    () =>
      createRuleResolver({
        rules: quality?.rules,
        rows: summary.data?.rows,
        libraryName: names.library,
      }),
    [quality?.rules, summary.data?.rows, names.library, locale],
  );

  const applicableRules = useMemo(() => {
    const rules = quality?.rules ?? [];
    return rules
      .map((rule, idx) => ({ rule, number: idx + 1 }))
      .filter(({ rule }) => {
        if (rule.libraries?.length) {
          const listed = rule.libraries.includes(library.id);
          if (rule.exceptLibraries ? listed : !listed) return false;
        }
        if (rule.kind === "movie" && library.mediaType === "show") return false;
        if (rule.kind === "episode" && library.mediaType === "movie") return false;
        if (chosenByPlugin) return ruleHasLimits(rule);
        return Boolean(rule.profile) || ruleHasLimits(rule);
      });
  }, [quality?.rules, library.id, library.mediaType, chosenByPlugin]);

  const sectionError = summary.error ?? config.error;
  const cells = row?.cells ?? [];

  return (
    <section data-testid="library-releases" className="rounded-xl border border-border bg-surface">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-5 py-4">
        <h2 className="text-sm font-semibold text-fg">{t("Releases")}</h2>
        <div className="flex flex-wrap items-center gap-3">
          <Link to="/releases/rules" className="text-xs font-medium text-primary hover:underline">
            {t("All rules")}
          </Link>
          {!chosenByPlugin ? (
            <Button size="sm" variant="outline" onClick={() => setDrawer({ open: true })}>
              <Plus size={14} />
              {t("Add a rule for {name}", { name: library.name })}
            </Button>
          ) : null}
        </div>
      </div>

      {chosenByPlugin ? (
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-5 py-3 text-xs text-fg-muted">
          <span className="flex items-center gap-2">
            <Plug size={13} aria-hidden />
            {t("Releases are chosen by {plugin}. Only limits from rules apply.", {
              plugin: pluginLabel,
            })}
          </span>
          {library.pluginId ? (
            <Link
              to={`/plugins/installed?plugin=${encodeURIComponent(library.pluginId)}`}
              className="font-medium text-primary hover:underline"
            >
              {t("Open plugin")}
            </Link>
          ) : null}
        </div>
      ) : null}

      {sectionError ? (
        <div className="p-5">
          <ErrorPanel
            error={sectionError}
            onRetry={() => {
              void summary.reload();
              void config.reload();
            }}
          />
        </div>
      ) : !summary.data || !quality ? (
        <LoadingRows rows={2} />
      ) : (
        <>
          <div className="grid gap-3 p-5 sm:grid-cols-2">
            <div
              data-testid="library-releases-home"
              className="space-y-3 rounded-lg border border-border p-3.5"
            >
              <p className="flex items-center gap-1.5 text-xs text-fg-muted">
                <Home size={13} aria-hidden />
                <span className="font-medium text-fg">{t("At home")}</span>
                <span>· {t("anyone, any device")}</span>
              </p>
              {cells.map((pair, idx) => (
                <div key={pair.kind || idx} className="space-y-1">
                  {cells.length > 1 && pair.kind ? (
                    <p className="text-xs text-fg-muted">{summaryKindLabel(pair.kind)}</p>
                  ) : null}
                  <SummaryCellView
                    cell={pair.home}
                    kind={pair.kind}
                    where="home"
                    chosenByPlugin={chosenByPlugin}
                    quality={quality}
                    resolveRule={resolveRule}
                    onOpenRule={openRule}
                  />
                </div>
              ))}
            </div>
            <div
              data-testid="library-releases-away"
              className="space-y-3 rounded-lg border border-border p-3.5"
            >
              <p className="flex items-center gap-1.5 text-xs text-fg-muted">
                <Globe size={13} aria-hidden />
                <span className="font-medium text-fg">{t("Away")}</span>
                <span>· {t("anyone, any device")}</span>
              </p>
              {cells.map((pair, idx) => (
                <div key={pair.kind || idx} className="space-y-1">
                  {cells.length > 1 && pair.kind ? (
                    <p className="text-xs text-fg-muted">{summaryKindLabel(pair.kind)}</p>
                  ) : null}
                  <SummaryCellView
                    cell={pair.away}
                    kind={pair.kind}
                    where="away"
                    chosenByPlugin={chosenByPlugin}
                    quality={quality}
                    resolveRule={resolveRule}
                    onOpenRule={openRule}
                  />
                </div>
              ))}
            </div>
          </div>

          <div className="border-t border-border">
            <p className="px-5 pt-3 pb-1.5 text-xs text-fg-muted">{t("Rules that apply here")}</p>
            {applicableRules.length === 0 ? (
              <p className="px-5 pb-4 text-sm text-fg-muted">
                {chosenByPlugin
                  ? t("No limit rules apply here yet.")
                  : t("No rules apply here yet. Everything uses the defaults.")}
              </p>
            ) : (
              <ul className="divide-y divide-border">
                {applicableRules.map(({ rule, number }) => {
                  const r = localizedRule(rule);
                  const showProfile = !chosenByPlugin && Boolean(r.profile);
                  return (
                    <li
                      key={r.id || number}
                      className="flex flex-wrap items-center gap-x-3 gap-y-2 px-5 py-3"
                    >
                      <span className="w-5 shrink-0 text-xs tabular-nums text-fg-muted">
                        {number}
                      </span>
                      <span className="min-w-0 flex-1 basis-40 truncate text-sm font-medium text-fg">
                        {ruleTitle(r, names)}
                      </span>
                      <span className="flex flex-wrap items-center gap-2">
                        {showProfile ? (
                          <span className="inline-flex items-center gap-1.5 text-sm font-medium text-fg">
                            <ArrowRight aria-hidden size={14} className="shrink-0 text-fg-muted" />
                            <span>{r.profile}</span>
                          </span>
                        ) : (
                          <span className="text-xs text-fg-muted">{t("No change")}</span>
                        )}
                        <LimitBadges
                          maxHeight={r.maxHeight ?? 0}
                          maxBitrateKbps={r.maxBitrateKbps ?? 0}
                          stereo={Boolean(r.stereoAudio)}
                        />
                        <Button
                          size="sm"
                          variant="outline"
                          aria-label={t("Edit rule {n}", { n: number })}
                          onClick={() => setDrawer({ open: true, ruleId: r.id })}
                        >
                          <Pencil size={13} /> {t("Edit")}
                        </Button>
                      </span>
                    </li>
                  );
                })}
              </ul>
            )}
          </div>
        </>
      )}

      <RuleDrawer
        open={drawer.open}
        ruleId={drawer.ruleId}
        fallback={drawer.fallback}
        lockLibrary={library.id}
        onClose={() => setDrawer({ open: false })}
        onSaved={() => {
          void refresh();
          void summary.reload();
        }}
      />
    </section>
  );
}

export function LibrarySettings({
  library,
  localFolderStatus,
  onSaved,
}: {
  library: Library;
  localFolderStatus?: ComponentProps<typeof LevelBadge>;
  onSaved: () => void;
}) {
  const navigate = useNavigate();
  const { health } = useApp();
  const collectionSources = useAsync(
    (signal) =>
      library.source === "collection"
        ? librariesApi.listCollectionSources(signal)
        : Promise.resolve([]),
    [library.source],
  );
  const pluginCatalogue =
    library.source === "plugin" && Boolean(library.kind?.library.catalogueField);
  const registry = useAsync(
    (signal) => librariesApi.catalogueSources(signal, { librarySources: pluginCatalogue }),
    [pluginCatalogue],
  );
  const cache = useAsync(
    (signal) =>
      library.source === "plugin" ? librariesApi.cache(library.id, signal) : Promise.resolve(null),
    [library.id, library.source],
  );
  const setup = useAsync(
    (signal) =>
      library.source === "plugin"
        ? librariesApi.librarySetup(library.id, signal)
        : Promise.resolve(null),
    [library.id, library.source],
  );
  const setupBlocked =
    setup.data?.pluginId === library.pluginId && Boolean(setup.data?.blockers.length);
  const storedCardShape: "" | LibraryCardShape =
    library.source === "plugin"
      ? library.cardShape || ""
      : library.cardShape === "landscape" || library.cardShape === "square"
        ? library.cardShape
        : "poster";
  const resolvedPresentations = library.presentations;
  const stored = useMemo(
    () => ({
      name: library.name,
      hidden: library.hidden,
      cardShape: storedCardShape,
      presentApps: initialAppSwitches(library),
      sources: library.sources ?? [],
      collectionId: library.collectionId,
      metadataSource: library.metadataSource ?? "",
      cacheMaxBytes: cache.data?.maxBytes ?? 0,
      cacheTTL: cache.data?.ttlSeconds ?? 0,
    }),
    [library, resolvedPresentations, storedCardShape, cache.data],
  );
  const { draft, setDraft, dirty, reset } = useDraft(stored);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [editing, setEditing] = useState(false);
  if (library.source === "plugin" && cache.loading && !cache.data) return <LoadingRows />;
  if (!draft) return <LoadingRows />;
  const adapterOnly = Boolean(draft.presentApps.adapterOnly);
  const attachedSources =
    registry.data?.filter((source) => draft.sources.includes(source.id)) ?? [];
  const sourceNames = attachedSources.map(sourceLabel);
  const hierarchy = formatCatalogueHierarchy(library);
  const loadInProgress = attachedSources.some(
    ({ group, health }) => group !== "arr" && health === "loading",
  );
  const catalogueHealth = attachedSources.some(
    ({ health }) => health === "error" || health === "attention",
  )
    ? "warn"
    : attachedSources.some(({ health }) => health === "ok")
      ? "ok"
      : undefined;
  const guard = library.source === "plugin" && resolveDeleteGuard(library.sync);
  const summaryHealth = guard
    ? "warn"
    : library.sync?.lastError
      ? "error"
      : library.source === "plugin"
        ? catalogueHealth
        : health.find((item) => item.id === "catalog")?.level;
  const summaryBadge =
    library.source === "local-folders"
      ? localFolderStatus
      : summaryHealth && summaryHealth !== "unknown"
        ? { level: summaryHealth, label: guard ? t("Needs review") : undefined }
        : undefined;
  const summaryBusy =
    library.source !== "local-folders" && (library.sync?.running || loadInProgress);
  const save = async () => {
    setSaving(true);
    setError(null);
    try {
      const body: Record<string, unknown> = {
        name: draft.name.trim(),
        hidden: draft.hidden,
      };
      if (draft.cardShape !== stored.cardShape) {
        body.cardShape =
          library.source !== "plugin" && draft.cardShape === "poster" ? "" : draft.cardShape;
      }
      if (
        library.source !== "builtin" &&
        JSON.stringify(draft.presentApps) !== JSON.stringify(stored.presentApps)
      ) {
        const patch: AppSwitchPatch = {};
        if (draft.presentApps.adapterOnly !== stored.presentApps.adapterOnly)
          patch.adapterOnly = draft.presentApps.adapterOnly;
        for (const app of resolvedPresentations.apps) {
          if (app.available && draft.presentApps[app.app] !== stored.presentApps[app.app]) {
            patch[app.app] = draft.presentApps[app.app];
          }
        }
        for (const [id, visible] of Object.entries(draft.presentApps.adapters ?? {})) {
          if (visible !== stored.presentApps.adapters?.[id]) {
            (patch.adapters ??= {})[id] = visible;
          }
        }
        body.presentApps = patch;
      }
      if (JSON.stringify(draft.sources) !== JSON.stringify(stored.sources))
        body.sources = draft.sources;
      if (draft.collectionId !== stored.collectionId) body.collectionId = draft.collectionId;
      if (draft.metadataSource !== stored.metadataSource)
        body.metadataSource = draft.metadataSource;
      await librariesApi.patch(library.id, body);
      if (
        cache.data &&
        (draft.cacheMaxBytes !== stored.cacheMaxBytes || draft.cacheTTL !== stored.cacheTTL)
      )
        await librariesApi.setCache(library.id, draft.cacheMaxBytes, draft.cacheTTL);
      onSaved();
      void cache.reload();
      toast.success(t("Settings saved"));
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };
  const shown = publishedTo({
    ...library,
    hidden: draft.hidden,
    present: previewPresent(resolvedPresentations, draft.presentApps),
    adapterApps: library.adapterApps?.map((app) => ({
      ...app,
      visible: draft.presentApps.adapters?.[app.id] ?? app.visible,
    })),
  });
  return (
    <>
      <div className="grid items-start gap-6 xl:grid-cols-[minmax(0,1fr)_300px]">
        <div className="min-w-0 space-y-6">
          {library.source !== "local-folders" ? (
            <TitlesComeFrom
              library={library}
              sources={draft.sources}
              onChange={(sources) => setDraft({ ...draft, sources })}
            >
              {library.source === "collection" ? (
                <SettingsRow
                  setting="library-collection-source"
                  title={t("Collection")}
                  description={
                    collectionSources.data?.find((c) => c.id === draft.collectionId)?.name ??
                    t("Collection")
                  }
                  control={
                    <Button size="sm" variant="outline" onClick={() => setEditing(true)}>
                      {t("Change")}
                    </Button>
                  }
                />
              ) : null}
              {library.source !== "plugin" ? (
                <SettingsRow
                  setting="library-details-from"
                  title={t("Details from")}

                  control={
                    <LibraryMetadataSource
                      mediaType={library.mediaType}
                      value={draft.metadataSource}
                      onChange={(metadataSource) => setDraft({ ...draft, metadataSource })}
                      disabled={saving}
                    />
                  }
                />
              ) : null}
            </TitlesComeFrom>
          ) : null}
          <SettingsSection title={t("Basics")}>
            <SettingsRow
              setting="library-name"
              title={t("Name")}
              control={
                <Input
                  aria-label={t("Library name")}
                  value={draft.name}
                  onChange={(e) => setDraft({ ...draft, name: e.target.value })}
                />
              }
            />
            {!adapterOnly ? (
              <CardShapeRow
                library={library}
                value={draft.cardShape}
                onChange={(cardShape) => setDraft({ ...draft, cardShape })}
              />
            ) : null}
            <SettingsRow
              setting="library-hide-from-apps"
              title={t("Hide from apps")}
              description={t("The library stays in this console but disappears from every app.")}
              control={
                <Switch
                  aria-label={t("Hide from apps")}
                  checked={draft.hidden}
                  onChange={(e) => setDraft({ ...draft, hidden: e.target.checked })}
                />
              }
            />
            <SettingsRow
              setting="library-sharing"
              title={t("Sharing")}
              control={
                <Link className={buttonVariants({ variant: "outline", size: "sm" })} to="/viewers">
                  {t("Open Viewers")}
                </Link>
              }
            />
          </SettingsSection>
          {library.source !== "builtin" ? (
            <PresentationsEditor
              library={library}
              resolved={resolvedPresentations}
              switches={draft.presentApps}
              setupBlocked={setupBlocked}
              onChange={(presentApps) => setDraft({ ...draft, presentApps })}
            />
          ) : null}
          {!resolvedPresentations.adapterOnly &&
          library.hasVideo &&
          library.source !== "local-folders" ? (
            <LibraryReleasesSection library={library} />
          ) : null}
          {library.source === "plugin" && library.kind?.sync?.mode !== "push" ? (
            <PluginLibrarySyncSection library={library} onChanged={onSaved} />
          ) : null}
          {cache.data ? (
            <LibraryCacheCard
              library={library}
              data={cache.data}
              maxBytes={draft.cacheMaxBytes}
              ttlSeconds={draft.cacheTTL}
              onChange={(cacheMaxBytes, cacheTTL) =>
                setDraft({ ...draft, cacheMaxBytes, cacheTTL })
              }
              onReload={() => void cache.reload()}
            />
          ) : null}
          {cache.error ? (
            <ErrorPanel error={cache.error} onRetry={() => void cache.reload()} />
          ) : null}
          {library.source === "builtin" ||
          library.source === "catalogue" ||
          library.source === "collection" ||
          library.source === "plugin" ||
          library.source === "local-folders" ? (
            <SettingsSection title={t("Remove")}>
              <SettingsRow
                setting="library-delete"
                title={t("Delete this library")}
                description={t("Media and watch history are kept.")}
                control={
                  <Button
                    size="sm"
                    variant="destructive"
                    disabled={saving}
                    onClick={() => {
                      if (
                        window.confirm(
                          t("Delete the library “{name}”? Media and watch history are kept.", {
                            name: library.name,
                          }),
                        )
                      )
                        void librariesApi
                          .remove(library.id)
                          .then(() => navigate("/libraries"))
                          .catch((e) => toast.error(errorMessage(e)));
                    }}
                  >
                    {t("Delete")}
                  </Button>
                }
              />
            </SettingsSection>
          ) : null}
        </div>
        <aside className="rounded-xl border border-border bg-surface p-5 xl:sticky xl:top-5">
          <div className="flex items-center gap-3">
            <LibrarySourceIcon library={library} size={24} />
            <h2 className="text-sm font-semibold text-fg">{draft.name}</h2>
          </div>
          {library.itemCount !== undefined ? (
            <p className="mt-4 text-2xl font-semibold">
              {hierarchy ?? tn(library.itemCount, "{count} title", "{count} titles")}
            </p>
          ) : null}
          {library.source === "local-folders" && library.fileCount !== undefined ? (
            <p className="mt-1 text-xs text-fg-muted">
              {tn(library.fileCount, "{count} file", "{count} files")}
            </p>
          ) : null}
          {!hierarchy &&
          library.source === "plugin" &&
          typeof (library.storedItems ?? library.itemCount) === "number" &&
          typeof library.maxPluginItems === "number" &&
          library.maxPluginItems > 0 ? (
            <p className="mt-1 text-xs text-fg-muted">
              {formatStoredCapSummary(
                library.storedItems ?? library.itemCount ?? 0,
                library.maxPluginItems,
              )}
            </p>
          ) : null}
          {summaryBusy ? (
            <div className="mt-3">
              <Badge variant="secondary" className="gap-1">
                <RefreshCw size={11} className="animate-spin" aria-hidden />
                {library.sync?.phase === "reindexing"
                  ? t("Reindexing")
                  : loadInProgress
                    ? t("Importing…")
                    : t("Syncing")}
              </Badge>
            </div>
          ) : summaryBadge ? (
            <div className="mt-3">
              <LevelBadge {...summaryBadge} />
            </div>
          ) : null}
          <p className="mt-4 text-sm text-fg-muted">
            {t("Titles from: {sources}", {
              sources:
                library.source === "local-folders" ? t("Local folders") : sourceNames.join(", "),
            })}
          </p>
          <p className="mt-3 text-sm text-fg-muted">
            {draft.hidden
              ? t("Hidden from apps")
              : setupBlocked
                ? t("Waiting for plugin setup")
                : shown.length
                  ? t("In apps: {apps}", { apps: shown.join(", ") })
                  : t("Not shown in any app yet")}
          </p>
        </aside>
      </div>
      <SaveBar
        dirty={dirty}
        saving={saving}
        disabled={!draft.name.trim()}
        error={error}
        onSave={() => void save()}
        onDiscard={() => {
          reset();
          setError(null);
        }}
      />
      {editing ? (
        <NarrowingEditor
          library={{ ...library, collectionId: draft.collectionId }}
          onClose={() => setEditing(false)}
          onChange={(collectionId) => {
            setDraft({
              ...draft,
              ...(collectionId ? { collectionId } : {}),
            });
            setEditing(false);
          }}
        />
      ) : null}
    </>
  );
}

function PluginLibrarySyncSection({
  library,
  onChanged,
}: {
  library: Library;
  onChanged: () => void;
}) {
  const [busyAction, setBusyAction] = useState<"sync" | "full" | "keep" | "force" | null>(null);
  const running = Boolean(library.sync?.running);
  const guard = running ? null : resolveDeleteGuard(library.sync);
  const capSummary =
    library.containerCount !== undefined &&
    library.storedItems !== undefined &&
    library.maxPluginItems
      ? formatStoredCapSummary(library.storedItems, library.maxPluginItems)
      : formatItemStorageSummary(library);
  const status = guard
    ? ""
    : formatSyncStatusLine(library.sync, {
        count: library.storedItems ?? library.itemCount ?? 0,
      });
  const summaryLine = capSummary && status ? `${capSummary} · ${status}` : capSummary || status;
  const isBusy = running || Boolean(busyAction);

  const runSync = async (action: "sync" | "full" | "keep" | "force", opts: LibrarySyncRequest) => {
    setBusyAction(action);
    try {
      const res = await librariesApi.sync(library.id, opts);
      notifySyncResponse(res);
    } catch (e) {
      notifySyncError(e);
    } finally {
      onChanged();
      setBusyAction(null);
    }
  };

  return (
    <SettingsSection title={t("Library sync")}>
      <SettingsRow
        setting="library-sync"
        title={library.kind?.label ?? library.name}
        description={
          <div className="space-y-1">
            {summaryLine ? <span>{summaryLine}</span> : null}
            {!running && !guard && library.sync?.failure ? (
              <PluginFailureDetails failure={library.sync.failure} />
            ) : null}
            {guard ? (
              <DeleteGuardChoice
                guard={guard}
                busyAction={busyAction}
                onKeep={() => void runSync("keep", { keepExisting: true })}
                onRemoveMissing={() =>
                  void runSync("force", {
                    force: true,
                    fullWalk: guard.source === "walk",
                  })
                }
              />
            ) : null}
          </div>
        }
        control={
          <div className="flex flex-wrap gap-2">
            <Button
              size="sm"
              variant="outline"
              disabled={isBusy}
              onClick={() => void runSync("full", { fullWalk: true })}
            >
              {busyAction === "full" ? (
                <RefreshCw size={13} className="animate-spin" aria-hidden />
              ) : null}
              {t("Full re-sync")}
            </Button>
            <Button
              size="sm"
              disabled={isBusy}
              onClick={() => void runSync("sync", { fullWalk: false })}
            >
              <RefreshCw
                size={13}
                className={cn((busyAction === "sync" || running) && "animate-spin")}
                aria-hidden
              />{" "}
              {running ? t("Syncing…") : t("Sync now")}
            </Button>
          </div>
        }
      />
    </SettingsSection>
  );
}
