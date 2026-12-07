import { Button, SearchSelect, confirmDialog } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { viewerStatus } from "../viewers/ViewerStatus";

export function LANViewer({
  value,
  onChange,
  createLivingRoomGuest = false,
  viewersOnly = false,
  disabled = false,
}: {
  value?: number;
  onChange: (id?: number) => void;
  createLivingRoomGuest?: boolean;
  viewersOnly?: boolean;
  disabled?: boolean;
}) {
  const viewers = useAsync(() => api.viewers(), []);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  async function createGuest() {
    if (
      !(await confirmDialog({
        title: t("Create a living-room guest"),
        message: t("Starts with the Kids preset (PG). You can change it on the guest's profile."),
        confirmLabel: t("Create a living-room guest"),
      }))
    )
      return;
    setBusy(true);
    setError(undefined);
    try {
      const viewer = await apiFetch<{ id: number }>("/frontends/dlna/guest", {
        method: "POST",
        body: "{}",
      });
      await viewers.reload();
      onChange(viewer.id);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="space-y-3 px-5 py-4">
      <SearchSelect
        ariaLabel={t("Browse as")}
        placeholder={t("No viewer selected")}
        value={value == null ? "" : String(value)}
        onChange={(next) => onChange(next ? Number(next) : undefined)}
        clearable
        searchable
        disabled={disabled}
        options={(viewers.data ?? [])
          .filter(
            (v) => viewerStatus(v) === "active" || (!viewersOnly && viewerStatus(v) === "owner"),
          )
          .map((v) => ({ value: String(v.id), label: v.title || v.username }))}
      />
      {createLivingRoomGuest ? (
        <Button disabled={busy} onClick={() => void createGuest()}>
          {t("Create a living-room guest")}
        </Button>
      ) : null}
      {error != null && <ErrorPanel error={error} />}
    </div>
  );
}
