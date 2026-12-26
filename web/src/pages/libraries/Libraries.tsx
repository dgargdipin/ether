import { PluginFailureDetails, pluginFailureSentence } from "../../components/PluginFailure";
import { LibrarySourceIcon, sourceLabel } from "./CatalogueSources";
import {
  Badge,
  Button,
  EmptyState,
  Switch,
  confirmDialog,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowLeft,
  ArrowRight,
  ArrowUpDown,
  Clapperboard,
  EyeOff,
  Plus,
  RefreshCw,
  Trash2,
} from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { Link, Navigate, Route, Routes, useNavigate, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { ActionMenu } from "../../components/ActionMenu";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { DomainPage } from "../../components/layout";
import { DragHandle, SortableList, arrayMove } from "../../components/Sortable";
import { LevelBadge } from "../../components/status";
import { t, tn, tx } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import { librariesApi, publishedTo, type Library, type LibrarySync } from "./api";
import { NewLibraryDrawer } from "./LibraryEditor";
import { TitleInspector } from "./browser/TitleInspector";
import { LibraryPage } from "./LibraryPage";
import { LibraryVisibilityWarning } from "./LibraryVisibilityWarning";
import {
  formatCatalogueHierarchy,
  formatDeleteGuardSummary,
  formatItemStorageSummary,
  resolveDeleteGuard,
} from "./syncStatus";
import "./libraries.css";

export default function Libraries() {
  return (
    <Routes>
      <Route index element={<LibrariesIndex />} />
      <Route path=":id/:tab?" element={<LibraryPage />} />
      <Route path="*" element={<Navigate to="/libraries" replace />} />
    </Routes>
  );
}

function LibrariesIndex() {
  const [params, setParams] = useSearchParams();
  const titleKey = params.get("title");
  const startWithFolder = params.get("new") === "folder";
  return (
    <>
      <LibrariesList
        startWithFolder={startWithFolder}
        onDismissFolder={() => {
          const next = new URLSearchParams(params);
          next.delete("new");
          setParams(next, { replace: true });
        }}
      />
      {titleKey ? (
        <TitleInspector
          key={titleKey}
          titleKey={titleKey}
          onClose={() => {
            const next = new URLSearchParams(params);
            next.delete("title");
            setParams(next, { replace: true });
          }}
        />
      ) : null}
    </>
  );
}

function sourceBadge(lib: Library): string {
  if (lib.source === "builtin") return lib.mediaType === "show" ? t("TV shows") : t("Movies");
  if (lib.mediaType === "home-video") return t("Home videos");
  if (lib.source === "catalogue") return t("Catalogue sources");
  if (lib.source === "collection") return t("Collection");
  return lib.pluginName || lib.pluginId || t("Plugin");
}

export function isDisabledPluginError(raw?: string): boolean {
  if (!raw) return false;
  return raw.toLowerCase().includes("plugin is disabled");
}

export function formatLibrarySyncError(raw: string, sync?: LibrarySync | null): ReactNode {
  const guard = resolveDeleteGuard(sync ?? (raw ? ({ lastError: raw } as LibrarySync) : undefined));
  if (guard) {
    return formatDeleteGuardSummary(guard);
  }
  if (sync?.failure) return pluginFailureSentence(sync.failure);
  const lower = raw.trim().toLowerCase();
  if (lower.includes("plugin is disabled")) {
    return tx("Its plugin is turned off. Turn it on in {link}.", {
      link: (
        <Link to="/plugins/installed" className="font-medium underline hover:text-fg">
          {t("Plugins")}
        </Link>
      ),
    });
  }
  if (lower === "plugins: not found") {
    return tx("Its plugin is not installed. Check {link}.", {
      link: (
        <Link to="/plugins/installed" className="font-medium underline hover:text-fg">
          {t("Plugins")}
        </Link>
      ),
    });
  }
  if (lower === "plugins: plugin was revoked") {
    return t("Its plugin was disabled for safety.");
  }
  if (lower === "plugins: no runtime registered for this plugin") {
    return t("Its plugin runtime is unavailable right now.");
  }
  if (lower === "plugins: host service unavailable") {
    return t("A service this plugin needs is unavailable right now.");
  }
  if (lower === "plugins: storage quota exceeded") {
    return t("Its plugin ran out of storage space.");
  }
  if (lower === "plugins: permission denied") {
    return t("Its plugin is missing a required permission.");
  }
  return raw.replace(/^plugins:\s*/i, "");
}

function LibrariesList({
  startWithFolder,
  onDismissFolder,
}: {
  startWithFolder: boolean;
  onDismissFolder: () => void;
}) {
  const navigate = useNavigate();
  const { health } = useApp();
  const list = useAsync((signal) => librariesApi.list(signal), []);
  const registry = useAsync((signal) => librariesApi.catalogueSources(signal), []);
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [creating, setCreating] = useState(false);
  const [editingOrder, setEditingOrder] = useState(false);
  const [busy, setBusy] = useState(false);
  const catalogHealth = health.find((h) => h.id === "catalog");
  const libs = list.data ?? [];
  const needsRefresh = libs.some((l) => l.sync?.running || l.visibilityPending);

  useEffect(() => {
    if (!isPhone || libs.length === 0) setEditingOrder(false);
  }, [isPhone, libs.length]);

  useEffect(() => {
    if (!needsRefresh) return;
    const timer = window.setInterval(() => {
      void list.reload();
    }, 2500);
    return () => window.clearInterval(timer);
  }, [needsRefresh, list.reload]);

  const act = async (run: () => Promise<unknown>, done?: string, failure?: string) => {
    setBusy(true);
    try {
      await run();
      await list.reload();
      if (done) toast.success(done);
    } catch (e) {
      toast.error(failure ?? errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const applyOrder = (next: Library[]) => {
    const rawSlots = libs.map((l) => l.sort).sort((a, b) => a - b);
    const hasDuplicates = rawSlots.some((s, idx) => idx > 0 && s === rawSlots[idx - 1]);
    const targetSort = (idx: number) => (hasDuplicates ? idx + 1 : (rawSlots[idx] ?? idx + 1));
    void act(async () => {
      for (let idx = 0; idx < next.length; idx++) {
        const lib = next[idx]!;
        const want = targetSort(idx);
        if (lib.sort !== want) {
          await librariesApi.patch(lib.id, { sort: want });
        }
      }
    });
  };

  const move = (index: number, dir: -1 | 1) => {
    const to = index + dir;
    if (to < 0 || to >= libs.length) return;
    applyOrder(arrayMove(libs, index, to));
  };

  const confirmDelete = async (lib: Library) => {
    const ok = await confirmDialog({
      title: t("Delete {name}?", { name: lib.name }),
      message: lib.sources?.some((id) => id.startsWith("folder:"))
        ? t("Delete the library “{name}”? Your files on disk and watch history are kept.", {
            name: lib.name,
          })
        : t("Delete the library “{name}”? Media and watch history are kept.", {
            name: lib.name,
          }),
      confirmLabel: t("Delete"),
      tone: "danger",
    });
    if (ok) void act(() => librariesApi.remove(lib.id), t("Library deleted"));
  };

  return (
    <DomainPage
      title={t("Libraries")}
      base="/libraries"
      actions={
        isPhone ? (
          editingOrder ? (
            <Button size="sm" onClick={() => setEditingOrder(false)}>
              {t("Done")}
            </Button>
          ) : (
            <div className="flex items-center gap-2">
              <Button size="sm" onClick={() => setCreating(true)}>
                <Plus size={14} /> {t("New library")}
              </Button>
              {libs.length > 0 ? (
                <ActionMenu
                  variant="outline"
                  label={t("More actions")}
                  items={[
                    {
                      key: "edit-order",
                      label: t("Edit order"),
                      icon: ArrowUpDown,
                      onSelect: () => setEditingOrder(true),
                    },
                  ]}
                />
              ) : null}
            </div>
          )
        ) : (
          <Button size="sm" onClick={() => setCreating(true)}>
            <Plus size={14} /> {t("New library")}
          </Button>
        )
      }
    >
      {list.error ? <ErrorPanel error={list.error} onRetry={() => void list.reload()} /> : null}
      {list.loading && !list.data ? <LoadingRows /> : null}
      {!list.loading && libs.length === 0 && !list.error ? (
        <EmptyState icon={<Clapperboard size={22} aria-hidden />} title={t("No libraries yet")} />
      ) : (
        <SortableList
          items={libs}
          getId={(lib) => String(lib.id)}
          strategy="grid"
          className="libraries-grid"
          onReorder={(next) => applyOrder(next)}
          renderItem={(lib, handle, i) => {
            const shown = publishedTo(lib);
            const sources =
              lib.source === "collection"
                ? t("Collection")
                : registry.data
                    ?.filter(
                      (source) =>
                        lib.sources?.includes(source.id) ||
                        source.libraries.some((item) => item.id === lib.id),
                    )
                    .map(sourceLabel)
                    .join(", ");
            const syncBad = lib.sync?.lastError;
            const syncGuard = lib.sync?.running ? null : resolveDeleteGuard(lib.sync);
            const pluginDisabled = isDisabledPluginError(syncBad);
            const removable =
              lib.source === "catalogue" || lib.source === "collection" || lib.source === "plugin";
            const menuItems: ContextMenuEntry[] = [
              ...(libs.length > 1
                ? ([
                    {
                      key: "move-left",
                      label: t("Move left"),
                      icon: ArrowLeft,
                      disabled: busy || i === 0,
                      onSelect: () => move(i, -1),
                    },
                    {
                      key: "move-right",
                      label: t("Move right"),
                      icon: ArrowRight,
                      disabled: busy || i === libs.length - 1,
                      onSelect: () => move(i, 1),
                    },
                  ] satisfies ContextMenuEntry[])
                : []),
              ...(removable
                ? ([
                    { key: "sep-delete", separator: true },
                    {
                      key: "delete",
                      label: t("Delete"),
                      icon: Trash2,
                      danger: true,
                      disabled: busy,
                      onSelect: () => void confirmDelete(lib),
                    },
                  ] satisfies ContextMenuEntry[])
                : []),
            ];
            const tapCardOpens = isPhone && !editingOrder;
            return (
              <section
                data-card-actions={tapCardOpens ? undefined : true}
                className={tapCardOpens ? "library-card library-card-interactive" : "library-card"}
                aria-label={lib.name}
                onClick={
                  tapCardOpens
                    ? (event) => {
                        if ((event.target as Element).closest("a, button, input, label")) return;
                        navigate(`/libraries/${lib.id}`);
                      }
                    : undefined
                }
              >
                <div className="library-card-head">
                  <span className="library-card-icon">
                    <LibrarySourceIcon library={lib} />
                  </span>
                  <div className="min-w-0 flex-1">
                    <Link to={`/libraries/${lib.id}`} className="library-card-name">
                      {lib.name}
                    </Link>
                    <p className="library-card-meta">
                      {sources || sourceBadge(lib)}
                      {sources && lib.source === "catalogue" && Boolean(lib.rules?.length)
                        ? ` · ${t("Rules")}`
                        : ""}
                      {lib.source === "plugin" &&
                      typeof (lib.storedItems ?? lib.itemCount) === "number"
                        ? ` · ${formatCatalogueHierarchy(lib) ?? formatItemStorageSummary(lib)}`
                        : typeof lib.itemCount === "number"
                          ? ` · ${
                              typeof lib.fileCount === "number"
                                ? tn(lib.itemCount, "{count} title", "{count} titles", {
                                    count: formatNumber(lib.itemCount, 0),
                                  })
                                : tn(lib.itemCount, "{count} item", "{count} items", {
                                    count: formatNumber(lib.itemCount, 0),
                                  })
                            }`
                          : ""}
                      {typeof lib.fileCount === "number"
                        ? ` · ${tn(lib.fileCount, "{count} file", "{count} files", {
                            count: formatNumber(lib.fileCount, 0),
                          })}`
                        : ""}
                    </p>
                  </div>
                  {lib.source === "builtin" && catalogHealth ? (
                    <LevelBadge
                      level={catalogHealth.level}
                      label={catalogHealth.level === "ok" ? t("Healthy") : t("Needs attention")}
                    />
                  ) : lib.source === "plugin" && lib.sync?.running ? (
                    <Badge variant="secondary" className="gap-1">
                      <RefreshCw size={11} className="animate-spin" aria-hidden />
                      {lib.sync.phase === "reindexing" ? t("Reindexing") : t("Syncing")}
                    </Badge>
                  ) : syncGuard ? (
                    <LevelBadge level="warn" label={t("Needs review")} />
                  ) : syncBad ? (
                    <LevelBadge
                      level={pluginDisabled ? "warn" : "error"}
                      label={pluginDisabled ? t("Plugin off") : t("Sync failed")}
                    />
                  ) : lib.source === "plugin" && lib.sync?.lastOk ? (
                    <LevelBadge level="ok" label={t("Healthy")} />
                  ) : null}
                </div>
                <p className="library-card-apps">
                  {lib.hidden ? (
                    <>
                      <EyeOff size={13} aria-hidden /> {t("Hidden from apps")}
                    </>
                  ) : shown.length ? (
                    t("In apps: {apps}", { apps: shown.join(", ") })
                  ) : (
                    t("Not shown in any app yet")
                  )}
                </p>
                <LibraryVisibilityWarning
                  library={lib}
                  disabled={busy}
                  onShowUnmatched={() =>
                    void act(
                      () => librariesApi.patch(lib.id, { visibilityDefault: "show" }),
                      t("Settings saved"),
                      t("Could not save visibility rules"),
                    )
                  }
                />
                {syncBad ||
                syncGuard ||
                (lib.source === "builtin" && catalogHealth && catalogHealth.level !== "ok") ? (
                  <p className="library-card-error" role="alert">
                    {syncBad || syncGuard
                      ? formatLibrarySyncError(syncBad ?? "", lib.sync)
                      : catalogHealth?.summary}
                  </p>
                ) : null}
                {lib.sync?.failure && !syncGuard ? (
                  <PluginFailureDetails failure={lib.sync.failure} />
                ) : null}
                {!tapCardOpens ? (
                  <div className="library-card-actions">
                    {!isPhone ? (
                      <Button size="sm" onClick={() => navigate(`/libraries/${lib.id}`)}>
                        {t("Open")}
                      </Button>
                    ) : null}
                    <label className="library-card-hide">
                      <Switch
                        aria-label={t("Hide {name} from apps", { name: lib.name })}
                        checked={lib.hidden}
                        disabled={busy}
                        onChange={(e) =>
                          void act(() => librariesApi.patch(lib.id, { hidden: e.target.checked }))
                        }
                      />
                      <span>{t("Hide from apps")}</span>
                    </label>
                    <span className="flex-1" />
                    {libs.length > 1 ? (
                      <DragHandle handle={handle} label={t("Reorder {name}", { name: lib.name })} />
                    ) : null}
                    <ActionMenu
                      card
                      label={t("More actions for {name}", { name: lib.name })}
                      items={menuItems}
                    />
                  </div>
                ) : null}
              </section>
            );
          }}
        />
      )}
      {creating || startWithFolder ? (
        <NewLibraryDrawer
          key={startWithFolder ? "folder" : "new"}
          startWithFolder={startWithFolder}
          onClose={() => {
            setCreating(false);
            if (startWithFolder) onDismissFolder();
          }}
          onCreated={(lib) => {
            setCreating(false);
            void list.reload();
            navigate(`/libraries/${lib.id}`, { replace: startWithFolder });
          }}
          onPluginOpened={(libId) => {
            setCreating(false);
            void list.reload();
            if (libId) navigate(`/libraries/${libId}`, { replace: startWithFolder });
            else if (startWithFolder) onDismissFolder();
          }}
        />
      ) : null}
    </DomainPage>
  );
}
