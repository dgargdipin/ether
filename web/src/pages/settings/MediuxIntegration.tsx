import { Badge, toast } from "@braedonsaunders/appkit-ui";
import { useRef, useState } from "react";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { t } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { MediuxLibraryEntry } from "../metadata/studio/MediuxLibrary";
import { TitleArtworkDrawer } from "../metadata/studio/TitleArtworkDrawer";

export function MediuxIntegration({
  enabled,
  locked,
  onSave,
}: {
  enabled: boolean;
  locked: boolean;
  onSave: (disabled: boolean) => void;
}) {
  const [open, setOpen] = useState(false);
  const [title, setTitle] = useState<TitleCard | null>(null);
  const [saving, setSaving] = useState(false);
  const trigger = useRef<HTMLElement | null>(null);
  const description = t("Community poster sets for movies, shows and seasons. No account needed.");

  async function toggle(next: boolean) {
    setSaving(true);
    try {
      await api.putSection("mediux", { disabled: !next });
      onSave(!next);
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setSaving(false);
    }
  }

  return (
    <>
      <IntegrationAppCard
        identity={{ id: "mediux", name: "MediUX" }}
        description={description}
        details={<p>{description}</p>}
        status={
          <Badge variant={enabled ? "success" : "secondary"}>{enabled ? t("On") : t("Off")}</Badge>
        }
        enabled={enabled}
        onToggle={(next) => void toggle(next)}
        disabled={locked}
        busy={saving}
        configureLabel={t("Choose artwork")}
        action={enabled ? <MediuxLibraryEntry /> : undefined}
        onConfigure={
          enabled
            ? () => {
                trigger.current =
                  document.activeElement instanceof HTMLElement ? document.activeElement : null;
                setOpen(true);
              }
            : undefined
        }
      />
      <TitleArtworkDrawer
        open={open}
        title={title}
        onPickTitle={setTitle}
        onClose={() => setOpen(false)}
        onSaved={() => {}}
        restoreFocusTo={() => trigger.current}
      />
    </>
  );
}
