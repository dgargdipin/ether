import { Button, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { RefreshCw } from "lucide-react";
import { useEffect, useState } from "react";
import { useAppOptional } from "../../app-context";
import { CopyButton } from "../../components/CopyButton";
import { ErrorPanel, LoadingInline, LoadingRows } from "../../components/feedback";
import { LevelBadge } from "../../components/status";
import {
  releaseNotesLink,
  releaseVersion,
  UpdateNotesDrawer,
} from "../../components/UpdateNotesDrawer";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t, tn } from "../../i18n";
import { api, ApiError, errorMessage } from "../../lib/api";
import {
  formatDate,
  formatDateTime,
  isPlainObject,
  parseTime,
  relativeTime,
} from "../../lib/format";
import { plexDirectHealth, remoteHealth } from "../../lib/health";
import { useAsync, type AsyncState } from "../../lib/hooks";
import { phaseText } from "../../lib/startup-text";
import type { StartupPhase } from "../../lib/ops";
import type { UpdateStatus } from "../../lib/types";
import { SecureAddresses } from "./SecureAddresses";

/**
 * Settings helpers shared with the Settings page. Usenet providers and indexers
 * now live in pages/sources, quality in pages/releases, cache and transcoding
 * status in pages/playback.
 */

// ---- Status cards -----------------------------------------------------------------------

/** Remote-access and plex.direct health for the Plex app page. Account sign-in lives on that page, not here. */
export function PlexStatus({ remote }: { remote: unknown }) {
  const app = useAppOptional();
  const [syncingFriends, setSyncingFriends] = useState(false);
  const r = remoteHealth(remote);
  const c = plexDirectHealth(remote);
  const claimed = isPlainObject(remote) && remote.claimed === true;
  const friendSyncError =
    isPlainObject(remote) && typeof remote.friendSyncError === "string"
      ? remote.friendSyncError
      : "";
  const friends = isPlainObject(remote) && typeof remote.friends === "number" ? remote.friends : 0;
  const lastFriendSync = isPlainObject(remote) ? parseTime(remote.lastFriendSync) : null;
  const conns =
    isPlainObject(remote) && Array.isArray(remote.publishedUris)
      ? remote.publishedUris.filter((uri): uri is string => typeof uri === "string")
      : [];
  const syncFriends = async () => {
    setSyncingFriends(true);
    try {
      await api.syncPlexFriends();
      void app?.refreshDashboard();
      toast.success(t("Shared users synced"));
    } catch (e) {
      void app?.refreshDashboard();
      toast.error(errorMessage(e));
    } finally {
      setSyncingFriends(false);
    }
  };
  return (
    <SettingsSection title={t("Status")}>
      <SettingsRow
        title={t("Remote access")}
        description={r.details.join(" · ") || r.summary}
        control={<LevelBadge level={r.level} label={r.summary} />}
      />
      {claimed ? (
        <SettingsRow
          title={t("Shared users")}
          description={
            friendSyncError
              ? friendSyncError
              : lastFriendSync
                ? `${tn(friends, "{count} shared user", "{count} shared users")} · ${t("Last sync {when}", { when: relativeTime(lastFriendSync) })}`
                : t("Not synced yet")
          }
          control={
            <Button
              variant="outline"
              size="sm"
              disabled={syncingFriends}
              onClick={() => void syncFriends()}
            >
              <RefreshCw size={14} /> {syncingFriends ? t("Syncing…") : t("Sync shared users")}
            </Button>
          }
        />
      ) : null}
      <SettingsRow
        title={t("plex.direct certificate")}
        description={c.details.join(" · ") || c.summary}
        control={<LevelBadge level={c.level} label={c.statusLabel ?? c.summary} />}
      />
      <SecureAddresses remote={remote} />
      {conns.length ? (
        <SettingsRow
          stacked
          title={t("Published addresses")}
          description={t(
            "These are registration addresses. Plex may provide different HTTPS addresses to apps.",
          )}
        >
          <ul className="space-y-1 text-xs">
            {conns.map((uri, i) => (
              <li key={i} className="flex items-center gap-2">
                <code className="truncate text-fg-muted">{uri}</code>
              </li>
            ))}
          </ul>
        </SettingsRow>
      ) : null}
    </SettingsSection>
  );
}

