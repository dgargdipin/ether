import { Button, Select } from "@braedonsaunders/appkit-ui";
import { Pin as PinIcon } from "lucide-react";
import { useId, useState } from "react";
import { ErrorPanel } from "../../components/feedback";
import { Field } from "../../components/fields";
import { TitleSearch } from "../../components/pickers";
import { t } from "../../i18n";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { releaseConsole, type ChildTitle } from "../../lib/releases";
import { SeasonPinDrawer } from "./SeasonPinDrawer";

const pad = (n: number | undefined) => String(n ?? 0).padStart(2, "0");

/** Pick a movie, or a show then a season then an episode. */
export function TitlePicker({
  onPick,
  onPinsChanged,
  onPickPack,
  selectedKey,
}: {
  onPick: (key: string, name: string, media?: "movie" | "tv") => void;
  onPinsChanged?: () => void;
  onPickPack?: (key: string, name: string) => void;
  selectedKey?: string;
}) {
  const id = useId();
  const [show, setShow] = useState<TitleCard | null>(null);
  const [season, setSeason] = useState("");
  const [pinningSeason, setPinningSeason] = useState(false);
  const seasons = useAsync(
    async (signal) =>
      show && { key: show.key, items: await releaseConsole.children(show.key, signal) },
    [show?.key],
  );
  const episodes = useAsync(
    async (signal) =>
      season ? { key: season, items: await releaseConsole.children(season, signal) } : null,
    [season],
  );
  const seasonItems = seasons.data?.key === show?.key ? seasons.data?.items : undefined;
  const episodeItems = episodes.data?.key === season ? episodes.data.items : undefined;
  const seasonList = (seasonItems ?? []).filter((s) => s.type !== "episode");
  const episodeList = episodeItems ?? [];

  const pickPack = (series: TitleCard, selectedSeason?: ChildTitle) => {
    const seriesName = series.year ? `${series.title} (${series.year})` : series.title;
    if (!selectedSeason) {
      onPickPack?.(series.key, seriesName);
      return;
    }
    const seasonName = selectedSeason.title || t("Season {n}", { n: selectedSeason.season ?? 0 });
    onPickPack?.(selectedSeason.key, `${seriesName} · ${seasonName}`);
  };

  return (
    <div className="space-y-3">
      <TitleSearch
        placeholder={t("Find a movie or show…")}
        clearOnPick={Boolean(onPickPack)}
        onPick={(title) => {
          setSeason("");
          if (title.type === "show") {
            setShow(title);
            if (onPickPack) pickPack(title);
            return;
          }
          setShow(null);
          onPick(title.key, title.year ? `${title.title} (${title.year})` : title.title, "movie");
        }}
      />
      {show ? (
        <div
          className="flex flex-wrap items-end gap-3"
          role="group"
          aria-label={onPickPack ? t("Override scope") : t("Episode")}
        >
          {onPickPack ? null : <p className="w-full text-sm font-medium text-fg">{show.title}</p>}
          <Field label={t("Season")} htmlFor={`${id}-season`} className="w-full sm:w-48">
            <Select
              id={`${id}-season`}
              aria-label={t("Season")}
              value={season}
              onChange={(e) => {
                const key = e.target.value;
                setSeason(key);
                if (onPickPack)
                  pickPack(
                    show,
                    seasonList.find((entry) => entry.key === key),
                  );
              }}
              disabled={!seasonItems}
            >
              <option value="">
                {onPickPack ? t("Entire show") : seasonItems ? t("Choose a season") : t("Loading…")}
              </option>
              {seasonList.map((s: ChildTitle) => (
                <option key={s.key} value={s.key}>
                  {s.title || t("Season {n}", { n: s.season ?? 0 })}
                </option>
              ))}
            </Select>
          </Field>
          <Field
            label={t("Episode")}
            htmlFor={`${id}-episode`}
            className="w-full sm:w-auto sm:min-w-64 sm:flex-1"
          >
            <Select
              id={`${id}-episode`}
              aria-label={t("Episode")}
              value={
                onPickPack && episodeList.some((ep) => ep.key === selectedKey) ? selectedKey : ""
              }
              disabled={!season || !episodeItems}
              onChange={(e) => {
                const ep = episodeList.find((x) => x.key === e.target.value);
                if (ep)
                  onPick(
                    ep.key,
                    `${show.title} S${pad(ep.season)}E${pad(ep.episode)}${ep.title ? ` · ${ep.title}` : ""}`,
                    "tv",
                  );
                else if (onPickPack)
                  pickPack(
                    show,
                    seasonList.find((entry) => entry.key === season),
                  );
              }}
            >
              <option value="">
                {onPickPack && season ? t("Entire season") : t("Choose an episode")}
              </option>
              {episodeList.map((ep) => (
                <option key={ep.key} value={ep.key}>
                  {ep.pinned
                    ? t("{episode} (pinned)", { episode: `E${pad(ep.episode)} ${ep.title}` })
                    : `E${pad(ep.episode)} ${ep.title}`}
                </option>
              ))}
            </Select>
          </Field>
          {season && !onPickPack ? (
            <Button
              variant="outline"
              onClick={() => setPinningSeason(true)}
              disabled={!episodeItems || episodeList.length === 0}
            >
              <PinIcon size={14} /> {t("Pin a release for every episode")}
            </Button>
          ) : null}
          {seasons.error ? <ErrorPanel error={seasons.error} className="w-full" /> : null}
          {episodes.error ? <ErrorPanel error={episodes.error} className="w-full" /> : null}
          <SeasonPinDrawer
            open={pinningSeason && Boolean(season)}
            target={season ? { key: season } : null}
            label={(() => {
              const s = seasonList.find((item) => item.key === season);
              const sTitle = s ? s.title || t("Season {n}", { n: s.season ?? 0 }) : "";
              return sTitle ? `${show.title} · ${sTitle}` : show.title;
            })()}
            onClose={() => setPinningSeason(false)}
            onPinned={() => {
              void episodes.reload();
              onPinsChanged?.();
            }}
          />
        </div>
      ) : null}
    </div>
  );
}

