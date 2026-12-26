import {
  Badge,
  Button,
  Input,
  Select,
  Spinner,
  cn,
  confirmDialog,
  promptDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowDownUp,
  ArrowUpRight,
  Ban,
  HeartPulse,
  Pin as PinIcon,
  PinOff,
  Undo2,
  CircleDashed,
  Clock,
  RefreshCw,
  ShieldAlert,
} from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Field } from "../../../components/fields";
import { PluginActionMenu } from "../../../viewspec/slots/Slots";
import { ErrorPanel } from "../../../components/feedback";
import { t, tn } from "../../../i18n";
import { errorMessage } from "../../../lib/api";
import type { TitleDetail } from "../../../lib/contract";
import { formatBytes } from "../../../lib/format";
import { useAsync } from "../../../lib/hooks";
import { explainPlexServerStepAside } from "../../../lib/plex-servers";
import {
  MEDIA_MOVIE,
  MEDIA_TV,
  NOT_MEDIA_FILE_REASON,
  PROFILE_DOWNLOAD,
  PROFILE_NONE,
  ageDays,
  hasReleaseQuality,
  normalizeInfoHash,
  qualityLabel,
  rangeLabel,
  releaseConsole,
  type ConsoleRelease,
  releaseReasonLabel,
  releaseIndexerLabel,
  type ConsoleSearch,
} from "../../../lib/releases";
import { localToday } from "../../calendar/model";
import { ReleaseHealthBadge } from "../../releases/ReleaseHealthBadge";
import { PinStatusBadge } from "../../releases/Pinned";
import { OriginFilter } from "../../releases/OriginFilter";
import { PinModeField, pinModeLabel } from "../../releases/pinMode";
import { RecordDrawer } from "../../sources/form";
import { evidenceLine, useReleaseEvidence } from "./TitleInspector";
import { airLabel, episodeState } from "./TitleEpisodes";
import { shortCode, type ScheduleEpisode, type ShowSchedule } from "./titleSchedule";

/**
 * What Ether would play right now: the release it picks first, the
 * fallbacks, and plain reasons when nothing qualifies. Released and
 * playable are different things, so unreleased titles need an explicit search.
 */
