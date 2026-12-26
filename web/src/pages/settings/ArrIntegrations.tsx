import { Badge, Button, Input, Select, Switch, toast } from "@braedonsaunders/appkit-ui";
import { Plus, Trash2 } from "lucide-react";
import { type ReactNode, useEffect, useId, useState } from "react";
import { Navigate, useNavigate, useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { Field, TestButton, type TestState } from "../../components/fields";
import { IntegrationTab } from "../../components/IntegrationTab";
import { ContentIntegrationCards, type ContentService } from "./ContentIntegrations";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { getLocale, t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import { usePublicUrlEnvironment } from "../apps/AwayFromHome";

type ArrKind = "radarr" | "sonarr";
interface DownloadClientSettings {
  etherUrl: string;
  completedPath: string;
  remotePath: string;
}
interface MountPair {
  arrPath: string;
  etherPath: string;
}
interface Connection {
  id: string;
  kind: ArrKind;
  name: string;
  url: string;
  apiKey: string;
  mode?: "readonly" | "full";
  webhookBaseUrl?: string;
  arrPath?: string;
  etherPath?: string;
  mountPairs?: MountPair[];
  folderError?: string;
  rootFolder?: string;
  qualityProfileId?: number;
  tagIds?: number[];
  monitor?: string;
  seasonFolder?: boolean;
  live?: boolean;
  lastEvent?: number;
  liveError?: string;
  readOnly?: boolean;
  disabled?: boolean;
  handleDownloads?: boolean;
  downloadClient?: Partial<DownloadClientSettings>;
  downloadStatus?: {
    registered: boolean;
    lastGrab?: number;
    lastSuccessfulGrabAt?: number;
    lastGrabErrorAt?: number;
    grabError?: string;
    grabErrorAction?: "retry" | "failed_history";
    registrationError?: string;
    lastError?: string;
    etherUrl?: string;
    folderPath?: string;
    folderState?: "visible" | "missing";
  };
  defaultCompletedFolder?: string;
  managedBy?: string;
}

type ArrDraft = Omit<
  Connection,
  | "live"
  | "lastEvent"
  | "liveError"
  | "folderError"
  | "readOnly"
  | "downloadStatus"
  | "downloadClient"
  | "managedBy"
  | "defaultCompletedFolder"
> & { downloadClient: DownloadClientSettings; mountPairs: MountPair[] };

const endpoint = "/arr-integrations";
const brands = { radarr: "Radarr", sonarr: "Sonarr" } as const;

type ArrRemovalOutcome = "done" | "manual" | "not_configured";
interface ArrRemovalResult {
  webhook: ArrRemovalOutcome;
  downloadClient: ArrRemovalOutcome;
}
type ArrRemoval = ArrRemovalResult & { name: string; kind: ArrKind };

export function ArrRemovalNotice({
  removal,
  onDismiss,
}: {
  removal: ArrRemoval;
  onDismiss: () => void;
}) {
  const app = brands[removal.kind];
  const followUp = removal.webhook === "manual" || removal.downloadClient === "manual";
  const webhook =
    removal.webhook === "manual"
      ? t(
          "Ether couldn't remove its connection from {app}. In {app}, open Settings › Connect and delete the entry whose name starts with Ether.",
          { app },
        )
      : removal.webhook === "done"
        ? t("Removed live updates from {app}.", { app })
        : t("Live updates weren't set up.");
  const downloads =
    removal.downloadClient === "manual"
      ? t(
          "Ether couldn't remove its download clients from {app}. In {app}, open Settings › Download Clients and delete the Ether clients for this connection.",
          { app },
        )
      : removal.downloadClient === "done"
        ? t("Removed Ether's download clients from {app}.", { app })
        : t("Download clients weren't set up.");
  return (
    <section
      className={`flex items-start justify-between gap-4 rounded-lg border p-4 ${followUp ? "border-warning/40 bg-warning/10" : "border-border"}`}
    >
      <div role="status" className="space-y-1">
        <p className="font-semibold">{t("Removed {name}", { name: removal.name })}</p>
        <p className="text-sm">{webhook}</p>
        <p className="text-sm">{downloads}</p>
      </div>
      <Button type="button" size="sm" variant="ghost" onClick={onDismiss}>
        {t("Dismiss")}
      </Button>
    </section>
  );
}

export function useArrIntegrations() {
  const connections = useAsync((signal) => apiFetch<Connection[]>(endpoint, { signal }), []);
  const [removal, setRemoval] = useState<ArrRemoval | null>(null);
  useInterval(
    () => void connections.reload(),
    connections.data?.some(
      (row) =>
        row.mode === "full" ||
        row.arrPath ||
        row.downloadStatus?.registered ||
        row.downloadStatus?.lastError,
    )
      ? 30000
      : null,
  );
  return {
    connections,
    removal,
    setRemoval,
    enabled: {
      radarr: connections.data?.some((row) => row.kind === "radarr" && !row.disabled),
      sonarr: connections.data?.some((row) => row.kind === "sonarr" && !row.disabled),
    },
  };
}

export function ArrIntegrations({
  tab,
  connections,
  enabled,
  setRemoval,
  playbackSources,
}: ReturnType<typeof useArrIntegrations> & {
  tab: ArrKind | "overview";
  playbackSources?: { services: ContentService[]; reload: () => void };
}) {
  const navigate = useNavigate();
  const [query] = useSearchParams();
  const linkedId = query.get("arr");
  const linked = connections.data?.find((row) => row.id === linkedId && !row.disabled);
  const [adding, setAdding] = useState<ArrKind | null>(null);
  const publicUrl = usePublicUrlEnvironment(tab !== "overview" || adding !== null).data?.url;
  useEffect(() => {
    if (tab !== "overview" && linked?.kind === tab) {
      document.getElementById(`arr-${linked.id}`)?.scrollIntoView?.({ block: "nearest" });
    }
  }, [tab, linked?.id, linked?.kind]);
  const [busy, setBusy] = useState(false);
  const rowsOf = (kind: ArrKind) => connections.data?.filter((row) => row.kind === kind) ?? [];
  const isLocked = (kind: ArrKind) => rowsOf(kind).some((row) => row.readOnly);
  const close = () => setAdding(null);
  const reload = async () => {
    await connections.reload();
  };
  const added = async () => {
    await reload();
    close();
  };
  async function toggle(kind: ArrKind, next: boolean) {
    if (!connections.data || isLocked(kind)) return;
    if (next && rowsOf(kind).length === 0) {
      setAdding(kind);
      return;
    }
    setBusy(true);
    try {
      connections.setData(
        await apiFetch<Connection[]>(`${endpoint}/kind/${kind}`, {
          method: "PUT",
          body: JSON.stringify({ enabled: next }),
        }),
      );
      if (!next && tab === kind) navigate("/services/overview");
    } catch (error) {
      toast.error(t("Couldn't save the change"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  }
  const editor =
    adding && (tab === "overview" || adding === tab) ? (
      <ArrConnectionEditor
        key={adding}
        kind={adding}
        initialSetup={tab === "overview"}
        onClose={close}
        onChanged={added}
        publicUrl={publicUrl}
      />
    ) : null;
  if (tab === "overview") {
    if (linked) return <Navigate to={`/services/${linked.kind}?${query}`} replace />;
    return (
      <>
        <ContentIntegrationCards
          groupTitle={t("Library sources")}
          services={playbackSources?.services ?? []}
          reload={playbackSources?.reload ?? reload}
          footer={
            connections.error ? (
              <ErrorPanel error={connections.error} onRetry={() => void connections.reload()} />
            ) : null
          }
        >
          {(["radarr", "sonarr"] as const).map((kind) => (
            <IntegrationAppCard
              key={kind}
              identity={{ id: kind, name: brands[kind] }}
              description={t("Use {app} as a library source.", { app: brands[kind] })}
              enabled={enabled[kind]}
              busy={busy || connections.loading}
              disabled={isLocked(kind) || !!connections.error}
              configureDisabled={isLocked(kind) || !!connections.error}
              status={
                <Badge variant={enabled[kind] ? "success" : "secondary"}>
                  {enabled[kind] ? t("On") : t("Off")}
                </Badge>
              }
              details={isLocked(kind) ? <p>{t("From the server configuration")}</p> : undefined}
              onToggle={(next) => void toggle(kind, next)}
              configureHref={enabled[kind] ? `/services/${kind}` : undefined}
              onConfigure={() => void toggle(kind, true)}
              configureLabel={t(enabled[kind] ? "Manage {app}" : "Set up {app}", {
                app: brands[kind],
              })}
            />
          ))}
        </ContentIntegrationCards>
        {editor}
      </>
    );
  }
  const downloadWarning = rowsOf(tab).some(
    (row) => !row.disabled && hasCurrentGrabError(row.downloadStatus),
  );
  return (
    <IntegrationTab
      id={tab}
      name={brands[tab]}
      enabled={!!enabled[tab]}
      statusVariant={downloadWarning ? "warning" : undefined}
      statusLabel={downloadWarning ? t("Needs attention") : undefined}
      onToggle={(next) => void toggle(tab, next)}
      disabled={busy || isLocked(tab)}
      toggleHelp={isLocked(tab) ? t("From the server configuration") : undefined}
    >
      {rowsOf(tab).map((row) => (
        <ArrConnectionEditor
          key={row.id}
          kind={tab}
          connection={row}
          initialSetup={false}
          onChanged={reload}
          onRemoved={(result) => setRemoval({ ...result, kind: row.kind, name: row.name })}
          publicUrl={publicUrl}
        />
      ))}
      {editor ?? (
        <Button size="sm" variant="outline" onClick={() => setAdding(tab)}>
          <Plus size={14} /> {t("Add {name}", { name: brands[tab] })}
        </Button>
      )}
    </IntegrationTab>
  );
}

function connectionDraft(kind: ArrKind, connection?: Connection): ArrDraft {
  return {
    id: connection?.id ?? "",
    kind,
    name: connection?.name ?? brands[kind],
    url: connection?.url ?? "",
    apiKey: connection?.apiKey ?? "",
    mode: connection?.mode ?? "readonly",
    handleDownloads: connection?.handleDownloads ?? true,
    downloadClient: {
      etherUrl: connection?.downloadClient?.etherUrl ?? "",
      completedPath: connection?.downloadClient?.completedPath ?? "",
      remotePath: connection?.downloadClient?.remotePath ?? "",
    },
    webhookBaseUrl: connection?.webhookBaseUrl,
    arrPath: connection?.arrPath,
    etherPath: connection?.etherPath,
    mountPairs: connection?.mountPairs ?? [],
    rootFolder: connection?.rootFolder,
    qualityProfileId: connection?.qualityProfileId,
    tagIds: connection?.tagIds,
    monitor: connection?.monitor,
    seasonFolder: connection?.seasonFolder,
  };
}

function ArrConnectionEditor({
  kind,
  connection,
  initialSetup,
  publicUrl,
  onClose,
  onChanged,
  onRemoved,
}: {
  kind: ArrKind;
  connection?: Connection;
  initialSetup: boolean;
  publicUrl?: string;
  onClose?: () => void;
  onChanged: () => Promise<void>;
  onRemoved?: (result: ArrRemovalResult) => void;
}) {
  const [draft, setDraft] = useState(() => connectionDraft(kind, connection));
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [busy, setBusy] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [error, setError] = useState<unknown>();
  const fieldId = useId();
  const brand = brands[kind];
  const ready = Boolean(draft.name.trim() && draft.url.trim() && draft.apiKey.trim());
  const locked = busy || test.status === "running";
  const update = (fields: Partial<ArrDraft>) => setDraft((prev) => ({ ...prev, ...fields }));
  const edit = (field: "name" | "url" | "apiKey", value: string) => {
    setDraft((prev) => ({ ...prev, [field]: value }));
    setTest({ status: "idle" });
    setError(undefined);
  };
  const runTest = async () => {
    setTest({ status: "running" });
    try {
      const { count } = await apiFetch<{ count: number }>(`${endpoint}/test`, {
        method: "POST",
        body: JSON.stringify(draft),
      });
      setTest({
        status: "ok",
        message:
          kind === "radarr"
            ? tn(count, "{count} movie", "{count} movies")
            : tn(count, "{count} show", "{count} shows"),
      });
    } catch (e) {
      setTest({ status: "fail", message: errorMessage(e) });
    }
  };
  const save = async (remove = false) => {
    setBusy(true);
    setError(undefined);
    try {
      const path = connection ? `${endpoint}/${encodeURIComponent(connection.id)}` : endpoint;
      if (remove) {
        const result = await apiFetch<ArrRemovalResult>(`${path}/remove`, { method: "POST" });
        onRemoved?.(result);
        await onChanged();
        return;
      }
      const saved = await apiFetch<Connection>(path, {
        method: connection ? "PUT" : "POST",
        body: JSON.stringify(draft),
      });
      if (connection) {
        setDraft(connectionDraft(kind, saved));
        setTest({ status: "idle" });
      }
      await onChanged();
      toast.success(t("Saved {name}", { name: draft.name }));
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };
  const title = connection?.name ?? t("Add {name}", { name: brand });
  const cancel =
    onClose ??
    (() => {
      setDraft(connectionDraft(kind, connection));
      setTest({ status: "idle" });
      setError(undefined);
    });
  const disabled = locked || !!connection?.readOnly;
  const downloadStatus = connection?.downloadStatus;
  const downloadsEnabled = draft.mode === "full" && (draft.handleDownloads ?? true);
  const foldersMissing = downloadsEnabled && downloadStatus?.folderState === "missing";
  const filesMissing = !!connection?.folderError;
  const needsMapping = foldersMissing || filesMissing;
  const updateDownload = (key: keyof DownloadClientSettings, value: string) =>
    setDraft((prev) => ({
      ...prev,
      downloadClient: { ...prev.downloadClient, [key]: value },
    }));
  const mappings = (
    <ArrPathFields
      draft={draft}
      update={update}
      disabled={disabled}
      readOnly={connection?.readOnly}
      publicUrl={publicUrl}
    />
  );
  const diagnostics = connection ? <ArrConnectionStatus connection={connection} /> : null;
  const footer = connection?.readOnly ? null : (
    <IntegrationSetupFooter
      onCancel={cancel}
      onSave={() => void save()}
      disabled={locked || removing}
      saveDisabled={!ready}
      saveLabel={initialSetup ? undefined : t("Save")}
    />
  );
  const fields = (
    <div className="space-y-3">
      {connection?.readOnly ? (
        <Badge variant="secondary">{t("From the server configuration")}</Badge>
      ) : null}
      <Field label={t("Connection mode")} htmlFor={`${fieldId}-mode`}>
        <ArrPicker
          id={`${fieldId}-mode`}
          value={draft.mode ?? "readonly"}
          options={[
            { value: "readonly", label: t("Read only") },
            { value: "full", label: t("Full integration") },
          ]}
          disabled={connection?.readOnly || locked}
          onChange={(mode) => update({ mode: mode === "full" ? "full" : "readonly" })}
        />
      </Field>
      <div className="grid gap-3 sm:grid-cols-3">
        <Field label={t("Name")} htmlFor={`${fieldId}-name`}>
          <Input
            id={`${fieldId}-name`}
            value={draft.name}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("name", e.target.value)}
          />
        </Field>
        <Field label={t("Server URL")} htmlFor={`${fieldId}-url`}>
          <Input
            id={`${fieldId}-url`}
            type="url"
            value={draft.url}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("url", e.target.value)}
          />
        </Field>
        <Field label={t("API key")} htmlFor={`${fieldId}-key`}>
          <Input
            id={`${fieldId}-key`}
            type="password"
            autoComplete="new-password"
            value={draft.apiKey}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("apiKey", e.target.value)}
          />
        </Field>
      </div>
      {draft.mode === "full" ? (
        <DownloadClientFields
          id={fieldId}
          kind={kind}
          enabled={draft.handleDownloads ?? true}
          settings={draft.downloadClient}
          connection={connection}
          disabled={locked || Boolean(connection?.readOnly)}
          onToggle={(handleDownloads) => setDraft((prev) => ({ ...prev, handleDownloads }))}
          onChange={updateDownload}
        />
      ) : downloadStatus?.registered ||
        downloadStatus?.lastError ||
        hasCurrentGrabError(downloadStatus) ? (
        <DownloadClientStatus status={downloadStatus} kind={kind} />
      ) : null}
      <TestButton
        state={test}
        disabled={!ready || busy || removing}
        onTest={() => void runTest()}
      />
      {filesMissing ? diagnostics : null}
      {needsMapping ? mappings : null}
      <details className="text-sm">
        <summary className="cursor-pointer text-fg-muted">{t("Advanced")}</summary>
        <div className="mt-3 space-y-3">
          {!filesMissing ? diagnostics : null}
          {!needsMapping ? mappings : null}
          {downloadsEnabled ? (
            <>
              <Field label={t("Completed folder in Ether")} htmlFor={`${fieldId}-completedPath`}>
                <Input
                  id={`${fieldId}-completedPath`}
                  value={draft.downloadClient.completedPath}
                  placeholder={connection?.defaultCompletedFolder}
                  disabled={disabled}
                  onChange={(e) => updateDownload("completedPath", e.currentTarget.value)}
                />
              </Field>
              {!foldersMissing && !downloadStatus?.folderPath ? (
                <RemoteFolderField
                  id={fieldId}
                  brand={brand}
                  value={draft.downloadClient.remotePath}
                  disabled={disabled}
                  onChange={(value) => updateDownload("remotePath", value)}
                />
              ) : null}
            </>
          ) : null}
        </div>
      </details>
      {draft.mode === "full" ? (
        <ArrTitleDefaults draft={draft} update={update} disabled={disabled} ready={ready} />
      ) : null}
      {error ? <MutationError error={error} /> : null}
      {connection && !connection.readOnly ? (
        <div className="border-t border-border pt-4">
          {removing ? (
            <div className="space-y-2">
              <p className="text-sm text-fg-muted">
                {t("Libraries using this connection will stop syncing.")}
              </p>
              <div className="flex gap-2">
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  onClick={() => setRemoving(false)}
                >
                  {t("Cancel")}
                </Button>
                <Button
                  size="sm"
                  variant="destructive"
                  disabled={busy}
                  onClick={() => void save(true)}
                >
                  {t("Remove connection")}
                </Button>
              </div>
            </div>
          ) : (
            <Button size="sm" variant="outline" disabled={locked} onClick={() => setRemoving(true)}>
              {t("Remove connection")}
            </Button>
          )}
        </div>
      ) : null}
    </div>
  );
  return initialSetup ? (
    <Drawer open title={t("Set up {app}", { app: brand })} onClose={cancel} footer={footer}>
      {fields}
    </Drawer>
  ) : (
    <section
      id={connection ? `arr-${connection.id}` : undefined}
      aria-labelledby={`${fieldId}-heading`}
      className="space-y-4 rounded-lg border border-border p-4"
    >
      <h3 id={`${fieldId}-heading`} className="font-semibold [overflow-wrap:anywhere]">
        {title}
      </h3>
      {fields}
      {footer}
    </section>
  );
}

interface ArrOption {
  id: number;
  name?: string;
  path?: string;
  label?: string;
}

function ArrPathFields({
  draft,
  update,
  disabled,
  readOnly,
  publicUrl,
}: {
  draft: ArrDraft;
  update: (fields: Partial<ArrDraft>) => void;
  disabled: boolean;
  readOnly?: boolean;
  publicUrl?: string;
}) {
  const fieldId = useId();
  const webhookUrl = draft.webhookBaseUrl || publicUrl;
  const updateMount = (index: number, field: keyof MountPair, value: string) =>
    update({
      mountPairs: draft.mountPairs.map((pair, i) =>
        i === index ? { ...pair, [field]: value } : pair,
      ),
    });
  const webhookField = (
    <Field label={t("Ether URL for live updates")} htmlFor={`${fieldId}-webhook`}>
      <Input
        id={`${fieldId}-webhook`}
        type="url"
        value={draft.webhookBaseUrl ?? ""}
        placeholder={publicUrl}
        disabled={disabled}
        onChange={(e) => update({ webhookBaseUrl: e.target.value })}
      />
    </Field>
  );
  return (
    <>
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label={t("Path in {app}", { app: brands[draft.kind] })} htmlFor={`${fieldId}-arr`}>
          <Input
            id={`${fieldId}-arr`}
            value={draft.arrPath ?? ""}
            disabled={disabled}
            onChange={(e) => update({ arrPath: e.target.value })}
          />
        </Field>
        <Field label={t("Path in Ether")} htmlFor={`${fieldId}-ether`}>
          <Input
            id={`${fieldId}-ether`}
            value={draft.etherPath ?? ""}
            disabled={disabled}
            onChange={(e) => update({ etherPath: e.target.value })}
          />
        </Field>
      </div>
      {draft.mountPairs.map((pair, i) => (
        <div key={i} className="flex items-end gap-2">
          <div className="grid min-w-0 flex-1 gap-3 sm:grid-cols-2">
            <Field
              label={t("Mount path in {app}", { app: brands[draft.kind] })}
              htmlFor={`${fieldId}-arr-mount-${i}`}
            >
              <Input
                id={`${fieldId}-arr-mount-${i}`}
                value={pair.arrPath}
                disabled={disabled}
                onChange={(e) => updateMount(i, "arrPath", e.target.value)}
                placeholder="/mnt/zurg"
              />
            </Field>
            <Field label={t("Mount path in Ether")} htmlFor={`${fieldId}-ether-mount-${i}`}>
              <Input
                id={`${fieldId}-ether-mount-${i}`}
                value={pair.etherPath}
                disabled={disabled}
                onChange={(e) => updateMount(i, "etherPath", e.target.value)}
                placeholder="/mnt/zurg"
              />
            </Field>
          </div>
          {readOnly ? null : (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              aria-label={t("Remove folder")}
              disabled={disabled}
              onClick={() => update({ mountPairs: draft.mountPairs.filter((_, j) => j !== i) })}
            >
              <Trash2 size={14} />
            </Button>
          )}
        </div>
      ))}
      {readOnly ? null : (
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={disabled}
          onClick={() =>
            update({ mountPairs: [...draft.mountPairs, { arrPath: "", etherPath: "" }] })
          }
        >
          <Plus size={14} /> {t("Add folder")}
        </Button>
      )}
      {draft.mode === "full" ? (
        webhookUrl ? (
          <ArrOverride
            text={t("Ether URL for live updates")}
            value={webhookUrl}
            disabled={disabled}
            readOnly={readOnly}
          >
            {webhookField}
          </ArrOverride>
        ) : (
          webhookField
        )
      ) : null}
    </>
  );
}

function ArrTitleDefaults({
  draft,
  update,
  disabled,
  ready,
}: {
  draft: ArrDraft;
  update: (fields: Partial<ArrDraft>) => void;
  disabled: boolean;
  ready: boolean;
}) {
  const fieldId = useId();
  const [options, setOptions] = useState<{
    roots: ArrOption[];
    profiles: ArrOption[];
    tags: ArrOption[];
  }>();
  const [optionsError, setOptionsError] = useState<unknown>();
  const [loading, setLoading] = useState(false);
  const optionKey = JSON.stringify([draft.url, draft.apiKey]);
  const [loadedKey, setLoadedKey] = useState("");
  const loaded = optionKey === loadedKey ? options : undefined;
  async function load() {
    setLoading(true);
    setOptionsError(undefined);
    try {
      const data = await apiFetch<NonNullable<typeof options>>(`${endpoint}/options`, {
        method: "POST",
        body: JSON.stringify(draft),
      });
      setOptions(data);
      setLoadedKey(optionKey);
    } catch (error) {
      setOptionsError(error);
    } finally {
      setLoading(false);
    }
  }
  const monitors = [
    { value: "all", label: t("All episodes") },
    { value: "future", label: t("Future episodes") },
    { value: "missing", label: t("Missing episodes") },
    { value: "existing", label: t("Existing episodes") },
    { value: "firstSeason", label: t("First season") },
    { value: "latestSeason", label: t("Latest season") },
    { value: "none", label: t("None") },
  ];
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 className="text-sm font-medium">{t("Defaults for new titles")}</h4>
        <Button
          size="sm"
          variant="outline"
          disabled={disabled || !ready || loading}
          onClick={() => void load()}
        >
          {loading ? t("Loading…") : t("Load options")}
        </Button>
      </div>
      {optionsError ? <MutationError error={optionsError} /> : null}
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label={t("Root folder")} htmlFor={`${fieldId}-root`}>
          <ArrPicker
            id={`${fieldId}-root`}
            value={draft.rootFolder ?? ""}
            disabled={disabled || !loaded}
            options={[
              {
                value: draft.rootFolder ?? "",
                label: draft.rootFolder || t("Choose a folder"),
              },
              ...(loaded?.roots ?? [])
                .filter((option) => option.path && option.path !== draft.rootFolder)
                .map((option) => ({ value: option.path!, label: option.path! })),
            ]}
            onChange={(rootFolder) => update({ rootFolder })}
          />
        </Field>
        <Field label={t("Quality profile")} htmlFor={`${fieldId}-quality`}>
          <ArrPicker
            id={`${fieldId}-quality`}
            value={String(draft.qualityProfileId ?? 0)}
            disabled={disabled || !loaded}
            options={[
              { value: "0", label: t("Choose a profile") },
              ...(loaded?.profiles ?? []).map((option) => ({
                value: String(option.id),
                label: option.name ?? String(option.id),
              })),
              ...(!loaded && draft.qualityProfileId
                ? [
                    {
                      value: String(draft.qualityProfileId),
                      label: String(draft.qualityProfileId),
                    },
                  ]
                : []),
            ]}
            onChange={(value) => update({ qualityProfileId: Number(value) })}
          />
        </Field>
      </div>
      {loaded?.tags?.length ? (
        <fieldset className="flex flex-wrap gap-3" disabled={disabled}>
          <legend className="mb-1 text-sm font-medium">{t("Tags")}</legend>
          {loaded.tags
            .filter((tag) => tag.label !== "ether")
            .map((tag) => (
              <label className="flex items-center gap-1.5 text-sm" key={tag.id}>
                <input
                  type="checkbox"
                  checked={draft.tagIds?.includes(tag.id) ?? false}
                  onChange={(event) =>
                    update({
                      tagIds: event.target.checked
                        ? [...(draft.tagIds ?? []), tag.id]
                        : draft.tagIds?.filter((id) => id !== tag.id),
                    })
                  }
                />
                {tag.label}
              </label>
            ))}
        </fieldset>
      ) : null}
      {draft.kind === "sonarr" ? (
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label={t("Monitor")} htmlFor={`${fieldId}-monitor`}>
            <ArrPicker
              id={`${fieldId}-monitor`}
              value={draft.monitor ?? "all"}
              disabled={disabled}
              options={monitors}
              onChange={(monitor) => update({ monitor })}
            />
          </Field>
          <label className="flex items-center gap-2 self-end py-2 text-sm">
            <input
              type="checkbox"
              checked={!!draft.seasonFolder}
              disabled={disabled}
              onChange={(event) => update({ seasonFolder: event.target.checked })}
            />
            {t("Use season folders")}
          </label>
        </div>
      ) : null}
    </div>
  );
}

function ArrPicker({
  id,
  value,
  disabled,
  options,
  onChange,
}: {
  id: string;
  value: string;
  disabled: boolean;
  options: { value: string; label: string }[];
  onChange: (value: string) => void;
}) {
  return (
    <Select
      id={id}
      value={value}
      disabled={disabled}
      onChange={(event) => onChange(event.currentTarget.value)}
    >
      {options.map((option) => (
        <option key={option.value} value={option.value}>
          {option.label}
        </option>
      ))}
    </Select>
  );
}

function DownloadClientFields({
  id,
  kind,
  enabled,
  settings,
  connection,
  disabled,
  onToggle,
  onChange,
}: {
  id: string;
  kind: ArrKind;
  enabled: boolean;
  settings: DownloadClientSettings;
  connection?: Connection;
  disabled: boolean;
  onToggle: (enabled: boolean) => void;
  onChange: (key: keyof DownloadClientSettings, value: string) => void;
}) {
  const status = connection?.downloadStatus;
  const brand = brands[kind];
  const address = settings.etherUrl || status?.etherUrl;
  return (
    <div className="space-y-3 border-t border-border pt-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <label htmlFor={`${id}-download-client`} className="font-medium">
            {t("Ether handles downloads")}
          </label>
          <p className="text-sm text-fg-muted">
            {t("{app} chooses releases and Ether supplies stream links for it to import.", {
              app: brand,
            })}
          </p>
          {connection?.readOnly ? (
            <p className="text-sm text-fg-muted">
              {connection.managedBy === "ETHER_ARR_INTEGRATIONS"
                ? t("Set by the {variable} environment variable.", {
                    variable: connection.managedBy,
                  })
                : t("Set by the sources file")}
            </p>
          ) : null}
        </div>
        <Switch
          id={`${id}-download-client`}
          checked={enabled}
          disabled={disabled}
          onChange={(e) => onToggle(e.currentTarget.checked)}
        />
      </div>
      {connection ? <DownloadClientStatus status={status} kind={kind} /> : null}
      {enabled ? (
        <>
          <ArrOverride
            text={
              address
                ? t("Ether address {address}", { address })
                : t("Ether will find its address when you save.")
            }
            disabled={disabled}
            readOnly={connection?.readOnly}
          >
            <Field label={t("Ether address for the download client")} htmlFor={`${id}-etherUrl`}>
              <Input
                id={`${id}-etherUrl`}
                type="url"
                value={settings.etherUrl}
                placeholder={status?.etherUrl}
                disabled={disabled}
                onChange={(e) => onChange("etherUrl", e.currentTarget.value)}
              />
            </Field>
          </ArrOverride>
          {status?.folderState === "visible" && status.folderPath ? (
            <ArrOverride
              text={t("{app} sees this folder as {path}", {
                app: brand,
                path: status.folderPath,
              })}
              disabled={disabled}
              readOnly={connection?.readOnly}
            >
              <RemoteFolderField
                id={id}
                brand={brand}
                value={settings.remotePath}
                disabled={disabled}
                onChange={(value) => onChange("remotePath", value)}
              />
            </ArrOverride>
          ) : null}
          {status?.folderState === "missing" ? (
            <div className="space-y-2">
              <p className="text-sm text-fg-muted">
                {t(
                  "Share Ether’s completed folder with {app}, then enter the folder path it sees.",
                  { app: brand },
                )}
              </p>
              <RemoteFolderField
                id={id}
                brand={brand}
                value={settings.remotePath}
                disabled={disabled}
                onChange={(value) => onChange("remotePath", value)}
              />
            </div>
          ) : null}
        </>
      ) : null}
    </div>
  );
}

function ArrOverride({
  text,
  value,
  disabled,
  readOnly,
  children,
}: {
  text: string;
  value?: string;
  disabled: boolean;
  readOnly?: boolean;
  children: ReactNode;
}) {
  const [changing, setChanging] = useState(false);
  const description = useId();
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-sm">
        <p id={description} className="text-fg-muted [overflow-wrap:anywhere]">
          {text}
          {value ? ` · ${value}` : null}
        </p>
        {!readOnly ? (
          <Button
            size="sm"
            variant="link"
            className="h-auto p-0"
            disabled={disabled}
            aria-expanded={changing}
            aria-describedby={description}
            onClick={() => setChanging((open) => !open)}
          >
            {changing ? t("Done") : t("Change")}
          </Button>
        ) : null}
      </div>
      {changing ? children : null}
    </div>
  );
}

function RemoteFolderField({
  id,
  brand,
  value,
  disabled,
  onChange,
}: {
  id: string;
  brand: string;
  value: string;
  disabled: boolean;
  onChange: (value: string) => void;
}) {
  return (
    <Field
      label={t("Completed folder as {app} sees it", { app: brand })}
      htmlFor={`${id}-remotePath`}
    >
      <Input
        id={`${id}-remotePath`}
        value={value}
        disabled={disabled}
        onChange={(e) => onChange(e.currentTarget.value)}
      />
    </Field>
  );
}

function ArrConnectionStatus({ connection: row }: { connection: Connection }) {
  return (
    <div className="space-y-1 text-sm text-fg-muted [overflow-wrap:anywhere]">
      {row.mode === "full" && !row.disabled ? (
        <p>
          {row.liveError || (row.live ? t("Live updates: on") : t("Live updates: off"))}
          {row.lastEvent
            ? ` · ${t("Last event {time}", { time: new Date(row.lastEvent * 1000).toLocaleString() })}`
            : ""}
        </p>
      ) : null}
      {row.folderError ? <p>{row.folderError}</p> : null}
    </div>
  );
}

function downloadErrorText(message: string, hasNextStep = false): string {
  switch (message) {
    case "Ether ran out of time checking the download.":
      return t("Ether ran out of time checking the download.");
    case "Ether ran out of time checking the download. Try again.":
      return hasNextStep
        ? t("Ether ran out of time checking the download.")
        : t("Ether ran out of time checking the download. Try again.");
    case "Ether could not check a video file in the download":
      return t("Ether could not check a video file in the download");
    case "The download has too many missing pieces":
      return t("The download has too many missing pieces");
    default:
      return message;
  }
}

function hasCurrentGrabError(status: Connection["downloadStatus"]): boolean {
  return !!status?.grabError && (status.lastGrabErrorAt ?? 0) > (status.lastSuccessfulGrabAt ?? 0);
}

function formatDownloadTime(time: number): string {
  return new Date(time).toLocaleString(getLocale(), {
    month: "numeric",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
  });
}

function DownloadClientStatus({
  status,
  kind,
}: {
  status: Connection["downloadStatus"];
  kind: ArrKind;
}) {
  const lastGrab = status?.lastSuccessfulGrabAt
    ? status.lastSuccessfulGrabAt / 1000
    : !status?.lastGrabErrorAt && status?.lastGrab
      ? status.lastGrab * 1000
      : undefined;
  const registrationError =
    status?.registrationError ?? (status?.lastGrabErrorAt ? undefined : status?.lastError);
  const warning =
    hasCurrentGrabError(status) && status?.lastGrabErrorAt && status.grabError
      ? t("Last error {time}: {error}", {
          time: formatDownloadTime(status.lastGrabErrorAt / 1000),
          error: downloadErrorText(status.grabError, true),
        })
      : null;
  const app = brands[kind];
  const nextStep = warning
    ? status?.grabErrorAction === "failed_history"
      ? t("{app} can try another release.", { app })
      : status?.grabErrorAction === "retry"
        ? t("Ether will check again if {app} retries.", { app })
        : t("Try another release in {app}.", { app })
    : null;
  return (
    <div className="space-y-1 text-sm [overflow-wrap:anywhere]" role="status">
      <p className="text-fg-muted">
        {status?.registered ? t("Download client registered") : t("Download client not registered")}
        {lastGrab ? ` · ${t("Last grab {time}", { time: formatDownloadTime(lastGrab) })}` : null}
        {registrationError
          ? ` · ${t("Last error")} — ${downloadErrorText(registrationError)}`
          : null}
      </p>
      {warning ? (
        <div className="text-warning">
          <p>{warning}</p>
          <p>{nextStep}</p>
        </div>
      ) : null}
    </div>
  );
}
