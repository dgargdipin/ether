import { Select } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { t, tn } from "../i18n";
import { formatNumber } from "../lib/format";
import type { ProwlarrImportProvenance } from "../lib/types";
import { NumberInput } from "./fields";
import { SettingsRow } from "./SettingsRow";

type DailyLimitMode = "unknown" | "unlimited" | "custom";

function modeFor(dailyLimit: number, unlimitedDailyLimit?: boolean): DailyLimitMode {
  if (unlimitedDailyLimit) return "unlimited";
  if (dailyLimit > 0) return "custom";
  return "unknown";
}

export function formatDailyLimitLabel(dailyLimit: number, unlimitedDailyLimit?: boolean): string {
  if (unlimitedDailyLimit) return t("Unlimited");
  if (dailyLimit > 0) {
    return tn(
      dailyLimit,
      "{count} request a day (searches and downloads)",
      "{count} requests a day (searches and downloads)",
    );
  }
  return t("Unknown (Ether assumes {count})", { count: formatNumber(1000) });
}

export function prowlarrLimitMatches(
  dailyLimit: number,
  unlimitedDailyLimit: boolean | undefined,
  prowlarrImport: ProwlarrImportProvenance,
): boolean {
  return (
    dailyLimit === (prowlarrImport.dailyLimit ?? 0) &&
    Boolean(unlimitedDailyLimit) === Boolean(prowlarrImport.unlimitedDailyLimit)
  );
}

/**
 * Shared Daily limit control for both an individual indexer drawer and the
 * Prowlarr connection: Unknown (Ether assumes 1,000), Unlimited, or a number.
 */
export function DailyLimitField({
  dailyLimit,
  unlimitedDailyLimit,
  prowlarrImport,
  usedToday,
  error,
  disabled,
  lockNote,
  onChange,
}: {
  dailyLimit: number;
  unlimitedDailyLimit?: boolean;
  prowlarrImport?: ProwlarrImportProvenance;
  usedToday?: number;
  error?: string;
  disabled?: boolean;
  lockNote?: string;
  onChange: (next: { dailyLimit: number; unlimitedDailyLimit: boolean }) => void;
}) {
  const mode = modeFor(dailyLimit, unlimitedDailyLimit);
  const [customDraft, setCustomDraft] = useState(() => (dailyLimit > 0 ? dailyLimit : 1000));

  useEffect(() => {
    if (dailyLimit > 0) setCustomDraft(dailyLimit);
  }, [dailyLimit]);

  const isDisabled = Boolean(disabled || lockNote);
  const provenance = prowlarrImport
    ? prowlarrLimitMatches(dailyLimit, unlimitedDailyLimit, prowlarrImport)
      ? t("Synced from Prowlarr ({value}).", {
          value: formatDailyLimitLabel(
            prowlarrImport.dailyLimit ?? 0,
            prowlarrImport.unlimitedDailyLimit,
          ),
        })
      : t("Set on this indexer (Prowlarr: {value}).", {
          value: formatDailyLimitLabel(
            prowlarrImport.dailyLimit ?? 0,
            prowlarrImport.unlimitedDailyLimit,
          ),
        })
    : null;

  const row = (
    <SettingsRow
      setting="indexer-daily-limit"
      title={t("Daily limit")}
      description={
        error ? (
          <span className="text-danger">{error}</span>
        ) : (
          <span className="block space-y-1">
            <span className="block">
              {t(
                "Counts searches, downloads and capability checks each day, and still pauses if the indexer asks Ether to wait.",
              )}
            </span>
            {provenance ? <span className="block text-fg-subtle">{provenance}</span> : null}
            {mode === "custom" && usedToday !== undefined ? (
              <span className="block tabular-nums text-fg-subtle">
                {t("{used} of {limit} requests used today (searches and downloads)", {
                  used: formatNumber(usedToday),
                  limit: formatNumber(dailyLimit),
                })}
              </span>
            ) : null}
          </span>
        )
      }
      control={
        <div className="space-y-2 sm:w-72">
          <Select
            aria-label={t("Daily limit")}
            value={mode}
            disabled={isDisabled}
            onChange={(e) => {
              const next = e.currentTarget.value as DailyLimitMode;
              if (next === "unlimited") {
                onChange({ dailyLimit: 0, unlimitedDailyLimit: true });
              } else if (next === "custom") {
                const n = Math.max(1, Math.round(customDraft || 1000));
                onChange({ dailyLimit: n, unlimitedDailyLimit: false });
              } else {
                onChange({ dailyLimit: 0, unlimitedDailyLimit: false });
              }
            }}
          >
            <option value="unknown">
              {t("Unknown (Ether assumes {count})", { count: formatNumber(1000) })}
            </option>
            <option value="unlimited">{t("Unlimited")}</option>
            <option value="custom">{t("Custom daily limit")}</option>
          </Select>
          {mode === "custom" ? (
            <NumberInput
              aria-label={t("Requests per day (searches and downloads)")}
              min={1}
              step={1}
              disabled={isDisabled}
              value={dailyLimit}
              onChange={(n) => {
                const clamped = Math.max(1, Math.round(n));
                setCustomDraft(clamped);
                onChange({ dailyLimit: clamped, unlimitedDailyLimit: false });
              }}
            />
          ) : null}
        </div>
      }
    />
  );

  if (lockNote) {
    return (
      <fieldset disabled aria-label={lockNote}>
        {row}
        <p className="px-4 pb-2 text-xs text-fg-muted">{lockNote}</p>
      </fieldset>
    );
  }
  return row;
}
