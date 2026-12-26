import { Badge } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import { relativeTime } from "../../lib/format";
import { releaseReasonLabel, type HealthResult } from "../../lib/releases";

export function ReleaseHealthBadge({ health }: { health?: HealthResult | null }) {
  if (!health) return <span className="text-xs text-fg-subtle">{t("Not checked")}</span>;
  if (health.source === "rejected") {
    return (
      <Badge variant="destructive">
        {health.reason ? releaseReasonLabel(health.reason) : t("Rejected")}
      </Badge>
    );
  }
  if (health.source === "blocked")
    return (
      <span>
        <Badge variant="destructive" title={health.reason && releaseReasonLabel(health.reason)}>
          {t("Blocked")}
        </Badge>
      </span>
    );
  return (
    <span>
      {health.healthy ? (
        <Badge variant="success">{t("Healthy")}</Badge>
      ) : health.blocked ? (
        <Badge variant="destructive">{t("Failed")}</Badge>
      ) : (
        <Badge variant="warning">{t("Check failed")}</Badge>
      )}
      <span className="mt-1 block text-[11px] text-fg-subtle">
        {health.source === "verified"
          ? t("Verified {when}", { when: relativeTime(health.checkedAt) })
          : t("Checked {when}", { when: relativeTime(health.checkedAt) })}
      </span>
      {health.reason && !health.healthy ? (
        <span className="block text-[11px] text-fg-muted">{releaseReasonLabel(health.reason)}</span>
      ) : null}
    </span>
  );
}
