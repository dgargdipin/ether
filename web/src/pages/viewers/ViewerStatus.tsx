import { Badge } from "@braedonsaunders/appkit-ui";
import { localized, t } from "../../i18n";
import type { Viewer, ViewerAccessStatus, ViewerLifecycle } from "../../lib/contract";

export const PLEX_ACCESS_URL = "https://app.plex.tv/desktop/#!/settings/manage-library-access";

/**
 * The viewer's lifecycle. Servers send it on every viewer; the fallback
 * derives it from the owner flag and Plex link so partial payloads (and the
 * mock's DLNA guests) still behave safely: Plex viewers can be paused and
 * resumed in Ether, while removal and merging remain managed on plex.tv.
 */
export function viewerLifecycle(viewer: Viewer): ViewerLifecycle {
  if (viewer.lifecycle) return viewer.lifecycle;
  if (viewer.isOwner)
    return {
      source: "owner",
      paused: false,
      plexShared: false,
      canRemove: false,
      canMerge: false,
      canPause: false,
      managedBy: "",
    };
  if (viewer.plexId > 0)
    return {
      source: "plex",
      paused: false,
      plexShared: viewerStatus(viewer) === "active",
      canRemove: false,
      canMerge: false,
      canPause: true,
      managedBy: "plex",
    };
  return {
    source: "local",
    paused: false,
    plexShared: false,
    canRemove: true,
    canMerge: true,
    canPause: true,
    managedBy: "",
  };
}
export function viewerStatus(viewer: Viewer): ViewerAccessStatus {
  return viewer.accessStatus ?? (viewer.isOwner ? "owner" : "active");
}
const LABELS: Record<ViewerAccessStatus, string> = localized(() => ({
  owner: t("Owner"),
  active: t("Has access"),
  imported: t("Imported history"),
  inactive: t("No current access"),
}));
export function ViewerStatus({ viewer }: { viewer: Viewer }) {
  const status = viewerStatus(viewer);
  return <Badge variant={status === "active" ? "success" : "default"}>{LABELS[status]}</Badge>;
}
