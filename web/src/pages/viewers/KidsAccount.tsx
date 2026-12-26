import {
  Badge,
  Button,
  Label,
  Progress,
  Textarea,
  SearchSelect,
  Select,
  Switch,
  toast,
} from "@braedonsaunders/appkit-ui";
import { ChevronDown, Plus, Trash2, X } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { ChipGroup, NumberInput } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t, tn } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { apiFetch, errorMessage } from "../../lib/api";
import { formatMinutes, formatNumber, unit } from "../../lib/format";
import type { ViewerGroup } from "./ViewerGroups";
import type { SafetyPolicy } from "./shared";

// The Kids section of a viewer's page (the kids account switch, watch
// time, warnings and the paused stop), today's watch time, and owner
// messages to a viewer's players. Served by /safety/viewers on the server.

export type KidsStatus = { state: "kids" | "off"; age: string };

export type WatchStatus = {
  day: string;
  timezone: string;
  resetsAt: string;
  limitMinutes: number;
  bonusMinutes: number;
  usedSeconds: number;
  leftSeconds: number;
  limited: boolean;
  exhausted: boolean;
  episodesInARow: number;
  sittingItems: number;
  inARowReached: boolean;
  breakUntil?: string;
};

/** One viewer named on a viewer page. */
export type ViewerRef = { id: number; name: string };

export type ViewerSafety = {
  kids: KidsStatus;
  watch?: WatchStatus;
  changes?: string[];
  /** Viewers linked as this Kids account's parents. */
  parents?: ViewerRef[];
  parentGroupIds?: string[];
  parentChoices?: ViewerRef[];
  contentGuideAvailable?: boolean;
};

/** The Kids account switch's age groups: safety.KidsPreset's age bands. */
export const KIDS_AGES = localized(
  () =>
    [
      { value: "preschool", label: t("Ages 2–5") },
      { value: "family", label: t("Ages 6–12") },
      { value: "teens", label: t("Ages 13–17") },
    ] as const,
);

export const GUIDE_CATEGORIES = localized(
  () =>
    [
      { key: "sex", label: t("Sex and nudity") },
      { key: "violence", label: t("Violence and gore") },
      { key: "profanity", label: t("Profanity") },
      { key: "substances", label: t("Alcohol, drugs and smoking") },
      { key: "frightening", label: t("Frightening scenes") },
      { key: "other", label: t("Other content") },
    ] as const,
);
export const GUIDE_LEVELS = localized(
  () =>
    [
      { value: "none", label: t("None") },
      { value: "mild", label: t("Mild") },
      { value: "moderate", label: t("Moderate") },
      { value: "severe", label: t("Severe") },
      { value: "unlimited", label: t("No limit") },
    ] as const,
);

/** Reused by the owner viewer settings and /ether/me self-service. */
export function ContentGuideRows({
  enabled,
  limits,
  unknown,
  available,
  onChange,
  disabled = false,
}: {
  enabled: boolean;
  limits: Record<string, string>;
  unknown: "allow" | "block";
  available: boolean;
  onChange: (
    patch: Partial<
      Pick<SafetyPolicy, "contentGuideEnabled" | "contentGuideMax" | "contentGuideUnknown">
    >,
  ) => void;
  disabled?: boolean;
}) {
  if (!available) return null;
  return (
    <>
      <SettingsRow
        title={
          <span className="flex flex-wrap items-baseline gap-2">
            {t("Parents Guide limits")}
            <Link
              className="text-xs text-primary hover:underline"
              to="/plugins/installed?plugin=community.parentsguide"
            >
              {t("Manage plugin")}
            </Link>
          </span>
        }
        control={
          <Switch
            checked={enabled}
            disabled={disabled}
            aria-label={t("Use Parents Guide limits")}
            onChange={(e) => onChange({ contentGuideEnabled: e.currentTarget.checked })}
          />
        }
      />
      {enabled ? (
        <>
          {GUIDE_CATEGORIES.map(({ key, label }) => (
            <SettingsRow
              key={key}
              title={label}
              control={
                <Select
                  className="w-36"
                  aria-label={label}
                  disabled={disabled}
                  value={limits[key] || "unlimited"}
                  onChange={(e) =>
                    onChange({ contentGuideMax: { ...limits, [key]: e.currentTarget.value } })
                  }
                >
                  {GUIDE_LEVELS.map((level) => (
                    <option key={level.value} value={level.value}>
                      {level.label}
                    </option>
                  ))}
                </Select>
              }
            />
          ))}
          <SettingsRow
            title={t("No cached guide")}
            control={
              <Select
                className="w-36"
                aria-label={t("No cached guide")}
                disabled={disabled}
                value={unknown}
                onChange={(e) =>
                  onChange({ contentGuideUnknown: e.currentTarget.value as "allow" | "block" })
                }
              >
                <option value="allow">{t("Allow playback")}</option>
                <option value="block">{t("Block playback")}</option>
              </Select>
            }
          />
        </>
      ) : null}
    </>
  );
}

