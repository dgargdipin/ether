import { useSlots, PluginActionMenu } from "../../viewspec/slots/Slots";
import { PluginView } from "../../viewspec/PluginView";
import { SlotAnchor } from "../../components/SlotXray";
import { textOf } from "../../lib/extend";
import { usePageTitle } from "../../lib/document-title";
import { SubtabNav } from "../../components/layout";
import {
  Avatar,
  Badge,
  DetailPageLayout,
  EmptyState,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { ArrowLeft, CheckCircle2, Gauge, History } from "lucide-react";
import { useCallback, useState } from "react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { PageSubtabs } from "../../components/layout";
import { Artwork } from "../../components/Artwork";
import { Meter } from "../../components/charts";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { titleSubtitle } from "../../components/Poster";
import { viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import SignInMethods from "../me/SignInMethods";
import { FavoritesMirror } from "../me/FavoritesMirror";
import { ConnectApps } from "../me/ConnectApps";
import { FavoriteEpisodeAlerts } from "../me/FavoriteEpisodeAlerts";
import { NotInterested, type NotInterestedEntry } from "../me/NotInterested";
import { getToken } from "../../lib/api";
import { api, apiFetch, errorMessage } from "../../lib/api";
import type { Viewer, ViewerDetail } from "../../lib/contract";
import { formatDateTime, formatPercent, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { titlePosterURL } from "../../lib/titles";
import { PAGE_HOME } from "../../lib/pages";
import { RowBody } from "../recommendations/RowVisuals";
import { ViewerWatchlist } from "./sections/ViewerWatchlist";
import { ViewerRecommendationLanguages } from "./ViewerRecommendationLanguages";
import { TasteView } from "./TasteView";
import { ViewerDashboard } from "./ViewerDashboard";
import { ViewerAccess, ViewerAccountSync } from "./ViewerAccess";
import { ViewerActions, TvCodeForm } from "./ViewerActions";
import { ViewerPlayback } from "./ViewerPlayback";
import { ViewerStatus, viewerLifecycle, viewerStatus } from "./ViewerStatus";

const TABS = [
  "overview",
  "home",
  "taste",
  "activity",
  "playback",
  "limits",
  "sign-in",
  "lists",
] as const;
type Tab = (typeof TABS)[number];
function asTab(raw: string | undefined): Tab | undefined {
  return raw && (TABS as readonly string[]).includes(raw) ? (raw as Tab) : undefined;
}

export default function ViewerProfile() {
  const { id: raw, tab: routeTab } = useParams();
  const id = Number(raw);
  const slots = useSlots("viewer.tab");
  const pluginTab = slots.find((d) => `plugin:${d.owner}:${d.meta?.key}` === routeTab);
  const tab = pluginTab ? routeTab! : (asTab(routeTab) ?? "overview");
  const navigate = useNavigate();
  const [search, setSearch] = useSearchParams();
  const listTab = ["alerts", "hidden"].includes(search.get("list") ?? "")
    ? search.get("list")!
    : "watchlist";
  const signInTab = search.get("signin") === "sync" ? "sync" : "access";

  const viewer = useAsync<ViewerDetail | null>(() => api.viewer(id), [id]);
  const taste = useAsync(() => api.taste(id), [id]);
  const [refreshing, setRefreshing] = useState(false);
  const [settingsRev, setSettingsRev] = useState(0);
  const loadFavorites = useCallback(
    () => apiFetch<{ enabled: boolean }>(`/viewers/${id}/favorites-mirror`),
    [id],
  );
  const saveFavorites = useCallback(
    (enabled: boolean) =>
      apiFetch(`/viewers/${id}/favorites-mirror`, {
        method: "POST",
        body: JSON.stringify({ enabled }),
      }),
    [id],
  );
  const loadAlerts = useCallback(
    () => apiFetch<{ enabled: boolean }>(`/viewers/${id}/favorite-episode-alert`),
    [id],
  );
  const loadHidden = useCallback(async (): Promise<NotInterestedEntry[]> => {
    const result = await apiFetch<{
      items: {
        handle: string;
        key?: string;
        title?: string;
        year?: number;
        poster?: string;
        posterPath?: string;
      }[];
    }>(`/viewers/${id}/not-interested`);
    return (result.items ?? []).map((item) => ({
      handle: item.handle,
      title: item.title,
      year: item.year,
      poster: item.poster ?? titlePosterURL(item, 92),
      unavailable: !item.title,
    }));
  }, [id]);
  const restoreHidden = useCallback(
    async (handle: string) => {
      const result = await apiFetch<{ restored: boolean }>(
        `/viewers/${id}/not-interested/restore`,
        { method: "POST", body: JSON.stringify({ handle }) },
      );
      if (!result.restored) throw new Error("restore failed");
    },
    [id],
  );

  const v = viewer.data;
  const activeViewer = v && v.id === id ? v : null;
  const tabTitle = pluginTab
    ? textOf(pluginTab.label) || pluginTab.meta?.key || null
    : tab === "home"
      ? t("Home")
      : tab === "taste"
        ? t("Taste")
        : tab === "activity"
          ? t("Recent activity")
          : tab === "playback"
            ? t("Audio & subtitles")
            : tab === "limits"
              ? t("Limits")
              : tab === "sign-in"
                ? t("Sign-in & devices")
                : tab === "lists"
                  ? t("Lists & alerts")
                  : null;
  const subTitle =
    tab === "sign-in" && signInTab === "sync"
      ? t("Connected accounts")
      : tab === "lists" && listTab === "alerts"
        ? t("Alerts")
        : tab === "lists" && listTab === "hidden"
          ? t("Not interested")
          : null;
  usePageTitle(activeViewer ? [t("Viewers"), viewerName(activeViewer), tabTitle, subTitle] : null);
  const setTab = (next: string) => navigate(`/viewers/${id}/${next}`);
  // Hooks run before the loading and error returns below.
  const plexConnected = useAppOptional()?.boot.plexEnabled !== false;

  const refresh = async () => {
    setRefreshing(true);
    try {
      await api.refreshViewer(id);
      toast.success(t("Rows rebuilt"), { description: t("Their Home is up to date.") });
    } catch (e) {
      toast.error(t("Couldn't rebuild rows"), { description: errorMessage(e) });
    } finally {
      setRefreshing(false);
    }
  };

  if (viewer.error)
    return (
      <div className="p-6">
        <BackLink />
        <ErrorPanel error={viewer.error} onRetry={() => void viewer.reload()} />
      </div>
    );
  if (!v)
    return (
      <div className="grid flex-1 place-items-center">
        <Spinner size={22} label={t("Loading viewer")} />
      </div>
    );
  const name = viewerName(v);
  const life = viewerLifecycle(v);
  // Watchlist, alerts and connected apps need server access; a viewer kept
  // for imported history (or paused / unshared) has none of them.
  const serverAccess =
    v.isOwner ||
    (!life.paused &&
      !(life.managedBy === "plex" && life.plexShared === false) &&
      viewerStatus(v) === "active");

  return (
    <DetailPageLayout
      header={
        <div>
          <BackLink />
          <div className="mt-2 flex flex-wrap items-center gap-4">
            <Avatar src={v.thumb} name={name} size={56} />
            <div className="min-w-0 flex-1">
              <h1 className="flex flex-wrap items-center gap-2 text-xl font-semibold text-fg">
                {name}
                {life.managedBy === "plex" && plexConnected ? (
                  <>
                    {life.paused ? <Badge variant="warning">{t("Paused by owner")}</Badge> : null}
                    {life.plexShared === false ? (
                      <Badge variant="outline">{t("Not shared on plex.tv")}</Badge>
                    ) : (
                      <>
                        {!life.paused ? <ViewerStatus viewer={v} /> : null}
                        <Badge variant="secondary">{t("Managed on plex.tv")}</Badge>
                      </>
                    )}
                  </>
                ) : life.paused ? (
                  <Badge variant="warning">{t("Paused")}</Badge>
                ) : (
                  <ViewerStatus viewer={v} />
                )}
              </h1>
              <p className="text-sm text-fg-muted">
                {v.username} · {t("Active {time}", { time: relativeTime(v.lastActive) })}
              </p>
              <ExperienceLink viewer={v} />
            </div>
            <PluginActionMenu
              slot="actionMenu.viewer"
              recordId={String(id)}
              onRefresh={() => void viewer.reload()}
            />
            <ViewerActions
              viewer={v}
              onChange={() => {
                void viewer.reload();
                setSettingsRev((n) => n + 1);
              }}
              onRebuild={() => void refresh()}
              rebuilding={refreshing}
              onPreviewHome={() => setTab("home")}
            />
          </div>
        </div>
      }
      subtabs={
        <SlotAnchor>
          <SubtabNav
            ariaLabel={t("Viewer sections")}
            active={tab}
            onSelect={setTab}
            tabs={[
              { key: "overview", label: t("Overview") },
              { key: "home", label: t("Home") },
              { key: "taste", label: t("Taste") },
              { key: "activity", label: t("Recent activity") },
              { key: "playback", label: t("Audio & subtitles") },
              { key: "limits", label: t("Limits") },
              { key: "sign-in", label: t("Sign-in & devices") },
              ...(serverAccess ? [{ key: "lists", label: t("Lists & alerts") }] : []),
              // Plugin tabs follow Ether's own sections.
              ...slots.map((d) => ({
                key: `plugin:${d.owner}:${d.meta!.key}`,
                label: textOf(d.label),
              })),
            ]}
          />
        </SlotAnchor>
      }
    >
      {pluginTab ? (
        <PluginView
          plugin={pluginTab.owner}
          page={pluginTab.meta!.key}
          params={{ recordType: "viewer", recordId: String(id) }}
        />
      ) : tab === "overview" ? (
        <ViewerDashboard viewer={v} taste={taste.data} />
      ) : tab === "limits" ? (
        <ViewerAccess key={`${id}:${settingsRev}`} viewer={v} />
      ) : tab === "playback" ? (
        <ViewerPlayback key={`${id}:${settingsRev}`} viewer={v} />
      ) : tab === "sign-in" ? (
        <div className="space-y-6">
          <PageSubtabs
            ariaLabel={t("Sign-in and devices sections")}
            active={signInTab}
            onSelect={(next) =>
              setSearch(
                (previous) => {
                  if (next === "access") previous.delete("signin");
                  else previous.set("signin", next);
                  return previous;
                },
                { preventScrollReset: true },
              )
            }
            tabs={[
              { key: "access", label: t("Access & devices") },
              { key: "sync", label: t("Connected accounts") },
            ]}
          />
          {signInTab === "sync" ? (
            <ViewerAccountSync key={id} viewer={v} />
          ) : (
            <SignInMethods
              base={`/users/${id}`}
              token={getToken()}
              owner
              self={v.isOwner}
              quickConnect={
                <section className="rounded-xl border border-border bg-surface p-5 space-y-4">
                  <h2 className="font-semibold">{t("Approve a TV code")}</h2>
                  <TvCodeForm key={id} viewer={v} />
                </section>
              }
              beforeDevices={
                serverAccess ? <ConnectApps base={`/viewers/${id}`} token={getToken()} /> : null
              }
            />
          )}
        </div>
      ) : tab === "home" ? (
        <TheirHome key={v.id} viewer={v} />
      ) : tab === "activity" ? (
        <Activity viewer={v} />
      ) : tab === "taste" ? (
        <div className="space-y-8">
          <ViewerRecommendationLanguages key={v.id} id={v.id} />
          {taste.error ? (
            <ErrorPanel error={taste.error} onRetry={() => void taste.reload()} />
          ) : !taste.data ? (
            <LoadingRows rows={4} />
          ) : (
            <TasteView userId={id} taste={taste.data} onChange={(next) => taste.setData(next)} />
          )}
        </div>
      ) : (
        <div className="space-y-6">
          {serverAccess ? (
            <>
              <PageSubtabs
                ariaLabel={t("Lists and alerts sections")}
                active={listTab}
                onSelect={(next) =>
                  setSearch(
                    (previous) => {
                      previous.set("list", next);
                      return previous;
                    },
                    { preventScrollReset: true },
                  )
                }
                tabs={[
                  { key: "watchlist", label: t("Watchlist") },
                  { key: "alerts", label: t("Alerts") },
                  { key: "hidden", label: t("Not interested") },
                ]}
              />
              {listTab === "watchlist" ? (
                <>
                  <ViewerWatchlist viewerId={id} />
                  <FavoritesMirror load={loadFavorites} save={saveFavorites} />
                </>
              ) : listTab === "alerts" ? (
                <FavoriteEpisodeAlerts load={loadAlerts} />
              ) : (
                <NotInterested load={loadHidden} restore={restoreHidden} />
              )}
            </>
          ) : null}
        </div>
      )}
    </DetailPageLayout>
  );
}

function BackLink() {
  return (
    <Link
      to="/viewers"
      className="inline-flex items-center gap-1 text-sm text-fg-muted hover:text-fg"
    >
      <ArrowLeft size={14} /> {t("Viewers")}
    </Link>
  );
}

/** Deep link to this viewer's drawer in Activity › Experience. */
function ExperienceLink({ viewer }: { viewer: ViewerDetail }) {
  return (
    <Link
      to={`/activity/experience?viewer=${viewer.id}`}
      className="inline-flex items-center gap-1 text-sm font-medium text-primary hover:underline"
    >
      <Gauge size={14} /> {t("See this viewer's experience")}
    </Link>
  );
}

function Activity({ viewer }: { viewer: ViewerDetail }) {
  const recent = viewer.recent ?? [];
  if (recent.length === 0)
    return (
      <EmptyState
        icon={<History />}
        title={t("Nothing watched recently")}
        description={t("Plays, finishes and abandons appear here as they happen.")}
      />
    );
  return (
    <div className="overflow-auto rounded-xl border border-border bg-surface">
      <table className="w-full text-left">
        <thead className="bg-bg-subtle text-xs text-fg-muted">
          <tr>
            <th className="p-3">{t("Title")}</th>
            <th className="p-3">{t("Progress")}</th>
            <th className="p-3 text-right">{t("Last watched")}</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-border">
          {recent.map((r, i) => (
            <tr key={`${r.title.key}-${i}`}>
              <td className="p-3">
                <div className="flex items-center gap-3">
                  <Artwork
                    src={r.title.poster}
                    alt=""
                    title={r.title.title}
                    className="aspect-[2/3] w-12 shrink-0 rounded"
                  />
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-sm font-medium text-fg">{r.title.title}</p>
                    <p className="truncate text-xs text-fg-muted">{titleSubtitle(r.title)}</p>
                  </div>
                </div>
              </td>
              <td className="p-3">
                {!r.completed ? (
                  <div className="mt-1.5 max-w-xs">
                    <Meter
                      value={r.progress}
                      valueLabel={formatPercent(r.progress)}
                      label={t("Stopped at")}
                    />
                  </div>
                ) : null}
              </td>
              <td className="p-3 text-right">
                {r.completed ? (
                  <Badge variant="success">
                    <CheckCircle2 size={11} /> {t("Finished")}
                  </Badge>
                ) : (
                  <Badge variant="warning">{t("In progress")}</Badge>
                )}
                <p className="mt-1 text-xs text-fg-subtle" title={formatDateTime(r.at)}>
                  {relativeTime(r.at)}
                </p>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function TheirHome({ viewer }: { viewer: Viewer }) {
  const home = useAsync(
    (signal) =>
      api.previewPage(
        PAGE_HOME,
        { viewer: viewer.id, device: "tv", at: new Date().toISOString() },
        signal,
      ),
    [viewer.id],
  );
  const current = home.data;

  return (
    <div className="space-y-4">
      <div className="flex justify-end">
        <Link
          to={`/recommendations?page=home&editing=${viewer.id}`}
          className="text-sm font-medium text-primary hover:underline"
        >
          {t("Shape it in Home screens →")}
        </Link>
      </div>
      {home.error ? (
        <ErrorPanel error={home.error} onRetry={() => void home.reload()} />
      ) : !current ? (
        <Spinner size={20} label={t("Building their Home")} />
      ) : (
        <div className="space-y-5">
          {(current.rows ?? [])
            .filter((r) => !r.ghost)
            .map((r) => (
              <section key={r.hubId} aria-label={r.title} className="space-y-2">
                <h3 className="text-sm font-semibold text-fg">{r.title}</h3>
                <RowBody row={r} showRating={Boolean(current.access)} />
              </section>
            ))}
        </div>
      )}
    </div>
  );
}
