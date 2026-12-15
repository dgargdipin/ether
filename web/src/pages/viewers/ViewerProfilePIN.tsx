import { Button, Input, Label, confirmDialog } from "@braedonsaunders/appkit-ui";
import { useId, useState, type FormEvent, type ReactNode } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { profileError } from "./ViewerGroups";

export const validProfilePIN = (pin: string) => /^\d{4,12}$/.test(pin);

export function saveProfilePIN(id: number, pin: string | null) {
  return apiFetch<{ pinRequired: boolean }>(`/users/${id}/profile-pin`, {
    method: "PUT",
    body: JSON.stringify({ pin }),
  });
}

export function confirmPINRemoval() {
  return confirmDialog({
    message: t("Remove profile PIN?"),
    confirmLabel: t("Remove PIN"),
    tone: "danger",
  });
}

export function ProfilePINFields({
  pinRequired,
  pin,
  disabled,
  onChange,
  onRemove,
  children,
}: {
  pinRequired: boolean;
  pin: string | null;
  disabled: boolean;
  onChange: (pin: string) => void;
  onRemove: () => void;
  children?: ReactNode;
}) {
  const inputId = useId();
  return (
    <section>
      <h2 className="font-semibold">{t("Profile PIN")}</h2>
      <div className="divide-y divide-border">
        <SettingsRow
          stacked
          className="px-0"
          title={
            <div className="flex flex-wrap items-center gap-x-3">
              <span className="font-normal text-fg-muted">
                {pin === null ? t("PIN will be removed") : pinRequired ? t("PIN set") : t("No PIN")}
              </span>
              {pinRequired &&
                (pin === null ? (
                  <Button
                    type="button"
                    variant="link"
                    size="sm"
                    className="h-auto p-0"
                    disabled={disabled}
                    onClick={() => onChange("")}
                  >
                    {t("Undo")}
                  </Button>
                ) : (
                  <Button
                    type="button"
                    variant="link"
                    size="sm"
                    className="h-auto p-0"
                    disabled={disabled}
                    onClick={onRemove}
                  >
                    {t("Remove PIN")}
                  </Button>
                ))}
            </div>
          }
        />
        <SettingsRow
          stacked
          className="px-0"
          title={<Label htmlFor={inputId}>{pinRequired ? t("New PIN") : t("PIN")}</Label>}
          control={
            <div className="flex flex-wrap gap-2">
              <Input
                id={inputId}
                className="w-40 max-w-full"
                type="password"
                inputMode="numeric"
                autoComplete="new-password"
                minLength={4}
                maxLength={12}
                pattern="[0-9]{4,12}"
                placeholder={t("4 to 12 digits")}
                value={pin ?? ""}
                disabled={disabled}
                onChange={(event) => onChange(event.target.value)}
              />
              {children}
            </div>
          }
        />
      </div>
    </section>
  );
}

export function ViewerProfilePIN({
  id,
  pinRequired,
  onChange,
}: {
  id: number;
  pinRequired: boolean;
  onChange: (required: boolean) => void;
}) {
  const [pin, setPIN] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function save(value: string | null) {
    setBusy(true);
    setError("");
    try {
      const result = await saveProfilePIN(id, value);
      onChange(result.pinRequired);
      setPIN("");
    } catch (err) {
      setError(profileError(err));
    } finally {
      setBusy(false);
    }
  }

  function submit(event: FormEvent) {
    event.preventDefault();
    if (validProfilePIN(pin)) void save(pin);
  }

  return (
    <form className="space-y-2" onSubmit={submit}>
      <ProfilePINFields
        pin={pin}
        pinRequired={pinRequired}
        disabled={busy}
        onChange={setPIN}
        onRemove={async () => {
          if (await confirmPINRemoval()) await save(null);
        }}
      >
        <Button type="submit" disabled={busy || !validProfilePIN(pin)}>
          {t("Save")}
        </Button>
      </ProfilePINFields>
      {error && (
        <p role="alert" className="text-sm text-danger">
          {error}
        </p>
      )}
    </form>
  );
}