export function TitleAvailability({
  title,
  schedule,
  episodeKey,
  onEpisodeKey,
  onLibraryReload,
  revision = 0,
  arrDownloaded = false,
}: {
  title: TitleDetail;
  schedule: ShowSchedule | null;
  episodeKey: string | null;
  onEpisodeKey: (key: string) => void;
  onLibraryReload: () => Promise<void>;
  revision?: number;
  arrDownloaded?: boolean;
}) {
  const today = localToday();
  const isShow = title.type === "show";
  // The latest aired episode can fall beyond the bounded schedule window.
  const last = schedule?.last;
  const aired = isShow
    ? [
        ...(last ? [last] : []),
        ...(schedule?.episodes ?? [])
          .filter((e) => e.key !== last?.key && e.airDate && e.airDate <= today)
          .reverse(),
      ]
    : [];
  const picked: ScheduleEpisode | undefined = isShow
    ? (aired.find((e) => e.key === episodeKey) ?? (episodeKey ? undefined : aired[0]))
    : undefined;
  const searchKey = isShow ? (episodeKey ?? picked?.key ?? null) : title.key;
  const searchName = isShow
    ? picked
      ? `${title.title} ${shortCode(picked)}`
      : title.title
    : title.title;
  const evidence = useReleaseEvidence(
    isShow ? searchKey : title.key,
    isShow ? "episode" : title.type,
    true,
  );
  const movieKey = title.type === "movie" ? Number(title.key) : 0;
  const stepAside = useAsync(
    (signal) =>
      movieKey > 0 ? explainPlexServerStepAside(movieKey, signal) : Promise.resolve(undefined),
    [revision],
    title.key,
  ).data;
  const movieUnreleased =
    title.type === "movie" && !arrDownloaded && !revision && !title.isReleased;

  const [searchEarly, setSearchEarly] = useState(false);
  const code = evidence.data?.code;
  const rejections = evidence.data?.rejections ?? [];
  const visible =
    code === "release_date" || code === "search" || code === "playable" || code === "digital";
  const showEarlySearch = movieUnreleased && !searchEarly && !visible;

  return (
    <div className="catalog-tab">
      {stepAside?.hidden ? (
        <Notice icon={<ShieldAlert size={16} />}>
          {t("Hidden on Plex apps: {server} holds this movie.", {
            server: stepAside.servers.join(", ") || t("your server"),
          })}
        </Notice>
      ) : null}
      {!isShow && !arrDownloaded ? <MovieVerdict code={code} /> : null}
      {isShow ? (
        <div className="catalog-avail-pick">
          <label htmlFor="catalog-avail-episode">{t("Episode")}</label>
          {aired.length ? (
            <Select
              sheetTitle={t("Episode")}
              aria-label={t("Episode")}
              id="catalog-avail-episode"
              value={searchKey ?? ""}
              onChange={(e) => onEpisodeKey(e.target.value)}
            >
              {episodeKey && !picked ? (
                <option value={episodeKey}>{t("Selected episode")}</option>
              ) : null}
              {aired.map((e) => (
                <option key={e.key} value={e.key}>
                  {shortCode(e)} · {e.title} · {airLabel(e.airDate, today)}
                </option>
              ))}
            </Select>
          ) : (
            <p className="text-sm text-fg-muted">
              {episodeKey
                ? t("Checking the episode you picked.")
                : t("No recently aired episode to check. Pick one from Episodes.")}
            </p>
          )}
        </div>
      ) : null}
      {rejections.length > 0 ? (
        <details className="rounded-md border border-border p-3 text-sm">
          <summary className="cursor-pointer font-medium">{t("Rejected")}</summary>
          <ul className="mt-2 space-y-2">
            {rejections.map(({ release, reason }) => (
              <li key={JSON.stringify([release, reason])} className="break-words">
                <span className="block">{release}</span>
                <span className="text-fg-muted">{releaseReasonLabel(reason)}</span>
              </li>
            ))}
          </ul>
        </details>
      ) : null}
      {showEarlySearch ? (
        <Notice
          icon={<Clock size={16} />}
          actions={
            <Button size="sm" variant="outline" onClick={() => setSearchEarly(true)}>
              {t("Search releases")}
            </Button>
          }
        >
          {t("This movie hasn’t been released yet.")}
        </Notice>
      ) : searchKey ? (
        <Sources
          key={`${searchKey}:${revision}`}
          searchKey={searchKey}
          name={searchName}
          media={title.type === "movie" ? MEDIA_MOVIE : MEDIA_TV}
          episode={picked}
          today={today}
          forceFresh={revision > 0}
          onSearched={async () => {
            await Promise.all([evidence.reload(), onLibraryReload()]);
          }}
        />
      ) : null}
    </div>
  );
}

function Notice({
  icon,
  children,
  actions,
  tone,
}: {
  icon: ReactNode;
  children: ReactNode;
  actions?: ReactNode;
  tone?: "warn";
}) {
  return (
    <div className={cn("catalog-notice", tone && `is-${tone}`)}>
      {icon}
      <div className="catalog-notice-body">
        <p>{children}</p>
        {actions ? <div className="catalog-notice-actions">{actions}</div> : null}
      </div>
    </div>
  );
}

function MovieVerdict({ code }: { code?: string }) {
  if (code === "theatrical" || code === "home_release_wait")
    return <Notice icon={<Clock size={16} />}>{evidenceLine(code)}</Notice>;
  if (code === "quality")
    return (
      <Notice tone="warn" icon={<ShieldAlert size={16} />}>
        {t("Hidden from viewers: releases exist, but none meets your quality profile yet.")}
      </Notice>
    );
  return code === "waiting" ? (
    <Notice icon={<CircleDashed size={16} />}>{evidenceLine(code)}</Notice>
  ) : null;
}

