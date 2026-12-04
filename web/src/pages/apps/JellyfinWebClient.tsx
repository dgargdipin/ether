import { Badge, SettingsSection } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";

export interface ClientPresenceStatus {
  enabled: boolean;
  ready: boolean;
  missing: boolean;
  version?: string;
  expected?: string;
}

export interface ClientsDirStatus {
  fromEnvironment: boolean;
  readOnly: boolean;
  variable?: string;
  vela?: ClientPresenceStatus;
  jellyfinWeb?: ClientPresenceStatus;
}

export function JellyfinWebClient() {
  const res = useAsync(
    (signal) =>
      apiFetch<{ value: ClientsDirStatus | null }>("/status/clients", { signal })
        .then((r) => r.value)
        .catch(() => null),
    [],
  );
  const clients = res.data;
  if (!clients?.readOnly) return null;
  const envVar = clients.variable || "ETHER_CLIENTS_DIR";
  const jf = clients.jellyfinWeb;
  const ready = Boolean(jf?.ready);
  return (
    <SettingsSection title={t("Jellyfin Web")}>
      <div className="space-y-2 p-5">
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant="secondary">{t("Provided by environment")}</Badge>
          {ready ? (
            <p className="text-sm text-fg-muted">
              {t("Installed version: {version}", {
                version: jf?.version || t("Unknown"),
              })}
            </p>
          ) : null}
        </div>
        {ready ? (
          <p className="text-sm text-fg-muted">
            {t("Managed by the {name} read-only directory. Automatic downloads are disabled.", {
              name: envVar,
            })}
          </p>
        ) : (
          <p role="alert" className="text-sm text-danger">
            {t(
              "Jellyfin Web is missing from the read-only {name} directory (expected {path}). Native Jellyfin apps still work.",
              { name: envVar, path: jf?.expected || "jellyfin-web" },
            )}
          </p>
        )}
      </div>
    </SettingsSection>
  );
}
