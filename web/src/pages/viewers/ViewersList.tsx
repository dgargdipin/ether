import { ConsoleAvatar } from "../../components/ConsoleImage";
import { Button, EmptyState, Input, Select, Skeleton, cn, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import {
  ArrowDown,
  ArrowUp,
  MonitorSmartphone,
  Plus,
  RefreshCw,
  Search,
  SlidersHorizontal,
  Users,
} from "lucide-react";
import { Navigate, useNavigate } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { DomainPage } from "../../components/layout";
import { PagedTable, type PagedTableSort } from "../../components/PagedTable";
import { loadViewers, viewerName } from "../../components/pickers";
import { ResponsiveActions } from "../../components/ResponsiveActions";
import { localized, t, tn } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import { ratingLevelLabel } from "../../lib/contentRatings";
import type { Viewer } from "../../lib/contract";
import {
  formatDateTime,
  formatNumber,
  isPlainObject,
  parseTime,
  relativeTime,
} from "../../lib/format";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import type { EtherUser } from "../../lib/types";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { isActiveViewer, isPlexSource, KidBadge, LifecycleBadges, lifecycleOf } from "./lifecycle";
import { ViewerGroups } from "./ViewerGroups";
import { AddViewerDrawer } from "./ManageViewers";
import { ImportPlexViewersDrawer } from "./ImportPlexViewersDrawer";
import { SignInProviders, useSignInProviders } from "./sections/SignInProviders";
import { SignInLockouts } from "./sections/SignInLockouts";
import Admins from "./Administrators";
import { WatchlistAlerts } from "./sections/WatchlistDefaults";
import "../../components/paged-table-toolbar.css";
import "./people.css";

type PeopleFilter = "all" | "active" | "paused" | "plex";

const TABS = localized(
  () =>
    [
      { key: "people", label: t("People") },
      { key: "groups", label: t("Groups") },
      { key: "access", label: t("Access") },
      { key: "watchlists", label: t("Watchlists") },
      { key: "security", label: t("Security") },
      { key: "admins", label: t("Administrators") },
    ] as const,
);

type ViewersTab = (typeof TABS)[number]["key"];
const tabHref = (key: string) => (key === "people" ? "/viewers" : `/viewers/${key}`);

export default function ViewersList({ tab = "people" }: { tab?: ViewersTab }) {
  const app = useAppOptional();
  const remote = app?.dashboard?.sections?.remote;
  const canSyncPlex =
    app?.boot.plexEnabled !== false && isPlainObject(remote) && remote.claimed === true;
  const admins = app?.boot.admins;
  const signInProviders = useSignInProviders(!admins);
  const access = signInProviders.data;
  const hasAccess = !admins && Boolean(access?.plugins.length || access?.providers?.length);
  const tabs = TABS.filter((item) => {
    if (item.key === "access") return hasAccess;
    if (item.key === "groups" || item.key === "security") return !admins;
    if (item.key === "admins") {
      return !admins || admins.role.fullAccess || admins.role.permissions.includes("admins.manage");
    }
    return true;
  });
  const [adding, setAdding] = useState(false);
  const [syncing, setSyncing] = useState(false);
  const [importing, setImporting] = useState(false);
  const [version, setVersion] = useState(0);
  const syncPlex = async () => {
    setSyncing(true);
    try {
      await api.syncPlexFriends();
      setVersion((v) => v + 1);
      void app?.refreshDashboard();
      toast.success(t("Shared users synced"));
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSyncing(false);
    }
  };
  if (tab === "groups") {
    return admins ? (
      <Navigate to="/viewers" replace />
    ) : (
      <ViewerGroups tabs={tabs} tabHref={tabHref} />
    );
  }
  if (
    tab === "access" &&
    (admins || (!hasAccess && !signInProviders.loading && !signInProviders.error))
  ) {
    return <Navigate to="/viewers" replace />;
  }
  const peopleMenuItems = [
    ...(canSyncPlex
      ? [
          {
            key: "sync-plex",
            label: syncing ? t("Syncing…") : t("Sync shared users"),
            icon: RefreshCw,
            disabled: syncing,
            onSelect: () => void syncPlex(),
          },
        ]
      : []),
    {
      key: "import-plex",
      label: t("Import from Plex"),
      icon: MonitorSmartphone,
      onSelect: () => setImporting(true),
    },
  ];
  return (
    <DomainPage
      title={t("Viewers")}
      base="/viewers"
      tabs={tabs}
      active={tab === "access" && !hasAccess ? "people" : tab}
      tabHref={tabHref}
      actions={
        tab === "people" ? (
          <ResponsiveActions
            primary={
              <Button size="sm" onClick={() => setAdding(true)}>
                <Plus size={14} /> {t("Add viewer")}
              </Button>
            }
            secondary={peopleMenuItems.map(({ key, label, icon: Icon, disabled, onSelect }) => (
              <Button key={key} size="sm" variant="outline" disabled={disabled} onClick={onSelect}>
                <Icon size={14} /> {label}
              </Button>
            ))}
            menuItems={peopleMenuItems}
          />
        ) : undefined
      }
    >
      {tab === "people" && (
        <>
          <People key={version} />
          <AddViewerDrawer
            open={adding}
            onClose={() => setAdding(false)}
            onCreated={() => setVersion((v) => v + 1)}
            onOpenPlexImport={() => {
              setAdding(false);
              setImporting(true);
            }}
          />
          <ImportPlexViewersDrawer
            open={importing}
            onClose={() => setImporting(false)}
            onImported={() => setVersion((v) => v + 1)}
          />
        </>
      )}
      {tab === "access" && <SignInProviders settings={signInProviders} />}
      {tab === "watchlists" && <WatchlistAlerts />}
      {tab === "security" && <SignInLockouts />}
      {tab === "admins" && <Admins />}
    </DomainPage>
  );
}

/** A short "what's limited" line from the viewer's user record. */
function limitsSummary(u: EtherUser | undefined): string {
  if (!u) return "—";
  const parts: string[] = [];
  if (u.streamLimit > 0) parts.push(tn(u.streamLimit, "{count} stream", "{count} streams"));
  if (u.maxContentRating && !u.isOwner)
    parts.push(
      t("Up to {rating}", {
        rating: ratingLevelLabel(u.maxContentRating).split(" · ").join("/"),
      }),
    );
  if (!u.maxContentRating && !u.isOwner) parts.push(t("No content rating limit"));
  return parts.length ? parts.join(" · ") : "—";
}

const DEFAULT_PEOPLE_SORT: PagedTableSort = { key: "name", dir: "asc" };

function People() {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const navigate = useNavigate();
  const plexConnected = useAppOptional()?.boot.plexEnabled !== false;
  const [status, setStatus] = useState<PeopleFilter>("active");
  const [searchQuery, setSearchQuery] = useState("");
  const [sort, setSort] = useState<PagedTableSort | null>(DEFAULT_PEOPLE_SORT);
  const [filterOpen, setFilterOpen] = useState(false);
  const state = useAsync(() => loadViewers(true), []);
  // Limits come from the user records; the list still works without them.
  const users = useAsync(() => api.users().catch(() => [] as EtherUser[]), []);
  const byId = new Map((users.data ?? []).map((u) => [u.id, u]));
  const viewers = state.data ?? [];
  const isPaused = (v: Viewer) => lifecycleOf(v).paused;
  const fromPlex = (v: Viewer) => isPlexSource(lifecycleOf(v).source);
  const filtered = viewers.filter((v) =>
    status === "all"
      ? true
      : status === "active"
        ? isActiveViewer(v)
        : status === "paused"
          ? isPaused(v)
          : fromPlex(v),
  );
  const filters: { value: PeopleFilter; label: string }[] = [
    {
      value: "active",
      label: t("Active ({count})", { count: viewers.filter(isActiveViewer).length }),
    },
    { value: "all", label: t("All ({count})", { count: viewers.length }) },
    { value: "paused", label: t("Paused ({count})", { count: viewers.filter(isPaused).length }) },
    ...(plexConnected
      ? [
          {
            value: "plex" as PeopleFilter,
            label: t("From Plex ({count})", { count: viewers.filter(fromPlex).length }),
          },
        ]
      : []),
  ];
  const phoneFilterActive =
    status !== "active" ||
    sort?.key !== DEFAULT_PEOPLE_SORT.key ||
    sort?.dir !== DEFAULT_PEOPLE_SORT.dir;
  return (
    <div
      className={
        isPhone
          ? "space-y-3"
          : "people-table grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-3"
      }
    >
      {isPhone ? (
        <>
          <div className="flex flex-nowrap items-center gap-2">
            <div className="relative min-w-0 flex-1">
              <Search
                size={14}
                className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                type="search"
                className="h-10 pl-8"
                aria-label={t("Search viewers…")}
                placeholder={t("Search viewers…")}
                value={searchQuery}
                onChange={(e) => setSearchQuery(e.currentTarget.value)}
              />
            </div>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className={cn(
                "h-10 shrink-0",
                phoneFilterActive && "border-primary/40 bg-primary-subtle",
              )}
              onClick={() => setFilterOpen(true)}
            >
              <SlidersHorizontal size={14} aria-hidden />
              {t("Filter")}
            </Button>
          </div>
          <Drawer
            open={filterOpen}
            onClose={() => setFilterOpen(false)}
            size="sm"
            title={t("Filters")}
            footer={
              <div className="flex items-center justify-between gap-2">
                {phoneFilterActive ? (
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => {
                      setStatus("active");
                      setSort(DEFAULT_PEOPLE_SORT);
                    }}
                  >
                    {t("Reset")}
                  </Button>
                ) : (
                  <span />
                )}
                <Button size="sm" onClick={() => setFilterOpen(false)}>
                  {t("Done")}
                </Button>
              </div>
            }
          >
            <div className="space-y-4">
              <label className="block space-y-1.5">
                <span className="text-xs font-medium text-fg-muted">{t("Viewer status")}</span>
                <Select
                  aria-label={t("Viewer status")}
                  className="h-10 w-full text-sm"
                  value={status}
                  onChange={(e) => setStatus(e.target.value as PeopleFilter)}
                >
                  {filters.map((f) => (
                    <option key={f.value} value={f.value}>
                      {f.label}
                    </option>
                  ))}
                </Select>
              </label>
              <div className="space-y-1.5">
                <span className="text-xs font-medium text-fg-muted">{t("Sort by")}</span>
                <div className="flex items-center gap-2">
                  <Select
                    aria-label={t("Sort by")}
                    className="h-10 min-w-0 flex-1 text-sm"
                    value={sort?.key ?? DEFAULT_PEOPLE_SORT.key}
                    onChange={(e) =>
                      setSort({
                        key: e.target.value,
                        dir: sort?.dir ?? DEFAULT_PEOPLE_SORT.dir,
                      })
                    }
                  >
                    <option value="name">{t("Viewer")}</option>
                    <option value="active">{t("Last active")}</option>
                    <option value="plays">{t("Plays · 30d")}</option>
                    <option value="hours">{t("Hours · 30d")}</option>
                  </Select>
                  <Button
                    type="button"
                    variant="outline"
                    size="icon"
                    className="size-10 shrink-0"
                    aria-label={t("Sort direction")}
                    onClick={() =>
                      setSort((current) => ({
                        key: current?.key ?? DEFAULT_PEOPLE_SORT.key,
                        dir: (current?.dir ?? DEFAULT_PEOPLE_SORT.dir) === "asc" ? "desc" : "asc",
                      }))
                    }
                  >
                    {(sort?.dir ?? DEFAULT_PEOPLE_SORT.dir) === "asc" ? (
                      <ArrowUp size={15} />
                    ) : (
                      <ArrowDown size={15} />
                    )}
                  </Button>
                </div>
              </div>
            </div>
          </Drawer>
        </>
      ) : (
        <div
          role="group"
          aria-label={t("Viewer status")}
          className="people-actions flex flex-wrap justify-end gap-1.5"
        >
          {filters.map((f) => (
            <button
              key={f.value}
              type="button"
              aria-pressed={status === f.value}
              onClick={() => setStatus(f.value)}
              className={
                status === f.value
                  ? "rounded-full border border-primary/40 bg-primary-subtle px-3 py-1 text-sm font-medium text-primary"
                  : "rounded-full border border-border bg-surface px-3 py-1 text-sm font-medium text-fg-muted hover:border-border-strong hover:text-fg"
              }
            >
              {f.label}
            </button>
          ))}
        </div>
      )}
      {state.error ? (
        <div className="col-span-full">
          <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
        </div>
      ) : !state.data ? (
        <div className="col-span-full space-y-2" role="status" aria-label={t("Loading viewers")}>
          {Array.from({ length: 4 }, (_, i) => (
            <Skeleton key={i} className="h-14 w-full rounded-lg" />
          ))}
        </div>
      ) : (
        <div className={isPhone ? undefined : "paged-table-results"}>
          <PagedTable<Viewer>
            rows={filtered}
            rowKey={(v) => String(v.id)}
            searchable
            searchQuery={isPhone ? searchQuery : undefined}
            sort={isPhone ? sort : undefined}
            onSortChange={isPhone ? setSort : undefined}
            hideMobileControls={isPhone}
            pageSize={15}
            onRowClick={(v) => navigate(`/viewers/${v.id}`)}
            defaultSort={DEFAULT_PEOPLE_SORT}
            empty={
              <EmptyState
                icon={<Users />}
                title={viewers.length ? t("No viewers match this filter") : t("No viewers yet")}
              />
            }
            labels={pagedTableLabels({ searchPlaceholder: t("Search viewers…") })}
            columns={[
              {
                key: "name",
                header: t("Viewer"),
                mobileRole: "primary",
                search: (v) => `${v.title} ${v.username}`,
                // The owner ("You") always leads the default name sort.
                sortValue: (v) => `${v.isOwner ? "0" : "1"}${viewerName(v).toLowerCase()}`,
                cell: (v) => (
                  <span className="flex items-center gap-3">
                    <ConsoleAvatar src={v.thumb} name={viewerName(v)} size={34} />
                    <span className="min-w-0">
                      <span className="flex flex-wrap items-center gap-1.5 font-medium text-fg">
                        {v.isOwner ? t("You") : viewerName(v)} {v.kidProfile && <KidBadge />}
                        <LifecycleBadges viewer={v} plexConnected={plexConnected} />
                      </span>
                      <span className="block text-xs text-fg-muted">
                        {v.isOwner ? `${viewerName(v)} · ${v.username}` : v.username}
                      </span>
                    </span>
                  </span>
                ),
              },
              {
                key: "active",
                header: t("Last active"),
                mobileRole: "meta",
                sortValue: (v) => parseTime(v.lastActive) ?? null,
                cell: (v) => (
                  <span title={formatDateTime(v.lastActive)} className="text-fg-muted">
                    {relativeTime(v.lastActive)}
                  </span>
                ),
              },
              {
                key: "plays",
                header: t("Plays · 30d"),
                mobileRole: "meta",
                align: "right",
                sortValue: (v) => v.plays30d,
                cell: (v) => <span className="tabular-nums">{formatNumber(v.plays30d, 0)}</span>,
              },
              {
                key: "hours",
                header: t("Hours · 30d"),
                mobileRole: "meta",
                align: "right",
                sortValue: (v) => v.hoursWatched30d,
                cell: (v) => (
                  <span className="tabular-nums">{formatNumber(v.hoursWatched30d, 1)}</span>
                ),
              },
              {
                key: "limits",
                header: t("Viewing limits"),
                mobileRole: "meta",
                cell: (v) => (
                  <span className="text-fg-muted">
                    {users.data ? limitsSummary(byId.get(v.id)) : ""}
                  </span>
                ),
              },
            ]}
          />
        </div>
      )}
    </div>
  );
}
