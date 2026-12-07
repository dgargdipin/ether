import { ConfigSection } from "../../components/ConfigSection";
import { PERSONAL_TOUCHES } from "../settings/schema";
import {
  Avatar,
  Button,
  EmptyState,
  PagedTable,
  Skeleton,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { MonitorSmartphone, Plus, RefreshCw, Users } from "lucide-react";
import { useNavigate } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { ErrorPanel } from "../../components/feedback";
import { DomainPage } from "../../components/layout";
import { loadViewers, viewerName } from "../../components/pickers";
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
import { useAsync } from "../../lib/hooks";
import type { EtherUser } from "../../lib/types";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { isActiveViewer, isPlexSource, LifecycleBadges, lifecycleOf } from "./lifecycle";
import { AddViewerDrawer } from "./ManageViewers";
import { ImportPlexViewersDrawer } from "./ImportPlexViewersDrawer";
import { SignInLockouts } from "./sections/SignInLockouts";
import { WatchlistAlerts } from "./sections/WatchlistDefaults";
import { PlexAccessNote } from "./ViewerStatus";

type PeopleFilter = "all" | "active" | "paused" | "plex";

const TABS = localized(
  () =>
    [
      { key: "people", label: t("People") },
      { key: "watchlists", label: t("Watchlists") },
      { key: "security", label: t("Security") },
    ] as const,
);

type ViewersTab = (typeof TABS)[number]["key"];

export default function ViewersList({ tab = "people" }: { tab?: ViewersTab }) {
  const app = useAppOptional();
  const remote = app?.dashboard?.sections?.remote;
  const canSyncPlex =
    app?.boot.plexEnabled !== false && isPlainObject(remote) && remote.claimed === true;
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
  return (
    <DomainPage
      title={t("Viewers")}
      base="/viewers"
      tabs={TABS}
      active={tab}
      tabHref={(key) => (key === "people" ? "/viewers" : `/viewers/${key}`)}
      tabActions={
        tab === "people" && (
          <div className="flex flex-wrap items-center gap-2">
            {canSyncPlex ? (
              <Button
                variant="outline"
                size="sm"
                disabled={syncing}
                onClick={() => void syncPlex()}
              >
                <RefreshCw size={14} /> {syncing ? t("Syncing…") : t("Sync shared users")}
              </Button>
            ) : null}
            <Button size="sm" variant="outline" onClick={() => setImporting(true)}>
              <MonitorSmartphone size={14} /> {t("Import from Plex")}
            </Button>
            <Button size="sm" onClick={() => setAdding(true)}>
              <Plus size={14} /> {t("Add viewer")}
            </Button>
          </div>
        )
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
      {tab === "watchlists" && (
        <>
          <WatchlistAlerts />
          <ConfigSection
            configKey="personalize"
            groups={PERSONAL_TOUCHES}
            label={t("Personal touches")}
          />
        </>
      )}
      {tab === "security" && <SignInLockouts />}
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

function People() {
  const navigate = useNavigate();
  const plexConnected = useAppOptional()?.boot.plexEnabled !== false;
  const [status, setStatus] = useState<PeopleFilter>("active");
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
  if (state.error) return <ErrorPanel error={state.error} onRetry={() => void state.reload()} />;
  if (!state.data)
    return (
      <div className="space-y-2" role="status" aria-label={t("Loading viewers")}>
        {Array.from({ length: 4 }, (_, i) => (
          <Skeleton key={i} className="h-14 w-full rounded-lg" />
        ))}
      </div>
    );
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <PlexAccessNote />
        <div role="group" aria-label={t("Viewer status")} className="flex flex-wrap gap-1.5">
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
      </div>
      <PagedTable<Viewer>
        rows={filtered}
        rowKey={(v) => String(v.id)}
        searchable
        pageSize={15}
        onRowClick={(v) => navigate(`/viewers/${v.id}`)}
        defaultSort={{ key: "name", dir: "asc" }}
        empty={
          <EmptyState
            icon={<Users />}
            title={viewers.length ? t("No viewers match this filter") : t("No viewers yet")}
            description={
              viewers.length
                ? t("Choose another status or search to see more people.")
                : plexConnected
                  ? t("Share this server from Plex.tv, or import viewing history.")
                  : t("Add a viewer to get them watching.")
            }
          />
        }
        labels={pagedTableLabels({ searchPlaceholder: t("Search viewers…") })}
        columns={[
          {
            key: "name",
            header: t("Viewer"),
            search: (v) => `${v.title} ${v.username}`,
            // The owner ("You") always leads the default name sort.
            sortValue: (v) => `${v.isOwner ? "0" : "1"}${viewerName(v).toLowerCase()}`,
            cell: (v) => (
              <span className="flex items-center gap-3">
                <Avatar src={v.thumb} name={viewerName(v)} size={34} />
                <span className="min-w-0">
                  <span className="flex flex-wrap items-center gap-1.5 font-medium text-fg">
                    {v.isOwner ? t("You") : viewerName(v)}{" "}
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
            align: "right",
            sortValue: (v) => v.plays30d,
            cell: (v) => <span className="tabular-nums">{formatNumber(v.plays30d, 0)}</span>,
          },
          {
            key: "hours",
            header: t("Hours · 30d"),
            align: "right",
            sortValue: (v) => v.hoursWatched30d,
            cell: (v) => <span className="tabular-nums">{formatNumber(v.hoursWatched30d, 1)}</span>,
          },
          {
            key: "limits",
            header: t("Viewing limits"),
            cell: (v) => (
              <span className="text-fg-muted">
                {users.data ? limitsSummary(byId.get(v.id)) : ""}
              </span>
            ),
          },
        ]}
      />
    </div>
  );
}
