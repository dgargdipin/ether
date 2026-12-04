import { useEffect, useRef, useState } from "react";
import { Badge, Button, SettingsSection } from "@braedonsaunders/appkit-ui";
import { ErrorPanel } from "../../components/feedback";
import { UpdateNotesDrawer } from "../../components/UpdateNotesDrawer";
import { api, apiFetch } from "../../lib/api";
import { t } from "../../i18n";

export type VelaDistributionStatus = {
  installed: boolean;
  installedVersion: string;
  availableVersion: string;
  rollbackAvailable: boolean;
  managedByEnvironment?: boolean;
  environmentVariable?: string;
  busy: boolean;
  phase: string;
  downloaded: number;
  total: number;
  error?: string;
};

export function VelaDistribution() {
  const [status, setStatus] = useState<VelaDistributionStatus>();
  const [error, setError] = useState<unknown>();
  const [pending, setPending] = useState(false);
  const [changelog, setChangelog] = useState<{ version: string; available?: boolean } | null>(null);
  const request = useRef<AbortController | null>(null);
  async function action(name: "check" | "install" | "rollback") {
    const controller = new AbortController();
    request.current = controller;
    setPending(true);
    setError(undefined);
    try {
      setStatus(
        await apiFetch<VelaDistributionStatus>(`/vela/${name}`, {
          method: "POST",
          body: "{}",
          signal: controller.signal,
        }),
      );
    } catch (err) {
      if (!controller.signal.aborted) setError(err);
    } finally {
      if (request.current === controller) request.current = null;
      setPending(false);
    }
  }
  useEffect(() => {
    const controller = new AbortController();
    void apiFetch<VelaDistributionStatus>("/vela/status", { signal: controller.signal })
      .then((st) => {
        if (controller.signal.aborted) return;
        setStatus(st);
        if (!st.managedByEnvironment) {
          void action("check");
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted) setError(err);
      });
    return () => {
      controller.abort();
      request.current?.abort();
    };
  }, []);
  useEffect(() => {
    if (!pending && !status?.busy) return;
    const controller = new AbortController();
    const timer = setInterval(() => {
      void apiFetch<VelaDistributionStatus>("/vela/status", { signal: controller.signal })
        .then(setStatus)
        .catch(() => {});
    }, 1000);
    return () => {
      clearInterval(timer);
      controller.abort();
    };
  }, [pending, status?.busy]);
  const managed = Boolean(status?.managedByEnvironment);
  const envVar = status?.environmentVariable || "ETHER_CLIENTS_DIR";
  const busy = !managed && (pending || status?.busy);
  const progress = status?.total
    ? Math.min(100, Math.round((status.downloaded * 100) / status.total))
    : undefined;
  return (
    <SettingsSection title={status?.installed || managed ? t("Vela") : t("Install Vela")}>
      <div className="space-y-3 p-5">
        {managed ? (
          <div className="flex flex-wrap items-center gap-2">
            <Badge variant="secondary">{t("Provided by environment")}</Badge>
            {status?.installed ? (
              <p className="text-sm text-fg-muted">
                {t("Installed version: {version}", {
                  version: status.installedVersion || t("Unknown"),
                })}
              </p>
            ) : null}
          </div>
        ) : (
          <p>
            {status?.installed
              ? t("Installed version: {version}", {
                  version: status.installedVersion || t("Unknown"),
                })
              : t("Install Vela to watch Ether in your browser.")}
          </p>
        )}
        {managed ? (
          status?.installed ? (
            <p className="text-sm text-fg-muted">
              {t(
                "Managed by the {name} read-only directory. Updates and rollbacks are disabled here.",
                { name: envVar },
              )}
            </p>
          ) : (
            <p role="alert" className="text-sm text-danger">
              {t(
                "Vela is missing from the read-only {name} directory (expected {path}). Automatic downloads are disabled.",
                { name: envVar, path: "vela/index.html" },
              )}
            </p>
          )
        ) : null}
        {!managed && status?.availableVersion ? (
          <p>{t("Available version: {version}", { version: status.availableVersion })}</p>
        ) : null}
        {busy ? (
          <p role="status">
            {status?.phase === "checking"
              ? t("Checking for updates…")
              : status?.phase === "rollback"
                ? t("Restoring previous version…")
                : t("Installing Vela…")}
            {progress === undefined ? "" : ` ${progress}%`}
          </p>
        ) : null}
        <div className="flex flex-wrap gap-2">
          {!managed && status?.availableVersion ? (
            <Button disabled={busy} onClick={() => void action("install")}>
              {status.installed ? t("Update") : t("Install Vela")}
            </Button>
          ) : null}
          {!managed ? (
            <Button disabled={busy} onClick={() => void action("check")}>
              {t("Check for updates")}
            </Button>
          ) : null}
          {!managed && status?.rollbackAvailable ? (
            <Button disabled={busy} onClick={() => void action("rollback")}>
              {t("Roll back")}
            </Button>
          ) : null}
          {!managed && pending ? (
            <Button onClick={() => request.current?.abort()}>{t("Cancel")}</Button>
          ) : null}
          {(!managed && status?.availableVersion) || status?.installedVersion ? (
            <Button
              onClick={() =>
                setChangelog(
                  !managed && status?.availableVersion
                    ? { version: status.availableVersion, available: true }
                    : { version: status!.installedVersion },
                )
              }
            >
              {t("Changelog")}
            </Button>
          ) : null}
        </div>
        {changelog ? (
          <UpdateNotesDrawer
            key={changelog.version}
            {...changelog}
            loadNotes={api.velaNotes}
            onClose={() => setChangelog(null)}
          />
        ) : null}
        {error ? (
          <ErrorPanel error={error} />
        ) : status?.error ? (
          <ErrorPanel error={new Error(status.error)} />
        ) : null}
      </div>
    </SettingsSection>
  );
}
