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
import { useLayoutEffect, useRef, useState } from "react";
import { useAppOptional } from "../app-context";
import { t, tn } from "../i18n";
import { ApiError, apiFetch, errorMessage } from "../lib/api";
import { DailyLimitField, formatDailyLimitLabel } from "./DailyLimitField";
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

function createDraft(config: Saved["config"] = {}) {
  return {
    disabled: config.disabled ?? false,
    connection: { url: config.url ?? "", apiKey: config.apiKey ?? "" },
    dailyLimit: config.dailyLimit ?? 0,
    unlimitedDailyLimit: config.unlimitedDailyLimit ?? false,
    dailyGrabs: config.dailyGrabs ?? 0,
    priority: config.priority ?? 0,
    tags: (config.tags ?? []).map(String),
  };
}

type Draft = ReturnType<typeof createDraft>;

function configBody({ connection, tags, unlimitedDailyLimit, ...settings }: Draft) {
  return {
    ...connection,
    ...settings,
    ...(unlimitedDailyLimit ? { unlimitedDailyLimit: true } : {}),
    ...(tags.length ? { tags: tags.map(Number) } : {}),
  };
}

type DrawerState = {
  draft: Draft;
  tagOptions: Tag[] | null;
  outcome: { draft: Draft; result: Result; preview: boolean } | null;
  status: string;
  kept: boolean;
  pending: "preview" | "import" | null;
};

function emptyState(): DrawerState {
  return {
    draft: createDraft(),
    tagOptions: null,
    outcome: null,
    status: "",
    kept: false,
    pending: null,
  };
}

