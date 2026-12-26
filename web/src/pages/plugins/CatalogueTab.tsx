import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  EmptyState,
  Input,
  Switch,
  buttonVariants,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowUpCircle,
  CheckCircle2,
  Download,
  ExternalLink,
  Plus,
  RefreshCw,
  Search,
  ShieldCheck,
  Store,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ToolbarMultiPicker } from "../../components/ToolbarPicker";
import { Section } from "../../components/layout";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { apiFetch, errorMessage } from "../../lib/api";
import { applyPluginUpdate } from "./applyPluginUpdate";
import { confirmLibraryRebuild } from "./rebuildLibrary";
import { invalidateRegistry } from "../../lib/extend";
import { useStreamEvent } from "../../lib/stream";
import { MarketplaceControls } from "./MarketplaceControls";
import { PermissionSheet, RuntimeLimitsCard } from "./PermissionSheet";
import { safeHref } from "../../viewspec/cells";
import {
  categoryLabel,
  kindIcon,
  kindLabel,
  type CatalogueEntry,
  type InstallPreview,
  type PluginSummary,
} from "./types";

const INDEX_MAX_AGE_SECONDS = 5 * 60;

const SUBMIT_PLUGIN_URL = "https://github.com/braedonsaunders/ether-plugins#submit-a-plugin";

const KIND_FILTERS = [
  "source",
  "integration",
  "notification_channel",
  "livetv_source",
  "extension",
  "content",
] as const;

interface CatalogueResponse {
  entries?: CatalogueEntry[];
  configured?: boolean;
  fetchedAt?: number;
  lastError?: string;
}