// ---- Updates -----------------------------------------------------------------------------

const UPDATE_STATE: Record<UpdateStatus["state"], string> = localized(() => ({
  idle: t("Idle"),
  downloading: t("Downloading"),
  staged: t("Downloaded"),
  "waiting-for-window": t("Waiting for maintenance window"),
  "waiting-for-idle": t("Waiting until nobody is watching"),
  "waiting-for-rollout": t("Rolling out gradually"),
  "waiting-for-turn": t("Waiting for another server to finish updating"),
  draining: t("Waiting for playback on this server to finish"),
  applying: t("Installing — Ether will restart"),
  "rolled-back": t("Rolled back"),
}));

/** Maps internal Go updater strings to plain owner language so raw `updater:` messages never surface. */
export function describeUpdaterMessage(raw?: string | null): string {
  if (!raw) return "";
  const lower = raw.toLowerCase();
  if (raw === "update checks are turned off in Maintenance › Updates")
    return t("Update checks are turned off below.");
  if (
    lower.includes("no release public key configured") ||
    lower.includes("decode public key") ||
    lower.includes("public key size")
  )
    return t("This build can't check for signed updates.");
  if (
    lower.includes("manifest signature verification failed") ||
    lower.includes("bad private key size")
  )
    return t("The update feed's signature couldn't be verified.");
  if (lower.includes("update feed is expired or lacks signed freshness"))
    return t("The update feed is out of date. Check this server's clock, or try again later.");
  if (
    lower.includes("no artifact for this platform") ||
    lower.includes("manifest has no artifacts")
  )
    return t("No update package is available for this platform.");
  if (lower.includes("artifact checksum mismatch"))
    return t("The downloaded update didn't match its checksum.");
  if (lower.includes("installed version is too old to update directly"))
    return t(
      "This version is too old to update automatically. Install the latest release manually.",
    );
  if (lower.includes("this installation cannot update itself"))
    return t("This installation can't update itself automatically.");
  if (lower.includes("rolled back on another cluster node"))
    return t("This release was rolled back on another server in the cluster.");
  if (lower.includes("download over size cap"))
    return t("The update download was larger than expected.");
  if (lower.includes("updates are disabled in this build"))
    return t("Updates are disabled in this build");
  if (/\bupdater(?:\s+rollback)?:/i.test(raw)) {
    if (lower.startsWith("check:") || lower.startsWith("update feed settings:"))
      return t("Couldn't check for updates. Check the server logs for details.");
    if (lower.startsWith("download:"))
      return t("Couldn't download the update. Check the server logs for details.");
    return t("Update failed. Check the server logs for details.");
  }
  return raw;
}

/** True when the build itself cannot check for updates (e.g. missing release signing key). */
export function buildCannotCheckUpdates(s: UpdateStatus | null | undefined): boolean {
  if (!s || s.enabled) return false;
  const reason = (s.disabledReason ?? "").toLowerCase();
  if (!reason) return true;
  return (
    reason.includes("no release public key configured") ||
    reason.includes("decode public key") ||
    reason.includes("public key size") ||
    reason.includes("updates are disabled in this build")
  );
}

/** When a self-applying install will put the available update in, in plain words. */
function installPlanText(s: UpdateStatus): string | null {
  const a = s.available;
  if (!a || s.capability !== "self-apply" || s.state === "applying") return null;
  if (s.requested) return null; // the toast and state already say it
  if (!s.autoUpdate || s.automaticUpdateHold || s.automaticUpdateStateUnavailable)
    return t("Installs when you choose Update now.");
  if (a.critical) return t("Security fix: installs the next time nobody is watching.");
  if (s.channel === "beta") return null;
  if (a.installAfter)
    return t(
      "New releases reach servers a few at a time. This one installs on its own after {time}, at night once nobody is watching.",
      { time: formatDateTime(a.installAfter) },
    );
  if (a.catchUp)
    return t(
      "Someone has watched every night lately, so it installs the next time nobody watches for half an hour.",
    );
  return t("Installs tonight between {start} and {end}, once nobody is watching.", {
    start: s.window.start,
    end: s.window.end,
  });
}