const releaseSort = {
  rank: (row: ConsoleRelease) => row.rank ?? 100_000 - row.score,
  release: (row: ConsoleRelease) => row.release.name,
  quality: (row: ConsoleRelease) => row.release.info.height ?? 0,
  size: (row: ConsoleRelease) => row.release.size,
  score: (row: ConsoleRelease) => row.score,
};

function Sources({
  searchKey,
  name,
  media,
  episode,
  today,
  forceFresh = false,
  onSearched,
}: {
  searchKey: string;
  name: string;
  media: typeof MEDIA_MOVIE | typeof MEDIA_TV;
  episode?: ScheduleEpisode;
  today: string;
  forceFresh?: boolean;
  onSearched?: () => Promise<void>;
}) {
  const id = useId();
  const [profile, setProfile] = useState("");
  const profiles = useAsync(() => releaseConsole.profiles(media), [media]);
  const [query, setQuery] = useState("");
  const [origin, setOrigin] = useState("");
  const [sortBy, setSortBy] = useState<keyof typeof releaseSort>("rank");
  const [descending, setDescending] = useState(false);
  const [limit, setLimit] = useState(5);
  const result = useAsync<ConsoleSearch>(
    async (signal) => {
      const search = await releaseConsole.search(searchKey, { fresh: forceFresh, profile }, signal);
      if (!signal.aborted) void onSearched?.();
      return search;
    },
    [searchKey, forceFresh, profile],
  );
  const [busy, setBusy] = useState(false);
  const [pinning, setPinning] = useState<ConsoleRelease | null>(null);
  const [pinningByHash, setPinningByHash] = useState(false);
  const [hashValue, setHashValue] = useState("");
  const [hashName, setHashName] = useState("");
  const [note, setNote] = useState("");
  const [fallback, setFallback] = useState(false);
  const [pinError, setPinError] = useState<unknown>(null);
  const [pinSaving, setPinSaving] = useState(false);

  const key = searchKey;
  const normalizedHash = normalizeInfoHash(hashValue);

  const act = async (fn: () => Promise<unknown>, done: string) => {
    setBusy(true);
    try {
      await fn();
      toast.success(done);
      await result.reload();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  const searchAgain = async () => {
    setBusy(true);
    try {
      await releaseConsole.forget(key);
      const search = await releaseConsole.search(key, { profile, fresh: true });
      result.setData(search);
      void onSearched?.();
      if (!search.indexerStatus) toast.success(t("Searched the indexers again"));
    } catch (e) {
      toast.error(t("Search failed"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  const block = async (r: ConsoleRelease) => {
    const reason = await promptDialog({
      title: t("Block this release?"),
      label: t("Reason"),
      placeholder: t("e.g. wrong language, bad encode"),
      confirmLabel: t("Block"),
    });
    if (reason === null) return;
    await act(
      () =>
        releaseConsole.block({
          releaseId: r.release.id,
          key,
          reason,
          name: r.release.name,
          indexer: r.release.indexer,
        }),
      t("Release blocked"),
    );
  };

  const unpin = async () => {
    const ok = await confirmDialog({
      title: t("Unpin this title?"),
      message: t("Ether goes back to picking the best release automatically."),
      confirmLabel: t("Unpin"),
    });
    if (ok) await act(() => releaseConsole.unpin(key), t("Pin removed"));
  };

  const check = async (releaseId: string) => {
    setBusy(true);
    try {
      const h = await releaseConsole.checkHealth(releaseId, key);
      if (h.healthy) toast.success(t("Release is healthy"));
      else if (h.source === "rejected")
        toast.error(h.reason ? releaseReasonLabel(h.reason) : t("Rejected"));
      else
        toast.error(h.blocked ? t("Release failed and was blocked") : t("Health check failed"), {
          description: h.reason && releaseReasonLabel(h.reason),
        });
      await result.reload();
    } catch (e) {
      toast.error(t("Health check failed"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  const savePin = async () => {
    if (!pinning) return;
    setPinSaving(true);
    setPinError(null);
    try {
      const pin = await releaseConsole.pin(key, pinning.release.id, note, fallback);
      toast.success(t("Release pinned"), {
        description: pin.blocklistRemoved ? t("Removed from the blocklist") : undefined,
      });
      setPinning(null);
      await result.reload();
    } catch (e) {
      setPinError(e);
    } finally {
      setPinSaving(false);
    }
  };

  const saveHashPin = async () => {
    if (!normalizedHash) return;
    setPinSaving(true);
    setPinError(null);
    try {
      const pin = await releaseConsole.pinByHash(key, hashValue, {
        name: hashName,
        note,
        fallback,
      });
      toast.success(t("Release pinned"), {
        description: pin.blocklistRemoved ? t("Removed from the blocklist") : undefined,
      });
      setPinningByHash(false);
      await result.reload();
    } catch (e) {
      setPinError(e);
    } finally {
      setPinSaving(false);
    }
  };

  if (episode && !forceFresh && episodeState(episode, today) === "upcoming")
    return <Notice icon={<Clock size={16} />}>{t("This episode has not aired yet.")}</Notice>;
  if (result.error) return <ErrorPanel error={result.error} onRetry={() => void result.reload()} />;
  if (!result.data)
    return (
      <div className="catalog-searching">
        <Spinner size={18} label={t("Searching your indexers")} />
        <p>{t("Searching your indexers and ranking releases the way playback does…")}</p>
      </div>
    );
  const rows = result.data.releases ?? [];
  const rejected = rows.filter((row) => row.rejected).length;
  const winner = rows.find((row) => row.winner && !row.rejected);
  const filter = query.trim().toLowerCase();
  const matches = rows.filter(
    (row) =>
      (!origin || row.origin?.id === origin) &&
      [
        row.release.name,
        row.release.indexer,
        row.origin?.label,
        row.release.info.group,
        row.reason,
        ...(row.customFormats ?? []).map((format) => format.name),
      ].some((value) => value?.toLowerCase().includes(filter)),
  );
  matches.sort((a, b) => {
    const left = releaseSort[sortBy](a);
    const right = releaseSort[sortBy](b);
    const comparison =
      typeof left === "number" && typeof right === "number"
        ? left - right
        : String(left).localeCompare(String(right));
    return descending ? -comparison : comparison;
  });
  const { pin, runtimeConsensus } = result.data;

  return (
    <section className="catalog-sources" aria-label={t("What Ether would play")}>
      <header>
        <div className="catalog-sources-heading">
          <h3>{t("What Ether would play")}</h3>
          <p>
            {rows.length
              ? [
                  tn(rows.length, "{count} release found", "{count} releases found"),
                  rejected
                    ? tn(
                        rejected,
                        "{count} ruled out by your rules",
                        "{count} ruled out by your rules",
                      )
                    : null,
                  result.data.cached ? t("from the last search") : null,
                ]
                  .filter(Boolean)
                  .join(" · ")
              : result.data.indexerStatus
                ? null
                : t("No releases found on your indexers.")}
          </p>
          {runtimeConsensus ? (
            <p>
              {t("Releases agree on {actual} min. Ether uses that instead of {expected} min.", {
                actual: runtimeConsensus.releaseMinutes,
                expected: runtimeConsensus.catalogueMinutes,
              })}
            </p>
          ) : null}
        </div>
        <div className="catalog-sources-actions">
          <Button
            size="sm"
            variant="outline"
            disabled={busy || pinSaving || result.loading}
            onClick={() => {
              setHashValue("");
              setHashName("");
              setNote("");
              setFallback(false);
              setPinError(null);
              setPinningByHash(true);
            }}
          >
            <PinIcon size={14} aria-hidden />
            {t("Pin by info hash")}
          </Button>
          <Button
            size="sm"
            variant="outline"
            disabled={busy || pinSaving || result.loading}
            onClick={() => void searchAgain()}
          >
            <RefreshCw size={14} aria-hidden />
            {t("Search again")}
          </Button>
        </div>
      </header>
      {result.data.indexerStatus ? (
        <Notice icon={<ShieldAlert size={16} />} tone="warn">
          {result.data.indexerStatus === "failed"
            ? t("Online search failed. Showing local releases.")
            : t("Some online sources did not respond. Results may be incomplete.")}
        </Notice>
      ) : null}
      <div className="flex flex-wrap items-end gap-3">
        <Field label={t("Release profile")} htmlFor={`${id}-profile`}>
          <Select
            id={`${id}-profile`}
            disabled={busy || pinSaving || result.loading}
            value={profile}
            onChange={(event) => {
              setProfile(event.currentTarget.value);
              setLimit(5);
            }}
          >
            <option value="">
              {profiles.data?.default
                ? t("Default ({profile})", { profile: profiles.data.default })
                : t("Default")}
            </option>
            {profiles.data?.profiles.map((profile) => (
              <option key={profile} value={profile}>
                {profile}
              </option>
            ))}
            <option value={PROFILE_NONE}>{t("No profile limits")}</option>
            <option value={PROFILE_DOWNLOAD}>{t("Offline download")}</option>
          </Select>
        </Field>
        {rows.length > 0 ? (
          <>
            <Field label={t("Sort by")} htmlFor={`${id}-sort`}>
              <Select
                id={`${id}-sort`}
                value={sortBy}
                onChange={(event) => {
                  setSortBy(event.currentTarget.value as keyof typeof releaseSort);
                  setLimit(5);
                }}
              >
                <option value="rank">{t("Verdict")}</option>
                <option value="release">{t("Release")}</option>
                <option value="quality">{t("Quality")}</option>
                <option value="size">{t("Size")}</option>
                <option value="score">{t("Score")}</option>
              </Select>
            </Field>
            <Button
              size="icon"
              variant="outline"
              aria-label={t("Reverse sort direction")}
              aria-pressed={descending}
              onClick={() => {
                setDescending(!descending);
                setLimit(5);
              }}
            >
              <ArrowDownUp size={14} aria-hidden />
            </Button>
            <OriginFilter
              sources={rows.map((row) => ({ indexer: row.release.indexer, origin: row.origin }))}
              value={origin}
              onChange={(value) => {
                setOrigin(value);
                setLimit(5);
              }}
            />
            <Input
              className="w-full sm:w-44"
              type="search"
              aria-label={t("Filter releases")}
              placeholder={t("Filter releases")}
              value={query}
              onChange={(event) => {
                setQuery(event.currentTarget.value);
                setLimit(5);
              }}
            />
          </>
        ) : null}
      </div>
      {pin ? (
        <div className="catalog-release">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium">{t("Pinned release")}</span>
            <PinStatusBadge pin={pin} />
            <Badge variant="secondary">{pinModeLabel(pin.fallback)}</Badge>
          </div>
          <p className="catalog-release-name" title={pin.release.name}>
            {pin.release.name}
          </p>
          {pin.origin ? (
            <p className="text-sm text-fg-muted">
              {releaseIndexerLabel(pin.release.indexer, pin.origin)}
            </p>
          ) : null}
          {pin.note ? <p className="text-sm text-fg-muted">{pin.note}</p> : null}
          {pin.lastReason ? (
            <p className="text-xs text-warning">{releaseReasonLabel(pin.lastReason)}</p>
          ) : null}
          {result.data.pinNote ? (
            <p className="text-xs text-warning">{releaseReasonLabel(result.data.pinNote)}</p>
          ) : null}
          {!matches.slice(0, limit).some((row) => row.pinned) ? (
            <div className="flex flex-wrap gap-2">
              <Button
                size="sm"
                variant="ghost"
                disabled={busy || pinSaving || result.loading}
                onClick={() => void check(pin.release.id)}
              >
                {t("Check health")}
              </Button>
              <Button
                size="sm"
                variant="ghost"
                disabled={busy || pinSaving || result.loading}
                onClick={() => void unpin()}
              >
                {t("Unpin")}
              </Button>
            </div>
          ) : null}
        </div>
      ) : null}
      {matches.slice(0, limit).map((r) => (
        <ReleaseCard
          key={JSON.stringify([r.release.indexerId || r.release.indexer, r.release.id])}
          r={r}
          primary={r === winner}
          actions={
            <PluginActionMenu
              slot="actionMenu.release"
              recordId={r.release.id}
              onRefresh={() => void result.reload()}
              label={t("Actions for {release}", { release: r.release.name })}
              items={[
                ...(r.runtimeRejectionId
                  ? [
                      {
                        key: "allow-runtime-release",
                        label: t("Allow this release"),
                        icon: Undo2,
                        onSelect: () =>
                          void act(
                            () => releaseConsole.allowRuntimeRelease(key, r.runtimeRejectionId!),
                            t("Release allowed"),
                          ),
                        disabled: busy || pinSaving || result.loading,
                      },
                    ]
                  : []),
                ...(r.titleBlocked
                  ? [
                      {
                        key: "unblock-title-release",
                        label: r.blocked ? t("Unblock for this title") : t("Unblock"),
                        icon: Undo2,
                        onSelect: () =>
                          void act(
                            () =>
                              releaseConsole.setTitleBlock(key, {
                                releaseId: r.release.id,
                                blocked: false,
                              }),
                            t("Release unblocked"),
                          ),
                        disabled: busy || pinSaving || result.loading,
                      },
                    ]
                  : []),
                r.pinned
                  ? {
                      key: "unpin",
                      label: t("Unpin"),
                      icon: PinOff,
                      onSelect: () => void unpin(),
                      disabled: busy || pinSaving || result.loading,
                    }
                  : {
                      key: "pin",
                      label: t("Pin to this title"),
                      icon: PinIcon,
                      onSelect: () => {
                        setNote("");
                        setFallback(false);
                        setPinError(null);
                        setPinning(r);
                      },
                      disabled: busy || pinSaving || result.loading,
                    },
                {
                  key: "health",
                  label: t("Check health"),
                  icon: HeartPulse,
                  onSelect: () => void check(r.release.id),
                  disabled: busy || pinSaving || result.loading,
                },
                r.blocked
                  ? {
                      key: "unblock",
                      label: t("Unblock"),
                      icon: Undo2,
                      onSelect: () =>
                        void act(
                          () => releaseConsole.unblock(r.release.id),
                          t("Release unblocked"),
                        ),
                      disabled: busy || pinSaving || result.loading,
                    }
                  : {
                      key: "block",
                      label: t("Block…"),
                      icon: Ban,
                      danger: true,
                      onSelect: () => void block(r),
                      disabled: busy || pinSaving || result.loading,
                    },
              ]}
            />
          }
        />
      ))}
      {rows.length > 0 && !matches.length ? (
        <p className="text-sm text-fg-muted">{t("Nothing matches")}</p>
      ) : null}
      {matches.length > limit ? (
        <Button size="sm" variant="outline" onClick={() => setLimit((count) => count + 20)}>
          {t("Show more")}
        </Button>
      ) : null}
      {!rows.length ? (
        <Notice icon={<CircleDashed size={16} />}>
          {t(
            "Nothing turned up for this one. If you expected releases, check that your indexers and download sources are set up and reachable.",
          )}{" "}
          <Link to="/sources" className="catalog-link">
            {t("Sources")}
            <ArrowUpRight size={13} aria-hidden />
          </Link>
        </Notice>
      ) : null}
      {rejected > 0 && rejected === rows.length ? (
        <Notice tone="warn" icon={<ShieldAlert size={16} />}>
          {t("Every release was ruled out. The most common reason: {reason}", {
            reason: releaseReasonLabel(commonReason(rows)) || t("not stated"),
          })}
        </Notice>
      ) : null}
      <RecordDrawer
        open={pinning !== null}
        title={t("Pin release")}
        description={name}
        onClose={() => setPinning(null)}
        onSave={() => void savePin()}
        saving={pinSaving}
        saveLabel={t("Pin release")}
        error={pinError}
      >
        {pinning ? (
          <div className="space-y-4">
            <div className="space-y-1 rounded-lg border border-border bg-bg-subtle px-4 py-3">
              <p className="break-all font-mono text-xs text-fg">{pinning.release.name}</p>
              <p className="text-xs text-fg-muted">
                {qualityLabel(pinning.release.info)} · {formatBytes(pinning.release.size)} ·{" "}
                {releaseIndexerLabel(pinning.release.indexer, pinning.origin)}
              </p>
            </div>
            <PinModeField id={`${id}-mode`} fallback={fallback} onChange={setFallback} />
            <Field label={t("Note")} htmlFor={`${id}-note`}>
              <Input
                id={`${id}-note`}
                value={note}
                maxLength={500}
                onChange={(e) => setNote(e.currentTarget.value)}
                placeholder={t("e.g. the only encode with correct colours")}
              />
            </Field>
          </div>
        ) : null}
      </RecordDrawer>

      <RecordDrawer
        open={pinningByHash}
        title={t("Pin by info hash")}
        description={name}
        onClose={() => setPinningByHash(false)}
        onSave={() => void saveHashPin()}
        saving={pinSaving}
        saveDisabled={!normalizedHash}
        saveLabel={t("Pin release")}
        error={pinError}
      >
        <div className="space-y-4">
          <p className="text-sm text-fg-muted">
            {t(
              "Pin a torrent already on your debrid account when searches no longer find it. Ether checks the hash when you play or check the pin.",
            )}
          </p>
          <Field
            label={t("Info hash")}
            htmlFor={`${id}-hash`}
            hint={
              hashValue.trim() && !normalizedHash
                ? t("Enter a 40-character hex or 32-character base32 info hash.")
                : t("40-character hex or 32-character base32 info hash.")
            }
          >
            <Input
              id={`${id}-hash`}
              className="font-mono"
              value={hashValue}
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setHashValue(e.currentTarget.value)}
              placeholder="0123456789abcdef0123456789abcdef01234567"
            />
          </Field>
          <Field
            label={t("Release name")}
            htmlFor={`${id}-hash-name`}
            hint={t("Optional: shown until Ether reads the file name.")}
          >
            <Input
              id={`${id}-hash-name`}
              value={hashName}
              maxLength={500}
              onChange={(e) => setHashName(e.currentTarget.value)}
              placeholder={t("e.g. Movie.2024.2160p.WEB-DL")}
            />
          </Field>
          <PinModeField id={`${id}-hash-mode`} fallback={fallback} onChange={setFallback} />
          <Field label={t("Note")} htmlFor={`${id}-hash-note`}>
            <Input
              id={`${id}-hash-note`}
              value={note}
              maxLength={500}
              onChange={(e) => setNote(e.currentTarget.value)}
              placeholder={t("e.g. the only encode with correct colours")}
            />
          </Field>
        </div>
      </RecordDrawer>
    </section>
  );
}

function commonReason(rows: ConsoleRelease[]): string {
  const n = new Map<string, number>();
  for (const r of rows) if (r.reason) n.set(r.reason, (n.get(r.reason) ?? 0) + 1);
  return [...n.entries()].sort((a, b) => b[1] - a[1])[0]?.[0] ?? "";
}

function ReleaseCard({
  r,
  primary,
  actions,
}: {
  r: ConsoleRelease;
  primary?: boolean;
  actions: ReactNode;
}) {
  const range = rangeLabel(r.release.info);
  const age = ageDays(r.release.pubDate);
  const indexerLabel =
    r.release.indexer === "Library" && !r.origin
      ? t("Library")
      : releaseIndexerLabel(r.release.indexer, r.origin);
  return (
    <article className={cn("catalog-release", primary && "is-primary")}>
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="flex flex-wrap items-start gap-2">
          {verdict(r)}
          {r.pinned ? <Badge variant="outline">{t("Pinned")}</Badge> : null}
          {r.titleBlocked ? <Badge variant="destructive">{t("Bad release")}</Badge> : null}
          {r.blocked && r.health?.source !== "blocked" ? (
            <Badge variant="destructive" title={r.blockReason && releaseReasonLabel(r.blockReason)}>
              {t("Blocked")}
            </Badge>
          ) : null}
        </div>
        {actions}
      </div>
      <p className="catalog-release-quality">
        {[
          hasReleaseQuality(r.release.info) ? qualityLabel(r.release.info) : null,
          range,
          r.release.info.edition,
        ]
          .filter(Boolean)
          .join(" · ")}
      </p>
      <p className="catalog-release-name" title={r.release.name}>
        {r.release.name}
      </p>
      <p className="catalog-release-meta">
        {[
          r.release.size > 0 ? formatBytes(r.release.size) : null,
          indexerLabel,
          r.release.info.group,
          age !== null ? tn(age, "{count} day old", "{count} days old") : null,
          r.release.grabs ? tn(r.release.grabs, "{count} grab", "{count} grabs") : null,
        ]
          .filter(Boolean)
          .join(" · ")}
      </p>
      <p className="catalog-release-meta">
        {t("Score")} {r.score.toFixed(0)}
        {(r.customFormats ?? []).map((format) => (
          <span key={format.id}>
            {" · "}
            {t("{score} {format}", {
              score: format.score > 0 ? `+${format.score}` : String(format.score),
              format: format.name,
            })}
          </span>
        ))}
      </p>
      {r.rejected && r.reason === NOT_MEDIA_FILE_REASON ? null : (
        <div className="max-w-full self-start">
          <ReleaseHealthBadge health={r.health} />
        </div>
      )}
    </article>
  );
}

function verdict(r: ConsoleRelease) {
  if (r.rejected)
    return (
      <span>
        <Badge variant="destructive">{t("Rejected")}</Badge>
        {r.reason ? (
          <span className="mt-1 block text-xs text-fg-muted">
            {r.minimumFormatScore != null
              ? t("Score {score} is below this profile's minimum of {minimum}", {
                  score: r.formatScore,
                  minimum: r.minimumFormatScore,
                })
              : releaseReasonLabel(r.reason)}
          </span>
        ) : null}
      </span>
    );
  return (
    <span>
      <Badge variant={r.winner ? "success" : "secondary"}>
        {r.winner ? t("Plays first") : t("Fallback #{rank}", { rank: r.rank ?? "?" })}
      </Badge>
      {r.minimumFormatScore != null ? (
        <span className="mt-1 block text-xs text-warning">
          {t("Best available — below this profile's minimum (score {score} of {minimum})", {
            score: r.formatScore,
            minimum: r.minimumFormatScore,
          })}
        </span>
      ) : r.reason ? (
        <span className="mt-1 block text-xs text-fg-muted">{releaseReasonLabel(r.reason)}</span>
      ) : null}
      {r.route ? <span className="mt-1 block text-[11px] text-fg-subtle">{r.route}</span> : null}
      {r.compatibility ? (
        <span className="mt-1 block text-[11px] text-fg-subtle">{r.compatibility}</span>
      ) : null}
    </span>
  );
}
