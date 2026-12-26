import { Button, SettingsSection, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { ChevronRight } from "lucide-react";
import { useState } from "react";
import { useApp } from "../../app-context";
import { ContactLinks } from "../../components/ContactLinks";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { SettingAnchor } from "../../components/SettingFocus";
import { t } from "../../i18n";
import { api, ApiError } from "../../lib/api";
import { contactFieldMessage, hasContact, type ContactFields } from "../../lib/contact";
import { useAsync } from "../../lib/hooks";
import { SchemaField, type FieldDef } from "./SchemaForm";

function contactFields(): (FieldDef & { key: keyof ContactFields })[] {
  return [
    { key: "email", label: t("Email"), kind: "text", placeholder: "name@example.com" },
    { key: "discord", label: "Discord", kind: "text" },
    { key: "whatsapp", label: "WhatsApp", kind: "text", placeholder: "+15551234567" },
    { key: "telegram", label: "Telegram", kind: "text", placeholder: "@username" },
    { key: "otherUrl", label: t("Other link"), kind: "url", placeholder: "https://" },
    { key: "otherLabel", label: t("Link name"), kind: "text" },
    { key: "note", label: t("Note"), kind: "textarea", lines: 2 },
  ];
}

export function OwnerContactSection() {
  const { boot } = useApp();
  const [open, setOpen] = useState(false);
  const title = t("Contact");
  const locked = boot.locked?.includes("server.contact") ?? false;
  return (
    <SettingsSection>
      <SettingAnchor id="contact">
        <button
          type="button"
          aria-haspopup="dialog"
          className="flex w-full items-center justify-between rounded-xl px-5 py-4 text-left text-sm font-medium text-fg hover:bg-bg-subtle"
          onClick={() => setOpen(true)}
        >
          {title}
          <ChevronRight size={16} className="text-fg-muted" aria-hidden />
        </button>
      </SettingAnchor>
      {open ? (
        <OwnerContactDrawer title={title} locked={locked} onClose={() => setOpen(false)} />
      ) : null}
    </SettingsSection>
  );
}

function OwnerContactDrawer({
  title,
  locked,
  onClose,
}: {
  title: string;
  locked: boolean;
  onClose: () => void;
}) {
  const state = useAsync(() => api.getConfigResponse(false), []);
  const [edits, setEdits] = useState<ContactFields>({});
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  const original = state.data?.config.server.contact ?? {};
  const contact = { ...original, ...edits };
  const fields = contactFields();
  const dirty = fields.some(({ key }) => (contact[key] ?? "") !== (original[key] ?? ""));
  const errors = error instanceof ApiError ? error.fields : undefined;

  async function save() {
    setSaving(true);
    setError(undefined);
    try {
      await api.putSection("server", { contact });
      toast.success(t("Settings saved"), { description: title });
      onClose();
    } catch (err) {
      setError(err);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Drawer
      open
      title={title}
      size="md"
      onClose={() => {
        if (!saving) onClose();
      }}
      footer={
        <div className="flex w-full flex-wrap justify-end gap-2">
          <Button type="button" variant="outline" onClick={onClose} disabled={saving}>
            {locked ? t("Close") : t("Cancel")}
          </Button>
          {!locked ? (
            <Button type="button" onClick={() => void save()} disabled={saving || !dirty}>
              {saving ? t("Saving…") : t("Save")}
            </Button>
          ) : null}
        </div>
      }
    >
      {state.error ? (
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
      ) : !state.data ? (
        <Spinner size={20} label={t("Loading settings")} />
      ) : (
        <div className="space-y-4">
          <SchemaField
            def={{ key: "contact", kind: "group", label: title, fields }}
            path="server.contact"
            value={contact}
            disabled={saving || locked}
            errors={Object.fromEntries(
              (errors ?? []).map(({ field, message }) => [
                field,
                contactFieldMessage(field) ?? message,
              ]),
            )}
            onChange={(next) => setEdits(next as ContactFields)}
          />
          {error && !errors?.some(({ field }) => field.startsWith("server.contact.")) ? (
            <ErrorPanel error={error} />
          ) : null}
          {hasContact(contact) ? (
            <SettingsSection title={t("Public preview")}>
              <div className="px-5 py-4">
                <ContactLinks contact={contact} />
              </div>
            </SettingsSection>
          ) : null}
        </div>
      )}
    </Drawer>
  );
}
