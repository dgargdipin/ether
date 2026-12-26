import { Button } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { ContactLinks } from "../../components/ContactLinks";
import { ViewerContactForm } from "../../components/ViewerContactForm";
import { Drawer } from "../../components/Drawer";
import { LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { hasContact, parseViewerContact } from "../../lib/contact";
import { useAsync } from "../../lib/hooks";

export function ViewerContactDrawer({
  viewerId,
  viewerName,
  onClose,
}: {
  viewerId: number;
  viewerName: string;
  onClose: () => void;
}) {
  const path = `/viewers/${viewerId}/contact-info`;
  const state = useAsync(
    async (signal) => parseViewerContact(await apiFetch(path, { signal })),
    [path],
  );
  const [editing, setEditing] = useState(false);
  if (editing && state.data) {
    return (
      <ViewerContactForm
        initial={state.data}
        save={async (value) =>
          parseViewerContact(await apiFetch(path, { method: "PUT", body: JSON.stringify(value) }))
        }
        onSaved={(value) => {
          state.setData(value);
          setEditing(false);
        }}
        drawer={{ title: t("Edit viewer contact info"), onClose: () => setEditing(false) }}
      />
    );
  }
  return (
    <Drawer
      open
      title={t("Contact · {name}", { name: viewerName })}
      onClose={onClose}
      footer={
        <div className="flex w-full flex-wrap items-center justify-between gap-2">
          <Button type="button" variant="outline" onClick={onClose}>
            {t("Close")}
          </Button>
          <Button
            type="button"
            disabled={state.loading || !!state.error || !state.data}
            onClick={() => setEditing(true)}
          >
            {t("Edit")}
          </Button>
        </div>
      }
    >
      {state.loading ? (
        <LoadingRows rows={2} />
      ) : state.error || !state.data ? (
        <div className="space-y-2">
          <p role="alert" className="text-sm text-danger">
            {t("The request could not be completed. Try again.")}
          </p>
          <Button variant="secondary" onClick={() => void state.reload()}>
            {t("Try again")}
          </Button>
        </div>
      ) : hasContact(state.data) ? (
        <ContactLinks contact={state.data} />
      ) : (
        <p className="text-sm text-fg-muted">{t("No contact info yet.")}</p>
      )}
    </Drawer>
  );
}
