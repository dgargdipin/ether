import { Badge, Button, Input, Select, toast } from "@braedonsaunders/appkit-ui";
import { RotateCcw } from "lucide-react";
import { useEffect, useId, useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Field } from "../../components/fields";
import { t, tn } from "../../i18n";
import { ApiError } from "../../lib/api";
import { formatBytes } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  MEDIA_TV,
  PROFILE_DOWNLOAD,
  PROFILE_NONE,
  normalizeInfoHash,
  qualityLabel,
  releaseIndexerLabel,
  releaseConsole,
  type ConsoleSeasonEpisode,
  type ConsoleSeasonSearch,
  type Pin,
  type PinBatchItem,
} from "../../lib/releases";
import { RecordDrawer } from "../sources/form";
import { OriginFilter } from "./OriginFilter";
import { PinModeField } from "./pinMode";

interface PinBatchError {
  pins?: Pin[];
  failures?: { key: string; reason: string }[];
}

function pinFailureMessage(reason: string): string {
  switch (reason) {
    case "unknown_release":
      return t("This release is no longer available in these results. Search again.");
    case "invalid_hash":
      return t("Enter a 40-character hex or 32-character base32 info hash.");
    case "invalid_episode":
    case "invalid_choice":
      return t("No matching release");
    case "name_too_long":
    case "note_too_long":
      return t("Use 500 characters or fewer.");
    case "not_media":
      return t("This release is not a video file.");
    case "too_many_pins":
      return t("Choose up to 500 episodes at a time.");
    case "save_failed":
      return t("Couldn't save");
    default:
      return t("Try again");
  }
}

export interface SeasonPinTarget {
  key?: string;
  show?: string;
  season?: number;
}

const pad = (n: number | undefined) => String(n ?? 0).padStart(2, "0");

function bestChoices(data: ConsoleSeasonSearch | null): Record<string, string> {
  const next: Record<string, string> = {};
  for (const ep of data?.episodes ?? []) {
    next[ep.key] = ep.winner || ep.releases?.[0]?.release.id || "";
  }
  return next;
}

/**
 * Bulk-pin a release for every aired episode in a season: defaults to each
 * episode's highest-ranked candidate, lets the owner switch to a season pack's
 * per-episode files or override individual episodes, and saves in one action.
 */
