import { t } from "../i18n";

/** An administrator role: a named set of console permissions. */
export interface AdminsRole {
  id: number;
  name: string;
  color?: string;
  fullAccess?: boolean;
  permissions: string[];
  members: number;
}

export interface AdminsMember {
  userId: number;
  roleId: number;
  name: string;
  addedAt: string;
}

/** One block of the permission editor (from the server's catalogue). */
export interface AdminsGroup {
  key: string;
  permissions: string[];
  routes: string[];
}

export interface AdminsState {
  roles: AdminsRole[];
  members: AdminsMember[];
  viewers: { id: number; name: string }[];
  catalog: AdminsGroup[];
  self: { owner: boolean; userId?: number; role?: AdminsRole };
}

/** The signed-in administrator, from bootstrap; absent for the owner. */
export interface AdminsSession {
  id: number;
  name: string;
  role: AdminsRole;
}

export function groupLabel(key: string): string {
  switch (key) {
    case "activity":
      return t("Activity");
    case "viewers":
      return t("Viewers");
    case "library":
      return t("Libraries");
    case "sources":
      return t("Sources");
    case "livetv":
      return t("Live TV");
    case "apps":
      return t("Apps");
    case "plugins":
      return t("Plugins");
    case "server":
      return t("Server");
    case "logs":
      return t("Logs");
    case "admins":
      return t("Administrators");
    default:
      return key;
  }
}

export function permissionLabel(id: string): string {
  if (id === "activity.control") return t("Stop and manage streams");
  if (id === "logs.view") return t("Read logs and the audit log");
  if (id === "admins.manage") return t("Manage administrators and roles");
  if (id.endsWith(".view")) return t("View");
  if (id.endsWith(".manage")) return t("Change");
  return id;
}

/**
 * Whether an administrator role may open a console route. The owner (no admins
 * session) and administrators with full access see everything; others see Overview and the areas
 * their permissions name.
 */
export function adminsCanOpen(
  admins: AdminsSession | null | undefined,
  catalog: AdminsGroup[],
  href: string,
): boolean {
  if (!admins) return true;
  if (["/notifications", "/flows", "/cluster"].includes(href)) return false;
  if (admins.role.fullAccess) return true;
  if (href === "/") return true;
  const held = new Set(admins.role.permissions);
  return catalog.some(
    (g) =>
      g.permissions.some((p) => held.has(p)) &&
      // A parent page opens when any area under it does (Problems for
      // someone who may read the logs).
      g.routes.some((r) => href === r || href.startsWith(r + "/") || r.startsWith(href + "/")),
  );
}

/** Console routes per group, mirrored from internal/admins for the sidebar. */
export const ADMIN_ROUTES: AdminsGroup[] = [
  { key: "activity", permissions: ["activity.view", "activity.control"], routes: ["/activity"] },
  { key: "viewers", permissions: ["viewers.view", "viewers.manage"], routes: ["/viewers"] },
  {
    key: "library",
    permissions: ["library.view", "library.manage"],
    routes: ["/libraries", "/collections", "/metadata", "/recommendations", "/calendar"],
  },
  {
    key: "sources",
    permissions: ["sources.view", "sources.manage"],
    routes: ["/sources", "/releases", "/cache"],
  },
  { key: "livetv", permissions: ["livetv.view", "livetv.manage"], routes: ["/livetv"] },
  {
    key: "apps",
    permissions: ["apps.view", "apps.manage"],
    routes: ["/apps", "/services", "/playback"],
  },
  {
    key: "plugins",
    permissions: ["plugins.view", "plugins.manage"],
    routes: ["/plugins", "/flows"],
  },
  {
    key: "server",
    permissions: ["server.view", "server.manage"],
    routes: ["/server", "/notifications", "/maintenance", "/problems", "/cluster"],
  },
  {
    key: "logs",
    permissions: ["logs.view"],
    routes: ["/problems/logs", "/problems/audit-log"],
  },
  { key: "admins", permissions: ["admins.manage"], routes: ["/viewers/admins"] },
];