/** The weekend choices: which days use the weekend limit and bedtime. */
export const WEEKENDS = localized(
  () =>
    [
      { value: "sat-sun", label: t("Saturday and Sunday") },
      { value: "fri-sat", label: t("Friday and Saturday") },
    ] as const,
);

/** True when the viewer's weekend is Friday and Saturday. */
export const friSatWeekend = (policy: Pick<SafetyPolicy, "weekend">) =>
  policy.weekend === "fri-sat";

/** The weekend picker: Saturday and Sunday (the default) or Friday and Saturday. */
export function WeekendRow({
  policy,
  onChange,
}: {
  policy: SafetyPolicy;
  onChange: (p: Partial<SafetyPolicy>) => void;
}) {
  return (
    <SettingsRow
      title={t("Weekend")}
      description={t("The days that use the weekend limit, and the nights before them.")}
      control={
        <Select
          className="w-full sm:w-52"
          aria-label={t("Weekend")}
          value={friSatWeekend(policy) ? "fri-sat" : "sat-sun"}
          onChange={(e) =>
            onChange({ weekend: e.currentTarget.value === "fri-sat" ? "fri-sat" : "sat-sun" })
          }
        >
          {WEEKENDS.map((o) => (
            <option key={o.value} value={o.value}>
              {o.label}
            </option>
          ))}
        </Select>
      }
    />
  );
}

/** The bedtime rows' descriptions for the viewer's weekend. */
export function bedtimeNights(policy: Pick<SafetyPolicy, "weekend">) {
  return friSatWeekend(policy)
    ? {
        school: t("Saturday to Wednesday nights."),
        weekend: t("Thursday and Friday nights. Leave empty to use the school-night time."),
      }
    : {
        school: t("Sunday to Thursday nights."),
        weekend: t("Friday and Saturday nights. Leave empty to use the school-night time."),
      };
}

/**
 * The Kids account switch and its age group. Both apply on the server at
 * once, so they wait while the page has unsaved changes.
 */
export function WatchTimeRows({
  viewerId,
  policy,
  watch,
  onChange,
  onWatch,
}: {
  viewerId: number;
  policy: SafetyPolicy;
  watch: WatchStatus | undefined;
  onChange: (p: Partial<SafetyPolicy>) => void;
  onWatch: (w: WatchStatus) => void;
}) {
  const [busy, setBusy] = useState(false);
  const bonus = async (minutes: number) => {
    setBusy(true);
    try {
      onWatch(await grantBonus(viewerId, minutes));
    } catch {
      // grantBonus showed the error.
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      {watch && (
        <div className="space-y-3 py-3">
          <WatchUsage watch={watch} />
          {watch.limited && <BonusMenu busy={busy} onBonus={(minutes) => void bonus(minutes)} />}
        </div>
      )}
      <SettingsRow
        title={t("Daily limit on school days")}
        description={
          friSatWeekend(policy)
            ? t("Minutes, Sunday to Thursday. 0 is no limit.")
            : t("Minutes, Monday to Friday. 0 is no limit.")
        }
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Daily limit on school days")}
            min={0}
            max={1440}
            value={policy.dailyMinutesSchoolDay ?? 0}
            onChange={(n) => onChange({ dailyMinutesSchoolDay: Math.max(0, Math.round(n)) })}
          />
        }
      />
      <SettingsRow
        title={t("Daily limit on weekends")}
        description={
          friSatWeekend(policy)
            ? t("Minutes, Friday and Saturday. 0 is no limit.")
            : t("Minutes, Saturday and Sunday. 0 is no limit.")
        }
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Daily limit on weekends")}
            min={0}
            max={1440}
            value={policy.dailyMinutesWeekend ?? 0}
            onChange={(n) => onChange({ dailyMinutesWeekend: Math.max(0, Math.round(n)) })}
          />
        }
      />
      <SettingsRow
        title={t("Episodes in a row")}
        description={t(
          "After this many, the next title waits for a 30-minute break. A movie counts as one. 0 is no limit.",
        )}
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Episodes in a row")}
            min={0}
            max={50}
            value={policy.episodesInARow ?? 0}
            onChange={(n) => onChange({ episodesInARow: Math.max(0, Math.round(n)) })}
          />
        }
      />
    </>
  );
}