export function CatalogueTab({
  onInstalled,
  onUpdated,
  onSelectInstalled,
  onOpenInstall,
  onBrowseDirectories,
}: {
  onInstalled: (pluginId: string) => void;
  onUpdated: () => void;
  onSelectInstalled: (pluginId: string) => void;
  onOpenInstall: () => void;
  onBrowseDirectories?: () => void;
}) {
  const { locale } = useLocale();
  const loadSequence = useRef(0);
  const [entries, setEntries] = useState<CatalogueEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [configured, setConfigured] = useState(true);
  const [fetchFailed, setFetchFailed] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [refreshErr, setRefreshErr] = useState<string | null>(null);

  const [query, setQuery] = useState("");
  const [kindFilter, setKindFilter] = useState<string[]>([]);
  const [categoryFilter, setCategoryFilter] = useState<string[]>([]);

  const [selected, setSelected] = useState<CatalogueEntry | null>(null);
  const [preview, setPreview] = useState<InstallPreview | null>(null);
  const [viewers, setViewers] = useState<number[]>([]);
  const [folders, setFolders] = useState<string[]>([]);
  const [operatorHosts, setOperatorHosts] = useState<string[]>([]);
  const [shadow, setShadow] = useState(false);
  const [installing, setInstalling] = useState(false);
  const [updating, setUpdating] = useState(false);
  const [updateStatus, setUpdateStatus] = useState<{ id: string; updated: boolean } | null>(null);
  const [installErr, setInstallErr] = useState<string | null>(null);

  const loadCatalogue = useCallback(async (quiet = false, signal?: AbortSignal) => {
    if (!quiet) setLoading(true);
    const sequence = ++loadSequence.current;
    try {
      const res = await apiFetch<CatalogueResponse>("/plugins/catalogue", { signal });
      if (signal?.aborted || sequence !== loadSequence.current) return;
      const list = Array.isArray(res?.entries) ? res.entries : [];
      const isConfigured = res?.configured !== false;
      const failedInitialFetch =
        isConfigured && list.length === 0 && !res?.fetchedAt && Boolean(res?.lastError);
      setEntries(list);
      setConfigured(isConfigured);
      setFetchFailed(failedInitialFetch);
      setSelected((prev) =>
        prev
          ? (list.find((e) => e.id === prev.id && e.marketplaceId === prev.marketplaceId) ?? null)
          : null,
      );
      return res;
    } catch {
      if (signal?.aborted || sequence !== loadSequence.current || quiet) return;
      setEntries([]);
      setConfigured(true);
      setFetchFailed(true);
    } finally {
      if (!signal?.aborted && sequence === loadSequence.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    void (async () => {
      const res = await loadCatalogue(false, signal);
      if (
        signal.aborted ||
        !res ||
        res.configured === false ||
        Date.now() / 1000 - (res.fetchedAt ?? 0) < INDEX_MAX_AGE_SECONDS
      )
        return;
      try {
        await apiFetch("/plugins/catalogue/refresh?ifStale=1", { method: "POST", signal });
      } catch {
        // Other marketplaces may still have refreshed successfully.
      } finally {
        if (!signal.aborted) await loadCatalogue(true, signal);
      }
    })();
    return () => controller.abort();
  }, [loadCatalogue]);

  useStreamEvent("plugins.changed", () => {
    void loadCatalogue(true);
  });

  const handleRefresh = async () => {
    setRefreshing(true);
    setRefreshErr(null);
    try {
      await apiFetch<CatalogueResponse>("/plugins/catalogue/refresh", {
        method: "POST",
        body: JSON.stringify({}),
      });
      await loadCatalogue(true);
    } catch (e) {
      setRefreshErr(errorMessage(e));
      await loadCatalogue(true);
    } finally {
      setRefreshing(false);
    }
  };

  const categories = useMemo(() => {
    const seen = new Set<string>();
    for (const entry of entries) {
      if (entry.category) seen.add(entry.category);
    }
    return Array.from(seen);
  }, [entries]);

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    return entries.filter((entry) => {
      if (kindFilter.length > 0 && !kindFilter.includes(entry.kind)) return false;
      if (categoryFilter.length > 0 && !categoryFilter.includes(entry.category ?? "")) return false;
      if (!q) return true;
      return (
        entry.name.toLowerCase().includes(q) ||
        entry.summary.toLowerCase().includes(q) ||
        entry.id.toLowerCase().includes(q) ||
        (entry.description && entry.description.toLowerCase().includes(q)) ||
        (entry.author && entry.author.toLowerCase().includes(q)) ||
        (entry.category && categoryLabel(entry.category).toLowerCase().includes(q))
      );
    });
  }, [entries, query, kindFilter, categoryFilter, locale]);

  useEffect(() => {
    let active = true;
    setPreview(null);
    if (selected && !selected.installed) {
      apiFetch<InstallPreview>("/plugins/install/preview", {
        method: "POST",
        body: JSON.stringify({
          kind: "catalogue",
          id: selected.id,
          marketplaceId: selected.marketplaceId,
        }),
      })
        .then((result) => {
          if (active) setPreview(result);
        })
        .catch((e) => {
          if (active) setInstallErr(errorMessage(e));
        });
    }
    return () => {
      active = false;
    };
  }, [selected]);

  useEffect(() => {
    if (!updateStatus) return;
    const timeout = window.setTimeout(() => setUpdateStatus(null), 5000);
    return () => window.clearTimeout(timeout);
  }, [updateStatus]);

  const openEntry = (entry: CatalogueEntry) => {
    setUpdateStatus(null);
    setSelected(entry);
    setViewers([]);
    setFolders([]);
    setOperatorHosts([]);
    setShadow(false);
    setInstallErr(null);
  };

  const handleInstall = async () => {
    if (!selected || !preview) return;
    setInstalling(true);
    setInstallErr(null);
    const install = (rebuildConfirmation?: string) =>
      apiFetch<PluginSummary>("/plugins/install", {
        method: "POST",
        body: JSON.stringify({
          kind: "catalogue",
          id: selected.id,
          marketplaceId: selected.marketplaceId,
          reviewFingerprint: preview.reviewFingerprint,
          replaceLibraries: rebuildConfirmation ? true : undefined,
          rebuildConfirmation,
          grants: {
            viewers: preview.needsViewers ? viewers : undefined,
            folders: preview.needsFolders ? folders : undefined,
            operatorHosts: preview.needsOperatorHosts ? operatorHosts : undefined,
          },
          shadow,
          acceptAddedPermissions: !!preview.addedPermissions?.length,
        }),
      });
    try {
      const installed = await install().catch(async (error: unknown) => {
        const confirmation = await confirmLibraryRebuild(error);
        if (!confirmation) throw error;
        return install(confirmation);
      });
      invalidateRegistry();
      setSelected(null);
      onInstalled(installed.id);
    } catch (e) {
      setInstallErr(errorMessage(e));
    } finally {
      setInstalling(false);
    }
  };

  const handleUpdate = async () => {
    if (!selected?.updateAvailable || updating) return;
    const { id, name } = selected;
    setUpdateStatus(null);
    setUpdating(true);
    try {
      const check = await apiFetch<{
        updateAvailable: boolean;
        applied?: boolean;
        version: string;
        addedPermissions?: string[];
      }>(`/plugins/${encodeURIComponent(id)}/update/check`, { method: "POST" });
      if (!check.updateAvailable) {
        await loadCatalogue(true);
        setUpdateStatus({ id, updated: false });
        return;
      }
      if (
        !check.applied &&
        !(await applyPluginUpdate(
          { id, name, version: check.version },
          check.addedPermissions ?? [],
        ))
      ) {
        return;
      }
      invalidateRegistry();
      onUpdated();
      await loadCatalogue(true);
      setUpdateStatus({ id, updated: true });
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setUpdating(false);
    }
  };

  const headerActions = (
    <>
      <MarketplaceControls
        onChanged={(showAdultContent) => {
          if (!showAdultContent) {
            setEntries((current) => current.filter((entry) => !entry.adult));
            setSelected((current) => (current?.adult ? null : current));
          }
          void loadCatalogue(true);
        }}
      />
      <a
        href={SUBMIT_PLUGIN_URL}
        target="_blank"
        rel="noreferrer"
        className="inline-flex items-center gap-1 px-2 py-1 text-xs text-fg-muted transition-colors hover:text-fg"
      >
        {t("Submit a plugin")} <ExternalLink size={12} aria-hidden />
      </a>
      {configured ? (
        <Button
          size="sm"
          variant="outline"
          onClick={() => void handleRefresh()}
          disabled={refreshing || loading}
        >
          <RefreshCw size={13} className={refreshing ? "animate-spin" : undefined} aria-hidden />{" "}
          {t("Refresh")}
        </Button>
      ) : null}
    </>
  );

  if (loading) {
    return (
      <Section title={t("Marketplace")} actions={headerActions}>
        <p className="text-xs text-fg-muted">{t("Loading marketplace…")}</p>
      </Section>
    );
  }

  if (!configured || fetchFailed) {
    return (
      <Section title={t("Marketplace")} actions={headerActions}>
        {refreshErr ? (
          <Alert variant="destructive">
            <AlertTitle>{t("Could not refresh marketplace")}</AlertTitle>
            <AlertDescription>{refreshErr}</AlertDescription>
          </Alert>
        ) : null}
        <EmptyState
          icon={<Store size={18} />}
          title={
            !configured ? t("No marketplace configured") : t("Could not reach the marketplace")
          }
          action={
            <div className="flex flex-wrap justify-center gap-2">
              {configured ? (
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => void handleRefresh()}
                  disabled={refreshing}
                >
                  <RefreshCw
                    size={14}
                    className={refreshing ? "animate-spin" : undefined}
                    aria-hidden
                  />{" "}
                  {t("Refresh")}
                </Button>
              ) : null}
              {onBrowseDirectories ? (
                <Button size="sm" variant="outline" onClick={onBrowseDirectories}>
                  {t("Browse plugin directories")}
                </Button>
              ) : null}
              <Button size="sm" onClick={onOpenInstall}>
                <Plus size={14} /> {t("Install from a link")}
              </Button>
            </div>
          }
        />
      </Section>
    );
  }

  if (entries.length === 0) {
    return (
      <Section title={t("Marketplace")} actions={headerActions}>
        {refreshErr ? (
          <Alert variant="destructive">
            <AlertTitle>{t("Could not refresh marketplace")}</AlertTitle>
            <AlertDescription>{refreshErr}</AlertDescription>
          </Alert>
        ) : null}
        <EmptyState
          icon={<Store size={18} />}
          title={t("No plugins in the marketplace yet")}
          action={
            <a
              href={SUBMIT_PLUGIN_URL}
              target="_blank"
              rel="noreferrer"
              className={buttonVariants({ variant: "outline", size: "sm" })}
            >
              {t("Submit a plugin")} <ExternalLink size={13} aria-hidden />
            </a>
          }
        />
      </Section>
    );
  }

  const selectedVersion =
    selected?.installed &&
    selected.updateAvailable &&
    selected.installedVersion &&
    selected.latestVersion
      ? `${selected.installedVersion} → ${selected.latestVersion}`
      : selected?.latestVersion
        ? `v${selected.latestVersion}`
        : undefined;
  const isSelectedInstalled = Boolean(selected?.installed);
  const selectedIcon = selected?.icon || preview?.icon;
  const homepage = selected?.homepage?.startsWith("https://") ? safeHref(selected.homepage) : null;
  const repo = selected?.repo?.startsWith("https://") ? safeHref(selected.repo) : null;

  return (
    <div className="space-y-6">
      <Section title={t("Marketplace")} actions={headerActions}>
        {refreshErr ? (
          <Alert variant="destructive">
            <AlertTitle>{t("Could not refresh marketplace")}</AlertTitle>
            <AlertDescription>{refreshErr}</AlertDescription>
          </Alert>
        ) : null}

        <div className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="relative w-full min-w-0 flex-1 sm:w-auto sm:min-w-[240px]">
              <Search
                size={15}
                className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                value={query}
                onChange={(e) => setQuery(e.currentTarget.value)}
                placeholder={t("Search catalogue…")}
                aria-label={t("Search catalogue")}
                className="pl-9"
              />
            </div>
            <div className="flex shrink-0 flex-wrap items-center gap-2">
              <ToolbarMultiPicker
                label={t("Kind")}
                value={kindFilter}
                onChange={setKindFilter}
                options={KIND_FILTERS.map((kind) => ({ value: kind, label: kindLabel(kind) }))}
              />
              {categories.length > 0 ? (
                <ToolbarMultiPicker
                  label={t("Category")}
                  value={categoryFilter}
                  onChange={setCategoryFilter}
                  options={categories.map((cat) => ({ value: cat, label: categoryLabel(cat) }))}
                />
              ) : null}
            </div>
          </div>
        </div>

        {filtered.length === 0 ? (
          <div className="mt-4">
            <EmptyState
              icon={<Search size={18} />}
              title={t("No matching plugins")}
              action={
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    setQuery("");
                    setKindFilter([]);
                    setCategoryFilter([]);
                  }}
                >
                  {t("Clear filters")}
                </Button>
              }
            />
          </div>
        ) : (
          <div className="mt-4 grid gap-3 sm:grid-cols-2">
            {filtered.map((entry) => (
              <button
                key={entry.id}
                type="button"
                onClick={() => openEntry(entry)}
                className="flex flex-col justify-between gap-3 rounded-xl border border-border bg-surface p-4 text-left transition-colors hover:border-border-strong hover:bg-surface-hover"
              >
                <div className="flex items-start gap-3.5">
                  {entry.icon ? (
                    <Artwork
                      src={entry.icon}
                      alt={entry.name}
                      title=""
                      className="size-11 shrink-0 rounded-lg bg-bg-subtle"
                      imgClassName="object-contain"
                      icon={kindIcon(entry.kind, 20)}
                    />
                  ) : (
                    <span
                      aria-hidden
                      className="flex size-11 shrink-0 items-center justify-center rounded-lg bg-primary/10 text-primary"
                    >
                      {kindIcon(entry.kind, 22)}
                    </span>
                  )}
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="truncate text-sm font-semibold text-fg">{entry.name}</span>
                      <Badge variant="success">
                        <ShieldCheck size={11} aria-hidden /> {t("Reviewed")}
                      </Badge>
                      {entry.installed ? (
                        <Badge variant="info">
                          <CheckCircle2 size={11} aria-hidden /> {t("Installed")}
                        </Badge>
                      ) : null}
                      {entry.updateAvailable ? (
                        <Badge variant="warning">
                          <ArrowUpCircle size={11} aria-hidden /> {t("Update available")}
                        </Badge>
                      ) : null}
                    </div>
                    <p className="mt-1 line-clamp-2 text-xs text-fg-muted">{entry.summary}</p>
                  </div>
                </div>

                <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border/60 pt-2.5 text-[11px] text-fg-subtle">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <Badge>{kindLabel(entry.kind)}</Badge>
                    {entry.marketplaceName ? <Badge>{entry.marketplaceName}</Badge> : null}
                    {entry.category && categoryLabel(entry.category) !== kindLabel(entry.kind) ? (
                      <Badge>{categoryLabel(entry.category)}</Badge>
                    ) : null}
                  </div>
                  {entry.latestVersion ? (
                    <span className="font-mono">v{entry.latestVersion}</span>
                  ) : null}
                </div>
              </button>
            ))}
          </div>
        )}
      </Section>

      <Drawer
        open={selected !== null}
        onClose={() => setSelected(null)}
        title={selected?.name ?? t("Plugin")}
        description={
          selectedVersion && selected ? `${selected.id} (${selectedVersion})` : selected?.id
        }
        size="lg"
        footer={
          selected ? (
            <div className="flex w-full items-center justify-between gap-2">
              <Button variant="ghost" onClick={() => setSelected(null)}>
                {t("Close")}
              </Button>
              {isSelectedInstalled ? (
                <div className="flex items-center gap-2">
                  <Button
                    variant={selected.updateAvailable ? "outline" : "default"}
                    onClick={() => {
                      const id = selected.id;
                      setSelected(null);
                      onSelectInstalled(id);
                    }}
                  >
                    {t("Open installed plugin")}
                  </Button>
                  {selected.updateAvailable ? (
                    <Button onClick={() => void handleUpdate()} disabled={updating}>
                      <ArrowUpCircle size={14} aria-hidden />
                      {updating ? t("Updating…") : t("Update")}
                    </Button>
                  ) : null}
                </div>
              ) : (
                <Button onClick={handleInstall} disabled={installing || !preview}>
                  <Download size={14} /> {t("Install")}
                </Button>
              )}
            </div>
          ) : undefined
        }
      >
        {selected ? (
          <div className="space-y-5">
            {installErr ? (
              <Alert variant="destructive">
                <AlertTitle>{t("Could not install plugin")}</AlertTitle>
                <AlertDescription>{installErr}</AlertDescription>
              </Alert>
            ) : null}

            <div className="flex items-start gap-3.5 rounded-xl border border-border bg-bg-subtle p-4">
              {selectedIcon ? (
                <Artwork
                  src={selectedIcon}
                  alt={selected.name}
                  title=""
                  className="size-12 shrink-0 rounded-lg bg-bg-subtle"
                  imgClassName="object-contain"
                  icon={kindIcon(selected.kind, 20)}
                />
              ) : (
                <span
                  aria-hidden
                  className="flex size-12 shrink-0 items-center justify-center rounded-lg bg-primary/10 text-primary"
                >
                  {kindIcon(selected.kind, 22)}
                </span>
              )}
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  <h3 className="text-base font-semibold text-fg">{selected.name}</h3>
                  {selected.marketplaceName ? <Badge>{selected.marketplaceName}</Badge> : null}
                  <Badge variant="success">
                    <ShieldCheck size={11} aria-hidden /> {t("Reviewed")}
                  </Badge>
                  {selected.installed ? (
                    <Badge variant="info">
                      <CheckCircle2 size={11} aria-hidden /> {t("Installed")}
                    </Badge>
                  ) : null}
                  {selected.updateAvailable ? (
                    <Badge variant="warning">
                      <ArrowUpCircle size={11} aria-hidden /> {t("Update available")}
                    </Badge>
                  ) : null}
                  <Badge>{kindLabel(selected.kind)}</Badge>
                  {selected.category &&
                  categoryLabel(selected.category) !== kindLabel(selected.kind) ? (
                    <Badge>{categoryLabel(selected.category)}</Badge>
                  ) : null}
                  {selected.latestVersion ? (
                    <span className="font-mono text-xs text-fg-subtle">
                      v{selected.latestVersion}
                    </span>
                  ) : null}
                  <span role="status" className="text-xs text-fg-muted empty:sr-only">
                    {updateStatus?.id === selected.id
                      ? updateStatus.updated
                        ? t("Updated")
                        : t("{name} is up to date", { name: selected.name })
                      : null}
                  </span>
                </div>
                <p className="mt-1 text-xs text-fg-muted">{selected.summary}</p>
                {selected.description ? (
                  <p className="mt-2 text-xs text-fg">{selected.description}</p>
                ) : null}
                {selected.author || selected.license || homepage || repo ? (
                  <div className="mt-2.5 flex flex-wrap items-center gap-3 text-xs text-fg-muted">
                    {selected.author ? (
                      <span>{t("By {author}", { author: selected.author })}</span>
                    ) : null}
                    {selected.license ? <span>{selected.license}</span> : null}
                    {homepage ? (
                      <a
                        href={homepage}
                        target="_blank"
                        rel="noreferrer"
                        className="inline-flex items-center gap-1 text-accent hover:underline"
                      >
                        {t("Homepage")} <ExternalLink size={12} aria-hidden />
                      </a>
                    ) : null}
                    {repo ? (
                      <a
                        href={repo}
                        target="_blank"
                        rel="noreferrer"
                        className="inline-flex items-center gap-1 text-accent hover:underline"
                      >
                        {t("Source repository")} <ExternalLink size={12} aria-hidden />
                      </a>
                    ) : null}
                  </div>
                ) : null}
              </div>
            </div>

            {selected.screenshots && selected.screenshots.length > 0 ? (
              <div className="space-y-2">
                <h4 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
                  {tn(selected.screenshots.length, "{count} screenshot", "{count} screenshots")}
                </h4>
                <div className="grid grid-cols-2 gap-2.5">
                  {selected.screenshots.map((shot, idx) => (
                    <Artwork
                      key={shot}
                      src={shot}
                      alt={t("{name} preview {index}", { name: selected.name, index: idx + 1 })}
                      className="rounded-lg border border-border"
                    />
                  ))}
                </div>
              </div>
            ) : null}

            {preview ? (
              <>
                <RuntimeLimitsCard
                  limits={preview.runtimeLimits}
                  requested={preview.manifest.ether?.runtime?.limits}
                />
                <PermissionSheet
                  permissions={preview.permissions}
                  durableQuota={preview.durableQuota}
                  verified={preview.verified}
                  needsViewers={preview.needsViewers}
                  needsFolders={preview.needsFolders}
                  needsOperatorHosts={preview.needsOperatorHosts}
                  viewers={viewers}
                  onChangeViewers={setViewers}
                  folders={folders}
                  onChangeFolders={setFolders}
                  operatorHosts={operatorHosts}
                  pendingOperatorHosts={preview.pendingOperatorHosts}
                  onChangeOperatorHosts={setOperatorHosts}
                  addedPermissions={preview.addedPermissions}
                />
              </>
            ) : isSelectedInstalled && selected.permissionLines ? (
              <PermissionSheet
                permissions={selected.permissionLines}
                verified
                viewers={viewers}
                onChangeViewers={setViewers}
                folders={folders}
                onChangeFolders={setFolders}
              />
            ) : null}

            {!isSelectedInstalled ? (
              <div className="flex items-center justify-between gap-4 rounded-xl border border-border bg-surface px-4 py-3">
                <div className="min-w-0">
                  <div className="text-xs font-medium text-fg">{t("Start in shadow mode")}</div>
                  <p className="text-xs text-fg-muted">
                    {t("Record what this plugin would change without touching your library.")}
                  </p>
                </div>
                <Switch
                  aria-label={t("Start in shadow mode")}
                  checked={shadow}
                  onChange={(e) => setShadow(e.currentTarget.checked)}
                />
              </div>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </div>
  );
}
