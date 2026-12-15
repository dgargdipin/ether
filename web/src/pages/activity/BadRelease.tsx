import { Button, Dialog, toast } from "@braedonsaunders/appkit-ui";
import { Ban } from "lucide-react";
import { useState } from "react";
import { useAppOptional } from "../../app-context";
import { t } from "../../i18n";
import { releaseConsole } from "../../lib/releases";

export function useCanBlockRelease() {
  const role = useAppOptional()?.boot.admins?.role;
  return !role || role.fullAccess || role.permissions.includes("sources.manage");
}

export function BadRelease({
  titleKey,
  releaseId,
  releaseName,
}: {
  titleKey: string;
  releaseId: string;
  releaseName?: string;
}) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const canBlockRelease = useCanBlockRelease();
  if (!canBlockRelease) return null;

  async function block(titleOnly: boolean) {
    setBusy(true);
    try {
      if (titleOnly) {
        await releaseConsole.setTitleBlock(titleKey, {
          releaseId,
          name: releaseName,
          blocked: true,
        });
      } else {
        await releaseConsole.blockBadRelease({ key: titleKey, releaseId, name: releaseName });
      }
      setOpen(false);
      toast.success(t("Release blocked"));
    } catch {
      toast.error(t("That didn't work"));
    } finally {
      setBusy(false);
    }
  }

  return (
    <span onClick={(event) => event.stopPropagation()}>
      <Button
        size="sm"
        variant="outline"
        className="whitespace-nowrap"
        onClick={() => setOpen(true)}
      >
        <Ban size={14} aria-hidden /> {t("Bad release")}
      </Button>
      <Dialog
        open={open}
        onClose={() => {
          if (!busy) setOpen(false);
        }}
        title={t("Block this release?")}
        footer={
          <div className="flex flex-wrap justify-end gap-2">
            <Button variant="ghost" disabled={busy} onClick={() => setOpen(false)}>
              {t("Cancel")}
            </Button>
            <Button variant="outline" disabled={busy} onClick={() => void block(true)}>
              {t("Block for this title")}
            </Button>
            <Button disabled={busy} onClick={() => void block(false)}>
              {t("Block release")}
            </Button>
          </div>
        }
      >
        <p className="text-sm">
          {t("Ether will try to switch anyone watching this copy before clearing its saved video.")}
        </p>
      </Dialog>
    </span>
  );
}
