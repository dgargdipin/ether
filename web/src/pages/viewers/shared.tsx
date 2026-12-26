import { MoreOptions } from "../../components/ConfigSection";
import { Input, SearchSelect, Select, SettingsSection, Switch } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, ArrowRight, X } from "lucide-react";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { getLocale, localized, t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { LANGUAGE_TAGS } from "../libraries/browser/CatalogPickers";
import { REGIONAL_TRACK_TAGS, baseLanguage } from "../setup/language";

const BIBLIOGRAPHIC_ISO639: Record<string, string> = {
  alb: "sq",
  arm: "hy",
  baq: "eu",
  bur: "my",
  chi: "zh",
  cze: "cs",
  dut: "nl",
  fre: "fr",
  geo: "ka",
  ger: "de",
  gre: "el",
  ice: "is",
  mac: "mk",
  mao: "mi",
  may: "ms",
  per: "fa",
  rum: "ro",
  slo: "sk",
  tib: "bo",
  wel: "cy",
};

/** Canonicalize an ISO 639 / BCP-47 track code for comparisons without mangling unknown tags. */
function canonicalTrackCode(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return "";
  const mapped = BIBLIOGRAPHIC_ISO639[trimmed.toLowerCase()] ?? trimmed;
  try {
    return Intl.getCanonicalLocales(mapped)[0] ?? mapped.toLowerCase();
  } catch {
    return mapped.toLowerCase();
  }
}

/** Human-readable localized language name for an ISO 639 or regional BCP-47 track tag. */
export function trackLanguageName(code: string, locale = getLocale()): string {
  const trimmed = code.trim();
  if (!trimmed) return "";
  const canonical = canonicalTrackCode(trimmed);
  try {
    return new Intl.DisplayNames([locale], { type: "language" }).of(canonical) ?? trimmed;
  } catch {
    return trimmed;
  }
}

export function TrackLanguageSelect({
  value,
  onChange,
  ariaLabel,
  placeholder,
  disabled,
  exclude,
  allowOtherTags = false,
  clearable,
  id,
}: {
  value: string;
  onChange: (value: string) => void;
  ariaLabel: string;
  placeholder?: string;
  disabled?: boolean;
  exclude?: string[];
  allowOtherTags?: boolean;
  clearable?: boolean;
  id?: string;
}) {
  const { locale } = useLocale();
  const [query, setQuery] = useState("");
  const options = useMemo(() => {
    const seen = new Set(exclude?.map((code) => canonicalTrackCode(code).toLowerCase()));
    const result: { value: string; label: string }[] = [];
    const add = (code: string) => {
      const key = canonicalTrackCode(code).toLowerCase();
      if (!key || seen.has(key)) return;
      seen.add(key);
      result.push({ value: code, label: trackLanguageName(code, locale) });
    };
    add(value);
    for (const tag of LANGUAGE_TAGS) add(baseLanguage(tag));
    for (const tag of REGIONAL_TRACK_TAGS) add(tag);
    result.sort((left, right) => left.label.localeCompare(right.label, locale));
    const tag = query.trim();
    if (allowOtherTags && tag.length <= 35 && /^[a-z]{2,3}(?:-[a-z0-9]{2,8})*$/i.test(tag)) {
      add(tag);
      const key = canonicalTrackCode(tag).toLowerCase();
      const option = result.find((item) => canonicalTrackCode(item.value).toLowerCase() === key);
      if (option && !option.label.toLowerCase().includes(tag.toLowerCase())) {
        option.label = `${option.label} (${tag})`;
      }
    }
    return result;
  }, [allowOtherTags, exclude, locale, query, value]);

  return (
    <SearchSelect
      {...searchSelectLabels()}
      value={value}
      options={options}
      onChange={onChange}
      onSearchChange={allowOtherTags ? setQuery : undefined}
      ariaLabel={ariaLabel}
      searchable
      clearable={clearable}
      id={id}
      disabled={disabled}
      placeholder={placeholder}
    />
  );
}

/**
 * Ordered multi-select language picker by name. Reuses the console's
 * `LANGUAGE_TAGS` + `REGIONAL_TRACK_TAGS` vocabulary and AppKit `SearchSelect`,
 * while preserving explicit preference order via numbered chips.
 */
export function OrderedLanguagePicker({
  value,
  onChange,
  ariaLabel,
  disabled,
}: {
  value: string[] | null | undefined;
  onChange: (next: string[]) => void;
  ariaLabel: string;
  disabled?: boolean;
}) {
  const { locale } = useLocale();
  const list = value ?? [];

  const move = (from: number, to: number) => {
    if (to < 0 || to >= list.length) return;
    const next = [...list];
    const [picked] = next.splice(from, 1);
    if (picked !== undefined) {
      next.splice(to, 0, picked);
      onChange(next);
    }
  };

  return (
    <div className="space-y-2">
      {list.length > 0 ? (
        <ol
          aria-label={t("{label} order", { label: ariaLabel })}
          className="flex flex-wrap gap-1.5"
        >
          {list.map((code, idx) => {
            const label = trackLanguageName(code, locale);
            return (
              <li
                key={`${code}-${idx}`}
                className="inline-flex items-center gap-1 rounded-full border border-border bg-bg-subtle py-0.5 pe-1.5 ps-2.5 text-xs text-fg"
              >
                <span className="tabular-nums text-fg-muted">{idx + 1}.</span>
                <span className="font-medium">{label}</span>
                {list.length > 1 ? (
                  <>
                    <button
                      type="button"
                      disabled={disabled || idx === 0}
                      aria-label={t("Move {language} earlier", { language: label })}
                      onClick={() => move(idx, idx - 1)}
                      className="rounded p-0.5 text-fg-muted hover:bg-surface-hover hover:text-fg disabled:opacity-35 max-md:inline-flex max-md:min-h-10 max-md:min-w-10 max-md:items-center max-md:justify-center"
                    >
                      <ArrowLeft size={12} />
                    </button>
                    <button
                      type="button"
                      disabled={disabled || idx === list.length - 1}
                      aria-label={t("Move {language} later", { language: label })}
                      onClick={() => move(idx, idx + 1)}
                      className="rounded p-0.5 text-fg-muted hover:bg-surface-hover hover:text-fg disabled:opacity-35 max-md:inline-flex max-md:min-h-10 max-md:min-w-10 max-md:items-center max-md:justify-center"
                    >
                      <ArrowRight size={12} />
                    </button>
                  </>
                ) : null}
                <button
                  type="button"
                  disabled={disabled}
                  aria-label={t("Remove {language}", { language: label })}
                  onClick={() => onChange(list.filter((_, i) => i !== idx))}
                  className="rounded p-0.5 text-fg-muted hover:bg-danger/10 hover:text-danger disabled:opacity-35 max-md:inline-flex max-md:min-h-10 max-md:min-w-10 max-md:items-center max-md:justify-center"
                >
                  <X size={12} />
                </button>
              </li>
            );
          })}
        </ol>
      ) : null}
      <TrackLanguageSelect
        value=""
        exclude={list}
        onChange={(next) => {
          if (next) onChange([...list, next]);
        }}
        ariaLabel={ariaLabel}
        disabled={disabled}
        placeholder={list.length > 0 ? t("Add language…") : t("Any language")}
      />
    </div>
  );
}

/** Split a comma-separated list, optionally lower-casing (language codes). */
function parseList(text: string, lower = false): string[] {
  return text
    .split(",")
    .map((s) => (lower ? s.trim().toLowerCase() : s.trim()))
    .filter(Boolean);
}

/**
 * Comma-separated list edited as text. Unlike `ListInput` it reports every
 * keystroke, so the save bar appears while typing rather than after blur.
 */
export function ListText({
  value,
  onChange,
  lower = false,
  placeholder,
  ariaLabel,
  disabled,
}: {
  value: string[] | null | undefined;
  onChange: (v: string[]) => void;
  lower?: boolean;
  placeholder?: string;
  ariaLabel: string;
  disabled?: boolean;
}) {
  const list = value ?? [];
  const [text, setText] = useState(list.join(", "));
  const key = JSON.stringify(list);
  useEffect(() => {
    // Follow outside changes (discard, reset, presets) without fighting typing.
    if (JSON.stringify(parseList(text, lower)) !== key) setText(list.join(", "));
  }, [key]);
  return (
    <Input
      aria-label={ariaLabel}
      value={text}
      disabled={disabled}
      placeholder={placeholder ?? t("Comma-separated")}
      onChange={(e) => {
        setText(e.target.value);
        onChange(parseList(e.target.value, lower));
      }}
    />
  );
}

// ---- Audio & subtitle rules (/stream-preferences/:user; user 0 is the default) ----

type SubtitleAppearance = {
  fontSize: string;
  fontFamily: string;
  fontColor: string;
  backgroundColor: string;
  backgroundStyle: string;
  backgroundOpacity: number;
  textOutline: boolean;
  textOutlineColor: string;
  position: string;
};

const DEFAULT_SUBTITLE_APPEARANCE: SubtitleAppearance = {
  fontSize: "large",
  fontFamily: "sans-serif",
  fontColor: "#ffffff",
  backgroundColor: "#000000",
  backgroundStyle: "box",
  backgroundOpacity: 75,
  textOutline: false,
  textOutlineColor: "#000000",
  position: "bottom",
};

export type StreamRules = {
  audioLanguages: string[];
  subtitleLanguages: string[];
  preferOriginal: boolean;
  subtitleMode: string;
  subtitleStyle: string;
  subtitleAppearance: SubtitleAppearance;
  loudness: boolean;
  nightMode: boolean;
  dialogueBoost: boolean;
  plexBoostDialog: string;
};

export type ShowMemory = {
  showId: number;
  showTitle?: string;
  kind: string;
  choice: { language: string; forced: boolean; sdh: boolean; off: boolean };
};

const INITIAL_RULES: StreamRules = {
  audioLanguages: [],
  subtitleLanguages: [],
  preferOriginal: false,
  subtitleMode: "off",
  subtitleStyle: "normal",
  subtitleAppearance: DEFAULT_SUBTITLE_APPEARANCE,
  loudness: false,
  nightMode: false,
  dialogueBoost: false,
  plexBoostDialog: "dialogue",
};

/** Fill gaps in a server response (older servers send null language lists). */
export function normalizeRules(r: Partial<StreamRules> | null | undefined): StreamRules {
  return {
    ...INITIAL_RULES,
    ...r,
    audioLanguages: r?.audioLanguages ?? [],
    subtitleLanguages: r?.subtitleLanguages ?? [],
    subtitleAppearance: { ...DEFAULT_SUBTITLE_APPEARANCE, ...r?.subtitleAppearance },
  };
}

export function sameRules(a: StreamRules, b: StreamRules): boolean {
  const keys = Object.keys(INITIAL_RULES) as (keyof StreamRules)[];
  return keys.every((k) => JSON.stringify(a[k]) === JSON.stringify(b[k]));
}

const SUBTITLE_MODES = localized(() => [
  { value: "off", label: t("Off unless I turn them on") },
  { value: "forced-only", label: t("Forced tracks only") },
  { value: "foreign-only", label: t("Only for foreign audio") },
  { value: "always", label: t("Always on") },
]);

const PLEX_BOOST_DIALOG_OPTIONS = localized(() => [
  { value: "dialogue", label: t("Dialogue boost") },
  { value: "night", label: t("Night mode") },
  { value: "both", label: t("Both") },
]);

function subtitleModeHelp(mode: string): string {
  switch (mode) {
    case "foreign-only":
      return t(
        "Shows full subtitles when the audio is in another language, and forced subtitles for foreign-language parts otherwise.",
      );
    case "forced-only":
      return t("Shows only forced subtitles for foreign-language parts and signs.");
    case "always":
      return t("Shows subtitles whenever a track in your language is available.");
    default:
      return t(
        "Stays off for audio you understand, and shows forced subtitles when the audio is in another language.",
      );
  }
}

const SUBTITLE_SIZES = localized(() => [
  { value: "small", label: t("Small") },
  { value: "medium", label: t("Medium") },
  { value: "large", label: t("Large") },
]);
const SUBTITLE_BACKGROUNDS = localized(() => [
  { value: "none", label: t("None") },
  { value: "shadow", label: t("Shadow") },
  { value: "box", label: t("Box") },
  { value: "outline", label: t("Outline") },
]);
const SUBTITLE_POSITIONS = localized(() => [
  { value: "bottom", label: t("Bottom") },
  { value: "center", label: t("Center") },
  { value: "top", label: t("Top") },
]);
const SUBTITLE_STYLES = localized(() => [
  { value: "normal", label: t("Normal") },
  { value: "sdh", label: t("SDH / hearing impaired") },
  { value: "forced", label: t("Forced") },
]);

/** The audio and subtitle choices, shared by the defaults and a viewer's override. */
export function StreamRulesFields({
  value,
  onChange,
  disabled,
  part,
  additionalLanguageRow,
}: {
  value: StreamRules;
  onChange: (next: StreamRules) => void;
  disabled?: boolean;
  /** Only the audio rows or only the subtitle rows; both when omitted. */
  part?: "audio" | "subtitles";
  additionalLanguageRow?: ReactNode;
}) {
  const audio = part !== "subtitles";
  const subtitles = part !== "audio";
  const set = <K extends keyof StreamRules>(k: K, v: StreamRules[K]) =>
    onChange({ ...value, [k]: v });
  const appearance = value.subtitleAppearance ?? DEFAULT_SUBTITLE_APPEARANCE;
  const setAppearance = (patch: Partial<SubtitleAppearance>) =>
    set("subtitleAppearance", { ...DEFAULT_SUBTITLE_APPEARANCE, ...appearance, ...patch });
  return (
    <>
      <SettingsSection title={t("Languages")}>
        {audio ? (
          <>
            <SettingsRow
              setting="audio-languages"
              title={t("Audio languages")}

              control={
                <div className="w-full sm:w-72">
                  <OrderedLanguagePicker
                    ariaLabel={t("Audio languages")}
                    value={value.audioLanguages}
                    onChange={(v) => set("audioLanguages", v)}
                    disabled={disabled}
                  />
                </div>
              }
            />
            <SettingsRow
              setting="prefer-the-original-language"
              title={t("Prefer the original language")}
              description={t("Play a title's original language before dubs.")}
              control={
                <Switch
                  aria-label={t("Prefer the original language")}
                  checked={value.preferOriginal}
                  disabled={disabled}
                  onChange={(e) => set("preferOriginal", e.target.checked)}
                />
              }
            />
            {additionalLanguageRow}
          </>
        ) : null}
        {subtitles ? (
          <>
            <SettingsRow
              setting="subtitle-languages"
              title={t("Subtitle languages")}

              control={
                <div className="w-full sm:w-72">
                  <OrderedLanguagePicker
                    ariaLabel={t("Subtitle languages")}
                    value={value.subtitleLanguages}
                    onChange={(v) => set("subtitleLanguages", v)}
                    disabled={disabled}
                  />
                </div>
              }
            />
            <SettingsRow
              setting="show-subtitles"
              title={t("Show subtitles")}
              description={subtitleModeHelp(value.subtitleMode)}
              control={
                <div className="w-full sm:w-64">
                  <Select
                    aria-label={t("Show subtitles")}
                    value={value.subtitleMode}
                    disabled={disabled}
                    onChange={(e) => set("subtitleMode", e.target.value)}
                  >
                    {SUBTITLE_MODES.map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </Select>
                </div>
              }
            />
            <SettingsRow
              setting="subtitle-style"
              title={t("Subtitle style")}
              control={
                <div className="w-full sm:w-64">
                  <Select
                    aria-label={t("Subtitle style")}
                    value={value.subtitleStyle}
                    disabled={disabled}
                    onChange={(e) => set("subtitleStyle", e.target.value)}
                  >
                    {SUBTITLE_STYLES.map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </Select>
                </div>
              }
            />
          </>
        ) : null}
      </SettingsSection>
      {subtitles ? (
        <SettingsSection title={t("Subtitle appearance")}>
          <MoreOptions
            setting="subtitle-appearance"
            label={t("More options: {title}", { title: t("Subtitle appearance") })}
          >
            <SettingsRow
              setting="size"
              title={t("Size")}
              control={
                <div className="w-full sm:w-64">
                  <Select
                    aria-label={t("Size")}
                    value={appearance.fontSize}
                    disabled={disabled}
                    onChange={(e) => setAppearance({ fontSize: e.target.value })}
                  >
                    {SUBTITLE_SIZES.map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </Select>
                </div>
              }
            />
            <SettingsRow
              setting="text-colour"
              title={t("Text colour")}
              description={t("A hex colour, such as #ffffff.")}
              control={
                <div className="w-full sm:w-40">
                  <Input
                    aria-label={t("Text colour")}
                    value={appearance.fontColor}
                    disabled={disabled}
                    placeholder="#ffffff"
                    onChange={(e) => setAppearance({ fontColor: e.target.value })}
                  />
                </div>
              }
            />
            <SettingsRow
              setting="background"
              title={t("Background")}
              control={
                <div className="flex w-full flex-col gap-2 sm:w-72 sm:flex-row sm:items-center">
                  <Select
                    aria-label={t("Background")}
                    value={appearance.backgroundStyle}
                    disabled={disabled}
                    onChange={(e) => setAppearance({ backgroundStyle: e.target.value })}
                  >
                    {SUBTITLE_BACKGROUNDS.map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </Select>
                  <Input
                    aria-label={t("Background colour")}
                    value={appearance.backgroundColor}
                    disabled={disabled}
                    placeholder="#000000"
                    onChange={(e) => setAppearance({ backgroundColor: e.target.value })}
                  />
                </div>
              }
            />
            <SettingsRow
              setting="position"
              title={t("Position")}
              control={
                <div className="w-full sm:w-64">
                  <Select
                    aria-label={t("Position")}
                    value={appearance.position}
                    disabled={disabled}
                    onChange={(e) => setAppearance({ position: e.target.value })}
                  >
                    {SUBTITLE_POSITIONS.map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </Select>
                </div>
              }
            />
          </MoreOptions>
        </SettingsSection>
      ) : null}
      {audio ? (
        <SettingsSection
          title={t("Audio processing")}
          description={t(
            "Needs server audio transcoding. Dialogue boost applies to sources with six or more channels.",
          )}
        >
          <MoreOptions
            setting="audio-processing"
            label={t("More options: {title}", { title: t("Audio processing") })}
          >
            {(
              [
                ["loudness", t("Normalize loudness")],
                ["dialogueBoost", t("Boost centre-channel dialogue")],
                ["nightMode", t("Night mode compression")],
              ] as const
            ).map(([key, label]) => (
              <SettingsRow
                key={key}
                setting={
                  {
                    loudness: "normalize-loudness",
                    nightMode: "night-mode-compression",
                    dialogueBoost: "boost-centre-channel-dialogue",
                  }[key]
                }
                title={label}
                control={
                  <Switch
                    aria-label={label}
                    checked={value[key]}
                    disabled={disabled}
                    onChange={(e) => set(key, e.target.checked)}
                  />
                }
              />
            ))}
            <SettingsRow
              setting="plex-boost-dialog"
              title={t('Plex "Boost Dialog" switch turns on')}
              control={
                <div className="w-full sm:w-64">
                  <Select
                    aria-label={t('Plex "Boost Dialog" switch turns on')}
                    value={value.plexBoostDialog}
                    disabled={disabled}
                    onChange={(e) => set("plexBoostDialog", e.target.value)}
                  >
                    {PLEX_BOOST_DIALOG_OPTIONS.map((option) => (
                      <option key={option.value} value={option.value}>
                        {option.label}
                      </option>
                    ))}
                  </Select>
                </div>
              }
            />
          </MoreOptions>
        </SettingsSection>
      ) : null}
    </>
  );
}

// ---- Safety policy (/safety/policies/:user) ----------------------------------------

export type SafetyPolicy = {
  bedtime?: {
    time: string;
    /** Bedtime on weekend nights (the nights before a weekend day); absent uses `time`. */
    weekendTime?: string;
    wakeTime: string;
    timezone: string;
    days?: number[];
  } | null;
  blockedGenres: string[];
  blockedKeywords: string[];
  /** Show only titles carrying one of these owner tags; empty is off. */
  allowedTags?: string[];
  /** Hide titles carrying any of these owner tags. */
  excludedTags?: string[];
  remoteDisabled: boolean;
  maxBitrateKbps: number;
  videoTranscodingDisabled?: boolean;
  /** Owner override for offline downloads; absent follows the server setting. */
  allowDownloads?: boolean | null;
  allowReleaseChoice?: boolean;
  /** Downloads only from releases that need no video conversion. */
  downloadTranscodingDisabled?: boolean;
  /** "" follows the server, "none" is no limit, else what the limit counts. */
  downloadLimitUnit?: "" | "none" | "titles" | "gb";
  downloadLimitAmount?: number;
  downloadLimitPeriod?: "" | "day" | "month";
  /** Highest download resolution for this viewer; 0 follows the server. */
  downloadMaxHeight?: number;
  allowedHours: number[];
  timezone: string;
  /** Daily watch time in minutes on school days; 0 or absent is no limit. */
  dailyMinutesSchoolDay?: number;
  /** Daily watch time in minutes on weekend days. */
  dailyMinutesWeekend?: number;
  /** The weekend: "sat-sun" (the default, also for empty) or "fri-sat". */
  weekend?: "" | "sat-sun" | "fri-sat";
  /** Titles in a row before a 30-minute break; 0 or absent is no limit. */
  episodesInARow?: number;
  /** Stop what is playing at bedtime instead of letting it finish. */
  stopAtBedtime?: boolean;
  /** Opt-in warnings before a limit stops playback. */
  limitWarnings?: { minutes: number; text?: string }[];
  limitWarningsOff?: boolean;
  /** Final message when today's watch time stops playback; empty uses the default. */
  limitStopMessage?: string;
  /** Final message when bedtime stops playback; empty uses the default. */
  bedtimeStopMessage?: string;
  /** Stop a stream paused this many minutes; 0 or absent is off. */
  pausedStopMinutes?: number;
  /** The Kids account switch's age group: preschool, family or teens. */
  kidsAge?: string;
  /** Optional local Parents Guide playback filter, independent of age rating. */
  contentGuideEnabled?: boolean;
  contentGuideMax?: Record<string, string>;
  contentGuideUnknown?: "allow" | "block";
};

function emptyPolicy(): SafetyPolicy {
  return {
    blockedGenres: [],
    blockedKeywords: [],
    remoteDisabled: false,
    maxBitrateKbps: 0,
    allowedHours: [],
    timezone: "",
  };
}

export function normalizePolicy(p: Partial<SafetyPolicy> | null | undefined): SafetyPolicy {
  const base = emptyPolicy();
  const out: SafetyPolicy = {
    ...base,
    ...p,
    blockedGenres: p?.blockedGenres ?? [],
    blockedKeywords: p?.blockedKeywords ?? [],
    contentGuideMax: { ...(p?.contentGuideMax ?? {}) },
    allowedTags: p?.allowedTags ?? [],
    excludedTags: p?.excludedTags ?? [],
    allowedHours: [...(p?.allowedHours ?? [])].sort((a, b) => a - b),
    timezone:
      p?.bedtime?.timezone || p?.timezone || (p?.allowedHours?.length ? "UTC" : base.timezone),
  };
  if (p?.allowDownloads === true || p?.allowDownloads === false) {
    out.allowDownloads = p.allowDownloads;
  } else {
    delete out.allowDownloads;
  }
  return out;
}

export const KID_PRESETS = localized(
  () =>
    [
      { value: "preschool", label: t("Young children") },
      { value: "family", label: t("Family") },
      { value: "teens", label: t("Teens") },
    ] as const,
);
