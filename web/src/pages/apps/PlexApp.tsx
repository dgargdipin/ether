import { useAppOptional } from "../../app-context";
import { PageSections } from "../../components/PageHeader";
import {
  Button,
  SettingsSection,
  Spinner,
  Switch,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { ExternalLink, RefreshCw } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import { useApp } from "../../app-context";
import { ConfigSection, MoreOptions } from "../../components/ConfigSection";
import { RemoteDiagnostics } from "../../components/RemoteDiagnostics";
import { ErrorPanel } from "../../components/feedback";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { t, tx } from "../../i18n";
import { ApiError, api, apiFetch, errorMessage } from "../../lib/api";
import { formatDateTime, parseTime } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import type { EtherConfig } from "../../lib/types";
import { environmentLockNote, SchemaField, type FieldDef } from "../settings/SchemaForm";
import * as schema from "../settings/schema";
import { PlexStatus } from "../settings/sections";
import { claimFailureMessage, plexAccountClaimed, translatePlexFieldError } from "./plex-account";
import { PublicUrlEnvironmentNote, usePublicUrlEnvironment } from "./AwayFromHome";
import { StatusRow, ConnectionStatusRow } from "../../components/AppStatusList";
import {
  AppAddressCard,
  ConnectDeviceCard,
  fetchEtherConfig,
  saveMainListenerPort,
  type HubFrontendInfo,
} from "./ConnectionHub";
import { LANViewer } from "./LANViewer";
import { awaySummary } from "./reachability";

type Obj = Record<string, unknown>;
type PlexDraft = { plex: Obj };
type Pin = { id: string; code: string; authUrl: string };
type PlexSection = "account" | "remote" | "downloads";

function plexSection(section: string | undefined): PlexSection {
  if (section === "remote" || section === "downloads") return section;
  return "account";
}

/** plex.* keys this tab edits. Away-from-home addresses live on Apps › Overview. */
const PLEX_TAB_KEYS = [
  "remoteAccess",
  "latestCompatibilityVersion",
  "useUpnp",
  "secureConnections",
  "trackLatestVersion",
  "compatibilityVersion",
];
const COMPATIBILITY_KEYS = [
  "plex.trackLatestVersion",
  "plex.compatibilityVersion",
  "plex.latestCompatibilityVersion",
];

function plexGroup(id: string) {
  const group = schema.PLEX.find((item) => item.id === id);
  if (!group) throw new Error(`missing Plex settings group ${id}`);
  return group;
}

function FieldList({
  fields,
  value,
  errors,
  prefix,
  onChange,
}: {
  fields: FieldDef[];
  value: Obj;
  errors: Record<string, string>;
  prefix: string;
  onChange: (key: string, next: unknown) => void;
}) {
  return (
    <>
      {fields.map((field) => (
        <SchemaField
          key={field.key}
          def={field}
          value={value[field.key]}
          path={`${prefix}.${field.key}`}
          error={errors[`${prefix}.${field.key}`]}
          errors={errors}
          onChange={(next) => onChange(field.key, next)}
        />
      ))}
    </>
  );
}

function PlexAccount({
  config,
  onChanged,
}: {
  config: EtherConfig;
  onChanged: () => Promise<void>;
}) {
  const plex = config.plex;
  const claimed = plexAccountClaimed(plex);
  const codeLocked = !!useAppOptional()?.boot?.environmentLocks?.["plex.claimCode"];
  const [claimCode, setClaimCode] = useState("");
  const [pin, setPin] = useState<Pin | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [claimFailed, setClaimFailed] = useState(false);
  const mounted = useRef(true);
  const pollRef = useRef<number | null>(null);
  const pinRun = useRef(0);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      pinRun.current++;
      if (pollRef.current) window.clearInterval(pollRef.current);
      pollRef.current = null;
    };
  }, []);

  async function claimServer(code?: string) {
    if (!mounted.current) return;
    setBusy(true);
    try {
      await api.claim(code);
      setClaimCode("");
      if (!mounted.current) return;
      setClaimFailed(false);
      setNotice(t("Server claimed to your Plex account."));
      await onChanged();
    } catch (error) {
      if (!mounted.current) return;
      setClaimFailed(true);
      setNotice(claimFailureMessage(error));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  async function startPin() {
    const run = ++pinRun.current;
    const current = () => mounted.current && run === pinRun.current;
    if (pollRef.current) window.clearInterval(pollRef.current);
    pollRef.current = null;
    setBusy(true);
    setClaimFailed(false);
    setNotice("");
    try {
      const next = await api.pinStart();
      if (!current()) return;
      setPin(next);
      window.open(next.authUrl, "_blank", "noopener,noreferrer");
      let polling = false;
      pollRef.current = window.setInterval(() => {
        if (!current() || polling) return;
        polling = true;
        void api
          .pinPoll(next.id)
          .then(async ({ done }) => {
            if (!current() || !done) return;
            if (pollRef.current) window.clearInterval(pollRef.current);
            pollRef.current = null;
            setPin(null);
            setNotice(t("Signed in. Claiming this server…"));
            await claimServer();
          })
          .catch((error: unknown) => {
            if (!current()) return;
            if (pollRef.current) window.clearInterval(pollRef.current);
            pollRef.current = null;
            setPin(null);
            setNotice((error as Error).message);
          })
          .finally(() => {
            polling = false;
          });
      }, 2000);
    } catch (error) {
      if (current()) setNotice((error as Error).message);
    } finally {
      if (current()) setBusy(false);
    }
  }

  async function unclaim() {
    const ok = await confirmUnclaim();
    if (!ok) return;
    setBusy(true);
    setNotice("");
    try {
      await api.putSection("plex", { claimed: false });
      await onChanged();
      setNotice("");
    } catch (error) {
      setNotice((error as Error).message);
    } finally {
      setBusy(false);
    }
  }

  const owner = plex.ownerUsername;
  return (
    <>
      <StatusRow
        state={claimed ? "reachable" : "warning"}
        title={
          claimed
            ? owner
              ? t("Claimed by Plex account {name}", { name: owner })
              : t("Claimed by owner")
            : t("Not claimed")
        }
        control={
          claimed ? (
            <Button variant="outline" size="sm" disabled={busy} onClick={() => void unclaim()}>
              {t("Sign out of Plex")}
            </Button>
          ) : (
            <Button size="sm" disabled={busy || pin != null} onClick={() => void startPin()}>
              {t("Sign in & claim")}
            </Button>
          )
        }
      />
      {claimed && plex.claimedFromEnvironment ? (
        <p className="px-5 pb-3 text-sm text-fg-muted">{environmentLockNote("ETHER_PLEX_CLAIM")}</p>
      ) : null}
      {!claimed && !pin ? (
        <>
          <SchemaField
            def={{ key: "claimCode", label: t("Plex claim code"), kind: "secret" }}
            path="plex.claimCode"
            value={codeLocked ? "••••••••" : claimCode}
            onChange={(value) => setClaimCode(String(value))}
          />
          {!codeLocked ? (
            <div className="px-5 pb-3">
              <Button
                variant="outline"
                size="sm"
                disabled={busy || !claimCode.trim()}
                onClick={() => void claimServer(claimCode)}
              >
                {t("Claim with code")}
              </Button>
            </div>
          ) : null}
        </>
      ) : null}
      {pin ? (
        <div className="space-y-3 px-5 py-4">
          <p className="text-sm text-fg">
            {t(
              "A plex.tv window opened. Sign in there and allow Ether; this page continues on its own.",
            )}
          </p>
          <div className="flex flex-wrap items-center gap-3 text-sm text-fg-muted">
            <Button
              variant="outline"
              size="sm"
              onClick={() => window.open(pin.authUrl, "_blank", "noopener,noreferrer")}
            >
              {t("Open plex.tv sign-in")} <ExternalLink size={13} />
            </Button>
            <span className="inline-flex items-center gap-2">
              {t("Waiting for approval")} <Spinner size={13} label={t("Waiting")} />
            </span>
          </div>
          {pin.code.length <= 8 ? (
            <p className="text-sm text-fg-muted">
              {tx("Or enter {code} at plex.tv/link.", {
                code: <span className="font-mono font-semibold text-fg">{pin.code}</span>,
              })}
            </p>
          ) : null}
        </div>
      ) : null}
      {notice ? <p className="px-5 py-3 text-sm text-fg-muted">{notice}</p> : null}
      {claimFailed && !pin ? (
        <div className="px-5 py-3">
          <Button variant="outline" size="sm" disabled={busy} onClick={() => void claimServer()}>
            {t("Claim server")}
          </Button>
        </div>
      ) : null}
    </>
  );
}

function confirmUnclaim() {
  return confirmDialog({
    title: t("Sign out of Plex"),
    message: t(
      "This removes the server from your Plex account. Plex apps will not see it until you sign in and claim it again.",
    ),
    confirmLabel: t("Sign out of Plex"),
    tone: "danger",
  });
}

function PlexLANSignIn({ lock }: { lock?: string }) {
  const settings = useAsync(() => apiFetch<{ viewerId?: number }>("/frontends/plex/settings"), []);
  const { draft, setDraft, dirty, reset } = useDraft(settings.data);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();

  async function save() {
    if (!draft || lock) return;
    setSaving(true);
    setError(undefined);
    try {
      await apiFetch("/frontends/plex/settings", {
        method: "PUT",
        body: JSON.stringify({ viewerId: draft.viewerId ?? null }),
      });
      await settings.reload();
    } catch (err) {
      setError(err);
    } finally {
      setSaving(false);
    }
  }

  return (
    <SettingsSection
      title={t("Sign in without plex.tv")}
      description={t(
        "Anyone connecting directly from your local network without a Plex token gets this viewer's access. Leave it empty to require Plex sign-in.",
      )}
    >
      {lock ? (
        <p className="px-5 pt-4 text-sm text-muted-foreground">{environmentLockNote(lock)}</p>
      ) : null}
      {settings.error ? <ErrorPanel error={settings.error} onRetry={settings.reload} /> : null}
      {draft ? (
        <LANViewer
          viewersOnly
          disabled={Boolean(lock) || saving}
          value={draft.viewerId}
          onChange={(viewerId) => setDraft({ ...draft, viewerId })}
        />
      ) : null}
      <SaveBar dirty={dirty} saving={saving} error={error} onSave={save} onDiscard={reset} />
    </SettingsSection>
  );
}

export function PlexApp({
  hidden,
  section,
  info,
  busy,
  onToggle,
  onReloadFrontends,
}: {
  hidden: boolean;
  section?: string;
  info?: HubFrontendInfo;
  busy?: boolean;
  onToggle?: (enabled: boolean) => void;
  onReloadFrontends?: () => Promise<unknown>;
}) {
  const navigate = useNavigate();
  const { boot, dashboard, refreshDashboard } = useApp();
  const config = useAsync(() => fetchEtherConfig(), []);
  const publicUrlEnv = usePublicUrlEnvironment(!hidden && plexSection(section) === "remote");
  const saved = useMemo<PlexDraft | null>(() => {
    const cfg = config.data;
    if (!cfg) return null;
    return {
      plex: {
        ...Object.fromEntries(
          PLEX_TAB_KEYS.map((key) => [key, cfg.plex[key as keyof typeof cfg.plex]]),
        ),
        showUnwatchedEpisodeCounts: cfg.plex.showUnwatchedEpisodeCounts !== false,
      },
    };
  }, [config.data]);
  const { draft, setDraft, dirty, reset } = useDraft(saved);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [error, setError] = useState<unknown>();
  const [saving, setSaving] = useState(false);
  const allowDownloads = useAppOptional()?.boot.capabilities?.downloads !== false;
  const active = section === "downloads" && !allowDownloads ? "account" : plexSection(section);
  const activeErrors = errors;
  const [checkingRemote, setCheckingRemote] = useState(false);
  const [checkedRemote, setCheckedRemote] =
    useState<Awaited<ReturnType<typeof api.checkPlexRemote>>>();
  const reportedStatus = info?.status;
  const previousCheck = parseTime(reportedStatus?.wanCheckedAt)?.getTime() ?? 0;
  const latestCheck = parseTime(checkedRemote?.checkedAt)?.getTime() ?? 0;
  const status =
    checkedRemote && latestCheck > previousCheck
      ? {
          ...reportedStatus,
          wan: checkedRemote.state,
          wanReason: checkedRemote.reason,
          wanAddress: checkedRemote.address,
          wanCheckedAt: checkedRemote.checkedAt,
        }
      : reportedStatus;

  async function checkRemote() {
    setCheckingRemote(true);
    try {
      const result = await api.checkPlexRemote();
      setCheckedRemote(result);
      if (!result.complete) toast.warning(t("Not confirmed"));
      void onReloadFrontends?.();
      void refreshDashboard();
    } catch {
      toast.error(t("Not confirmed"));
    } finally {
      setCheckingRemote(false);
    }
  }

  async function save() {
    if (!draft) return;
    setSaving(true);
    setError(undefined);
    setErrors({});
    try {
      await apiFetch("/config/plex", { method: "PUT", body: JSON.stringify(draft.plex) });
      toast.success(t("Settings saved"));
      await config.reload();
      void refreshDashboard?.();
    } catch (err) {
      if (err instanceof ApiError && err.fields) {
        const translatedFields = err.fields.map((field) => ({
          field: field.field,
          message: translatePlexFieldError(field),
        }));
        setError(new ApiError(err.status, err.code, err.message, translatedFields));
        setErrors(
          Object.fromEntries(translatedFields.map((field) => [field.field, field.message])),
        );
        const keys = translatedFields.map((field) => field.field);
        if (keys.some((key) => key.startsWith("plex."))) {
          const compatibility = keys.every((key) => COMPATIBILITY_KEYS.includes(key));
          navigate(compatibility ? "/apps/plex/account" : "/apps/plex/remote");
        }
      } else {
        setError(err);
      }
    } finally {
      setSaving(false);
    }
  }

  const saveBar = (
    <SaveBar
      dirty={dirty}
      saving={saving}
      error={error}
      onSave={save}
      onDiscard={() => {
        reset();
        setErrors({});
        setError(undefined);
      }}
    />
  );
  const downloads = allowDownloads && (
    <ConfigSection
      configKey="downloads"
      groups={schema.DOWNLOADS}
      label={t("Downloads")}
      hidden={hidden || active !== "downloads"}
    />
  );
  if (hidden)
    return (
      <>
        {saveBar}
        {downloads}
      </>
    );

  const addressHeader = info ? (
    <>
      <AppAddressCard
        info={info}
        port={config.data?.server?.port ?? info.descriptor.defaultPort ?? 32400}
        serverPort={config.data?.server?.port ?? 32400}
        busy={busy}
        onToggle={onToggle}
        onSavePlexPort={(nextPort) =>
          saveMainListenerPort(nextPort, config.data?.server?.port ?? 32400, async () => {
            if (config.data) await config.reload();
            await onReloadFrontends?.();
          })
        }
      />
      <ConnectDeviceCard
        info={info}
        preferredPort={String(config.data?.server?.port ?? 32400)}
        serverName={config.data?.server?.friendlyName || boot?.serverName || "Ether"}
      />
    </>
  ) : null;

  if (config.error) {
    return (
      <>
        {addressHeader}
        <ErrorPanel error={config.error} onRetry={() => void config.reload()} />
      </>
    );
  }
  if (!config.data || !draft) {
    return (
      <>
        {addressHeader}
        <div className="py-10 text-center">
          <Spinner size={20} label={t("Loading settings")} />
        </div>
      </>
    );
  }

  const setPlex = (key: string, value: unknown) =>
    setDraft((old) => (old ? { ...old, plex: { ...old.plex, [key]: value } } : old));
  const remote = plexGroup("remote");
  const secure = plexGroup("secure");
  const compatibility = plexGroup("compatibility");
  const tabs = [
    { key: "account", label: t("Account") },
    { key: "remote", label: t("Remote access") },
    ...(allowDownloads ? [{ key: "downloads", label: t("Downloads") }] : []),
  ];
  const plex = config.data.plex;
  const away = awaySummary(status, { remoteAccess: plex.remoteAccess !== false });

  return (
    <>
      {addressHeader}
      <SettingsSection
        title={t("Plex account")}
        description={
          plexAccountClaimed(plex)
            ? undefined
            : t("Sign in to plex.tv so Plex apps can find Ether.")
        }
      >
        <ConnectionStatusRow
          state={status?.wan}
          title={away.title}
          detail={away.detail}
          address={away.address}
          label={checkingRemote ? t("Checking…") : away.label}
          checked={
            active === "remote" && !checkingRemote && parseTime(status?.wanCheckedAt)
              ? t("Last checked {when}", { when: formatDateTime(status?.wanCheckedAt) })
              : undefined
          }
          action={
            active === "remote" && info?.enabled ? (
              <Button
                variant="outline"
                size="sm"
                disabled={checkingRemote}
                onClick={() => void checkRemote()}
              >
                <RefreshCw size={14} aria-hidden />
                {t("Check now")}
              </Button>
            ) : undefined
          }
        />
        <PlexAccount
          config={config.data}
          onChanged={async () => {
            await config.reload();
            void refreshDashboard?.();
          }}
        />
      </SettingsSection>
      <PageSections
        ariaLabel={t("Plex settings")}
        active={active}
        onSelect={(key) => navigate(`/apps/plex/${key}`)}
        tabs={tabs}
      />
      {active === "account" ? (
        <>
          <OptionGroup
            group={plexGroup("posters")}
            value={draft.plex}
            errors={activeErrors}
            onChange={setPlex}
          />
          <PlexLANSignIn lock={boot?.environmentLocks?.["plex.lanViewerId"]} />
          <PlexMetadata claimed={plexAccountClaimed(plex)} />
          <PlexWebhooks plex={plex} onSaved={config.reload} />
          <OptionGroup
            group={compatibility}
            value={draft.plex}
            errors={activeErrors}
            onChange={setPlex}
          />
        </>
      ) : null}
      {active === "remote" ? (
        <>
          <PlexStatus remote={dashboard?.sections?.remote} />
          {publicUrlEnv.data ? (
            <SettingsSection title={remote.title} description={remote.description}>
              <PublicUrlEnvironmentNote env={publicUrlEnv.data} />
            </SettingsSection>
          ) : (
            <OptionGroup
              group={remote}
              value={draft.plex}
              errors={activeErrors}
              onChange={setPlex}
            />
          )}
          <OptionGroup group={secure} value={draft.plex} errors={activeErrors} onChange={setPlex} />
          <RemoteDiagnostics />
        </>
      ) : null}
      {saveBar}
      {downloads}
    </>
  );
}

function OptionGroup({
  group,
  value,
  errors,
  onChange,
  moreLabel,
}: {
  group: {
    id?: string;
    title?: string;
    description?: string;
    fields: FieldDef[];
    more?: FieldDef[];
  };
  value: Obj;
  errors: Record<string, string>;
  prefix?: string;
  onChange: (key: string, next: unknown) => void;
  moreLabel?: string;
}) {
  const extra = group.more ?? [];
  const label = group.title
    ? t("More options: {title}", { title: group.title })
    : t("More options");
  return (
    <SettingsSection title={group.title} description={group.description}>
      <FieldList
        fields={group.fields}
        value={value}
        errors={errors}
        prefix="plex"
        onChange={onChange}
      />
      {extra.length ? (
        <MoreOptions
          setting={group.id}
          label={moreLabel ?? label}
          text={moreLabel ?? t("More options")}
          hasError={extra.some((field) => Boolean(errors[`plex.${field.key}`]))}
        >
          <FieldList
            fields={extra}
            value={value}
            errors={errors}
            prefix="plex"
            onChange={onChange}
          />
        </MoreOptions>
      ) : null}
    </SettingsSection>
  );
}

/** Plex's own metadata for Plex apps. It needs a claimed server and saves on change. */
function PlexMetadata({ claimed }: { claimed: boolean }) {
  const doc = useAsync(async () => (await fetchEtherConfig()).plex, []);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState<boolean>();
  // On unless the owner turned it off.
  const on = saved ?? doc.data?.usePlexMetadata !== false;
  return (
    <SettingsSection title={t("Metadata")}>
      <SettingsRow
        setting="use-plex-s-metadata-for-plex-apps"
        title={t("Use Plex's metadata for Plex apps")}
        description={
          claimed
            ? t("Plex apps use Plex's details when a title is matched. Other apps stay on TMDB.")
            : t("Claim this server to turn this on.")
        }
        control={
          <Switch
            aria-label={t("Use Plex's metadata for Plex apps")}
            checked={on}
            disabled={!claimed || saving || !doc.data}
            onChange={(e) => {
              const next = e.currentTarget.checked;
              setSaving(true);
              void apiFetch("/config/plex", {
                method: "PUT",
                body: JSON.stringify({ usePlexMetadata: next }),
              })
                .then(() => setSaved(next))
                .catch((err) => toast.error(t("Couldn't save"), { description: errorMessage(err) }))
                .finally(() => setSaving(false));
            }}
          />
        }
      />
    </SettingsSection>
  );
}

type PlexWebhookStatus = "disabled" | "unclaimed" | "waiting" | "unavailable" | "empty" | "ready";

function PlexWebhooks({
  plex,
  onSaved,
}: {
  plex: EtherConfig["plex"];
  onSaved: () => Promise<void>;
}) {
  const claimed = plexAccountClaimed(plex);
  const [saving, setSaving] = useState(false);
  const on = !plex.disableWebhooks;
  const status = useAsync(
    (signal) =>
      claimed && on
        ? apiFetch<{ webhooks: PlexWebhookStatus }>("/plex/status", { signal })
        : Promise.resolve(undefined),
    [claimed, on, plex.ownerPlexId],
  );
  useInterval(() => void status.reload(), claimed && on ? 15_000 : null);

  let description = t("Ether checks your Plex account when playback starts.");
  if (!claimed) {
    description = t("Claim this server to use Plex webhooks.");
  } else if (!on || status.data?.webhooks === "disabled") {
    description = t("Webhook delivery is off.");
  } else if (status.data?.webhooks === "unavailable") {
    description = t(
      "Ether couldn't read your Plex webhooks. Check your Plex account and Plex Pass. No webhooks are sent.",
    );
  } else if (status.data?.webhooks === "empty") {
    description = t("There are no webhook URLs in your Plex account.");
  } else if (status.data?.webhooks === "ready") {
    description = t("Playback notifications go to the webhook URLs saved in your Plex account.");
  }

  return (
    <SettingsSection title={t("Webhooks")}>
      <SettingsRow
        setting="send-plex-webhooks"
        title={t("Send Plex webhooks")}
        description={description}
        control={
          <Switch
            aria-label={t("Send Plex webhooks")}
            checked={on}
            disabled={!claimed || saving}
            onChange={(e) => {
              const next = e.currentTarget.checked;
              setSaving(true);
              void apiFetch("/config/plex", {
                method: "PUT",
                body: JSON.stringify({ disableWebhooks: !next }),
              })
                .then(onSaved)
                .catch((err) => toast.error(t("Couldn't save"), { description: errorMessage(err) }))
                .finally(() => setSaving(false));
            }}
          />
        }
      />
    </SettingsSection>
  );
}