/** Rows for limit warnings, the stop messages and the paused-stream stop. */
export function LimitMessageRows({
  policy,
  onChange,
}: {
  policy: SafetyPolicy;
  onChange: (p: Partial<SafetyPolicy>) => void;
}) {
  const fieldsId = useId();
  const warnings = policy.limitWarnings ?? [];
  const warningsEnabled = !policy.limitWarningsOff && warnings.length > 0;
  const placeholders = { minutes: "{minutes}", time: "{time}" };
  const setWarning = (i: number, w: { minutes: number; text?: string }) =>
    onChange({ limitWarnings: warnings.map((x, j) => (j === i ? w : x)) });
  return (
    <>
      <SettingsRow
        title={t("Warn before a limit stops playback")}
        description={
          warnings.length
            ? t(
                "Use {minutes} for the minutes left and {time} for the time it stops.",
                placeholders,
              )
            : t("Warnings 10, 5 and 1 minutes before, in the default words.")
        }
        control={
          <Switch
            checked={warningsEnabled}
            onChange={(e) =>
              onChange({
                limitWarningsOff: !e.target.checked,
                ...(e.target.checked && !warnings.length
                  ? { limitWarnings: [10, 5, 1].map((minutes) => ({ minutes })) }
                  : {}),
              })
            }
            aria-label={t("Warn before a limit stops playback")}
          />
        }
      />
      {warningsEnabled ? (
        <SettingsRow
          stacked
          title={t("Warnings")}
          control={
            <div className="space-y-2">
              {warnings.map((w, i) => (
                <div key={i} className="space-y-2 border-b border-border pb-3">
                  <div className="flex items-end justify-between gap-3">
                    <div className="space-y-1">
                      <Label htmlFor={`${fieldsId}-minutes-${i}`}>{t("Minutes before")}</Label>
                      <NumberInput
                        id={`${fieldsId}-minutes-${i}`}
                        className="w-20"
                        min={1}
                        max={120}
                        value={w.minutes}
                        onChange={(n) =>
                          setWarning(i, {
                            ...w,
                            minutes: Math.min(120, Math.max(1, Math.round(n))),
                          })
                        }
                      />
                    </div>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={t("Remove")}
                      onClick={() =>
                        onChange({ limitWarnings: warnings.filter((_, j) => j !== i) })
                      }
                    >
                      <Trash2 size={14} />
                    </Button>
                  </div>
                  <Label htmlFor={`${fieldsId}-text-${i}`}>{t("Warning text")}</Label>
                  <Textarea
                    id={`${fieldsId}-text-${i}`}
                    className="w-full"
                    rows={2}
                    placeholder={t("Default text")}
                    maxLength={300}
                    value={w.text ?? ""}
                    onChange={(e) => setWarning(i, { ...w, text: e.target.value })}
                  />
                </div>
              ))}
              {warnings.length < 5 ? (
                <Button
                  variant="outline"
                  size="sm"
                  onClick={() =>
                    onChange({
                      limitWarnings: warnings.length
                        ? [...warnings, { minutes: 1 }]
                        : [{ minutes: 10 }, { minutes: 5 }, { minutes: 1 }],
                    })
                  }
                >
                  <Plus size={13} /> {warnings.length ? t("Add warning") : t("Customize warnings")}
                </Button>
              ) : null}
            </div>
          }
        />
      ) : null}
      <div className="space-y-2 px-5 py-4">
        <Label htmlFor={`${fieldsId}-bedtime`}>{t("Bedtime stop message")}</Label>
        <p className="text-sm text-fg-muted">
          {t("Shown when bedtime stops playback. Leave empty for the default text.")}
        </p>
        <Textarea
          id={`${fieldsId}-bedtime`}
          className="w-full"
          rows={2}
          maxLength={300}
          value={policy.bedtimeStopMessage ?? ""}
          onChange={(e) => onChange({ bedtimeStopMessage: e.target.value })}
        />
      </div>
      <div className="space-y-2 px-5 py-4">
        <Label htmlFor={`${fieldsId}-watch`}>{t("Watch time stop message")}</Label>
        <p className="text-sm text-fg-muted">
          {t("Shown when today's watch time stops playback. Leave empty for the default text.")}
        </p>
        <Textarea
          id={`${fieldsId}-watch`}
          className="w-full"
          rows={2}
          maxLength={300}
          value={policy.limitStopMessage ?? ""}
          onChange={(e) => onChange({ limitStopMessage: e.target.value })}
        />
      </div>
      <SettingsRow
        title={t("Stop paused streams")}
        description={t("Minutes a stream can stay paused before it stops. 0 is off.")}
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Stop paused streams")}
            min={0}
            max={1440}
            value={policy.pausedStopMinutes ?? 0}
            onChange={(n) => onChange({ pausedStopMinutes: Math.max(0, Math.round(n)) })}
          />
        }
      />
    </>
  );
}

