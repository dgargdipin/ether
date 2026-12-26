import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { confirmLibraryRebuild } from "./rebuildLibrary";
import { translatePermissionLine, type PluginSummary } from "./types";

export async function applyPluginUpdate(
  plugin: { id: string; name: string; version: string },
  pendingPermissions: string[],
): Promise<boolean> {
  const confirmPermissions = (permissions: string[]) =>
    confirmDialog({
      title: t("Update {name}?", { name: plugin.name }),
      message: t("Version {version} asks for new access: {access}", {
        version: plugin.version,
        access: permissions.map(translatePermissionLine).join(", "),
      }),
      confirmLabel: t("Allow and update"),
    });

  let acceptAddedPermissions = false;
  if (pendingPermissions.length) {
    if (!(await confirmPermissions(pendingPermissions))) return false;
    acceptAddedPermissions = true;
  }
  const update = (rebuildConfirmation?: string) =>
    apiFetch<PluginSummary>(`/plugins/${encodeURIComponent(plugin.id)}/update`, {
      method: "POST",
      body: JSON.stringify({
        acceptAddedPermissions,
        replaceLibraries: rebuildConfirmation ? true : undefined,
        rebuildConfirmation,
      }),
    });

  const updateWithReview = async () => {
    try {
      await update();
    } catch (error) {
      const confirmation = await confirmLibraryRebuild(error);
      if (!confirmation) throw error;
      await update(confirmation);
    }
  };

  try {
    await updateWithReview();
  } catch (error) {
    if (!(error instanceof ApiError) || error.code !== "permission_increase" || !error.fields) {
      throw error;
    }
    if (!(await confirmPermissions(error.fields.map((field) => field.message)))) return false;
    acceptAddedPermissions = true;
    await updateWithReview();
  }
  return true;
}
