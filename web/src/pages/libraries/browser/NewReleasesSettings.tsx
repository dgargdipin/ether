import { Play, CalendarDays, Zap } from "lucide-react";
import { Input, SettingsSection, Switch, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { MoreOptions } from "../../../components/ConfigSection";
import { SaveBar, useDraft } from "../../../components/SaveBar";
import { SettingsRow } from "../../../components/SettingsRow";
import { t, tx } from "../../../i18n";
import { api, apiFetch } from "../../../lib/api";
import { formatNumber } from "../../../lib/format";
import { useAsync, useInterval } from "../../../lib/hooks";
import {
  applyReleaseModeFor,
  customRequestCeiling,
  releaseModeFor,
  type ReleaseMediaType,
  type ReleaseMode,
} from "../../../lib/release-mode";
import type { AvailabilityConfig } from "../../../lib/types";

interface Summary {
  ready: number;
  waiting: number;
}

interface ModeOption {
  value: ReleaseMode;
  recommended?: boolean;
  title: () => string;
  body: () => string;
}

const MOVIE_MODES: ModeOption[] = [
  {
    value: "playable",
    recommended: true,
    title: () => t("When they can play"),
    body: () => t("Ether watches for new releases that match your settings."),
  },
  {
    value: "digital",
    title: () => t("On digital release"),
    body: () =>
      t("Appears on its digital or physical release date. No checking, but some may not play yet."),
  },
  {
    value: "immediate",
    title: () => t("Right away"),
    body: () => t("Every new movie shows immediately, even if it's only in theatres."),
  },
];

const SHOW_MODES: ModeOption[] = [
  {
    value: "playable",
    recommended: true,
    title: () => t("When they can play"),
    body: () => t("Ether watches for new releases that match your settings."),
  },
  {
    value: "immediate",
    title: () => t("Right away"),
    body: () => t("Every new episode or show appears as soon as its air date arrives."),
  },
];

function HomeReleaseOffsetRow({
  availability,
  onChange,
}: {
  availability: AvailabilityConfig;
  onChange: (next: AvailabilityConfig) => void;
}) {
  const stored = availability.homeReleaseOffsetDays ?? 0;
  const [text, setText] = useState(() => String(stored));
  useEffect(() => {
    const trimmed = text.trim();
    const incomplete = trimmed === "" || trimmed === "-" || trimmed === "+";
    if (!incomplete && Number(trimmed) !== stored) setText(String(stored));
  }, [stored, text]);

  return (
    <SettingsRow
      setting="home-release-offset"
      title={t("Home-release offset (days)")}
      description={t(
        "Show movies before or after their digital or physical release date, such as -21 for three weeks early.",
      )}
      control={
        <Input
          aria-label={t("Home-release offset (days)")}
          type="number"
          inputMode="numeric"
          min={-366}
          max={366}
          step={1}
          className="w-24 tabular-nums"
          value={text}
          onChange={(e) => {
            const raw = e.currentTarget.value;
            setText(raw);
            const trimmed = raw.trim();
            if (trimmed === "" || trimmed === "-" || trimmed === "+") {
              if (stored !== 0) onChange({ ...availability, homeReleaseOffsetDays: 0 });
              return;
            }
            const parsed = Number(trimmed);
            if (!Number.isFinite(parsed)) return;
            const days = Math.trunc(parsed);
            if (days !== stored) onChange({ ...availability, homeReleaseOffsetDays: days });
          }}
          onBlur={() => setText(String(availability.homeReleaseOffsetDays ?? 0))}
        />
      }
    />
  );
}

/** Per-library release mode: movies have three modes; TV shows have two. */
export function NewReleasesSettings({
  availability,
  onAvailability,
  mediaType = "movie",
}: {
  availability: AvailabilityConfig;
  onAvailability: (next: AvailabilityConfig) => void;
  mediaType?: ReleaseMediaType;
}) {
  const summary = useAsync(
    (signal) =>
      mediaType === "movie"
        ? apiFetch<Summary>("/availability/summary", { signal })
        : Promise.resolve(null),
    [mediaType],
  );
  useInterval(() => {
    if (mediaType === "movie") void summary.reload();
  }, 30000);
  const mode = releaseModeFor(availability, mediaType);
  const modes = mediaType === "show" ? SHOW_MODES : MOVIE_MODES;

  return (
    <SettingsSection title={t("New releases")}>
      <div className="new-release-modes" role="radiogroup" aria-label={t("New releases")}>
        {modes.map((item) => {
          const selected = mode === item.value;
          const Icon =
            item.value === "playable" ? Play : item.value === "digital" ? CalendarDays : Zap;
          return (
            <div key={item.value} className="new-release-mode">
              <button
                type="button"
                role="radio"
                aria-checked={selected}
                className={`new-release-card${selected ? " is-selected" : ""}`}
                onClick={() => {
                  onAvailability(applyReleaseModeFor(availability, mediaType, item.value));
                }}
              >
                <Icon className="new-release-card-icon" aria-hidden="true" />
                <span className="new-release-card-head">
                  <span
                    data-setting={
                      {
                        playable: "when-they-can-play",
                        digital: "on-digital-release",
                        immediate: "right-away",
                      }[item.value]
                    }
                    className="new-release-card-title"
                  >
                    {item.title()}
                  </span>
                  {item.value === "digital" && mode !== "digital" ? (
                    <span data-setting="home-release-offset" hidden />
                  ) : null}
                  {item.recommended ? (
                    <span className="new-release-recommended">{t("Recommended")}</span>
                  ) : null}
                </span>
                <span className="new-release-card-body">{item.body()}</span>
              </button>
            </div>
          );
        })}
      </div>
      {mediaType === "movie" && mode === "digital" ? (
        <HomeReleaseOffsetRow availability={availability} onChange={onAvailability} />
      ) : null}
      {mediaType === "movie" && mode === "playable" && summary.data ? (
        <p className="new-release-status">
          {tx("{ready} ready · watching new releases for {waiting} titles", {
            ready: formatNumber(summary.data.ready),
            waiting: (
              <Link to="/libraries/1?waiting=1" className="text-primary underline">
                {formatNumber(summary.data.waiting)}
              </Link>
            ),
          })}
        </p>
      ) : null}
      <p className="new-release-status">
        <Link to="/viewers/watchlists" className="text-primary underline">
          {t("Also watching titles from viewers' watchlists")}
        </Link>
      </p>
    </SettingsSection>
  );
}

/**
 * Daily indexer budget for new-release checks (`availability.effort` /
 * `feedRequests`), edited on Sources › Indexers.
 */
function NewReleaseBudget({
  availability,
  onChange,
}: {
  availability: AvailabilityConfig;
  onChange: (next: AvailabilityConfig) => void;
}) {
  const ceiling = customRequestCeiling(availability);
  return (
    <SettingsRow
      setting="daily-budget-for-new-release-checks"
      title={t("Daily budget for new-release checks")}
      description={t("Leave empty to let Ether choose a daily limit from your indexers.")}
      control={
        <Input
          aria-label={t("Daily budget for new-release checks")}
          type="number"
          inputMode="numeric"
          min={0}
          max={100000}
          className="w-28 tabular-nums"
          value={ceiling ?? ""}
          onChange={(e) => {
            const raw = e.currentTarget.value.trim();
            const value = raw === "" ? 0 : Number(raw);
            if (!Number.isFinite(value) || value <= 0) {
              if (ceiling !== null)
                onChange({ ...availability, effort: "normal", feedRequests: 400 });
              return;
            }
            onChange({ ...availability, effort: "custom", feedRequests: Math.round(value) });
          }}
        />
      }
    />
  );
}

/**
 * Per-plugin daily allowance for background `usenet_check` calls
 * (`availability.pluginUsenetChecks`), edited alongside Ether's own budget on
 * Sources › Indexers.
 */
function PluginUsenetCheckBudget({
  availability,
  onChange,
}: {
  availability: AvailabilityConfig;
  onChange: (next: AvailabilityConfig) => void;
}) {
  return (
    <SettingsRow
      setting="daily-plugin-usenet-checks"
      title={t("Daily background Usenet checks per plugin")}
      description={t(
        "Maximum background checks each plugin may run per day (0 disables). Viewer playback never counts toward this limit.",
      )}
      control={
        <Input
          aria-label={t("Daily background Usenet checks per plugin")}
          type="number"
          inputMode="numeric"
          min={0}
          max={100000}
          className="w-28 tabular-nums"
          value={availability.pluginUsenetChecks ?? 20}
          onChange={(e) => {
            const raw = e.currentTarget.value.trim();
            const value = raw === "" ? 0 : Number(raw);
            if (!Number.isFinite(value)) return;
            onChange({
              ...availability,
              pluginUsenetChecks: Math.max(0, Math.min(100000, Math.round(value))),
            });
          }}
        />
      }
    />
  );
}

/**
 * The opt-in daily check that the debrid accounts still hold each preferred
 * pin's torrent (`availability.pinUpkeep`); it only reads account lists.
 */
function PinUpkeepSetting({
  availability,
  onChange,
}: {
  availability: AvailabilityConfig;
  onChange: (next: AvailabilityConfig) => void;
}) {
  return (
    <SettingsRow
      setting="check-preferred-pins"
      title={t("Check preferred pins")}
      description={t(
        "Once a day, while nothing plays, read each debrid account's torrent list and show on the Pinned page whether each preferred pin's torrent is still there. It only reads: it never adds, removes or blocks a release.",
      )}
      control={
        <Switch
          aria-label={t("Check preferred pins")}
          checked={availability.pinUpkeep ?? false}
          onChange={(e) => onChange({ ...availability, pinUpkeep: e.currentTarget.checked })}
        />
      }
    />
  );
}

/** The `availability` section (new-release modes, budget) as a draft with its own save. */
export function useAvailabilityDraft() {
  const config = useAsync(() => api.getConfig(), []);
  const stored = (config.data?.availability ?? null) as AvailabilityConfig | null;
  const { draft, setDraft, dirty, reset } = useDraft<AvailabilityConfig>(stored);
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const save = async () => {
    if (!draft) return;
    setSaving(true);
    setError(null);
    try {
      await api.putSection("availability", draft);
      toast.success(t("Settings saved"));
      await config.reload();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };
  const saveBar = (
    <SaveBar
      dirty={dirty}
      saving={saving}
      error={error}
      onSave={() => void save()}
      onDiscard={() => {
        reset();
        setError(null);
      }}
    />
  );
  return { draft, setDraft, saveBar };
}

/** Sources › Indexers: daily availability budgets, under More options. */
export function NewReleaseBudgetSection() {
  const availability = useAvailabilityDraft();
  if (!availability.draft) return null;
  return (
    <SettingsSection title={t("Daily budgets")}>
      <PinUpkeepSetting availability={availability.draft} onChange={availability.setDraft} />
      <MoreOptions
        setting="daily-budgets"
        label={t("More options: {title}", { title: t("Daily budgets") })}
      >
        <NewReleaseBudget availability={availability.draft} onChange={availability.setDraft} />
        <PluginUsenetCheckBudget
          availability={availability.draft}
          onChange={availability.setDraft}
        />
      </MoreOptions>
      {availability.saveBar}
    </SettingsSection>
  );
}
