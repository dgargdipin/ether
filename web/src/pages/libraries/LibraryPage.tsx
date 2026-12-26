import { Badge, Button, PageContainer, toast } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, BookmarkPlus, Pencil, RefreshCw } from "lucide-react";
import { useCallback, useEffect, useMemo, useState, type ComponentProps } from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { LevelBadge } from "../../components/status";
import { Workspace } from "../../components/workspace";
import { t } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { api, ApiError, errorMessage } from "../../lib/api";
import { usePageTitle } from "../../lib/document-title";
import { useAsync, useInterval } from "../../lib/hooks";
import { isRuleComplete } from "../../lib/rules";
import { editCollectionHref, newCollectionHref } from "../collections/links";
import { ArtworkActionsMenu, useCanChangeArtwork } from "../metadata/studio/TitleArtworkDrawer";
import { asObj } from "../settings/SchemaForm";
import { librariesApi, type Library, type LibrarySyncRequest } from "./api";
import { LibrarySourceIcon } from "./CatalogueSources";
import { CatalogBrowser } from "./browser/Catalog";
import { CatalogToolbarTooltip } from "./browser/CatalogToolbarTooltip";
import { collectionSpecFromBrowse, hasActiveBrowseFilter } from "./browser/collectionFromBrowse";
import { LibraryVisibilityWarning } from "./LibraryVisibilityWarning";
import { RulesPanel, type VisibilityRule } from "./browser/LibraryVisibility";
import { canEditLibrarySources, LibrarySourcesTab } from "./LibrarySourcesTab";
import { LibrarySettings } from "./LibrarySettings";
import { LibraryTabsSection } from "./LibraryTabsSection";
import { LocalHomeVideosTab } from "./LocalFoldersLibrary";
import { localFoldersApi } from "./localFoldersApi";
import { PluginBrowse } from "./PluginBrowse";
import {
  DeleteGuardChoice,
  formatSyncProgress,
  notifySyncError,
  notifySyncResponse,
  resolveDeleteGuard,
} from "./syncStatus";

interface RulesDraft {
  rules: VisibilityRule[];
  visibilityDefault: string;
  showSpecials: boolean;
}