function CommandLine({ command }: { command: string }) {
  return (
    <span className="mt-1 flex items-center gap-2">
      <code className="truncate rounded bg-bg-subtle px-2 py-1 text-xs">{command}</code>
      <CopyButton value={command} label={t("Copy command")} />
    </span>
  );
}

/** The exact way to update an install that cannot update itself. */
function ManualUpdate({ s }: { s: UpdateStatus }) {
  const a = s.available;
  if (!a) return null;
  const download =
    a.downloadUrl && a.downloadName ? (
      <a className="underline" href={a.downloadUrl} target="_blank" rel="noreferrer">
        {t("Download {file}", { file: a.downloadName })}
      </a>
    ) : null;
  const tag = s.channel === "beta" ? a.version : "latest";
  switch (s.notifyKind) {
    case "container":
      return (
        <span className="block">
          {t(
            "Ether runs in a container, so it updates when you pull the new image. With Docker Compose:",
          )}
          <CommandLine command="docker compose pull && docker compose up -d" />
          <span className="mt-1 block">
            {t("With plain Docker, pull the image, then recreate the container:")}
          </span>
          <CommandLine command={`docker pull ghcr.io/braedonsaunders/ether:${tag}`} />
          <span className="mt-1 block">
            {t("Watchtower can pull new images for you automatically.")}
          </span>
        </span>
      );
    case "macos":
      return (
        <span className="block">
          {t("Open the new version's disk image and drag Ether to Applications to update.")}{" "}
          {download}
        </span>
      );
    case "deb":
    case "rpm":
      return (
        <span className="block">
          {t(
            "Ether was installed with your package manager. Download the new package, then install it:",
          )}{" "}
          {download}
          {a.downloadName ? (
            <CommandLine
              command={
                s.notifyKind === "deb"
                  ? `sudo apt install ./${a.downloadName}`
                  : `sudo dnf install ./${a.downloadName}`
              }
            />
          ) : null}
        </span>
      );
    case "package":
      return (
        <span className="block">
          {t("Update Ether with the package manager that installed it.")}
        </span>
      );
    case "unsupervised":
      return (
        <span className="block">
          {t(
            "Ether isn't running as a service, so nothing would restart it after an update. Install the new version by hand, or run Ether as a service to update automatically.",
          )}{" "}
          {download}
        </span>
      );
    case "unwritable":
      return (
        <span className="block">
          {t(
            "The Ether service can't write to its install folder, so install the new version by hand.",
          )}{" "}
          {download}
        </span>
      );
    case "installer":
      return (
        <span className="block">
          {t("Run the new version's installer to update.")} {download}
        </span>
      );
    case "dev":
      return (
        <span className="block">{t("Development build: build the new version from source.")}</span>
      );
    default:
      return s.capabilityReason ? (
        <span className="block">
          {t("Install manually: {reason}.", { reason: describeUpdaterMessage(s.capabilityReason) })}
        </span>
      ) : null;
  }
}

/** The updater's status, refetched whenever `savedRevision` changes. */
export function useUpdateStatus(savedRevision = 0) {
  return useAsync(() => api.updateStatus(), [savedRevision]);
}

type UpdatesStatusProps = {
  openAvailableNotes?: boolean;
  onCloseAvailableNotes?: () => void;
};

/** The updater's status card, fetching its own status. */
export function UpdatesStatus(props: UpdatesStatusProps = {}) {
  return <UpdatesStatusView status={useUpdateStatus()} {...props} />;
}

/**
 * The updater's status card for a status the caller loads, so the settings
 * beside it render from the same answer in the same pass.
 */