/**
 * The bedtime switch and, when it is on, the school-night and weekend-night
 * times, wake time, days and the stop at bedtime. between renders after the
 * switch (the owner's page lists old allowed hours there).
 */
export function BedtimeRows({
  policy,
  onChange,
  between,
}: {
  policy: SafetyPolicy;
  onChange: (p: Partial<SafetyPolicy>) => void;
  between?: ReactNode;
}) {
  const p = policy;
  return (
    <>
      <SettingsRow
        title={t("Bedtime")}
        control={
          <Switch
            checked={!!p.bedtime}
            onChange={(e) =>
              onChange({
                allowedHours: [],
                bedtime: e.target.checked
                  ? { time: "20:00", wakeTime: "06:00", timezone: p.timezone }
                  : null,
              })
            }
            aria-label={t("Bedtime")}
          />
        }
      />
      {between}
      {p.bedtime ? (
        <>
          <SettingsRow
            title={t("Bedtime on school nights")}
            description={bedtimeNights(p).school}
            control={
              <input
                type="time"
                className="rounded border border-border bg-background px-3 py-2"
                aria-label={t("Bedtime on school nights")}
                required
                value={p.bedtime.time}
                onChange={(e) => onChange({ bedtime: { ...p.bedtime!, time: e.target.value } })}
              />
            }
          />
          <SettingsRow
            title={t("Bedtime on weekend nights")}
            description={bedtimeNights(p).weekend}
            control={
              <input
                type="time"
                className="rounded border border-border bg-background px-3 py-2"
                aria-label={t("Bedtime on weekend nights")}
                value={p.bedtime.weekendTime ?? ""}
                onChange={(e) =>
                  onChange({
                    bedtime: { ...p.bedtime!, weekendTime: e.target.value || undefined },
                  })
                }
              />
            }
          />
          <SettingsRow
            title={t("Wake time")}
            control={
              <input
                type="time"
                className="rounded border border-border bg-background px-3 py-2"
                aria-label={t("Wake time")}
                required
                value={p.bedtime.wakeTime || "06:00"}
                onChange={(e) => onChange({ bedtime: { ...p.bedtime!, wakeTime: e.target.value } })}
              />
            }
          />
          <SettingsRow
            stacked
            title={t("Days")}
            description={t(
              "Choose the days bedtime starts. With no days selected, it applies every day.",
            )}
            control={
              <ChipGroup
                ariaLabel={t("Days")}
                options={[
                  { value: 0, label: t("Sunday") },
                  { value: 1, label: t("Monday") },
                  { value: 2, label: t("Tuesday") },
                  { value: 3, label: t("Wednesday") },
                  { value: 4, label: t("Thursday") },
                  { value: 5, label: t("Friday") },
                  { value: 6, label: t("Saturday") },
                ]}
                value={p.bedtime.days ?? []}
                onChange={(days) => onChange({ bedtime: { ...p.bedtime!, days } })}
              />
            }
          />
          <SettingsRow
            title={t("Stop playback at bedtime")}
            description={t("When off, what is playing at bedtime can finish.")}
            control={
              <Switch
                checked={!!p.stopAtBedtime}
                onChange={(e) => onChange({ stopAtBedtime: e.target.checked })}
                aria-label={t("Stop playback at bedtime")}
              />
            }
          />
        </>
      ) : null}
    </>
  );
}

