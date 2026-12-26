import {
  Alert,
  AlertDescription,
  Button,
  Input,
  Select,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useMemo, useState, type FormEvent } from "react";
import { Drawer } from "../../../components/Drawer";
import { t } from "../../../i18n";
import { errorMessage } from "../../../lib/api";
import type { TitleDetail } from "../../../lib/contract";
import { formatBytes } from "../../../lib/format";
import { useAsync } from "../../../lib/hooks";
import { releaseConsole } from "../../../lib/releases";
import { shortCode, titleScheduleApi, type ShowSchedule } from "./titleSchedule";

export interface AddNzbTarget {
  key: string;
  label: string;
}

interface EpisodeChoice {
  key: string;
  season: number;
  episode: number;
  optionLabel: string;
  toastLabel: string;
}

interface SeasonChoice {
  season: number;
  seasonKey?: string;
}

function sortSeasons<T extends { season: number }>(rows: T[]): T[] {
  return [...rows].sort((a, b) => (a.season === 0 ? 1 : b.season === 0 ? -1 : a.season - b.season));
}

export function AddNzbDrawer({
  title,
  schedule,
  target,
  defaultEpisodeKey,
  onClose,
  onAdded,
}: {
  title: TitleDetail;
  schedule?: ShowSchedule | null;
  target?: AddNzbTarget;
  defaultEpisodeKey?: string | null;
  onClose: () => void;
  onAdded: (key: string) => void;
}) {
  const fileId = useId();
  const isShowPicker = title.type === "show" && !target;
  const hasScheduleSeasons = Boolean(schedule?.seasons?.length);

  const fallbackSeasons = useAsync(
    (signal) =>
      isShowPicker && !hasScheduleSeasons
        ? releaseConsole.children(title.key, signal)
        : Promise.resolve([]),
    [title.key, isShowPicker, hasScheduleSeasons],
  );

  const seasons: SeasonChoice[] = useMemo(() => {
    if (!isShowPicker) return [];
    if (hasScheduleSeasons) {
      return sortSeasons((schedule?.seasons ?? []).map((s) => ({ season: s.season })));
    }
    return sortSeasons(
      (fallbackSeasons.data ?? [])
        .filter((c) => c.type === "season" && c.season != null)
        .map((c) => ({ season: c.season!, seasonKey: c.key })),
    );
  }, [isShowPicker, hasScheduleSeasons, schedule?.seasons, fallbackSeasons.data]);

  const initialSeason = useMemo(() => {
    if (!isShowPicker || !seasons.length) return null;
    if (defaultEpisodeKey) {
      const known = [
        ...(schedule?.episodes ?? []),
        ...(schedule?.last ? [schedule.last] : []),
        ...(schedule?.next ? [schedule.next] : []),
      ].find((e) => e.key === defaultEpisodeKey);
      if (known && seasons.some((s) => s.season === known.season)) return known.season;
    }
    const preferred = schedule?.last?.season ?? schedule?.next?.season;
    if (preferred != null && seasons.some((s) => s.season === preferred)) return preferred;
    return seasons[0]!.season;
  }, [isShowPicker, seasons, defaultEpisodeKey, schedule]);

  const [pickedSeason, setPickedSeason] = useState<number | null>(null);
  const activeSeason =
    pickedSeason != null && seasons.some((s) => s.season === pickedSeason)
      ? pickedSeason
      : initialSeason;
  const activeSeasonChoice = seasons.find((s) => s.season === activeSeason);

  const episodesState = useAsync<EpisodeChoice[]>(
    async (signal) => {
      if (!isShowPicker || activeSeason == null) return [];
      if (hasScheduleSeasons) {
        const rows = await titleScheduleApi.season(title.key, activeSeason, signal);
        return rows.map((e) => {
          const code = shortCode(e);
          return {
            key: e.key,
            season: e.season,
            episode: e.episode,
            optionLabel: `${code} · ${e.title}`,
            toastLabel: `${title.title} ${code}`,
          };
        });
      }
      if (!activeSeasonChoice?.seasonKey) return [];
      const rows = await releaseConsole.children(activeSeasonChoice.seasonKey, signal);
      return rows
        .filter((c) => c.type === "episode" && c.episode != null)
        .map((c) => {
          const code = shortCode({ season: activeSeason, episode: c.episode! });
          return {
            key: c.key,
            season: activeSeason,
            episode: c.episode!,
            optionLabel: `${code} · ${c.title}`,
            toastLabel: `${title.title} ${code}`,
          };
        });
    },
    [
      title.key,
      title.title,
      isShowPicker,
      hasScheduleSeasons,
      activeSeason,
      activeSeasonChoice?.seasonKey,
    ],
  );

  const episodes = episodesState.data ?? [];
  const [pickedEpisodeKey, setPickedEpisodeKey] = useState<string>("");

  useEffect(() => {
    if (!isShowPicker || !episodes.length) return;
    if (pickedEpisodeKey && episodes.some((e) => e.key === pickedEpisodeKey)) return;
    if (defaultEpisodeKey && episodes.some((e) => e.key === defaultEpisodeKey)) {
      setPickedEpisodeKey(defaultEpisodeKey);
      return;
    }
    if (schedule?.last?.key && episodes.some((e) => e.key === schedule.last!.key)) {
      setPickedEpisodeKey(schedule.last.key);
      return;
    }
    setPickedEpisodeKey(episodes[0]!.key);
  }, [isShowPicker, episodes, pickedEpisodeKey, defaultEpisodeKey, schedule?.last]);

  const selectedEpisode = episodes.find((e) => e.key === pickedEpisodeKey) ?? episodes[0];
  const resolvedKey = target ? target.key : (selectedEpisode?.key ?? "");
  const resolvedLabel = target ? target.label : (selectedEpisode?.toastLabel ?? title.title);

  const [file, setFile] = useState<File | null>(null);
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (!file || !resolvedKey || busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await releaseConsole.addNzb(resolvedKey, file, name.trim() || undefined);
      toast.success(
        res.duplicate
          ? t("NZB already saved for {title}", { title: resolvedLabel })
          : t("NZB added for {title}", { title: resolvedLabel }),
      );
      onAdded(resolvedKey);
      onClose();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open
      title={t("Add NZB")}
      size="md"
      onClose={() => {
        if (!busy) onClose();
      }}
      footer={
        <div className="flex w-full flex-wrap justify-end gap-2">
          <Button variant="outline" disabled={busy} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button type="submit" form="add-nzb-form" disabled={busy || !file || !resolvedKey}>
            {busy ? t("Adding…") : t("Add NZB")}
          </Button>
        </div>
      }
    >
      <form id="add-nzb-form" onSubmit={(e) => void submit(e)} className="grid gap-4">
        <p className="m-0 text-sm text-fg-muted">
          {t(
            "Upload an NZB file you already have. Ether saves it in its NZB library and considers it when picking a release to play.",
          )}
        </p>

        {target ? (
          <div className="rounded-md border border-border bg-elevated/50 px-3 py-2 text-sm font-medium">
            {target.label}
          </div>
        ) : isShowPicker ? (
          fallbackSeasons.loading ? (
            <div className="py-4">
              <Spinner size={16} label={t("Loading seasons")} />
            </div>
          ) : !seasons.length ? (
            <p className="m-0 text-sm text-fg-muted">{t("No episodes available yet.")}</p>
          ) : (
            <div className="grid gap-3 sm:grid-cols-2">
              <label className="grid gap-1 text-sm font-medium">
                {t("Season")}
                <Select
                  searchable={false}
                  disabled={busy}
                  value={activeSeason != null ? String(activeSeason) : ""}
                  onChange={(e) => {
                    setPickedSeason(Number(e.target.value));
                    setPickedEpisodeKey("");
                  }}
                >
                  {seasons.map((s) => (
                    <option key={s.season} value={String(s.season)}>
                      {s.season === 0 ? t("Specials") : t("Season {number}", { number: s.season })}
                    </option>
                  ))}
                </Select>
              </label>
              <label className="grid gap-1 text-sm font-medium">
                {t("Episode")}
                <Select
                  searchable={false}
                  disabled={busy || episodesState.loading || !episodes.length}
                  value={selectedEpisode?.key ?? ""}
                  onChange={(e) => setPickedEpisodeKey(e.target.value)}
                >
                  {episodes.map((ep) => (
                    <option key={ep.key} value={ep.key}>
                      {ep.optionLabel}
                    </option>
                  ))}
                </Select>
              </label>
            </div>
          )
        ) : null}

        <label htmlFor={fileId} className="grid gap-1 text-sm font-medium">
          {t("NZB file")}
          <Input
            id={fileId}
            type="file"
            disabled={busy}
            accept=".nzb,application/x-nzb,application/xml,text/xml"
            onChange={(e) => {
              setFile(e.target.files?.[0] ?? null);
              setError(null);
            }}
          />
          {file ? (
            <span className="text-xs font-normal text-fg-muted">
              {file.name} · {formatBytes(file.size)}
            </span>
          ) : null}
        </label>

        <label className="grid gap-1 text-sm font-medium">
          {t("Release name (optional)")}
          <Input
            disabled={busy}
            value={name}
            placeholder={t("Defaults to the file name")}
            onChange={(e) => setName(e.target.value)}
          />
          <span className="text-xs font-normal text-fg-muted">
            {t("Helpful when the NZB file has a scrambled name.")}
          </span>
        </label>

        {error ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{errorMessage(error)}</AlertDescription>
          </Alert>
        ) : null}
      </form>
    </Drawer>
  );
}
