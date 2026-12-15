import { Button, Progress, SettingsSection, Switch, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { ErrorPanel } from "../../components/feedback";
import { useAsync } from "../../lib/hooks";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { formatBytes } from "../../lib/format";

export type BDJStatus = {
  state: "off" | "downloading" | "installed" | "failed" | "unavailable";
  enabled: boolean;
  locked: boolean;
  lockReason?: "operator-policy" | "platform";
  hostProvided?: boolean;
  version?: string;
  size?: number;
  downloaded?: number;
  downloadSize?: number;
  error?: string;
  canRemove?: boolean;
  platform: string;
};

export type DiscMenusStatus = {
  enabled: boolean;
  locked: boolean;
  lockReason?: "operator-policy";
};

const globalEndpoint = "/playback/disc-menus";
const endpoint = "/playback/disc-menus/java";

function statusText(status: BDJStatus): string {
  if (status.hostProvided)
    return t("Some Blu-ray menus need Java. This install already includes it.");
  if (status.state === "unavailable") return t("Not available on this platform");
  if (status.state === "downloading")
    return t("Downloading {downloaded} of {size}", {
      downloaded: formatBytes(status.downloaded ?? 0),
      size: formatBytes(status.downloadSize ?? 0),
    });
  if (status.state === "installed")
    return t("Installed · version {version} · {size}", {
      version: status.version ?? "—",
      size: formatBytes(status.size ?? 0),
    });
  if (status.state === "failed") return t("Download failed");
  return t("Off");
}

export function DiscMenus({
  policyLocked = false,
  javaAllowed = true,
}: {
  policyLocked?: boolean;
  javaAllowed?: boolean;
}) {
  const globalRequest = useAsync(
    (signal) => apiFetch<DiscMenusStatus>(globalEndpoint, { signal }),
    [],
  );
  const javaRequest = useAsync(
    (signal) => (javaAllowed ? apiFetch<BDJStatus>(endpoint, { signal }) : Promise.resolve(null)),
    [javaAllowed],
  );
  const global = policyLocked ? { enabled: false, locked: true } : globalRequest.data;
  const status = javaRequest.data;
  const reloadJava = javaRequest.reload;
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    if (
      !javaAllowed ||
      status?.state !== "downloading" ||
      javaRequest.loading ||
      javaRequest.error ||
      busy
    )
      return;
    const timer = window.setTimeout(() => void reloadJava(), 500);
    return () => window.clearTimeout(timer);
  }, [javaAllowed, status, javaRequest.loading, javaRequest.error, busy, reloadJava]);

  const act = async (path: string, init: RequestInit) => {
    setBusy(true);
    try {
      javaRequest.setData(await apiFetch<BDJStatus>(path, init));
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  };
  const setDiscMenus = async (enabled: boolean) => {
    setBusy(true);
    try {
      globalRequest.setData(
        await apiFetch<DiscMenusStatus>(globalEndpoint, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ enabled }),
        }),
      );
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  };
  const percent = status?.downloadSize
    ? Math.min(100, ((status.downloaded ?? 0) / status.downloadSize) * 100)
    : 0;
  const javaMenusTitle = t("Blu-ray Java menus");
  const details = status ? (
    <span className="block">
      {!status.hostProvided ? (
        <span>
          {t(
            "Runs Java menus on some Blu-ray discs. Downloads about 41 MB when turned on. DVD and standard Blu-ray menus already work without it.",
          )}
        </span>
      ) : null}
      <span className="mt-2 block space-y-2 text-sm text-fg-muted">
        <span role="status" aria-label={javaMenusTitle} className="block">
          {statusText(status)}
        </span>
        {status.state === "downloading" ? (
          <Progress value={percent} aria-label={t("Blu-ray Java menu download progress")} />
        ) : null}
        {status.state === "failed" ? (
          <span className="flex flex-wrap items-center gap-2">
            <span className="text-danger">{status.error}</span>
            {!status.hostProvided ? (
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => void act(`${endpoint}/retry`, { method: "POST" })}
              >
                {t("Retry")}
              </Button>
            ) : null}
          </span>
        ) : null}
        {!status.enabled && status.canRemove ? (
          <Button
            size="sm"
            variant="outline"
            disabled={busy}
            onClick={() => void act(endpoint, { method: "DELETE" })}
          >
            {t("Remove downloaded files")}
          </Button>
        ) : null}
      </span>
    </span>
  ) : null;
  return (
    <SettingsSection title={t("Disc menus")}>
      <ErrorPanel error={globalRequest.error} onRetry={() => void globalRequest.reload()} />
      {global ? (
        <SettingsRow
          setting="disc-menus"
          title={t("Disc menus")}
          description={
            <span>
              {t("Let apps open DVD and Blu-ray menus from full-disc copies.")}
              {global.locked ? (
                <span className="mt-2 block text-sm text-fg-muted">
                  {t("Disabled by operator policy")}
                </span>
              ) : null}
            </span>
          }
          control={
            <Switch
              aria-label={t("Disc menus")}
              checked={global.enabled}
              disabled={global.locked || busy}
              onChange={(event) => void setDiscMenus(event.currentTarget.checked)}
            />
          }
        />
      ) : null}
      {javaAllowed ? (
        <ErrorPanel error={javaRequest.error} onRetry={() => void reloadJava()} />
      ) : null}
      {javaAllowed && status ? (
        <SettingsRow
          setting="disc-menus-java"
          title={javaMenusTitle}
          description={details}
          control={
            <Switch
              aria-label={javaMenusTitle}
              checked={status.enabled}
              disabled={!global?.enabled || global.locked || status.locked || busy}
              onChange={(event) =>
                void act(endpoint, {
                  method: "POST",
                  headers: { "Content-Type": "application/json" },
                  body: JSON.stringify({ enabled: event.currentTarget.checked }),
                })
              }
            />
          }
        />
      ) : null}
    </SettingsSection>
  );
}
