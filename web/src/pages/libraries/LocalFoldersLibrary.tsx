import { Button, EmptyState, Input, Label, toast } from "@braedonsaunders/appkit-ui";
import {
  ArrowLeft,
  ArrowUp,
  CheckCircle2,
  ChevronRight,
  Film,
  Folder,
  Search,
  Video,
} from "lucide-react";
import { Fragment, useMemo, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { TitleSearch } from "../../components/pickers";
import { PosterCard } from "../../components/Poster";
import { t, tn } from "../../i18n";
import { ApiError, errorMessage } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { formatBytes, formatDate, formatNumber, parseTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { titlePosterURL, useTitle } from "../../lib/titles";
import { BreakablePath } from "./FolderSourceBrowser";
import {
  localFoldersApi,
  splitRelPath,
  type LocalCandidate,
  type LocalFolderRoot,
  type NeedsLookItem,
  type PersonalItem,
} from "./localFoldersApi";

function candidateRatingKey(candidate: LocalCandidate): string | undefined {
  if (!candidate.tmdb || candidate.tmdb <= 0) return undefined;
  const kind = candidate.kind === "episode" || candidate.kind === "show" ? 2 : 1;
  return String(kind * 1_000_000_000_000_000 + Math.trunc(candidate.tmdb));
}

function tmdbFromTitleCard(card: TitleCard): number | undefined {
  if (typeof card.tmdbId === "number" && card.tmdbId > 0) return Math.trunc(card.tmdbId);
  const n = Number(card.key);
  if (!Number.isSafeInteger(n) || n <= 0) return undefined;
  if (n >= 1_000_000_000_000_000) {
    const id = n % 1_000_000_000_000_000;
    return id > 0 ? id : undefined;
  }
  if (n >= 1_000_000) {
    const id = n % 1_000_000;
    return id > 0 ? id : n;
  }
  return n;
}

function isCandidateShow(candidate: LocalCandidate, item: NeedsLookItem): boolean {
  return (
    candidate.kind === "episode" ||
    candidate.kind === "show" ||
    candidate.kind === "tv" ||
    item.matchKind === "episode"
  );
}

function parseEpisodeCoordinates(
  seasonText: string,
  episodesText: string,
): { season: number; episodes: number[] } | null {
  const trimmedSeason = seasonText.trim();
  if (!trimmedSeason) return null;
  const season = Number(trimmedSeason);
  if (!Number.isSafeInteger(season) || season < 0) return null;
  const parts = episodesText
    .split(",")
    .map((part) => part.trim())
    .filter(Boolean);
  if (parts.length === 0) return null;
  const episodes: number[] = [];
  for (const part of parts) {
    const ep = Number(part);
    if (!Number.isSafeInteger(ep) || ep <= 0) return null;
    episodes.push(ep);
  }
  return { season, episodes };
}

function CandidateGuessCard({
  candidate,
  selected,
  disabled,
  onPick,
}: {
  candidate: LocalCandidate;
  selected?: boolean;
  disabled: boolean;
  onPick: () => void;
}) {
  const key = candidateRatingKey(candidate);
  const detail = useTitle(key);
  const title = candidate.title || detail?.title || t("Untitled");
  const year = candidate.year || detail?.year;
  const isShow =
    candidate.kind === "episode" || candidate.kind === "show" || candidate.kind === "tv";
  const poster =
    detail?.poster ||
    titlePosterURL(
      {
        key: key ?? title,
        title,
        year,
      },
      342,
    );
  const item: TitleCard = {
    key: key ?? title,
    type: isShow ? "show" : "movie",
    title,
    year,
    poster,
  };
  const subtitle = [year, isShow ? t("TV") : null].filter(Boolean).join(" · ");

  return (
    <div
      className={`w-28 shrink-0 rounded-lg sm:w-32 ${
        selected ? "ring-2 ring-primary ring-offset-2 ring-offset-surface" : ""
      }`}
    >
      <PosterCard
        item={item}
        subtitle={subtitle}
        onClick={disabled ? undefined : onPick}
        className={disabled ? "pointer-events-none opacity-60" : undefined}
        eager
      />
    </div>
  );
}

type PendingShowSelection = {
  title: string;
  candidate: LocalCandidate;
};

/** Drawer: click an unmatched file to open its match view with all actions in the footer. */
export function LocalNeedsLookDrawer({
  libraryId,
  roots,
  rootId,
  onClose,
  onResolved,
}: {
  libraryId: number;
  roots: LocalFolderRoot[];
  rootId?: number;
  onClose: () => void;
  onResolved: () => Promise<void>;
}) {
  const queue = useAsync(
    (signal) => localFoldersApi.needsLook(libraryId, 100, signal, rootId),
    [libraryId, rootId],
  );
  const [activeFileId, setActiveFileId] = useState<number | null>(null);
  const [busyFileId, setBusyFileId] = useState<number | null>(null);
  const [searching, setSearching] = useState(false);
  const [pendingShow, setPendingShow] = useState<PendingShowSelection | null>(null);
  const [seasonDraft, setSeasonDraft] = useState("");
  const [episodesDraft, setEpisodesDraft] = useState("");
  const [episodeError, setEpisodeError] = useState<string | null>(null);

  const rootById = useMemo(() => new Map(roots.map((r) => [r.id, r])), [roots]);
  const items = queue.data ?? [];
  const activeItem = activeFileId !== null ? items.find((i) => i.fileId === activeFileId) : null;

  const resetMatchState = () => {
    setSearching(false);
    setPendingShow(null);
    setSeasonDraft("");
    setEpisodesDraft("");
    setEpisodeError(null);
  };

  const openFile = (item: NeedsLookItem) => {
    resetMatchState();
    setActiveFileId(item.fileId);
  };

  const goBackToList = () => {
    resetMatchState();
    setActiveFileId(null);
  };

  const selectShow = (item: NeedsLookItem, title: string, candidate: LocalCandidate) => {
    setPendingShow({ title, candidate });
    setSeasonDraft(item.season !== undefined ? String(item.season) : "");
    setEpisodesDraft(item.episodes?.length ? item.episodes.join(", ") : "");
    setEpisodeError(null);
    setSearching(false);
  };

  const resolve = async (
    item: NeedsLookItem,
    action:
      | { type: "movie"; candidate: LocalCandidate; title: string }
      | {
          type: "episode";
          candidate: LocalCandidate;
          title: string;
          season: number;
          episodes: number[];
        }
      | { type: "personal" }
      | { type: "ignored" },
  ) => {
    setBusyFileId(item.fileId);
    setEpisodeError(null);
    try {
      if (action.type === "personal") {
        await localFoldersApi.resolveNeedsLook(item.fileId, { kind: "personal" });
        toast.success(t("Moved to Home videos"));
      } else if (action.type === "ignored") {
        await localFoldersApi.resolveNeedsLook(item.fileId, { kind: "ignored" });
        toast.success(t("File ignored"));
      } else if (action.type === "movie") {
        await localFoldersApi.resolveNeedsLook(item.fileId, {
          kind: "movie",
          candidate: { ...action.candidate, kind: "movie" },
        });
        toast.success(t("Matched to {title}", { title: action.title || t("selected title") }));
      } else {
        await localFoldersApi.resolveNeedsLook(item.fileId, {
          kind: "episode",
          candidate: { ...action.candidate, kind: "episode" },
          season: action.season,
          episodes: action.episodes,
        });
        toast.success(t("Matched to {title}", { title: action.title || t("selected title") }));
      }
      resetMatchState();
      setActiveFileId(null);
      await Promise.all([queue.reload(), onResolved()]);
    } catch (e) {
      if (e instanceof ApiError && e.code === "invalid_episode_mapping") {
        setEpisodeError(t("Enter a season and one or more episode numbers."));
      } else {
        toast.error(errorMessage(e));
      }
    } finally {
      setBusyFileId(null);
    }
  };

  const pickCandidate = (item: NeedsLookItem, cand: LocalCandidate) => {
    const title = cand.title || t("selected title");
    if (isCandidateShow(cand, item)) {
      selectShow(item, title, { ...cand, kind: "episode" });
      return;
    }
    void resolve(item, { type: "movie", candidate: cand, title });
  };

  const pickSearchCard = (item: NeedsLookItem, card: TitleCard) => {
    const tmdb = tmdbFromTitleCard(card);
    if (!tmdb) {
      toast.error(t("Could not determine catalogue ID for that title"));
      return;
    }
    const isEp = card.type === "show" || card.type === "episode";
    const candidate: LocalCandidate = {
      tmdb,
      title: card.title,
      year: card.year,
      kind: isEp ? "episode" : "movie",
    };
    if (isEp) {
      selectShow(item, card.title, candidate);
      return;
    }
    void resolve(item, { type: "movie", candidate, title: card.title });
  };

  const submitPendingShow = async () => {
    if (!activeItem || !pendingShow) return;
    const coords = parseEpisodeCoordinates(seasonDraft, episodesDraft);
    if (!coords) {
      setEpisodeError(t("Enter a season and one or more episode numbers."));
      return;
    }
    await resolve(activeItem, {
      type: "episode",
      candidate: pendingShow.candidate,
      title: pendingShow.title,
      season: coords.season,
      episodes: coords.episodes,
    });
  };

  const busy = activeItem ? busyFileId === activeItem.fileId : busyFileId !== null;

  const renderFileName = (fileName: string) =>
    fileName.split(/(?<=[./\\])/u).map((part, index) => (
      <Fragment key={index}>
        {index > 0 ? <wbr /> : null}
        <span className="whitespace-nowrap">{part}</span>
      </Fragment>
    ));

  const formatFolderDisplay = (item: NeedsLookItem) => {
    const { folder } = splitRelPath(item.relPath);
    const root = rootById.get(item.rootId);
    return [root?.path, folder].filter(Boolean).join("/") || t("Root folder");
  };

  const footer = activeItem ? (
    <div className="flex flex-wrap items-center justify-between gap-2">
      <Button variant="ghost" size="sm" disabled={busy} onClick={goBackToList}>
        <ArrowLeft size={14} />
        {t("Back")}
      </Button>
      <div className="flex flex-wrap items-center justify-end gap-2">
        <Button
          size="sm"
          variant={searching ? "secondary" : "outline"}
          disabled={busy}
          onClick={() => setSearching((current) => !current)}
        >
          <Search size={13} />
          {t("Search")}
        </Button>
        <Button
          size="sm"
          variant="outline"
          disabled={busy}
          onClick={() => void resolve(activeItem, { type: "personal" })}
        >
          <Video size={13} />
          {t("It's a home video")}
        </Button>
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onClick={() => void resolve(activeItem, { type: "ignored" })}
        >
          {t("Ignore")}
        </Button>
        {pendingShow ? (
          <Button size="sm" disabled={busy} onClick={() => void submitPendingShow()}>
            {t("Save match")}
          </Button>
        ) : null}
      </div>
    </div>
  ) : (
    <div className="flex justify-end">
      <Button variant="ghost" onClick={onClose}>
        {t("Close")}
      </Button>
    </div>
  );

  return (
    <Drawer open size="lg" onClose={onClose} title={t("Unmatched files")} footer={footer}>
      {queue.error ? <ErrorPanel error={queue.error} onRetry={() => void queue.reload()} /> : null}
      {queue.loading && !queue.data ? <LoadingRows rows={3} /> : null}
      {!queue.loading && !queue.error && items.length === 0 ? (
        <EmptyState icon={<CheckCircle2 size={22} aria-hidden />} title={t("All files matched")} />
      ) : null}

      {activeItem ? (
        (() => {
          const { fileName } = splitRelPath(activeItem.relPath);
          const folderDisplay = formatFolderDisplay(activeItem);
          const topGuesses = (activeItem.candidates ?? []).slice(0, 3);
          return (
            <div className="space-y-4">
              <div className="space-y-1">
                <p className="font-medium text-fg [overflow-wrap:break-word]">
                  {renderFileName(fileName)}
                </p>
                <p className="text-xs text-fg-muted">
                  <BreakablePath path={folderDisplay} />
                  {activeItem.size > 0 ? ` · ${formatBytes(activeItem.size)}` : ""}
                </p>
              </div>

              {topGuesses.length > 0 ? (
                <div className="flex flex-wrap gap-3">
                  {topGuesses.map((cand, idx) => (
                    <CandidateGuessCard
                      key={`${cand.tmdb ?? cand.imdb ?? cand.title ?? idx}-${idx}`}
                      candidate={cand}
                      selected={
                        pendingShow !== null &&
                        pendingShow.candidate.tmdb === cand.tmdb &&
                        pendingShow.title === (cand.title || t("selected title"))
                      }
                      disabled={busy}
                      onPick={() => pickCandidate(activeItem, cand)}
                    />
                  ))}
                </div>
              ) : (
                <p className="text-xs text-fg-muted">{t("No close catalogue guesses.")}</p>
              )}

              {pendingShow ? (
                <form
                  className="space-y-3 rounded-xl border border-border bg-bg-subtle p-4"
                  onSubmit={(event) => {
                    event.preventDefault();
                    void submitPendingShow();
                  }}
                >
                  <p className="text-sm font-medium text-fg">
                    {t("Selected show: {title}", { title: pendingShow.title })}
                  </p>
                  <div className="flex flex-wrap gap-3">
                    <div className="grid gap-1">
                      <Label htmlFor={`local-season-${activeItem.fileId}`}>{t("Season")}</Label>
                      <Input
                        id={`local-season-${activeItem.fileId}`}
                        className="w-24"
                        type="number"
                        min={0}
                        inputMode="numeric"
                        aria-invalid={Boolean(episodeError)}
                        value={seasonDraft}
                        onChange={(event) => {
                          setSeasonDraft(event.target.value);
                          setEpisodeError(null);
                        }}
                      />
                    </div>
                    <div className="grid gap-1">
                      <Label htmlFor={`local-episodes-${activeItem.fileId}`}>{t("Episodes")}</Label>
                      <Input
                        id={`local-episodes-${activeItem.fileId}`}
                        className="w-36"
                        placeholder="1, 2"
                        aria-invalid={Boolean(episodeError)}
                        value={episodesDraft}
                        onChange={(event) => {
                          setEpisodesDraft(event.target.value);
                          setEpisodeError(null);
                        }}
                      />
                    </div>
                  </div>
                  {episodeError ? (
                    <p role="alert" className="text-sm text-danger">
                      {episodeError}
                    </p>
                  ) : null}
                </form>
              ) : null}

              {searching ? (
                <div className="rounded-lg border border-border bg-bg-subtle p-3">
                  <TitleSearch
                    action="select"
                    includeUnbrowsable
                    showMediaType
                    disabled={busy}
                    label={t("Search catalogue for {file}", { file: fileName })}
                    placeholder={t("Search movies and TV shows…")}
                    onPick={(card) => pickSearchCard(activeItem, card)}
                  />
                </div>
              ) : null}
            </div>
          );
        })()
      ) : items.length > 0 ? (
        <ul aria-label={t("Unmatched files")} className="divide-y divide-border">
          {items.map((item) => {
            const { fileName } = splitRelPath(item.relPath);
            const folderDisplay = formatFolderDisplay(item);
            return (
              <li key={item.fileId}>
                <button
                  type="button"
                  onClick={() => openFile(item)}
                  className="flex w-full items-center gap-3 py-3.5 text-left hover:bg-surface-hover"
                >
                  <div className="min-w-0 flex-1 space-y-1">
                    <p className="font-medium text-fg [overflow-wrap:break-word]">
                      {renderFileName(fileName)}
                    </p>
                    <p className="text-xs text-fg-muted">
                      <BreakablePath path={folderDisplay} />
                      {item.size > 0 ? ` · ${formatBytes(item.size)}` : ""}
                    </p>
                  </div>
                  <ChevronRight size={16} className="shrink-0 text-fg-subtle" aria-hidden />
                </button>
              </li>
            );
          })}
        </ul>
      ) : null}
    </Drawer>
  );
}

/** Sub-tab: Home videos (personal items), browsable by folder in a full-width list. */
export function LocalHomeVideosTab({ libraryId }: { libraryId: number }) {
  const personal = useAsync(
    (signal) => localFoldersApi.personal(libraryId, { limit: 500 }, signal),
    [libraryId],
  );
  const [folderPath, setFolderPath] = useState<string[]>([]);

  const items: PersonalItem[] = personal.data ?? [];

  const { subfolders, filesInFolder } = useMemo(() => {
    const depth = folderPath.length;
    const counts = new Map<string, number>();
    const directFiles: PersonalItem[] = [];

    for (const item of items) {
      const chain = item.folderChain ?? [];
      let matchesPrefix = true;
      for (let i = 0; i < depth; i++) {
        if (chain[i] !== folderPath[i]) {
          matchesPrefix = false;
          break;
        }
      }
      if (!matchesPrefix) continue;
      if (chain.length > depth) {
        const nextFolder = chain[depth]!;
        counts.set(nextFolder, (counts.get(nextFolder) ?? 0) + 1);
      } else {
        directFiles.push(item);
      }
    }

    const sortedFolders = [...counts.entries()]
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([name, count]) => ({ name, count }));

    return { subfolders: sortedFolders, filesInFolder: directFiles };
  }, [items, folderPath]);

  return (
    <div className="space-y-3">
      {personal.error ? (
        <ErrorPanel error={personal.error} onRetry={() => void personal.reload()} />
      ) : null}
      {personal.loading && !personal.data ? <LoadingRows rows={3} /> : null}
      {!personal.loading && !personal.error && items.length === 0 ? (
        <EmptyState icon={<Film size={22} aria-hidden />} title={t("No home videos yet")} />
      ) : null}

      {items.length > 0 && folderPath.length > 0 ? (
        <div className="flex items-center gap-2">
          <Button
            size="sm"
            variant="ghost"
            aria-label={t("Up")}
            title={t("Up")}
            onClick={() => setFolderPath((prev) => prev.slice(0, -1))}
          >
            <ArrowUp size={15} />
          </Button>
          <nav
            aria-label={t("Home video folders")}
            className="flex min-w-0 flex-wrap items-center gap-1.5 text-sm"
          >
            <button
              type="button"
              onClick={() => setFolderPath([])}
              className="text-fg-muted hover:text-fg hover:underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
            >
              {t("Home videos")}
            </button>
            {folderPath.map((segment, index) => (
              <Fragment key={`${segment}-${index}`}>
                <span className="text-fg-subtle" aria-hidden>
                  /
                </span>
                <button
                  type="button"
                  onClick={() => setFolderPath(folderPath.slice(0, index + 1))}
                  className={
                    index === folderPath.length - 1
                      ? "font-medium text-fg max-md:inline-flex max-md:min-h-10 max-md:items-center"
                      : "text-fg-muted hover:text-fg hover:underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                  }
                >
                  {segment}
                </button>
              </Fragment>
            ))}
          </nav>
        </div>
      ) : null}

      {items.length > 0 ? (
        <ul aria-label={t("Home videos")} className="divide-y divide-border">
          {subfolders.map((sub) => (
            <li key={`folder:${sub.name}`}>
              <button
                type="button"
                onClick={() => setFolderPath([...folderPath, sub.name])}
                className="flex w-full items-center gap-3 py-3.5 text-left text-sm hover:bg-surface-hover"
              >
                <Folder size={18} className="shrink-0 text-fg-muted" aria-hidden />
                <span className="min-w-0 flex-1 truncate font-medium text-fg">{sub.name}</span>
                <span className="text-xs text-fg-muted">
                  {tn(sub.count, "{count} video", "{count} videos", {
                    count: formatNumber(sub.count, 0),
                  })}
                </span>
                <ChevronRight size={16} className="shrink-0 text-fg-subtle" aria-hidden />
              </button>
            </li>
          ))}
          {filesInFolder.map((video) => {
            const { fileName } = splitRelPath(video.relPath);
            const modDate = parseTime(video.modTime);
            const meta = [
              fileName !== video.title ? fileName : null,
              video.size > 0 ? formatBytes(video.size) : null,
              modDate ? formatDate(modDate) : null,
            ]
              .filter(Boolean)
              .join(" · ");
            return (
              <li key={`file:${video.fileId}`} className="flex items-center gap-3 py-3.5 text-sm">
                <Film size={18} className="shrink-0 text-fg-muted" aria-hidden />
                <div className="min-w-0 flex-1">
                  <p className="truncate font-medium text-fg">{video.title}</p>
                  {meta ? <p className="truncate text-xs text-fg-muted">{meta}</p> : null}
                </div>
              </li>
            );
          })}
        </ul>
      ) : null}
    </div>
  );
}
