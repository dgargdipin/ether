import { Button, Input, Select, Textarea } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { LockKeyhole } from "lucide-react";
import { t } from "../../../i18n";
import { TrackLanguageSelect } from "../../viewers/shared";

export type Fields = {
  title: string;
  originalTitle: string;
  year: number;
  releaseDate: string;
  summary: string;
  runtimeMinutes: number;
  language: string;
  genres: string[];
  contentRating: string;
  searchTerms: string;
  season?: number;
  episode?: number;
};

export const initialFields: Fields = {
  title: "",
  originalTitle: "",
  year: 0,
  releaseDate: "",
  summary: "",
  runtimeMinutes: 0,
  language: "",
  genres: [],
  contentRating: "",
  searchTerms: "",
};

export function fieldLabels() {
  return {
    title: t("Title"),
    originalTitle: t("Original title"),
    year: t("Year"),
    releaseDate: t("Release date"),
    summary: t("Overview"),
    runtimeMinutes: t("Runtime (minutes)"),
    language: t("Language"),
    genres: t("Genres"),
    contentRating: t("Content rating"),
    searchTerms: t("Search terms"),
    season: t("Season"),
    episode: t("Episode"),
  };
}

export function ManualTitleFields({
  fields,
  onChange,
  locked = [],
  onReset,
  disabled,
  showSearch,
  episode,
  manualEpisode,
}: {
  fields: Fields;
  onChange: (key: keyof Fields, value: Fields[keyof Fields]) => void;
  locked?: string[];
  onReset?: (key: keyof Fields) => void;
  disabled?: boolean;
  showSearch?: boolean;
  episode?: boolean;
  manualEpisode?: boolean;
}) {
  const labels = fieldLabels();
  const id = useId();
  const [genreInput, setGenreInput] = useState<{ text: string; genres: string[] }>();
  const change = (key: keyof Fields, value: string) => {
    if (key === "year" || key === "runtimeMinutes" || key === "season" || key === "episode") {
      onChange(key, Number(value));
    } else if (key === "genres") {
      const genres = value
        .split(",")
        .map((genre) => genre.trim())
        .filter(Boolean);
      setGenreInput({ text: value, genres });
      onChange(key, genres);
    } else {
      onChange(key, value);
    }
  };

  return (
    <fieldset disabled={disabled} className="grid gap-x-4 gap-y-3 sm:grid-cols-2">
      {(Object.keys(labels) as (keyof Fields)[])
        .filter((key) =>
          episode
            ? ["title", "summary", "releaseDate", "runtimeMinutes"].includes(key) ||
              (manualEpisode && (key === "season" || key === "episode"))
            : key !== "season" && key !== "episode" && (key !== "searchTerms" || showSearch),
        )
        .map((key) => {
          const value = fields[key];
          const isLocked = locked.includes(key);
          const wide =
            key === "title" || key === "summary" || key === "genres" || key === "searchTerms";
          return (
            <div key={key} className={wide ? "min-w-0 sm:col-span-2" : "min-w-0"}>
              <div className="flex items-center justify-between gap-2">
                <label
                  className="flex min-h-8 items-center gap-1.5 text-sm font-medium"
                  htmlFor={`${id}-${key}`}
                >
                  {episode && key === "releaseDate" ? t("Air date") : labels[key]}
                  {isLocked ? <LockKeyhole size={14} aria-label={t("Locked")} /> : null}
                </label>
                {isLocked && onReset ? (
                  <Button type="button" size="sm" variant="ghost" onClick={() => onReset(key)}>
                    {t("Reset to source")}
                  </Button>
                ) : null}
              </div>
              {key === "language" ? (
                <TrackLanguageSelect
                  id={`${id}-${key}`}
                  ariaLabel={labels.language}
                  value={fields.language ?? ""}
                  onChange={(language) => change("language", language)}
                  disabled={disabled}
                  allowOtherTags
                  clearable
                />
              ) : key === "summary" ? (
                <Textarea
                  id={`${id}-${key}`}
                  rows={4}
                  maxLength={16000}
                  value={String(value)}
                  onChange={(event) => change(key, event.target.value)}
                />
              ) : (
                <Input
                  id={`${id}-${key}`}
                  className="w-full"
                  required={key === "title"}
                  type={
                    key === "releaseDate" ? "date" : typeof value === "number" ? "number" : "text"
                  }
                  min={
                    key === "year"
                      ? 1800
                      : key === "episode"
                        ? 1
                        : typeof value === "number"
                          ? 0
                          : undefined
                  }
                  max={key === "year" ? 2200 : key === "runtimeMinutes" ? 14400 : undefined}
                  maxLength={key === "contentRating" ? 64 : key === "genres" ? undefined : 300}
                  placeholder={key === "genres" ? t("Separate with commas") : undefined}
                  value={
                    key === "genres"
                      ? genreInput && genreInput.genres === fields.genres
                        ? genreInput.text
                        : (fields.genres ?? []).join(", ")
                      : key === "season"
                        ? (value ?? 0)
                        : value || ""
                  }
                  onBlur={key === "genres" ? () => setGenreInput(undefined) : undefined}
                  onChange={(event) => change(key, event.target.value)}
                />
              )}
            </div>
          );
        })}
    </fieldset>
  );
}

export type ManualType = "movie" | "other" | "show";

export function ManualVideoType({
  value,
  onChange,
}: {
  value: ManualType;
  onChange: (value: ManualType) => void;
}) {
  return (
    <label className="grid gap-1 text-sm font-medium">
      {t("Type")}
      <Select
        value={value}
        searchable={false}
        onChange={(event) => onChange(event.target.value as ManualType)}
      >
        <option value="movie">{t("Movie")}</option>
        <option value="other">{t("Other video")}</option>
        <option value="show">{t("Show")}</option>
      </Select>
    </label>
  );
}
