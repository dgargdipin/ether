import { Alert, AlertDescription, Button, Input, Label } from "@braedonsaunders/appkit-ui";
import { useEffect, useRef, useState } from "react";
import { PasswordInput } from "../components/fields";
import { t } from "../i18n";
import { api, errorMessage, setToken } from "../lib/api";

export default function OwnerResetForm({
  onBack,
  onReady,
}: {
  onBack: () => void;
  onReady: () => void;
}) {
  const [code, setCode] = useState("");
  const [token, setResetToken] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const cancelled = useRef(false);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(null);
    setBusy(true);
    try {
      if (token) {
        const result = await api.completeOwnerReset(token, username, password);
        if (cancelled.current) return;
        setToken(result.token);
        onReady();
      } else {
        const result = await api.verifyOwnerReset(code);
        if (cancelled.current) return;
        setCode("");
        setUsername(result.username);
        setResetToken(result.token);
      }
    } catch (err) {
      if (!cancelled.current) setError(err);
    } finally {
      if (!cancelled.current) setBusy(false);
    }
  };

  return (
    <form id="owner-reset" onSubmit={submit} className="space-y-4">
      <div className="space-y-2">
        <h2 className="text-lg font-semibold">
          {token ? t("Set a new password") : t("Enter your recovery code")}
        </h2>
        <p className="text-sm text-fg-muted">
          {token
            ? t("Keep your current username or enter a new one.")
            : t(
                "Look for recovery-code.txt in Ether’s data directory or find the code in the server log. The code expires in 15 minutes.",
              )}
        </p>
      </div>
      {error ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{errorMessage(error)}</AlertDescription>
        </Alert>
      ) : null}
      {token ? (
        <div className="space-y-3">
          <Label htmlFor="reset-username">{t("Username")}</Label>
          <Input
            id="reset-username"
            autoComplete="username"
            value={username}
            onChange={(e) => setUsername(e.currentTarget.value)}
          />
          <Label htmlFor="reset-password">{t("New password")}</Label>
          <PasswordInput
            id="reset-password"
            autoComplete="new-password"
            minLength={12}
            required
            value={password}
            onChange={(e) => setPassword(e.currentTarget.value)}
          />
          <p className="text-xs text-fg-muted">{t("Use at least 12 characters.")}</p>
        </div>
      ) : (
        <div className="space-y-3">
          <Label htmlFor="reset-code">{t("Recovery code")}</Label>
          <Input
            id="reset-code"
            autoComplete="one-time-code"
            autoCapitalize="characters"
            spellCheck={false}
            value={code}
            onChange={(e) => setCode(e.currentTarget.value)}
          />
        </div>
      )}
      <Button
        type="submit"
        size="lg"
        className="w-full"
        disabled={busy || (token ? password.length < 12 : !code.trim())}
      >
        {token ? t("Save password and sign in") : t("Continue")}
      </Button>
      <button
        type="button"
        className="block w-full text-center text-sm text-primary underline-offset-4 hover:underline max-md:min-h-10"
        disabled={busy}
        onClick={onBack}
      >
        {t("Back to sign-in")}
      </button>
    </form>
  );
}