export function UpdatesStatusView({
  status,
  openAvailableNotes = false,
  onCloseAvailableNotes,
}: UpdatesStatusProps & { status: AsyncState<UpdateStatus> }) {
  const app = useAppOptional();
  const [busy, setBusy] = useState(false);
  const [notes, setNotes] = useState<{ version: string; available?: boolean } | null>(null);
  const s = status.data;
  const deepLinkVersion = s?.available?.version;
  const deepLinkHasNotes = Boolean(s?.available?.notes?.trim());
  useEffect(() => {
    if (openAvailableNotes && deepLinkVersion && deepLinkHasNotes) {
      setNotes({ version: deepLinkVersion, available: true });
    }
  }, [openAvailableNotes, deepLinkVersion, deepLinkHasNotes]);
  const starting =
    status.error instanceof ApiError &&
    status.error.code === "starting" &&
    status.error.phase !== "failed";
  const reconnecting =
    status.error instanceof ApiError &&
    status.error.status === 0 &&
    (s?.state === "applying" || s?.requested === true);
  useEffect(() => {
    if (!starting && !reconnecting) return;
    const timer = setInterval(() => void status.reload(), 5000);
    return () => clearInterval(timer);
  }, [starting, reconnecting, status.reload]);
  const updateInProgress =
    s?.confirming ||
    s?.checking ||
    s?.requested ||
    s?.state === "downloading" ||
    s?.state === "applying";
  useEffect(() => {
    if (!updateInProgress) return;
    const timer = setInterval(() => void status.reload(), 5000);
    return () => clearInterval(timer);
  }, [updateInProgress, status.reload]);
  if (starting) {
    const phase = (status.error as ApiError).phase as StartupPhase;
    const text = phaseText({
      phase,
      ready: false,
      message: "",
      started: "",
      since: "",
      elapsedSeconds: 0,
    });
    return (
      <div>
        <LoadingInline label={text.title} />
        <p>{text.detail}</p>
      </div>
    );
  }
  if (reconnecting) return <LoadingInline label={t("Starting Ether")} />;
  if (status.error) return <ErrorPanel error={status.error} onRetry={() => void status.reload()} />;
  if (!s) return <LoadingRows rows={2} />;

  const updateNow = async (force: boolean) => {
    setBusy(true);
    try {
      await api.updateNow(force);
      toast.success(
        force ? t("Installing update now") : t("Update will install once nobody is watching"),
      );
      await status.reload();
      void app?.refreshDashboard();
    } catch (e) {
      toast.error(t("Couldn't start the update"), {
        description: describeUpdaterMessage((e as Error).message),
      });
    } finally {
      setBusy(false);
    }
  };
  const resumeAutomaticUpdates = async () => {
    setBusy(true);
    try {
      status.setData(await api.resumeAutomaticUpdates());
      void app?.refreshDashboard();
    } catch {
      toast.error(t("Could not resume automatic updates."));
    } finally {
      setBusy(false);
    }
  };
  const hold = s.automaticUpdateHold;
  const canApply = s.capability === "self-apply" && s.state !== "applying";
  const lastError = describeUpdaterMessage(s.lastError);
  let availableText = t("Ether is up to date");
  if (s.available)
    availableText = t("Version {version} — {state}", {
      version: s.available.version,
      state: UPDATE_STATE[s.state],
    });
  else if (s.state === "rolled-back" && s.failedVersion)
    availableText = t("Version {version} was rolled back and will be skipped", {
      version: s.failedVersion,
    });
  else if (!s.enabled)
    availableText =
      describeUpdaterMessage(s.disabledReason) || t("Updates are disabled in this build");
  else if (lastError) availableText = lastError;
  else if (!s.lastCheck) availableText = t("Not checked yet");

  const plan = installPlanText(s);
  const availableLink = releaseNotesLink(s.available?.notesUrl);
  const availableVersion = s.available?.version;
  const hasAvailableNotes = s.available?.notes?.trim();

  return (
    <SettingsSection title={t("Status")}>
      {notes ? (
        <UpdateNotesDrawer
          key={notes.version}
          {...notes}
          onClose={() => {
            const closingAvailable = Boolean(notes.available);
            setNotes(null);
            if (closingAvailable && openAvailableNotes) onCloseAvailableNotes?.();
          }}
        />
      ) : null}
      <SettingsRow
        title={t("Installed")}
        description={
          s.confirming
            ? t("Version {version} — confirming the update", { version: s.current })
            : t("Version {version}", { version: s.current })
        }
        control={
          <div className="flex flex-wrap items-center gap-2">
            {s.current && s.current !== "dev" ? (
              <Button size="sm" variant="outline" onClick={() => setNotes({ version: s.current })}>
                {t("What's new in {version}", { version: releaseVersion(s.current) })}
              </Button>
            ) : null}
            {s.state === "rolled-back" ? (
              <LevelBadge level="warn" label={t("Rolled back")} />
            ) : (
              <LevelBadge
                level={s.lastError ? "warn" : "ok"}
                label={s.lastError ? t("Issue") : t("OK")}
              />
            )}
          </div>
        }
      />
      {hold || s.automaticUpdateStateUnavailable ? (
        <SettingsRow
          title={t("Automatic updates")}
          description={
            s.automaticUpdateStateUnavailable
              ? t(
                  "Automatic updates are paused because Ether could not read or save its update settings.",
                )
              : hold?.reason === "restore"
                ? t("Automatic updates are paused because you restored a backup on {date}.", {
                    date: formatDate(hold.at),
                  })
                : t(
                    "Automatic updates are paused because you switched to an older version on {date}.",
                    {
                      date: formatDate(hold?.at),
                    },
                  )
          }
          control={
            hold && !s.automaticUpdateStateUnavailable ? (
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => void resumeAutomaticUpdates()}
              >
                {t("Resume automatic updates")}
              </Button>
            ) : null
          }
        />
      ) : null}
      <SettingsRow
        title={t("Available")}
        description={
          <>
            {availableText}
            {availableVersion && hasAvailableNotes ? (
              <span className="block">
                <button
                  type="button"
                  className="underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                  onClick={() => setNotes({ version: availableVersion, available: true })}
                >
                  {t("Release notes")}
                </button>
              </span>
            ) : availableLink ? (
              <span className="block">
                <a className="underline" href={availableLink} target="_blank" rel="noreferrer">
                  {t("Release notes on GitHub")}
                </a>
              </span>
            ) : null}
            {plan ? <span className="block">{plan}</span> : null}
            {s.capability === "notify-only" ? <ManualUpdate s={s} /> : null}
          </>
        }
        control={
          s.available && canApply ? (
            s.requested && s.state === "waiting-for-idle" ? (
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => void updateNow(true)}
              >
                {t("Install now anyway")}
              </Button>
            ) : (
              <Button
                size="sm"
                disabled={busy || s.requested}
                onClick={() => void updateNow(false)}
              >
                {t("Update now")}
              </Button>
            )
          ) : null
        }
      />
      <SettingsRow
        title={
          s.lastCheck
            ? t("Last checked {time}", { time: formatDateTime(s.lastCheck) })
            : t("Last check")
        }
        control={
          <Button
            size="sm"
            variant="outline"
            disabled={!s.enabled || busy || s.checking}
            title={
              !s.enabled
                ? describeUpdaterMessage(s.disabledReason) ||
                  t("Updates are disabled in this build")
                : undefined
            }
            onClick={() => {
              setBusy(true);
              void api
                .checkUpdates()
                .then((next) => {
                  status.setData(next);
                  void app?.refreshDashboard();
                })
                .catch((e) => toast.error(describeUpdaterMessage((e as Error).message)))
                .finally(() => setBusy(false));
            }}
          >
            {s.checking ? t("Checking…") : t("Check now")}
          </Button>
        }
        description={
          <>
            {!s.lastCheck ? (s.enabled ? t("Not checked yet") : t("Never")) : null}
            {lastError ? <span className="block">{lastError}</span> : null}
            {s.enabled && s.nextCheck && !s.checking ? (
              <span className="block">
                {t("Next check: {time}", { time: formatDateTime(s.nextCheck) })}
              </span>
            ) : null}
          </>
        }
      />
    </SettingsSection>
  );
}