function useProwlarrImport({
  active = true,
  onImported,
  onImporting,
}: {
  active?: boolean;
  onImported?: () => void | Promise<void>;
  onImporting?: (busy: boolean) => void;
}) {
  const [state, setState] = useState(emptyState);
  // Update the current snapshot synchronously so event handlers and async replies
  // check the same draft even before React renders an edit.
  const current = useRef(state);
  const session = useRef<AbortSignal | null>(null);
  const tagRequest = useRef(0);

  function update(patch: Partial<DrawerState>) {
    current.current = { ...current.current, ...patch };
    setState(current.current);
  }

  function edit(patch: Partial<Draft>) {
    const { draft, pending } = current.current;
    if (!active || pending === "import") return;
    const connectionChanged = patch.connection !== undefined;
    update({
      draft: { ...draft, ...patch, ...(connectionChanged ? { tags: [] } : {}) },
      outcome: null,
      pending: null,
      ...(connectionChanged ? { tagOptions: null, status: "", kept: false } : {}),
    });
  }

  async function loadTags(reportError = true) {
    const signal = session.current;
    const { connection } = current.current.draft;
    if (!signal || !connection.url || !connection.apiKey) return;
    const request = ++tagRequest.current;
    const isCurrent = () =>
      !signal.aborted &&
      request === tagRequest.current &&
      connection === current.current.draft.connection;
    try {
      const r = await apiFetch<{ tags: Tag[] }>("/playback/prowlarr/tags", {
        method: "POST",
        body: JSON.stringify({ config: connection }),
        signal,
      });
      if (isCurrent()) update({ tagOptions: r.tags ?? [] });
    } catch (e) {
      if (isCurrent() && reportError) toast.error(errorMessage(e));
    }
  }

  useLayoutEffect(() => {
    update(emptyState());
    if (!active) return;
    const controller = new AbortController();
    const { signal } = controller;
    session.current = signal;
    const initialDraft = current.current.draft;
    apiFetch<Saved>("/playback/prowlarr", { signal })
      .then((saved) => {
        if (signal.aborted || current.current.draft !== initialDraft) return;
        const draft = createDraft(saved.config);
        update({ draft, status: saved.status ?? "", kept: Boolean(saved.kept) });
        if (!draft.disabled) void loadTags(false);
      })
      .catch(() => {});
    return () => {
      session.current = null;
      controller.abort();
    };
  }, [active]);

  function canImport({ draft, outcome }: DrawerState) {
    return outcome?.draft === draft && outcome.preview && outcome.result.status !== "unreachable";
  }

  async function run(commit: boolean) {
    const signal = session.current;
    const snapshot = current.current;
    const { draft } = snapshot;
    if (!signal || snapshot.pending || !draft.connection.url || !draft.connection.apiKey) return;
    if (commit && !canImport(snapshot)) return;
    update({ pending: commit ? "import" : "preview", ...(commit ? {} : { outcome: null }) });
    const isCurrent = () => !signal.aborted && current.current.draft === draft;
    if (commit) onImporting?.(true);
    try {
      const r = await apiFetch<Result>("/playback/prowlarr", {
        method: "POST",
        body: JSON.stringify({ config: configBody(draft), import: commit }),
        // Closing the UI can discard a preview. An import already sent may still save.
        signal: commit ? undefined : signal,
      });
      if (!isCurrent()) return;
      update({
        outcome: { draft, result: r, preview: !commit && !r.imported },
        status: r.status ?? "",
        kept: Boolean(r.kept),
      });
      if (commit && r.status !== "unreachable") {
        toast.success(t("Prowlarr indexers imported"));
        await onImported?.();
      }
    } catch (e) {
      if (!isCurrent()) return;
      if (e instanceof ApiError && e.status === 409) {
        toast.error(t("Prowlarr settings changed. Please try again."));
        return;
      }
      update({ status: "unreachable", kept: false });
      toast.error(errorMessage(e));
    } finally {
      if (isCurrent()) update({ pending: null });
      if (commit) onImporting?.(false);
    }
  }

  const { draft, tagOptions, outcome, status, kept, pending } = state;
  const options = (tagOptions ?? []).map((tag) => ({ value: String(tag.id), label: tag.label }));
  for (const id of draft.tags) {
    if (!options.some((o) => o.value === id))
      options.push({ value: id, label: t("Tag {id}", { id }) });
  }

  return {
    draft,
    edit,
    tagOptions,
    options,
    result: outcome?.result,
    status,
    kept,
    pending,
    canImport: canImport(state),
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

  const { draft } = s;
  const importing = s.pending === "import";

  return (
    <fieldset disabled={importing} className="space-y-4">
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
          checked={!draft.disabled}
          disabled={disabledLocked}
          onChange={(e) => s.edit({ disabled: !e.currentTarget.checked })}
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
          value={draft.connection.url}
          path="prowlarr.url"
          onChange={(value) => s.edit({ connection: { ...draft.connection, url: String(value) } })}
        />
        <SchemaField
          def={{ key: "apiKey", label: t("Prowlarr API key"), kind: "secret" }}
          value={draft.connection.apiKey}
          path="prowlarr.apiKey"
          onChange={(value) =>
            s.edit({ connection: { ...draft.connection, apiKey: String(value) } })
          }
        />
        <SettingsRow
          setting="prowlarr-tags"
          title={t("Tags")}
          description={t("Leave empty to use every indexer.")}
          control={
            <div className="space-y-2 sm:w-72">
              <MultiSelect
                value={draft.tags}
                disabled={tagsLocked || importing}
                onChange={(tags) => s.edit({ tags })}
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
                disabled={
                  Boolean(s.pending) ||
                  !draft.connection.url ||
                  !draft.connection.apiKey ||
                  tagsLocked
                }
                onClick={() => void s.loadTags()}
              >
                {t("Load tags")}
              </Button>
              {s.tagOptions?.length === 0 ? (
                <p className="text-xs text-fg-muted">{t("No tags on this Prowlarr.")}</p>
              ) : null}
            </div>
          }
        />
        <DailyLimitField
          dailyLimit={draft.dailyLimit}
          unlimitedDailyLimit={draft.unlimitedDailyLimit}
          lockNote={dailyLimitLockNote}
          onChange={(next) => s.edit(next)}
        />
      </SettingsSection>
    </fieldset>
  );
}

function ProwlarrActionButtons({ s }: { s: ProwlarrState }) {
  return (
    <>
      <Button
        variant="outline"
        disabled={Boolean(s.pending) || !s.draft.connection.url || !s.draft.connection.apiKey}
        onClick={() => void s.run(false)}
      >
        {t("Preview indexers")}
      </Button>
      <Button disabled={Boolean(s.pending) || !s.canImport} onClick={() => void s.run(true)}>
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
                    ? `${i.name} · ${formatDailyLimitLabel(i.dailyLimit)}`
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
export function ProwlarrImport({
  onImported,
  onImporting,
}: {
  onImported?: () => void | Promise<void>;
  onImporting?: (busy: boolean) => void;
}) {
  const s = useProwlarrImport({ onImported, onImporting });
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
        if (s.pending !== "import") onClose();
      }}
      title={t("Import from Prowlarr")}

      size="lg"
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={s.pending === "import"}>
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
