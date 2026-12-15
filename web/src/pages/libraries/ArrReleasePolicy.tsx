import { t } from "../../i18n";

export function ArrReleasePolicy({ kind, status }: { kind: "radarr" | "sonarr"; status?: string }) {
  return (
    <p className="text-sm text-fg-muted">
      {kind === "radarr"
        ? t(
            "Follows Radarr: shows what Radarr has downloaded. Radarr's Minimum Availability decides when new movies arrive.",
          )
        : t(
            "Follows Sonarr: shows what Sonarr has downloaded. Sonarr decides when new episodes arrive.",
          )}
      {status ? ` · ${status}` : null}
    </p>
  );
}
