import { Button, EmptyState, Input, Label, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import {
  ArrowUp,
  CheckCircle2,
  ChevronRight,
  Film,
  Folder,
  FolderOpen,
  Plus,
  RefreshCw,
  Search,
  Trash2,
  Video,
} from "lucide-react";
import { Fragment, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { TitleSearch } from "../../components/pickers";
import { PosterCard } from "../../components/Poster";
import { LevelBadge } from "../../components/status";
import { t, tn } from "../../i18n";
import { ApiError, errorMessage } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { formatBytes, formatDate, formatNumber, parseTime, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { titlePosterURL, useTitle } from "../../lib/titles";
import { FolderPickerDrawer } from "./LocalFoldersDrawer";
import {
  localFoldersApi,
  plainOfflineReason,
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

function CandidateGuessCard({
  candidate,
  disabled,
  onPick,
}: {
  candidate: LocalCandidate;
  disabled: boolean;
  onPick: () => void;
}) {
  const key = candidateRatingKey(candidate);
  const detail = useTitle(key);
  const title = candidate.title || detail?.title || t("Untitled");
  const year = candidate.year || detail?.year;
  const isShow = candidate.kind === "episode" || candidate.kind === "show";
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
    <div className="w-28 shrink-0 sm:w-32">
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

function folderScanLabel(root: LocalFolderRoot): string {
  const progress = root.progress;
  if (progress?.phase === "walking") return t("Looking for files…");
  if (progress?.phase === "matching" || progress?.phase === "probing") {
    if (progress.total > 0) {
      const counts = {
        done: formatNumber(progress.done, 0),
        total: formatNumber(progress.total, 0),
      };
      return progress.phase === "matching"
        ? t("Matching titles · {done} / {total} folders", counts)
        : t("Checking file details · {done} / {total}", counts);
    }
    return progress.phase === "matching" ? t("Matching titles…") : t("Checking file details…");
  }
  const finished = parseTime(root.lastScanFinished);
  const started = parseTime(root.lastScanStarted);
  // Older responses only have timestamps. A current response explicitly
  // reports idle when a job ends, even if it was interrupted.
  if (root.progress === undefined && started && (!finished || started > finished)) {
    return t("Scanning…");
  }
  return finished ? t("Last scan {time}", { time: relativeTime(finished) }) : t("Not scanned yet");
}

/** Primary tab of a Local folders library: its folders as one list. */
export function LocalFoldersTab({
  libraryId,
  roots,
  loading,
  error,
  addingFolder,
  onCloseAddFolder,
  onOpenAddFolder,
  onReload,
}: {
  libraryId: number;
  roots: LocalFolderRoot[];
  loading: boolean;
  error: unknown;
  addingFolder: boolean;
  onCloseAddFolder: () => void;
  onOpenAddFolder: () => void;
  onReload: () => Promise<void>;
}) {
  const navigate = useNavigate();
  const [busyId, setBusyId] = useState<number | null>(null);
  const [editingRoot, setEditingRoot] = useState<LocalFolderRoot | null>(null);

  const rescan = async (root: LocalFolderRoot) => {
    setBusyId(root.id);
    try {
      await localFoldersApi.rescanRoot(root.id);
      toast.success(t("Rescan started"));
      await onReload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusyId(null);
    }
  };

  const confirmRemove = async (root: LocalFolderRoot) => {
    const ok = await confirmDialog({
      title: t("Remove folder?"),
      message: t("Remove {path} from this library? Your files on disk are never touched.", {
        path: root.path,
      }),
      confirmLabel: t("Remove folder"),
      cancelLabel: t("Cancel"),
      tone: "danger",
    });
    if (!ok) return;
    setBusyId(root.id);
    try {
      await localFoldersApi.removeRoot(root.id);
      toast.success(t("Folder removed"));
      await onReload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusyId(null);
    }
  };

  return (
    <div className="app-scroll min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto max-w-5xl px-4 pb-6 pt-4 sm:px-5 lg:px-7">
        {error ? <ErrorPanel error={error} onRetry={() => void onReload()} /> : null}
        {loading && roots.length === 0 ? <LoadingRows rows={3} /> : null}
        {!loading && !error && roots.length === 0 ? (
          <EmptyState
            icon={<FolderOpen size={22} aria-hidden />}
            title={t("No folders yet")}
            action={
              <Button size="sm" onClick={onOpenAddFolder}>
                <Plus size={14} /> {t("Add folder")}
              </Button>
            }
          />
        ) : null}
        {roots.length > 0 ? (
          <ul
            aria-label={t("Library folders")}
            className="divide-y divide-border rounded-xl border border-border bg-surface"
          >
            {roots.map((root) => {
              const rowBusy = busyId === root.id;
              return (
                <li
                  key={root.id}
                  className="flex flex-col gap-3 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:px-5"
                >
                  <div className="min-w-0 flex-1 space-y-1.5">
                    <div className="flex flex-wrap items-center gap-2.5">
                      {root.online ? (
                        <FolderOpen size={18} className="shrink-0 text-fg-muted" aria-hidden />
                      ) : (
                        <Folder size={18} className="shrink-0 text-warning" aria-hidden />
                      )}
                      <span className="break-all font-medium text-fg">{root.path}</span>
                      <LevelBadge
                        level={root.online ? "ok" : "warn"}
                        label={root.online ? t("Online") : t("Offline")}
                      />
                    </div>
                    {!root.online ? (
                      <p className="text-sm text-warning">
                        {plainOfflineReason(root.offlineReason)}
                      </p>
                    ) : null}
                    <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-fg-muted">
                      <span className={root.progress ? "font-medium text-fg" : ""}>
                        {folderScanLabel(root)}
                      </span>
                      <span aria-hidden>·</span>
                      <span>
                        {tn(root.fileCount, "{count} file", "{count} files", {
                          count: formatNumber(root.fileCount, 0),
                        })}
                      </span>
                      <span aria-hidden>·</span>
                      {root.needsLookCount > 0 ? (
                        <button
                          type="button"
                          onClick={() => navigate(`/libraries/${libraryId}/needs-look`)}
                          className="font-medium text-primary hover:underline"
                        >
                          {tn(root.needsLookCount, "{count} needs a look", "{count} need a look", {
                            count: formatNumber(root.needsLookCount, 0),
                          })}
                        </button>
                      ) : (
                        <span>
                          {tn(0, "{count} needs a look", "{count} need a look", {
                            count: formatNumber(0, 0),
                          })}
                        </span>
                      )}
                      <span aria-hidden>·</span>
                      <span className={root.unreadableCount > 0 ? "font-medium text-warning" : ""}>
                        {tn(
                          root.unreadableCount,
                          "{count} unreadable file",
                          "{count} unreadable files",
                          { count: formatNumber(root.unreadableCount, 0) },
                        )}
                      </span>
                    </div>
                  </div>
                  <div className="flex shrink-0 flex-wrap items-center gap-2">
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={rowBusy}
                      onClick={() => void rescan(root)}
                    >
                      <RefreshCw size={13} className={rowBusy ? "animate-spin" : ""} />
                      {t("Rescan")}
                    </Button>
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={rowBusy}
                      onClick={() => setEditingRoot(root)}
                    >
                      {t("Change folder")}
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={rowBusy}
                      className="text-danger hover:text-danger"
                      onClick={() => void confirmRemove(root)}
                    >
                      <Trash2 size={13} />
                      {t("Remove")}
                    </Button>
                  </div>
                </li>
              );
            })}
          </ul>
        ) : null}
      </div>

      <FolderPickerDrawer
        open={addingFolder}
        title={t("Add folder")}
        submitLabel={t("Add folder")}
        onClose={onCloseAddFolder}
        onSave={async (path) => {
          const root = await localFoldersApi.createRoot(libraryId, path);
          void localFoldersApi.rescanRoot(root.id).catch(() => {});
          toast.success(t("Folder added"));
          await onReload();
        }}
      />

      <FolderPickerDrawer
        open={editingRoot !== null}
        title={t("Change folder")}
        initialPath={editingRoot?.path ?? ""}
        submitLabel={t("Save folder")}
        onClose={() => setEditingRoot(null)}
        onSave={async (path) => {
          if (!editingRoot) return;
          const updated = await localFoldersApi.editRoot(editingRoot.id, path);
          void localFoldersApi.rescanRoot(updated.id).catch(() => {});
          toast.success(t("Folder updated"));
          await onReload();
        }}
      />
    </div>
  );
}

/** Sub-tab: files below the confidence bar that need one click from the owner. */
export function LocalNeedsLookTab({
  libraryId,
  roots,
  onResolved,
}: {
  libraryId: number;
  roots: LocalFolderRoot[];
  onResolved: () => Promise<void>;
}) {
  const queue = useAsync(
    (signal) => localFoldersApi.needsLook(libraryId, 100, signal),
    [libraryId],
  );
  const [busyFileId, setBusyFileId] = useState<number | null>(null);
  const [searchingFileId, setSearchingFileId] = useState<number | null>(null);

  const [episodeEdits, setEpisodeEdits] = useState<
    Record<number, { season: string; episodes: string }>
  >({});

  const rootById = useMemo(() => new Map(roots.map((r) => [r.id, r])), [roots]);
  const items = queue.data ?? [];

  const resolve = async (
    item: NeedsLookItem,
    action:
      | { type: "candidate"; candidate: LocalCandidate }
      | { type: "search"; card: TitleCard }
      | { type: "personal" }
      | { type: "ignored" },
  ) => {
    const edit = episodeEdits[item.fileId];
    const editedSeason = Number(edit?.season);
    const coordinates = edit
      ? {
          season:
            edit.season.trim() && Number.isSafeInteger(editedSeason) ? editedSeason : undefined,
          episodes: edit.episodes.split(",").map((number) => {
            const episode = Number(number.trim());
            return Number.isSafeInteger(episode) ? episode : 0;
          }),
        }
      : { season: item.season, episodes: item.episodes };
    setBusyFileId(item.fileId);
    try {
      if (action.type === "personal") {
        await localFoldersApi.resolveNeedsLook(item.fileId, { kind: "personal" });
        toast.success(t("Moved to Home videos"));
      } else if (action.type === "ignored") {
        await localFoldersApi.resolveNeedsLook(item.fileId, { kind: "ignored" });
        toast.success(t("File ignored"));
      } else if (action.type === "candidate") {
        const isEp =
          action.candidate.kind === "episode" ||
          action.candidate.kind === "show" ||
          action.candidate.kind === "tv" ||
          item.matchKind === "episode";
        const kind = isEp ? "episode" : "movie";
        await localFoldersApi.resolveNeedsLook(item.fileId, {
          kind,
          candidate: { ...action.candidate, kind },
          ...(isEp ? coordinates : {}),
        });
        toast.success(
          t("Matched to {title}", { title: action.candidate.title || t("selected title") }),
        );
      } else {
        const tmdb = tmdbFromTitleCard(action.card);
        if (!tmdb) {
          toast.error(t("Could not determine catalogue ID for that title"));
          return;
        }
        const isEp = action.card.type === "show" || action.card.type === "episode";
        const kind = isEp ? "episode" : "movie";
        await localFoldersApi.resolveNeedsLook(item.fileId, {
          kind,
          candidate: {
            tmdb,
            title: action.card.title,
            year: action.card.year,
            kind,
          },
          ...(isEp ? coordinates : {}),
        });
        toast.success(t("Matched to {title}", { title: action.card.title }));
      }
      setSearchingFileId((cur) => (cur === item.fileId ? null : cur));
      await Promise.all([queue.reload(), onResolved()]);
    } catch (e) {
      if (e instanceof ApiError && e.code === "invalid_episode_mapping") {
        setEpisodeEdits((current) =>
          current[item.fileId]
            ? current
            : { ...current, [item.fileId]: { season: "", episodes: "" } },
        );
        toast.error(t("Enter a season and one or more episode numbers."));
      } else {
        toast.error(errorMessage(e));
      }
    } finally {
      setBusyFileId(null);
    }
  };

  return (
    <div className="app-scroll min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto max-w-5xl px-4 pb-6 pt-4 sm:px-5 lg:px-7">
        {queue.error ? (
          <ErrorPanel error={queue.error} onRetry={() => void queue.reload()} />
        ) : null}
        {queue.loading && !queue.data ? <LoadingRows rows={3} /> : null}
        {!queue.loading && !queue.error && items.length === 0 ? (
          <EmptyState
            icon={<CheckCircle2 size={22} aria-hidden />}
            title={t("Nothing needs a look")}
          />
        ) : null}
        {items.length > 0 ? (
          <ul
            aria-label={t("Files needing a look")}
            className="divide-y divide-border rounded-xl border border-border bg-surface"
          >
            {items.map((item) => {
              const { folder, fileName } = splitRelPath(item.relPath);
              const root = rootById.get(item.rootId);
              const folderDisplay =
                [root?.path, folder].filter(Boolean).join("/") || t("Root folder");
              const topGuesses = (item.candidates ?? []).slice(0, 3);
              const busy = busyFileId === item.fileId;
              const searching = searchingFileId === item.fileId;
              const edit = episodeEdits[item.fileId];

              return (
                <li key={item.fileId} className="space-y-4 px-4 py-4 sm:px-5 sm:py-5">
                  <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
                    <div className="min-w-0 flex-1 space-y-1">
                      <p className="break-all font-medium text-fg">{fileName}</p>
                      <p className="break-all text-xs text-fg-muted">
                        {folderDisplay}
                        {item.size > 0 ? ` · ${formatBytes(item.size)}` : ""}
                      </p>
                    </div>
                    <div className="flex shrink-0 flex-wrap items-center gap-2">
                      <Button
                        size="sm"
                        variant={searching ? "secondary" : "outline"}
                        disabled={busy}
                        onClick={() => setSearchingFileId(searching ? null : item.fileId)}
                      >
                        <Search size={13} />
                        {t("Search for it")}
                      </Button>
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={busy}
                        onClick={() => void resolve(item, { type: "personal" })}
                      >
                        <Video size={13} />
                        {t("It's a home video")}
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        disabled={busy}
                        onClick={() => void resolve(item, { type: "ignored" })}
                      >
                        {t("Ignore")}
                      </Button>
                    </div>
                  </div>

                  {edit ? (
                    <div className="flex flex-wrap gap-3">
                      <div className="grid gap-1">
                        <Label htmlFor={`local-season-${item.fileId}`}>{t("Season")}</Label>
                        <Input
                          id={`local-season-${item.fileId}`}
                          className="w-24"
                          type="number"
                          min={0}
                          inputMode="numeric"
                          value={edit.season}
                          onChange={(event) =>
                            setEpisodeEdits((current) => ({
                              ...current,
                              [item.fileId]: { ...edit, season: event.target.value },
                            }))
                          }
                        />
                      </div>
                      <div className="grid gap-1">
                        <Label htmlFor={`local-episodes-${item.fileId}`}>{t("Episodes")}</Label>
                        <Input
                          id={`local-episodes-${item.fileId}`}
                          className="w-36"
                          placeholder="1, 2"
                          value={edit.episodes}
                          onChange={(event) =>
                            setEpisodeEdits((current) => ({
                              ...current,
                              [item.fileId]: { ...edit, episodes: event.target.value },
                            }))
                          }
                        />
                      </div>
                    </div>
                  ) : null}

                  {topGuesses.length > 0 ? (
                    <div className="flex flex-wrap gap-3">
                      {topGuesses.map((cand, idx) => (
                        <CandidateGuessCard
                          key={`${cand.tmdb ?? cand.imdb ?? cand.title ?? idx}-${idx}`}
                          candidate={cand}
                          disabled={busy}
                          onPick={() => void resolve(item, { type: "candidate", candidate: cand })}
                        />
                      ))}
                    </div>
                  ) : (
                    <p className="text-xs text-fg-muted">{t("No close catalogue guesses.")}</p>
                  )}

                  {searching ? (
                    <div className="max-w-xl rounded-lg border border-border bg-bg-subtle p-3">
                      <TitleSearch
                        action="select"
                        includeUnbrowsable
                        showMediaType
                        disabled={busy}
                        label={t("Search catalogue for {file}", { file: fileName })}
                        placeholder={t("Search movies and TV shows…")}
                        onPick={(card) => void resolve(item, { type: "search", card })}
                      />
                    </div>
                  ) : null}
                </li>
              );
            })}
          </ul>
        ) : null}
      </div>
    </div>
  );
}

/** Sub-tab: Home videos (personal items), browsable by folder in a single list. */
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
    <div className="app-scroll min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto max-w-5xl space-y-3 px-4 pb-6 pt-4 sm:px-5 lg:px-7">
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
                className="text-fg-muted hover:text-fg hover:underline"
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
                        ? "font-medium text-fg"
                        : "text-fg-muted hover:text-fg hover:underline"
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
          <ul
            aria-label={t("Home videos")}
            className="divide-y divide-border rounded-xl border border-border bg-surface"
          >
            {subfolders.map((sub) => (
              <li key={`folder:${sub.name}`}>
                <button
                  type="button"
                  onClick={() => setFolderPath([...folderPath, sub.name])}
                  className="flex w-full items-center gap-3 px-4 py-3.5 text-left text-sm hover:bg-surface-hover sm:px-5"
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
                <li
                  key={`file:${video.fileId}`}
                  className="flex items-center gap-3 px-4 py-3.5 text-sm sm:px-5"
                >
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
    </div>
  );
}
