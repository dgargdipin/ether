import { Button } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { MutationError } from "../../components/feedback";
import { ServerProgress, useServerReconnect } from "../../components/ServerProgress";
import { t } from "../../i18n";
import { restoreApi, restoreErrorMessage, startupStatus } from "../../lib/ops";

export function StartFreshDrawer({ open, onClose }: { open: boolean; onClose: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [baseline, setBaseline] = useState<string | null>(null);
  const follow = useServerReconnect({ baseline, enabled: baseline !== null });

  useEffect(() => {
    if (follow.step === "done" && baseline) window.location.reload();
  }, [follow.step, baseline]);

  const running = busy && follow.step !== "failed";
  const close = () => {
    if (running) return;
    setBaseline(null);
    setBusy(false);
    setError(null);
    onClose();
  };

  const confirm = async () => {
    setBusy(true);
    setError(null);
    try {
      const status = await startupStatus();
      await restoreApi.startFresh();
      setBaseline(status.started);
    } catch (err) {
      setError(err);
      setBusy(false);
    }
  };

  return (
    <Drawer
      open={open}
      onClose={close}
      title={t("Start fresh")}
      size="md"
      footer={
        <div className="flex w-full justify-end gap-2">
          <Button variant="outline" disabled={running} onClick={close}>
            {t("Cancel")}
          </Button>
          <Button variant="destructive" disabled={busy} onClick={() => void confirm()}>
            {busy ? t("Saving…") : t("Start fresh")}
          </Button>
        </div>
      }
    >
      {baseline ? (
        <ServerProgress kind="restore" state={follow} />
      ) : (
        <div className="space-y-4 text-sm">
          <p>{t("Ether saves a backup, then restarts and opens setup.")}</p>
          <div>
            <h3 className="font-semibold">{t("Keep")}</h3>
            <p>
              {t(
                "Server name, Plex sign-in, owner and viewer accounts, PINs, viewing limits, watch history, and where everyone left off.",
              )}
            </p>
          </div>
          <div>
            <h3 className="font-semibold">{t("Remove")}</h3>
            <p>
              {t(
                "Sources, libraries, pages, add-ons, Live TV, recommendations, collections, caches, and other settings.",
              )}
            </p>
          </div>
          {error ? <MutationError error={new Error(restoreErrorMessage(error))} /> : null}
        </div>
      )}
    </Drawer>
  );
}
