import {
  Button,
  Input,
  Table,
  TableBody,
  TableCell,
  TableRow,
  Textarea,
} from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp, Plus, Trash2 } from "lucide-react";
import { useState } from "react";
import { NumberInput } from "../../../components/fields";
import { SubtabNav } from "../../../components/layout";
import { t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import { useMediaQuery } from "../../../lib/hooks";
import type { AttachedSource } from "./CreateTitleDrawer";
import { UnmatchedFiles, type FolderSelection } from "./UnmatchedFiles";

export type EpisodeInput = {
  number: number;
  title: string;
  airDate: string;
  summary: string;
  runtimeMinutes: number;
  source?: AttachedSource;
  ids?: { imdb?: string; tmdb?: number; tvdb?: number };
};

export type SeasonInput = { number: number; title: string; episodes: EpisodeInput[] };
type Episode = EpisodeInput & { id: number; still?: File };
export type Season = Omit<SeasonInput, "episodes"> & {
  id: number;
  episodes: Episode[];
  poster?: File;
};
type Proposal = EpisodeInput & { season: number };

export function numberAfter(rows: { number: number }[]) {
  return Math.max(0, ...rows.map((row) => row.number)) + 1;
}

export function seasonPayload(seasons: Season[]): SeasonInput[] {
  return seasons.map(({ number, title, episodes }) => ({
    number,
    title,
    episodes: episodes.map(({ number, title, airDate, summary, runtimeMinutes, source, ids }) => ({
      number,
      title,
      airDate,
      summary,
      runtimeMinutes,
      source,
      ids,
    })),
  }));
}

export function hasInvalidEpisodes(seasons: Season[]) {
  return (
    seasons.length > 100 ||
    seasons.reduce((count, row) => count + row.episodes.length, 0) > 500 ||
    new Set(seasons.map((row) => row.number)).size !== seasons.length ||
    seasons.some(
      (row) =>
        row.number < 0 ||
        row.number > 999 ||
        new Set(row.episodes.map((ep) => ep.number)).size !== row.episodes.length ||
        row.episodes.some((ep) => ep.number < 1 || ep.number > 99999 || !ep.title.trim()),
    )
  );
}

function EpisodeNumber({
  label,
  value,
  max,
  min,
  onChange,
}: {
  label: string;
  value: number;
  max: number;
  min: number;
  onChange: (value: number) => void;
}) {
  return (
    <label className="grid min-w-0 gap-1 text-sm">
      {label}
      <NumberInput min={min} max={max} value={value} onChange={onChange} />
    </label>
  );
}

export function ManualEpisodes({
  seasons,
  onChange,
  nextID,
  folder,
  source,
}: {
  seasons: Season[];
  onChange: (seasons: Season[]) => void;
  nextID: () => number;
  folder?: FolderSelection;
  source?: AttachedSource;
}) {
  const compact = useMediaQuery("(max-width: 767px)");
  const [generating, setGenerating] = useState(false);
  const [preview, setPreview] = useState<Proposal[]>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [plugin, setPlugin] = useState("");
  const [paths, setPaths] = useState("");
  const fileList = paths
    .split(/\r?\n/)
    .map((ref) => ref.trim())
    .filter(Boolean);
  const updateSeason = (id: number, update: Partial<Season>) =>
    onChange(seasons.map((row) => (row.id === id ? { ...row, ...update } : row)));

  async function loadPreview(files: AttachedSource[]) {
    setBusy(true);
    setError("");
    try {
      setPreview(
        await apiFetch<Proposal[]>("/metadata/manual-episodes/preview", {
          method: "POST",
          body: JSON.stringify(files),
        }),
      );
    } catch {
      setError(t("Could not preview episodes"));
    } finally {
      setBusy(false);
    }
  }

  function addPreview() {
    if (!preview) return;
    const next = seasons.map((row) => ({ ...row, episodes: [...row.episodes] }));
    for (const { season, ...episode } of preview) {
      let row = next.find((item) => item.number === season);
      if (!row) {
        row = { number: season, title: "", id: nextID(), episodes: [] };
        next.push(row);
      }
      row.episodes.push({ ...episode, id: nextID() });
    }
    if (hasInvalidEpisodes(next)) {
      setError(t("Enter unique season and episode numbers and a title for every episode."));
      return;
    }
    onChange(next);
    setGenerating(false);
    setPreview(undefined);
    setError("");
  }

  return (
    <div className="grid gap-4">
      <SubtabNav
        ariaLabel={t("Episodes")}
        active={generating ? "files" : "episodes"}
        tabs={[
          { key: "episodes", label: t("Episodes") },
          { key: "files", label: t("Generate from files") },
        ]}
        onSelect={(key) => {
          const files = key === "files";
          if (files === generating || busy) return;
          setGenerating(files);
          setPreview(undefined);
          setError("");
        }}
        actions={
          !generating ? (
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={() =>
                onChange([
                  ...seasons,
                  { id: nextID(), number: numberAfter(seasons), title: "", episodes: [] },
                ])
              }
            >
              <Plus size={15} />
              {t("Add season")}
            </Button>
          ) : null
        }
      />
      {error ? (
        <p role="alert" className="text-sm text-danger">
          {error}
        </p>
      ) : null}
      {generating ? (
        <section className="grid gap-3 rounded-lg border border-border bg-surface p-3">
          {preview ? (
            <>
              {(() => {
                const renderPreviewRow = (row: Proposal, i: number) => {
                  const change = (patch: Partial<Proposal>) =>
                    setPreview(preview.map((item, j) => (i === j ? { ...item, ...patch } : item)));
                  return (
                    <div className="grid gap-2">
                      <p className="break-all text-xs text-fg-muted">{fileName(row.source)}</p>
                      <div className="grid grid-cols-2 gap-2 sm:grid-cols-[5rem_5rem_minmax(0,1fr)]">
                        <EpisodeNumber
                          label={t("Season")}
                          value={row.season}
                          min={0}
                          max={999}
                          onChange={(season) => change({ season })}
                        />
                        <EpisodeNumber
                          label={t("Episode")}
                          value={row.number || 0}
                          min={1}
                          max={99999}
                          onChange={(number) => change({ number })}
                        />
                        <label className="col-span-2 grid gap-1 text-sm sm:col-span-1">
                          {t("Title")}
                          <Input
                            value={row.title}
                            onChange={(e) => change({ title: e.target.value })}
                          />
                        </label>
                      </div>
                      <div className="flex flex-wrap items-end justify-between gap-2">
                        <label className="grid gap-1 text-sm">
                          {t("Air date")}
                          <Input
                            type="date"
                            value={row.airDate}
                            onChange={(e) => change({ airDate: e.target.value })}
                          />
                        </label>
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          onClick={() => setPreview(preview.filter((_, j) => i !== j))}
                        >
                          {t("Remove")}
                        </Button>
                      </div>
                    </div>
                  );
                };
                return compact ? (
                  <div
                    role="region"
                    aria-label={t("Preview episodes")}
                    className="divide-y divide-border rounded-lg border border-border bg-surface"
                  >
                    {preview.map((row, i) => (
                      <div key={row.source?.ref ?? i} className="p-3">
                        {renderPreviewRow(row, i)}
                      </div>
                    ))}
                  </div>
                ) : (
                  <Table aria-label={t("Preview episodes")}>
                    <TableBody>
                      {preview.map((row, i) => (
                        <TableRow key={row.source?.ref ?? i}>
                          <TableCell className="whitespace-normal">
                            {renderPreviewRow(row, i)}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                );
              })()}
              <div className="flex flex-wrap justify-end gap-2">
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    setPreview(undefined);
                    setError("");
                  }}
                >
                  {t("Back")}
                </Button>
                <Button type="button" size="sm" disabled={!preview.length} onClick={addPreview}>
                  {t("Add episodes")}
                </Button>
              </div>
            </>
          ) : null}
          <fieldset
            disabled={busy}
            hidden={!!preview}
            className={preview ? "hidden" : "grid gap-3"}
          >
            {source?.kind === "file" &&
            !seasons.some((row) => row.episodes.some((ep) => ep.source?.ref === source.ref)) ? (
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() => void loadPreview([source])}
              >
                {t("Use this file")}
              </Button>
            ) : null}
            <UnmatchedFiles
              attachedFiles={seasons.flatMap((row) =>
                row.episodes.flatMap((ep) => (ep.source ? [ep.source.ref] : [])),
              )}
              initialFolder={folder}
              onPreview={(files) => void loadPreview(files)}
            />
            <details className="text-sm">
              <summary className="cursor-pointer max-md:flex max-md:min-h-10 max-md:items-center">
                {t("Enter a file list")}
              </summary>
              <div className="mt-2 grid gap-2">
                <label className="grid gap-1">
                  {t("Plugin ID")}
                  <Input value={plugin} onChange={(e) => setPlugin(e.target.value)} />
                </label>
                <label className="grid gap-1">
                  {t("File paths (one per line)")}
                  <Textarea rows={4} value={paths} onChange={(e) => setPaths(e.target.value)} />
                </label>
                <Button
                  type="button"
                  size="sm"
                  className="justify-self-start"
                  disabled={!plugin.trim() || !fileList.length || fileList.length > 32}
                  onClick={() =>
                    void loadPreview(
                      fileList.map((ref) => ({ plugin: plugin.trim(), kind: "file", ref })),
                    )
                  }
                >
                  {t("Preview episodes")}
                </Button>
              </div>
            </details>
          </fieldset>
        </section>
      ) : null}
      {seasons.map((row, index) => {
        const changeEpisode = (id: number, patch: Partial<Episode>) =>
          updateSeason(row.id, {
            episodes: row.episodes.map((ep) => (ep.id === id ? { ...ep, ...patch } : ep)),
          });
        return (
          <section
            key={row.id}
            className={
              generating ? "hidden" : "grid gap-3 rounded-lg border border-border bg-surface p-3"
            }
          >
            <div className="grid grid-cols-[4.5rem_minmax(0,1fr)] items-end gap-2 sm:grid-cols-[5rem_minmax(0,1fr)_auto]">
              <EpisodeNumber
                label={t("Season")}
                value={row.number}
                min={0}
                max={999}
                onChange={(number) => updateSeason(row.id, { number })}
              />
              <label className="grid min-w-0 gap-1 text-sm">
                {t("Title")}
                <Input
                  value={row.title}
                  onChange={(e) => updateSeason(row.id, { title: e.target.value })}
                />
              </label>
              <RowActions
                remove={() => onChange(seasons.filter((item) => item.id !== row.id))}
                up={index > 0 ? () => onChange(moveNumber(seasons, index, -1)) : undefined}
                down={
                  index + 1 < seasons.length
                    ? () => onChange(moveNumber(seasons, index, 1))
                    : undefined
                }
              />
            </div>
            <label className="grid min-w-0 gap-1 text-sm">
              {t("Poster")}
              <Input
                type="file"
                accept="image/jpeg,image/png,image/webp"
                onChange={(e) => updateSeason(row.id, { poster: e.target.files?.[0] })}
              />
            </label>
            {row.episodes.length
              ? (() => {
                  const renderEpisodeRow = (episode: Episode, i: number) => (
                    <div className="grid gap-2">
                      <div className="grid grid-cols-[4.5rem_minmax(0,1fr)] items-end gap-2 sm:grid-cols-[5rem_minmax(0,1fr)_auto]">
                        <EpisodeNumber
                          label={t("Episode")}
                          value={episode.number}
                          min={1}
                          max={99999}
                          onChange={(number) => changeEpisode(episode.id, { number })}
                        />
                        <label className="grid min-w-0 gap-1 text-sm">
                          {t("Title")}
                          <Input
                            value={episode.title}
                            maxLength={300}
                            onChange={(e) => changeEpisode(episode.id, { title: e.target.value })}
                          />
                        </label>
                        <RowActions
                          remove={() =>
                            updateSeason(row.id, {
                              episodes: row.episodes.filter((ep) => ep.id !== episode.id),
                            })
                          }
                          up={
                            i > 0
                              ? () =>
                                  updateSeason(row.id, {
                                    episodes: moveNumber(row.episodes, i, -1),
                                  })
                              : undefined
                          }
                          down={
                            i + 1 < row.episodes.length
                              ? () =>
                                  updateSeason(row.id, {
                                    episodes: moveNumber(row.episodes, i, 1),
                                  })
                              : undefined
                          }
                        />
                      </div>
                      {episode.source ? (
                        <p className="break-all text-xs text-fg-muted">
                          {fileName(episode.source)}
                        </p>
                      ) : null}
                      <details className="text-sm">
                        <summary className="cursor-pointer py-1 text-fg-muted max-md:flex max-md:min-h-10 max-md:items-center">
                          {t("Details")}
                        </summary>
                        <div className="grid gap-2 sm:grid-cols-2">
                          <label className="grid gap-1">
                            {t("Air date")}
                            <Input
                              type="date"
                              value={episode.airDate}
                              onChange={(e) =>
                                changeEpisode(episode.id, { airDate: e.target.value })
                              }
                            />
                          </label>
                          <EpisodeNumber
                            label={t("Runtime (minutes)")}
                            value={episode.runtimeMinutes}
                            min={0}
                            max={14400}
                            onChange={(runtimeMinutes) =>
                              changeEpisode(episode.id, { runtimeMinutes })
                            }
                          />
                          <label className="grid gap-1 sm:col-span-2">
                            {t("Overview")}
                            <Textarea
                              value={episode.summary}
                              maxLength={16000}
                              onChange={(e) =>
                                changeEpisode(episode.id, { summary: e.target.value })
                              }
                            />
                          </label>
                          <label className="grid min-w-0 gap-1 sm:col-span-2">
                            {t("Still image")}
                            <Input
                              type="file"
                              accept="image/jpeg,image/png,image/webp"
                              onChange={(e) =>
                                changeEpisode(episode.id, { still: e.target.files?.[0] })
                              }
                            />
                          </label>
                        </div>
                      </details>
                    </div>
                  );
                  return compact ? (
                    <div
                      role="region"
                      aria-label={t("Episodes")}
                      className="divide-y divide-border rounded-lg border border-border bg-surface"
                    >
                      {row.episodes.map((episode, i) => (
                        <div key={episode.id} className="p-3">
                          {renderEpisodeRow(episode, i)}
                        </div>
                      ))}
                    </div>
                  ) : (
                    <Table aria-label={t("Episodes")}>
                      <TableBody>
                        {row.episodes.map((episode, i) => (
                          <TableRow key={episode.id}>
                            <TableCell className="whitespace-normal">
                              {renderEpisodeRow(episode, i)}
                            </TableCell>
                          </TableRow>
                        ))}
                      </TableBody>
                    </Table>
                  );
                })()
              : null}
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="justify-self-start"
              onClick={() =>
                updateSeason(row.id, {
                  episodes: [
                    ...row.episodes,
                    {
                      id: nextID(),
                      number: numberAfter(row.episodes),
                      title: "",
                      runtimeMinutes: 0,
                      summary: "",
                      airDate: "",
                    },
                  ],
                })
              }
            >
              <Plus size={15} />
              {t("Add episode")}
            </Button>
          </section>
        );
      })}
    </div>
  );
}

function fileName(source?: AttachedSource) {
  return source?.ref.split(/[\\/]/).at(-1);
}

function moveNumber<T extends { number: number }>(rows: T[], index: number, by: number) {
  const result = [...rows];
  const from = rows[index]!;
  const to = rows[index + by]!;
  result[index] = { ...to, number: from.number };
  result[index + by] = { ...from, number: to.number };
  return result;
}

function RowActions({
  remove,
  up,
  down,
}: {
  remove: () => void;
  up?: () => void;
  down?: () => void;
}) {
  return (
    <div className="col-span-2 flex justify-end sm:col-span-1">
      {up ? (
        <Button type="button" size="icon" variant="ghost" aria-label={t("Move up")} onClick={up}>
          <ArrowUp size={14} />
        </Button>
      ) : null}
      {down ? (
        <Button
          type="button"
          size="icon"
          variant="ghost"
          aria-label={t("Move down")}
          onClick={down}
        >
          <ArrowDown size={14} />
        </Button>
      ) : null}
      <Button type="button" size="icon" variant="ghost" aria-label={t("Remove")} onClick={remove}>
        <Trash2 size={14} />
      </Button>
    </div>
  );
}