function LibraryRulesTab({
  library,
  mediaType,
  onSaved,
}: {
  library: Library;
  mediaType: "movie" | "show";
  onSaved: () => Promise<void>;
}) {
  const stored = useMemo<RulesDraft>(
    () => ({
      rules: library.rules ?? [],
      showSpecials: library.showSpecials ?? true,
      visibilityDefault: library.visibilityDefault === "hide" ? "hide" : "show",
    }),
    [library.rules, library.visibilityDefault, library.showSpecials],
  );
  const { draft, setDraft, dirty, reset } = useDraft<RulesDraft>(stored);
  const config = useAsync(() => api.getConfig(), []);
  const region = String(asObj(config.data?.catalog).region ?? "");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const rules = draft?.rules ?? stored.rules;
  const fallback = draft?.visibilityDefault ?? stored.visibilityDefault;
  const rulesReady = rules.every((g) => g.rules.length > 0 && g.rules.every(isRuleComplete));
  const canManageSeasons =
    (!library.mediaType || library.mediaType === "show" || library.mediaType === "mixed") &&
    library.source !== "plugin" &&
    library.source !== "local-folders" &&
    !library.pluginId;
  const showSpecials = draft?.showSpecials ?? stored.showSpecials;

  const save = useCallback(async () => {
    if (!draft) return;
    setSaving(true);
    setError(null);
    try {
      await librariesApi.patch(library.id, {
        rules: draft.rules,
        visibilityDefault: draft.visibilityDefault,
        ...(canManageSeasons && draft.showSpecials !== stored.showSpecials
          ? { showSpecials: draft.showSpecials }
          : {}),
      });
      toast.success(t("Settings saved"));
      await onSaved();
    } catch (e) {
      setError(e);
      if (!(e instanceof ApiError)) toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  }, [draft, library.id, onSaved, canManageSeasons, stored.showSpecials]);

  const showUnmatched = async () => {
    setSaving(true);
    try {
      await librariesApi.patch(library.id, { visibilityDefault: "show" });
      toast.success(t("Settings saved"));
      await onSaved();
    } catch {
      toast.error(t("Could not save visibility rules"));
    } finally {
      setSaving(false);
    }
  };

  return (
    <>
      {library.rulesBroken ? (
        <p role="alert" className="text-sm text-danger">
          {t(
            "Some saved rules could not be read. Titles stay hidden until you edit or remove the rules and save.",
          )}
        </p>
      ) : null}
      <LibraryVisibilityWarning
        library={library}
        disabled={saving || dirty}
        onShowUnmatched={() => void showUnmatched()}
      />
      <RulesPanel
        pluginLibrary={library.source === "plugin" ? library : undefined}
        libraryId={library.id}
        mediaType={library.source === "plugin" ? undefined : mediaType}
        rules={rules}
        fallback={fallback}
        region={region}
        specials={
          canManageSeasons
            ? {
                shown: showSpecials,
                onChange: (shown) =>
                  setDraft({ ...stored, rules, visibilityDefault: fallback, showSpecials: shown }),
              }
            : undefined
        }
        onRules={(next, nextFallback) =>
          setDraft({
            ...stored,
            rules: next,
            visibilityDefault: nextFallback ?? fallback,
            showSpecials,
          })
        }
        onFallback={(value) =>
          setDraft({ ...stored, rules, visibilityDefault: value, showSpecials })
        }
      />
      <SaveBar
        dirty={dirty || !!library.rulesBroken}
        saving={saving}
        error={error}
        disabled={dirty && !rulesReady}
        onSave={() => void save()}
        onDiscard={() => {
          reset();
          setError(null);
        }}
      />
    </>
  );
}

/** One library: Browse · Home videos (when folder sources) · Sources · Rules · Tabs · Settings. */
export function LibraryPage() {
  const { id: rawId, tab: rawTab } = useParams();
  const navigate = useNavigate();
  const { health, refreshDashboard } = useApp();
  const canChangeArtwork = useCanChangeArtwork();
  const [params, setParams] = useSearchParams();
  const [syncBusy, setSyncBusy] = useState<"keep" | "force" | "sync" | "full" | null>(null);
  const id = Number(rawId);
  const { locale } = useLocale();
  const library = useAsync((signal) => librariesApi.get(id, signal, locale), [id, locale]);
  const lib = library.data?.id === id ? library.data : null;
  const collectionId =
    canChangeArtwork && lib?.source === "collection" && lib.collectionId
      ? String(lib.collectionId)
      : undefined;
  const collection = useAsync(
    () => (collectionId ? api.collection(collectionId) : Promise.resolve(null)),
    [collectionId],
  );
  const collectionArtwork =
    collectionId && collection.data?.id === collectionId ? collection.data : null;
  const homeVideos = lib?.mediaType === "home-video";
  const hasFolderSources = Boolean(lib?.sources?.some((source) => source.startsWith("folder:")));
  const folderOnly = Boolean(
    lib &&
    (hasFolderSources ||
      (lib.source === "catalogue" && (!lib.mediaType || lib.mediaType === "home-video"))) &&
    !(lib.sources ?? []).some((s) => !s.startsWith("folder:") && !s.startsWith("local:")),
  );
  const localLibraryId = hasFolderSources || folderOnly ? lib?.id : undefined;
  const localRootsKey =
    localLibraryId === undefined
      ? undefined
      : `${localLibraryId}:${(lib?.sources ?? []).filter((s) => s.startsWith("folder:")).join(",")}`;
  const localRoots = useAsync(
    (signal) =>
      localLibraryId === undefined
        ? Promise.resolve([])
        : localFoldersApi.listRoots(localLibraryId, signal),
    [],
    localRootsKey,
  );
  const localSourceIds = (lib?.sources ?? [])
    .filter((source) => /^local:[1-9]\d*$/.test(source))
    .map((source) => Number(source.slice("local:".length)));
  const localSourceKey = `${lib?.id}:${localSourceIds.join(",")}`;
  const localBrowseSources = useAsync(
    async (signal) => {
      const roots = await Promise.allSettled(
        localSourceIds.map((sourceId) => localFoldersApi.listRoots(sourceId, signal)),
      );
      return {
        key: localSourceKey,
        hasFiles: roots.some(
          (result) =>
            result.status === "fulfilled" && result.value.some((root) => root.fileCount > 0),
        ),
      };
    },
    [localSourceKey],
  );
  const viewingFolderStatus = localLibraryId !== undefined && rawTab === "settings";
  useInterval(localRoots.reloadIfIdle, viewingFolderStatus ? 1500 : null);
  const hasSourcesTab = !!lib && canEditLibrarySources(lib);
  const activeTabLabel =
    rawTab === "home-videos" && !homeVideos && hasFolderSources
      ? t("Home videos")
      : rawTab === "sources" && hasSourcesTab
        ? t("Sources")
        : rawTab === "rules"
          ? t("Rules")
          : rawTab === "tabs" && !lib?.presentations.adapterOnly
            ? t("Tabs")
            : rawTab === "settings"
              ? t("Settings")
              : null;
  usePageTitle(lib ? [t("Libraries"), lib.name, activeTabLabel] : null);
  const catalogHealth = health.find((h) => h.id === "catalog");
  const pluginRunning = Boolean(lib?.source === "plugin" && lib.sync?.running);

  const visibilityPending = lib?.visibilityPending && rawTab === "rules";
  useEffect(() => {
    if (!pluginRunning && !visibilityPending) return;
    const timer = window.setInterval(() => {
      void library.reload();
    }, 1500);
    return () => window.clearInterval(timer);
  }, [pluginRunning, visibilityPending, library.reload]);

  const runPluginSync = useCallback(
    async (action: "keep" | "force" | "sync" | "full", opts: LibrarySyncRequest) => {
      if (!lib) return;
      setSyncBusy(action);
      try {
        const res = await librariesApi.sync(lib.id, opts);
        notifySyncResponse(res);
      } catch (e) {
        notifySyncError(e);
      } finally {
        await library.reload();
        setSyncBusy(null);
      }
    },
    [lib, library.reload],
  );

  if (!Number.isSafeInteger(id) || id <= 0)
    return (
      <>
        <Workspace title={t("Libraries")}>
          <ErrorPanel error={new Error(t("That library does not exist"))} />
        </Workspace>
      </>
    );
  if (library.loading && !lib)
    return (
      <>
        <Workspace title={t("Libraries")}>
          <LoadingRows />
        </Workspace>
      </>
    );
  if (!lib)
    return (
      <>
        <Workspace title={t("Libraries")}>
          <ErrorPanel error={library.error} onRetry={() => void library.reload()} />
        </Workspace>
      </>
    );

  const roots = localRoots.data ?? [];
  const needsLookTotal = roots.reduce((sum, r) => sum + (r.needsLookCount || 0), 0);
  let localFolderStatus: ComponentProps<typeof LevelBadge> | undefined;
  if (localLibraryId !== undefined && localRoots.error) {
    localFolderStatus = { level: "unknown" };
  } else if (localLibraryId !== undefined && localRoots.data) {
    if (folderOnly && roots.length === 0) {
      localFolderStatus = { level: "warn", label: t("No folders yet") };
    } else if (roots.some((root) => !root.online)) {
      localFolderStatus = { level: "warn", label: t("Folder offline") };
    } else if (needsLookTotal > 0 || roots.some((root) => root.unreadableCount > 0)) {
      localFolderStatus = { level: "warn" };
    } else if (roots.length > 0) {
      localFolderStatus = { level: "ok" };
    }
  }

  const tabs = [
    { key: "browse", label: t("Browse") },
    ...(!homeVideos && hasFolderSources ? [{ key: "home-videos", label: t("Home videos") }] : []),
    ...(hasSourcesTab ? [{ key: "sources", label: t("Sources") }] : []),
    { key: "rules", label: t("Rules") },
    ...(!lib.presentations.adapterOnly ? [{ key: "tabs", label: t("Tabs") }] : []),
    { key: "settings", label: t("Settings") },
  ];
  const defaultTab = "browse";
  const tab = tabs.some((x) => x.key === rawTab) ? rawTab! : defaultTab;
  const catalogType = lib.mediaType || "";
  const syncGuard =
    lib.source === "plugin" && !lib.sync?.running ? resolveDeleteGuard(lib.sync) : null;
  const canSaveAsCollection =
    tab === "browse" && !homeVideos && lib.source !== "plugin" && hasActiveBrowseFilter(params);

  return (
    <>
      <Workspace
        leading={
          <Button size="sm" variant="ghost" onClick={() => navigate("/libraries")}>
            <ArrowLeft size={14} /> {t("Libraries")}
          </Button>
        }
        title={lib.name}
        titleIcon={lib.logo ? <LibrarySourceIcon library={lib} size={24} /> : undefined}
        actions={
          <>
            {collectionArtwork?.key ? (
              <ArtworkActionsMenu
                key={collectionArtwork.key}
                label={t("Collection actions")}
                target={{
                  key: collectionArtwork.key,
                  type: "collection",
                  label: collectionArtwork.name,
                }}
                onSaved={() => void library.reload()}
              />
            ) : null}
            {folderOnly && localFolderStatus ? (
              <LevelBadge {...localFolderStatus} />
            ) : lib.source === "builtin" && catalogHealth ? (
              <LevelBadge
                level={catalogHealth.level}
                label={catalogHealth.level === "ok" ? t("Healthy") : catalogHealth.summary}
              />
            ) : lib.source === "plugin" && lib.sync?.running ? (
              <Badge variant="secondary" className="gap-1">
                <RefreshCw size={11} className="animate-spin" aria-hidden />
                {lib.sync.phase === "reindexing" ? t("Reindexing") : t("Syncing")}
              </Badge>
            ) : syncGuard ? (
              <LevelBadge level="warn" label={t("Needs review")} />
            ) : lib.sync?.lastError ? (
              <LevelBadge level="error" label={t("Sync failed")} />
            ) : lib.source === "collection" && lib.collectionId ? (
              <Button
                size="sm"
                variant="outline"
                onClick={() => navigate(editCollectionHref(String(lib.collectionId)))}
              >
                <Pencil size={14} aria-hidden />
                {t("Edit collection")}
              </Button>
            ) : null}
          </>
        }
        tabs={{
          ariaLabel: t("Library sections"),
          active: tab,
          onSelect: (key) =>
            navigate(key === defaultTab ? `/libraries/${id}` : `/libraries/${id}/${key}`),
          tabs,
        }}
      >
        <div className="workspace-scroll-pane flex min-w-0 flex-1 flex-col lg:min-h-0">
          <PageContainer key={tab} className="space-y-6">
            {tab === "home-videos" || (tab === "browse" && homeVideos) ? (
              <LocalHomeVideosTab libraryId={lib.id} />
            ) : tab === "browse" ? (
              lib.pluginId && lib.kindKey ? (
                <PluginBrowse
                  embedded
                  key={lib.id}
                  library={lib}
                  notice={
                    lib.sync?.running ? (
                      <div
                        role="status"
                        className="mb-3 flex flex-wrap items-center gap-2 rounded-lg border border-border bg-surface px-3.5 py-2.5 text-xs text-fg-muted"
                      >
                        <RefreshCw size={13} className="animate-spin text-fg" aria-hidden />
                        <span>
                          {formatSyncProgress(lib.sync, lib.storedItems ?? lib.itemCount ?? 0)}
                        </span>
                      </div>
                    ) : syncGuard ? (
                      <div className="mb-3">
                        <DeleteGuardChoice
                          guard={syncGuard}
                          busyAction={syncBusy}
                          onKeep={() => void runPluginSync("keep", { keepExisting: true })}
                          onRemoveMissing={() =>
                            void runPluginSync("force", {
                              force: true,
                              fullWalk: syncGuard.source === "walk",
                            })
                          }
                        />
                      </div>
                    ) : null
                  }
                />
              ) : (
                <CatalogBrowser
                  embedded
                  headerActions={(aiSpec) => {
                    const save =
                      canSaveAsCollection && aiSpec !== undefined
                        ? collectionSpecFromBrowse(params, lib, aiSpec)
                        : null;
                    return (
                      <>
                        {save && "spec" in save ? (
                          <CatalogToolbarTooltip label={t("Save as collection")}>
                            <Button
                              size="sm"
                              variant="outline"
                              className="catalog-toolbar-icon px-2"
                              aria-label={t("Save as collection")}
                              onClick={() =>
                                navigate(newCollectionHref({ fromLibrary: String(lib.id) }), {
                                  state: { spec: save.spec },
                                })
                              }
                            >
                              <BookmarkPlus size={15} aria-hidden />
                            </Button>
                          </CatalogToolbarTooltip>
                        ) : null}
                      </>
                    );
                  }}
                  params={params}
                  setParams={setParams}
                  refreshHealth={refreshDashboard}
                  libraryScope={{
                    id: lib.id,
                    name: lib.name,
                    acceptsPickedTitles:
                      !lib.pluginId &&
                      ((lib.source === "collection" && !!lib.collectionId) ||
                        (lib.source === "catalogue" && lib.sources?.includes("manual"))),
                    type: catalogType,
                    hasLocalFiles:
                      (hasFolderSources && roots.some((root) => root.fileCount > 0)) ||
                      (localSourceIds.length > 0 &&
                        localBrowseSources.data?.key === localSourceKey &&
                        localBrowseSources.data.hasFiles),
                    collectionId: lib.source === "collection" ? lib.collectionId : undefined,
                    arrSource:
                      lib.sources?.length === 1 && lib.sources[0]?.startsWith("arr:")
                        ? lib.sources[0].slice(4)
                        : undefined,
                  }}
                />
              )
            ) : tab === "sources" ? (
              <LibrarySourcesTab
                key={lib.id}
                library={lib}
                onSaved={async (saved) => {
                  if (saved) library.setData(saved);
                  await Promise.all([library.reload(), localRoots.reload()]);
                  void refreshDashboard();
                }}
              />
            ) : tab === "rules" ? (
              <LibraryRulesTab
                library={lib}
                mediaType={catalogType === "show" ? "show" : "movie"}
                onSaved={async () => {
                  await library.reload();
                  void refreshDashboard();
                }}
              />
            ) : tab === "tabs" ? (
              <LibraryTabsSection library={lib} onChanged={() => void library.reload()} />
            ) : (
              <LibrarySettings
                library={lib}
                localFolderStatus={localFolderStatus}
                onSaved={() => void Promise.all([library.reload(), localRoots.reload()])}
              />
            )}
          </PageContainer>
        </div>
      </Workspace>
    </>
  );
}
