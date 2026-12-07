import {
  Switch,
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  MultiSelect,
  SettingsSection,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { useAppOptional } from "../app-context";
import { t, tn } from "../i18n";
import { apiFetch, errorMessage } from "../lib/api";
import { DailyLimitField } from "./DailyLimitField";
import { Drawer } from "./Drawer";
import { environmentLockNote, SchemaField } from "../pages/settings/SchemaForm";
import { SettingsRow } from "./SettingsRow";

type Result = {
  indexers: {
    id: string;
    name: string;
    dailyLimit: number;
    unlimitedDailyLimit?: boolean;
    dailyGrabs: number;
    /** "torrent" for Torznab indexers; empty or "usenet" for Newznab. */
    protocol?: string;
  }[];
  imported: boolean;
  /** Enabled source indexers skipped for an unsupported protocol. Import is additive when no tags are chosen. */
  skippedUnknownProtocol?: number;
  warnings?: string[];
  /** "ok" after a read, "unreachable" when Prowlarr could not be read. */
  status?: string;
  /** True when a failed sync left the previous indexers in place. */
  kept?: boolean;
  /** Indexers disabled because they no longer have a chosen tag. */
  stopped?: number;
};

type Tag = { id: number; label: string };

type Saved = {
  config?: {
    disabled?: boolean;
    url?: string;
    apiKey?: string;
    dailyLimit?: number;
    unlimitedDailyLimit?: boolean;
    dailyGrabs?: number;
    priority?: number;
    tags?: number[];
  };
  status?: string;
  kept?: boolean;
};

function useProwlarrImport({
  active = true,
  onImported,
}: {
  active?: boolean;
  onImported?: () => void;
}) {
  const [disabled, setDisabled] = useState(false);
  const [url, setURL] = useState("");
  const [key, setKey] = useState("");
  const [dailyLimit, setDailyLimit] = useState(0);
  const [unlimitedDailyLimit, setUnlimitedDailyLimit] = useState(false);
  const [dailyGrabs, setDailyGrabs] = useState(0);
  const [priority, setPriority] = useState(0);
  const [tags, setTags] = useState<string[]>([]);
  const [tagOptions, setTagOptions] = useState<Tag[]>([]);
  const [tagsLoaded, setTagsLoaded] = useState(false);
  const [result, setResult] = useState<Result | null>(null);
  const [status, setStatus] = useState("");
  const [kept, setKept] = useState(false);
  const [busy, setBusy] = useState(false);

  const options = tagOptions.map((tag) => ({ value: String(tag.id), label: tag.label }));
  for (const id of tags) {
    if (!options.some((o) => o.value === id))
      options.push({ value: id, label: t("Tag {id}", { id }) });
  }

  async function loadTags(nextURL = url, nextKey = key) {
    const r = await apiFetch<{ tags: Tag[] }>("/playback/prowlarr/tags", {
      method: "POST",
      body: JSON.stringify({ config: { url: nextURL, apiKey: nextKey } }),
    });
    setTagOptions(r.tags ?? []);
    setTagsLoaded(true);
  }

  useEffect(() => {
    if (!active) return;
    let live = true;
    apiFetch<Saved>("/playback/prowlarr")
      .then(async (saved) => {
        if (!live) return;
        setDisabled(Boolean(saved.config?.disabled));
        const nextURL = saved.config?.url ?? "";
        const nextKey = saved.config?.apiKey ?? "";
        setURL((prev) => prev || nextURL);
        setKey((prev) => prev || nextKey);
        if (saved.config?.dailyLimit !== undefined) setDailyLimit(saved.config.dailyLimit);
        if (saved.config?.unlimitedDailyLimit !== undefined) {
          setUnlimitedDailyLimit(Boolean(saved.config.unlimitedDailyLimit));
        }
        if (saved.config?.dailyGrabs !== undefined) setDailyGrabs(saved.config.dailyGrabs);
        if (saved.config?.priority !== undefined) setPriority(saved.config.priority);
        setTags((prev) => (prev.length ? prev : (saved.config?.tags ?? []).map(String)));
        setStatus((prev) => prev || saved.status || "");
        setKept((prev) => prev || Boolean(saved.kept));
        if (!saved.config?.disabled && nextURL && nextKey) {
          try {
            const r = await apiFetch<{ tags: Tag[] }>("/playback/prowlarr/tags", {
              method: "POST",
              body: JSON.stringify({ config: { url: nextURL, apiKey: nextKey } }),
            });
            if (!live) return;
            setTagOptions(r.tags ?? []);
            setTagsLoaded(true);
          } catch {
            // The picker still shows the saved tag ids.
          }
        }
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [active]);

  function configBody() {
    const config: {
      disabled: boolean;
      url: string;
      apiKey: string;
      dailyLimit: number;
      unlimitedDailyLimit?: boolean;
      dailyGrabs: number;
      priority: number;
      tags?: number[];
    } = { disabled, url, apiKey: key, dailyLimit, dailyGrabs, priority };
    if (unlimitedDailyLimit) config.unlimitedDailyLimit = true;
    if (tags.length) config.tags = tags.map(Number);
    return config;
  }

  async function run(commit: boolean) {
    setBusy(true);
    try {
      const r = await apiFetch<Result>("/playback/prowlarr", {
        method: "POST",
        body: JSON.stringify({ config: configBody(), import: commit }),
      });
      setResult(r);
      setStatus(r.status ?? "");
      setKept(Boolean(r.kept));
      if (r.status === "unreachable") return;
      if (commit) {
        toast.success(t("Prowlarr indexers imported"));
        onImported?.();
      }
    } catch (e) {
      setStatus("unreachable");
      setKept(false);
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return {
    disabled,
    setDisabled,
    url,
    setURL,
    key,
    setKey,
    dailyLimit,
    setDailyLimit,
    unlimitedDailyLimit,
    setUnlimitedDailyLimit,
    tags,
    setTags,
    tagOptions,
    tagsLoaded,
    options,
    result,
    setResult,
    status,
    kept,
    busy,
    loadTags,
    run,
  };
}

type ProwlarrState = ReturnType<typeof useProwlarrImport>;

function ProwlarrFields({ s }: { s: ProwlarrState }) {
  const boot = useAppOptional()?.boot;
  const locked = boot?.locked ?? [];
  const wholeLocked = locked.includes("prowlarr");
  const disabledLocked = wholeLocked || locked.includes("prowlarr.disabled");
  const tagsLocked = wholeLocked || locked.includes("prowlarr.tags");
  const dailyLimitEnv =
    boot?.environmentLocks?.["prowlarr.dailyLimit"] ??
    boot?.environmentLocks?.["prowlarr.unlimitedDailyLimit"];
  const dailyLimitPolicy =
    wholeLocked ||
    locked.includes("prowlarr.dailyLimit") ||
    locked.includes("prowlarr.unlimitedDailyLimit");
  const dailyLimitLockNote = dailyLimitEnv
    ? environmentLockNote(dailyLimitEnv)
    : dailyLimitPolicy
      ? t("Fixed by operator policy")
      : undefined;

  return (
    <>
      {s.status === "unreachable" ? (
        <Alert variant="warning">
          <AlertTitle>{t("Prowlarr is unreachable")}</AlertTitle>
          {s.kept ? (
            <AlertDescription>{t("Still using the last indexers.")}</AlertDescription>
          ) : null}
        </Alert>
      ) : null}
      <label className="flex items-center justify-between gap-3 rounded-md border border-border px-3 py-2 text-sm">
        <span className="font-medium">{t("Enabled")}</span>
        <Switch
          aria-label={t("Enabled")}
          checked={!s.disabled}
          disabled={disabledLocked}
          onChange={(e) => s.setDisabled(!e.currentTarget.checked)}
        />
      </label>
      <SettingsSection title="Prowlarr">
        <SchemaField
          def={{
            key: "url",
            label: t("Prowlarr URL"),
            kind: "url",
            placeholder: "http://localhost:9696",
          }}
          value={s.url}
          path="prowlarr.url"
          onChange={(value) => {
            s.setURL(String(value));
            s.setResult(null);
          }}
        />
        <SchemaField
          def={{ key: "apiKey", label: t("Prowlarr API key"), kind: "secret" }}
          value={s.key}
          path="prowlarr.apiKey"
          onChange={(value) => {
            s.setKey(String(value));
            s.setResult(null);
          }}
        />
        <SettingsRow
          title={t("Tags")}
          description={t("Leave empty to use every indexer.")}
          control={
            <div className="space-y-2 sm:w-72">
              <MultiSelect
                value={s.tags}
                disabled={tagsLocked}
                onChange={(next) => {
                  s.setTags(next);
                  s.setResult(null);
                }}
                options={s.options}
                ariaLabel={t("Indexer tags")}
                placeholder={t("All tags")}
                searchPlaceholder={t("Search…")}
                noMatchesLabel={t("No matches")}
                clearLabel={t("Clear")}
                selectAllLabel={t("Select all")}
                clearable
                maxVisibleValues={4}
              />
              <Button
                variant="outline"
                size="sm"
                disabled={s.busy || !s.url || !s.key || tagsLocked}
                onClick={() =>
                  void s.loadTags().catch((e) => {
                    toast.error(errorMessage(e));
                  })
                }
              >
                {t("Load tags")}
              </Button>
              {s.tagsLoaded && s.tagOptions.length === 0 ? (
                <p className="text-xs text-fg-muted">{t("No tags on this Prowlarr.")}</p>
              ) : null}
            </div>
          }
        />
        <DailyLimitField
          dailyLimit={s.dailyLimit}
          unlimitedDailyLimit={s.unlimitedDailyLimit}
          lockNote={dailyLimitLockNote}
          onChange={(next) => {
            s.setDailyLimit(next.dailyLimit);
            s.setUnlimitedDailyLimit(next.unlimitedDailyLimit);
            s.setResult(null);
          }}
        />
      </SettingsSection>
    </>
  );
}

function ProwlarrActionButtons({ s }: { s: ProwlarrState }) {
  return (
    <>
      <Button
        variant="outline"
        disabled={s.busy || !s.url || !s.key}
        onClick={() => void s.run(false)}
      >
        {t("Preview indexers")}
      </Button>
      <Button
        disabled={s.busy || !s.result || s.result.imported || !s.key}
        onClick={() => void s.run(true)}
      >
        {t("Import indexers")}
      </Button>
    </>
  );
}

function ProwlarrResults({ s }: { s: ProwlarrState }) {
  const { result } = s;
  return (
    <>
      {result?.stopped ? (
        <p className="text-sm text-fg-muted">
          {tn(
            result.stopped,
            "{count} indexer no longer has a chosen tag",
            "{count} indexers no longer have a chosen tag",
          )}
        </p>
      ) : null}
      {result && (
        <ul className="space-y-2 text-sm">
          {result.indexers.map((i) => (
            <li key={i.id} className="flex flex-wrap items-center gap-2">
              <Badge variant="outline">{i.protocol === "torrent" ? "Torznab" : "Newznab"}</Badge>
              <span>
                {i.unlimitedDailyLimit
                  ? t("{name} · Unlimited", { name: i.name })
                  : i.dailyLimit > 0
                    ? tn(
                        i.dailyLimit,
                        "{name} · {count} API request a day",
                        "{name} · {count} API requests a day",
                        { name: i.name },
                      )
                    : t("{name} · Automatic limits", { name: i.name })}
              </span>
            </li>
          ))}
        </ul>
      )}
      {result?.skippedUnknownProtocol ? (
        <p className="text-sm text-fg-muted">
          {tn(
            result.skippedUnknownProtocol,
            "Skipped {count} indexer with an unsupported protocol",
            "Skipped {count} indexers with an unsupported protocol",
          )}
        </p>
      ) : null}
      {result?.warnings?.length ? (
        <Alert variant="warning">
          <AlertTitle>{t("Worth knowing")}</AlertTitle>
          <AlertDescription>
            <ul className="mt-1 list-disc space-y-1 pl-5">
              {result.warnings.map((w) => (
                <li key={w}>{w}</li>
              ))}
            </ul>
          </AlertDescription>
        </Alert>
      ) : null}
    </>
  );
}

/** Preview and import the Usenet and torrent indexers a Prowlarr instance already manages. */
export function ProwlarrImport({ onImported }: { onImported?: () => void }) {
  const s = useProwlarrImport({ onImported });
  return (
    <div className="space-y-4">
      <ProwlarrFields s={s} />
      <div className="flex flex-wrap gap-2">
        <ProwlarrActionButtons s={s} />
      </div>
      <ProwlarrResults s={s} />
    </div>
  );
}

/** Drawer wrapper for Prowlarr sync with Cancel, Preview and Import in a sticky footer. */
export function ProwlarrImportDrawer({
  open,
  onClose,
  onImported,
}: {
  open: boolean;
  onClose: () => void;
  onImported?: () => void;
}) {
  const s = useProwlarrImport({ active: open, onImported });
  return (
    <Drawer
      open={open}
      onClose={() => {
        if (!s.busy) onClose();
      }}
      title={t("Import from Prowlarr")}
      description={t("Sync indexers from Prowlarr.")}
      size="lg"
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={s.busy}>
            {t("Cancel")}
          </Button>
          <ProwlarrActionButtons s={s} />
        </div>
      }
    >
      <div className="space-y-4">
        <ProwlarrFields s={s} />
        <ProwlarrResults s={s} />
      </div>
    </Drawer>
  );
}