function parentGroupLabels(groups: ViewerGroup[]): Map<string, string> {
  const byName = new Map<string, ViewerGroup[]>();
  for (const group of groups) {
    const name = group.name.trim().toLocaleLowerCase();
    const matches = byName.get(name) ?? [];
    matches.push(group);
    byName.set(name, matches);
  }

  const labels = new Map<string, string>();
  for (const matches of byName.values()) {
    if (matches.length === 1) {
      labels.set(matches[0]!.id, matches[0]!.name);
      continue;
    }
    const bySize = new Map<number, ViewerGroup[]>();
    for (const group of matches) {
      const count = group.viewerIds.length;
      const peers = bySize.get(count) ?? [];
      peers.push(group);
      bySize.set(count, peers);
    }
    for (const [count, peers] of bySize) {
      const members = tn(count, "{count} member", "{count} members");
      peers.sort((a, b) => a.id.localeCompare(b.id));
      peers.forEach((group, index) => {
        const label = `${group.name} · ${members}`;
        labels.set(group.id, peers.length > 1 ? `${label} (${formatNumber(index + 1)})` : label);
      });
    }
  }
  return labels;
}

/** Parents can be individual viewers or existing profile groups. */
export function ParentsRow({
  viewerId,
  parents,
  choices,
  groups,
  groupIds,
  onChanged,
}: {
  viewerId: number;
  parents: ViewerRef[];
  choices: ViewerRef[];
  groups: ViewerGroup[];
  groupIds: string[];
  onChanged: (next: ViewerSafety) => void;
}) {
  const [busy, setBusy] = useState(false);
  const linked = parents.map((parent) => parent.id);
  const groupLabels = parentGroupLabels(groups);
  const candidates = [
    ...choices
      .filter((viewer) => !linked.includes(viewer.id))
      .map((viewer) => ({
        value: `viewer:${viewer.id}`,
        label: viewer.name,
      })),
    ...groups
      .filter((group) => !groupIds.includes(group.id))
      .map((group) => ({
        value: `group:${group.id}`,
        label: groupLabels.get(group.id) ?? group.name,
        hint: t("Group"),
      })),
  ];
  const save = async (parents: number[], groupIds: string[]) => {
    setBusy(true);
    try {
      onChanged(
        await apiFetch<ViewerSafety>(`/safety/viewers/${viewerId}/parents`, {
          method: "PUT",
          body: JSON.stringify({ parents, groupIds }),
        }),
      );
      toast.success(t("Parents saved"));
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const assignments = [
    ...parents.map((parent) => ({
      key: `viewer:${parent.id}`,
      name: parent.name,
      remove: () =>
        void save(
          linked.filter((id) => id !== parent.id),
          groupIds,
        ),
    })),
    ...groups
      .filter((group) => groupIds.includes(group.id))
      .map((group) => ({
        key: `group:${group.id}`,
        name: groupLabels.get(group.id) ?? group.name,
        remove: () =>
          void save(
            linked,
            groupIds.filter((id) => id !== group.id),
          ),
      })),
  ];
  return (
    <div className="space-y-3 py-3">
      {assignments.length > 0 && (
        <ul className="flex flex-wrap gap-2" aria-label={t("Parents")}>
          {assignments.map((parent) => (
            <li key={parent.key}>
              <Badge variant="secondary" className="gap-1 pr-1">
                {parent.name}
                <button
                  type="button"
                  className="rounded-sm p-0.5 hover:bg-black/10 disabled:opacity-50"
                  aria-label={t("Remove {name} as a parent", { name: parent.name })}
                  onClick={parent.remove}
                  disabled={busy}
                >
                  <X size={12} />
                </button>
              </Badge>
            </li>
          ))}
        </ul>
      )}
      <SearchSelect
        {...searchSelectLabels()}
        ariaLabel={t("Add a parent")}
        placeholder={t("Add a parent…")}
        value=""
        options={candidates}
        disabled={busy || candidates.length === 0}
        onChange={(value) => {
          if (value.startsWith("viewer:")) void save([...linked, Number(value.slice(7))], groupIds);
          if (value.startsWith("group:")) void save(linked, [...groupIds, value.slice(6)]);
        }}
      />
    </div>
  );
}

async function grantBonus(viewerId: number, minutes: number): Promise<WatchStatus> {
  try {
    const next = await apiFetch<WatchStatus>(`/safety/viewers/${viewerId}/bonus`, {
      method: "POST",
      body: JSON.stringify({ minutes }),
    });
    toast.success(t("Added {time} for today", { time: formatMinutes(minutes) }));
    return next;
  } catch (e) {
    toast.error(errorMessage(e));
    throw e;
  }
}

/** Today's watch time in one sentence. */
export function watchSummary(watch: WatchStatus): string {
  const used = Math.floor(watch.usedSeconds / 60);
  const left = Math.ceil(watch.leftSeconds / 60);
  const text = watch.limited
    ? watch.exhausted
      ? t("{used} watched. Today's watch time is used up.", { used: formatMinutes(used) })
      : t("{used} watched, {left} left.", {
          used: used ? formatMinutes(used) : unit(0, "minute"),
          left: formatMinutes(left),
        })
    : t("{used} watched. No daily limit today.", {
        used: used ? formatMinutes(used) : unit(0, "minute"),
      });
  return watch.bonusMinutes
    ? `${text} ${t("Includes {time} of bonus time.", { time: formatMinutes(watch.bonusMinutes) })}`
    : text;
}

export function WatchUsage({ watch }: { watch: WatchStatus }) {
  if (!watch.limited) return <p className="text-sm text-fg-muted">{watchSummary(watch)}</p>;
  const limit = Math.max(0, watch.limitMinutes + watch.bonusMinutes);
  const used = Math.floor(watch.usedSeconds / 60);
  const value = t("{used} of {limit}", {
    used: used ? formatMinutes(used) : unit(0, "minute"),
    limit: formatMinutes(limit),
  });
  return (
    <div className="space-y-2" role="status">
      <p className={watch.exhausted ? "text-sm font-semibold text-warning" : "text-sm text-fg"}>
        {watch.exhausted && <>{t("Used up today")} · </>}
        {value}
      </p>
      <Progress
        aria-label={t("Watch time")}
        aria-valuetext={value}
        value={limit > 0 ? (watch.usedSeconds / (limit * 60)) * 100 : 100}
        className={watch.exhausted ? "[&>div]:bg-warning" : undefined}
      />
    </div>
  );
}

export function BonusMenu({
  busy,
  onBonus,
  label = t("Add bonus time"),
}: {
  busy: boolean;
  onBonus: (minutes: number) => void;
  label?: string;
}) {
  return (
    <ActionMenu
      variant="outline"
      size="sm"
      disabled={busy}
      items={[15, 30, 60].map((minutes) => ({
        key: String(minutes),
        label: formatMinutes(minutes),
        onSelect: () => onBonus(minutes),
      }))}
    >
      {label} <ChevronDown size={14} />
    </ActionMenu>
  );
}