export function SeasonPinDrawer({
  open,
  target,
  label,
  onClose,
  onPinned,
}: {
  open: boolean;
  target: SeasonPinTarget | null;
  label?: string;
  onClose: () => void;
  onPinned?: (pins: Pin[]) => void;
}) {
  const id = useId();
  const [profile, setProfile] = useState("");
  const [freshTick, setFreshTick] = useState(0);
  const [sourceMode, setSourceMode] = useState("best");
  const [origin, setOrigin] = useState("");
  const [choices, setChoices] = useState<Record<string, string>>({});
  const [hashValue, setHashValue] = useState("");
  const [hashName, setHashName] = useState("");
  const [note, setNote] = useState("");
  const [fallback, setFallback] = useState(false);
  const [saving, setSaving] = useState(false);
  const [savedPins, setSavedPins] = useState<Set<string>>(() => new Set());
  const [saveError, setSaveError] = useState<{ episodes: string; details: string[] } | null>(null);

  const targetKey = target ? `${target.key ?? ""}|${target.show ?? ""}|${target.season ?? ""}` : "";

  const profiles = useAsync(
    () => (open ? releaseConsole.profiles(MEDIA_TV) : Promise.resolve(null)),
    [open],
  );

  const result = useAsync<ConsoleSeasonSearch | null>(
    (signal) =>
      open && target
        ? releaseConsole.season(target, { profile, fresh: freshTick > 0 }, signal)
        : Promise.resolve(null),
    [open],
    JSON.stringify([targetKey, profile, freshTick]),
  );

  useEffect(() => {
    if (!open) {
      setFreshTick(0);
      setSourceMode("best");
      setOrigin("");
      setChoices({});
      setHashValue("");
      setHashName("");
      setNote("");
      setFallback(false);
      setSavedPins(new Set());
      setSaveError(null);
    }
  }, [open, targetKey]);

  useEffect(() => {
    if (result.data) {
      setSourceMode("best");
      setChoices(bestChoices(result.data));
      setSaveError(null);
    }
  }, [result.data]);

  const data = result.data;
  const episodes = data?.episodes ?? [];
  const packs = data?.packs ?? [];
  const listedProfiles = profiles.data?.profiles ?? [];
  const normalizedHash = normalizeInfoHash(hashValue);

  const activePack = sourceMode.startsWith("pack:")
    ? (packs.find((p) => `pack:${p.id}` === sourceMode) ?? null)
    : null;

  const applySourceMode = (mode: string) => {
    setSourceMode(mode);
    if (!data || mode === "hash") return;
    if (mode === "best") {
      setChoices(bestChoices(data));
      return;
    }
    const pack = packs.find((p) => `pack:${p.id}` === mode);
    if (!pack) return;
    const next: Record<string, string> = {};
    for (const ep of episodes) {
      next[ep.key] = pack.episodeReleases[ep.key] ?? "";
    }
    setChoices(next);
  };

  const selectedPins: PinBatchItem[] =
    sourceMode === "hash"
      ? normalizedHash
        ? episodes.map((ep) => ({
            key: ep.key,
            infoHash: hashValue.trim(),
            ...(hashName.trim() ? { name: hashName.trim() } : {}),
          }))
        : []
      : episodes
          .map((ep) => ({ key: ep.key, releaseId: choices[ep.key] ?? "" }))
          .filter((item) => item.releaseId !== "");

  const reportSaveFailure = (response: PinBatchError | null, error?: unknown) => {
    const saved = response?.pins ?? [];
    if (saved.length > 0) {
      onPinned?.(saved);
      setSavedPins((previous) => new Set([...previous, ...saved.map((pin) => pin.titleKey)]));
    }
    const savedKeys = new Set(saved.map((pin) => pin.titleKey));
    const labels = new Map(episodes.map((ep) => [ep.key, `E${pad(ep.episode)}`]));
    const failures = new Map<string, string[]>();
    for (const { key, reason } of response?.failures ?? []) {
      const label = labels.get(key);
      if (label) failures.set(reason, [...(failures.get(reason) ?? []), label]);
    }
    const details = Array.from(failures, ([reason, labels]) => {
      const message = pinFailureMessage(reason);
      return `${labels.join(", ")} — ${message}`;
    });
    if (details.length === 0) {
      const code = error instanceof ApiError ? error.code : "";
      details.push(
        error instanceof ApiError && error.status === 401
          ? t("Your session has expired. Sign in again.")
          : code === "network"
            ? t("Check your connection and try again.")
            : pinFailureMessage(code),
      );
    }
    setSaveError({
      episodes: selectedPins
        .filter((pin) => !savedKeys.has(pin.key))
        .map((pin) => labels.get(pin.key))
        .join(", "),
      details,
    });
  };

  const save = async () => {
    if (saving || selectedPins.length === 0) return;
    setSaving(true);
    setSaveError(null);
    try {
      const saved = await releaseConsole.pinBatch(selectedPins, note, fallback, data?.pinSearch);
      const savedKeys = new Set(saved.map((pin) => pin.titleKey));
      if (selectedPins.some((pin) => !savedKeys.has(pin.key))) {
        reportSaveFailure({ pins: saved });
        return;
      }
      onPinned?.(saved);
      onClose();
      toast.success(tn(saved.length, "Pinned {count} episode", "Pinned {count} episodes"), {
        description: saved.some((pin) => pin.blocklistRemoved)
          ? t("Removed from the blocklist")
          : undefined,
      });
    } catch (e) {
      reportSaveFailure(e instanceof ApiError ? (e.body as PinBatchError | null) : null, e);
    } finally {
      setSaving(false);
    }
  };

  return (
    <RecordDrawer
      open={open}
      title={t("Pin a release for every episode")}
      description={data?.titleName || label}
      onClose={() => {
        if (!saving) onClose();
      }}
      onSave={() => void save()}
      saving={saving}
      saveDisabled={result.loading || Boolean(result.error) || selectedPins.length === 0}
      saveButtonClassName="h-auto max-w-full py-1.5 whitespace-normal"
      saveLabel={
        selectedPins.length > 0
          ? tn(selectedPins.length, "Pin {count} episode", "Pin {count} episodes")
          : t("Pin releases")
      }
      tools={
        saveError ? (
          <div
            role="alert"
            className="max-h-[25dvh] w-full min-w-0 overflow-y-auto rounded-md border border-danger p-2 text-sm break-words"
          >
            <p className="font-medium">{t("Could not confirm pins for these episodes")}</p>
            <p>{saveError.episodes}</p>
            <ul>
              {saveError.details.map((detail) => (
                <li key={detail}>{detail}</li>
              ))}
            </ul>
          </div>
        ) : null
      }
    >
      <fieldset disabled={saving} className="min-w-0 space-y-4">
        <div className="flex flex-wrap items-end gap-3">
          <Field
            label={t("Quality profile")}
            htmlFor={`${id}-profile`}
            className="min-w-0 flex-1 basis-48"
          >
            <Select
              id={`${id}-profile`}
              aria-label={t("Quality profile")}
              value={profile}
              onChange={(e) => setProfile(e.target.value)}
            >
              <option value="">
                {profiles.data?.default
                  ? t("Default ({profile})", { profile: profiles.data.default })
                  : t("Default")}
              </option>
              {listedProfiles.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
              <option value={PROFILE_NONE}>{t("No profile limits")}</option>
              <option value={PROFILE_DOWNLOAD}>{t("Offline download")}</option>
            </Select>
          </Field>
          <Button
            variant="outline"
            size="sm"
            disabled={result.loading}
            onClick={() => setFreshTick((n) => n + 1)}
          >
            <RotateCcw size={14} /> {t("Search again")}
          </Button>
        </div>

        {episodes.length > 0 ? (
          <div className="space-y-2">
            <OriginFilter
              sources={[
                ...packs,
                ...episodes.flatMap((ep) =>
                  (ep.releases ?? []).map((row) => ({
                    indexer: row.release.indexer,
                    origin: row.origin,
                  })),
                ),
              ]}
              value={origin}
              onChange={setOrigin}
            />
            <Field label={t("Release source")} htmlFor={`${id}-source`}>
              <Select
                id={`${id}-source`}
                aria-label={t("Release source")}
                triggerClassName="min-w-0 max-w-full"
                value={sourceMode}
                onChange={(e) => applySourceMode(e.target.value)}
              >
                <option value="best">{t("Best release per episode")}</option>
                {packs
                  .filter((pack) => !origin || pack.origin?.id === origin || pack === activePack)
                  .map((pack) => (
                    <option key={pack.id} value={`pack:${pack.id}`}>
                      {t("Season pack · {name} ({quality})", {
                        name: pack.name,
                        quality: qualityLabel(pack.info),
                      })}
                      {pack.origin ? ` · ${releaseIndexerLabel(pack.indexer, pack.origin)}` : ""}
                    </option>
                  ))}
                <option value="hash">{t("Pin by info hash")}</option>
              </Select>
            </Field>
            {activePack ? (
              <div className="rounded-lg border border-border bg-bg-subtle px-3 py-2 text-xs text-fg-muted">
                <p className="break-all font-mono text-fg">{activePack.name}</p>
                <p className="mt-0.5">
                  {qualityLabel(activePack.info)} · {formatBytes(activePack.size)} ·{" "}
                  {releaseIndexerLabel(activePack.indexer, activePack.origin)} ·{" "}
                  {tn(
                    Object.keys(activePack.episodeReleases).length,
                    "Covers {count} episode",
                    "Covers {count} episodes",
                  )}
                </p>
              </div>
            ) : null}
          </div>
        ) : null}

        {data?.partial && !result.loading && !result.error ? (
          <p
            role="status"
            className="rounded-lg border border-border bg-bg-subtle p-3 text-sm text-fg"
          >
            {t("Some sources did not finish. You can use these results or search again.")}
          </p>
        ) : null}

        {result.error ? (
          <ErrorPanel error={result.error} onRetry={() => void result.reload()} />
        ) : result.loading || !data ? (
          <div className="space-y-2">
            <p className="text-xs text-fg-muted">{t("Searching releases for every episode…")}</p>
            <LoadingRows rows={4} />
          </div>
        ) : episodes.length === 0 ? (
          <p className="text-sm text-fg-muted">{t("No aired episodes in this season yet.")}</p>
        ) : sourceMode === "hash" ? (
          <div className="space-y-4 rounded-lg border border-border bg-bg-subtle p-3">
            <p className="text-xs text-fg-muted">
              {t(
                "Pins every aired episode in this season to a season pack already on your debrid account.",
              )}
            </p>
            <Field
              label={t("Info hash")}
              htmlFor={`${id}-hash`}
              hint={
                hashValue.trim() && !normalizedHash
                  ? t("Enter a 40-character hex or 32-character base32 info hash.")
                  : t("40-character hex or 32-character base32 info hash.")
              }
            >
              <Input
                id={`${id}-hash`}
                className="font-mono"
                value={hashValue}
                autoComplete="off"
                spellCheck={false}
                onChange={(e) => setHashValue(e.currentTarget.value)}
                placeholder="0123456789abcdef0123456789abcdef01234567"
              />
            </Field>
            <Field
              label={t("Release name")}
              htmlFor={`${id}-hash-name`}
              hint={t("Optional: shown until Ether reads the file name.")}
            >
              <Input
                id={`${id}-hash-name`}
                value={hashName}
                maxLength={500}
                onChange={(e) => setHashName(e.currentTarget.value)}
                placeholder={t("e.g. Show.S01.1080p.WEB-DL")}
              />
            </Field>
          </div>
        ) : (
          <ul className="divide-y divide-border rounded-lg border border-border">
            {episodes.map((ep: ConsoleSeasonEpisode) => {
              const epReleases = ep.releases ?? [];
              const chosenId = choices[ep.key] ?? "";
              const chosenRow = epReleases.find((r) => r.release.id === chosenId);
              const chosen = chosenRow?.release;
              const visibleReleases = epReleases.filter(
                (r) => !origin || r.origin?.id === origin || r === chosenRow,
              );
              const code = `E${pad(ep.episode)}${ep.title ? ` · ${ep.title}` : ""}`;
              return (
                <li key={ep.key} className="space-y-2 px-3 py-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="text-sm font-medium text-fg">{code}</span>
                    {ep.pin || savedPins.has(ep.key) ? (
                      <Badge variant="secondary">{t("Pinned")}</Badge>
                    ) : null}
                  </div>
                  <Select
                    aria-label={t("Release for {episode}", { episode: code })}
                    triggerClassName="min-w-0 max-w-full"
                    value={chosenId}
                    disabled={epReleases.length === 0}
                    onChange={(e) => setChoices((prev) => ({ ...prev, [ep.key]: e.target.value }))}
                  >
                    <option value="">
                      {epReleases.length ? t("Skip this episode") : t("No matching release")}
                    </option>
                    {visibleReleases.map((cr) => (
                      <option key={cr.release.id} value={cr.release.id}>
                        {`${cr.release.name} (${qualityLabel(cr.release.info)} · ${formatBytes(cr.release.size)} · ${releaseIndexerLabel(cr.release.indexer, cr.origin)})`}
                      </option>
                    ))}
                  </Select>
                  {chosen ? (
                    <p className="text-xs text-fg-muted">
                      <span className="break-all font-mono text-fg">{chosen.name}</span>
                      {" · "}
                      {qualityLabel(chosen.info)} · {formatBytes(chosen.size)} ·{" "}
                      {releaseIndexerLabel(chosen.indexer, chosenRow?.origin)}
                    </p>
                  ) : activePack && !activePack.episodeReleases[ep.key] ? (
                    <p className="text-xs text-fg-subtle">
                      {t("This pack does not cover this episode.")}
                    </p>
                  ) : epReleases.length === 0 ? (
                    <p className="text-xs text-fg-subtle">
                      {t("No matching release found for this profile.")}
                    </p>
                  ) : null}
                </li>
              );
            })}
          </ul>
        )}

        <PinModeField id={`${id}-mode`} fallback={fallback} onChange={setFallback} />

        <Field label={t("Note")} htmlFor={`${id}-note`}>
          <Input
            id={`${id}-note`}
            value={note}
            maxLength={500}
            onChange={(e) => setNote(e.currentTarget.value)}
            placeholder={t("e.g. Blu-ray remux pack with original audio")}
          />
        </Field>
      </fieldset>
    </RecordDrawer>
  );
}
