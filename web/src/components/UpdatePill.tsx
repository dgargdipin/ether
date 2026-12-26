import { Badge, cn } from "@braedonsaunders/appkit-ui";
import { ArrowUpCircle, Loader2 } from "lucide-react";
import { Link } from "react-router-dom";
import { useApp } from "../app-context";
import { t } from "../i18n";
import type { UpdateStatus } from "../lib/types";
import { releaseVersion } from "./UpdateNotesDrawer";

/** What the console header pill should announce about server updates. */
export interface UpdateNotice {
  kind: "available" | "updating";
  version?: string;
  href: string;
}

const UPDATING_STATES = new Set<UpdateStatus["state"]>([
  "downloading",
  "applying",
  "draining",
  "waiting-for-turn",
  "waiting-for-idle",
]);

/** Narrow the dashboard's `updates` section to an UpdateStatus snapshot. */
export function parseUpdateStatus(raw: unknown): UpdateStatus | null {
  if (!raw || typeof raw !== "object" || !("state" in raw)) return null;
  return raw as UpdateStatus;
}

/**
 * Distill the updater's status into the header pill's state, or null when
 * there is no available update or active install to report.
 */
export function updateNotice(status: UpdateStatus | null | undefined): UpdateNotice | null {
  if (!status) return null;
  const version = status.available?.version?.trim() || undefined;
  if (UPDATING_STATES.has(status.state) || (status.requested && Boolean(version))) {
    return { kind: "updating", version, href: "/maintenance/updates" };
  }
  if (!version || status.state === "rolled-back") return null;
  const hasNotes = Boolean(status.available?.notes?.trim());
  return {
    kind: "available",
    version,
    href: hasNotes ? "/maintenance/updates?notes=available" : "/maintenance/updates",
  };
}

/**
 * The update notice for this server, from the dashboard every page already
 * holds. Hidden until setup is complete and an owner is signed in.
 */
export function useServerUpdate(): UpdateNotice | null {
  const { boot, dashboard } = useApp();
  if (boot.capabilities?.updates === false || !boot.setupComplete || !boot.authenticated)
    return null;
  return updateNotice(parseUpdateStatus(dashboard?.sections.updates));
}

/**
 * Compact header pill announcing an available Ether update or an update in
 * progress. Links to Maintenance › Updates (opening release notes directly
 * when available).
 */
export function UpdatePill({
  notice,
  compact = false,
  className,
  onNavigate,
}: {
  notice: UpdateNotice;
  /** Icon-only pill for tight mobile headers; accessible name stays full. */
  compact?: boolean;
  className?: string;
  onNavigate?: () => void;
}) {
  const rawVersion = notice.version?.replace(/^v/, "");
  const version = notice.version ? releaseVersion(notice.version) : undefined;
  const label =
    notice.kind === "updating"
      ? t("Updating…")
      : rawVersion
        ? t("Update v{version}", { version: rawVersion })
        : t("Update available");
  const ariaLabel =
    notice.kind === "updating"
      ? version
        ? t("Updating to {version}…", { version })
        : t("Updating…")
      : version
        ? t("Update available: {version}", { version })
        : t("Update available");

  return (
    <Link
      to={notice.href}
      onClick={onNavigate}
      aria-label={ariaLabel}
      title={ariaLabel}
      className={cn(
        "inline-flex min-h-10 shrink-0 cursor-pointer items-center justify-center rounded-full whitespace-nowrap transition hover:brightness-110 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 md:min-h-0",
        className,
      )}
    >
      <Badge variant="info" className={compact ? "px-2 py-1" : undefined}>
        {notice.kind === "updating" ? (
          <Loader2
            size={compact ? 14 : 12}
            className="animate-spin motion-reduce:animate-none"
            aria-hidden
          />
        ) : (
          <ArrowUpCircle size={compact ? 14 : 12} aria-hidden />
        )}
        {compact ? null : <span>{label}</span>}
      </Badge>
    </Link>
  );
}
