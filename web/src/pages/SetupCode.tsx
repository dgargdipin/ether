import { Alert, AlertDescription, Button, Card, Input, Label } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { EtherLogo } from "../components/brand";
import { t } from "../i18n";
import { LanguagePicker } from "../i18n/react";
import { api, ApiError, errorMessage } from "../lib/api";

export function SetupCode({ error, onReady }: { error: unknown; onReady: () => Promise<void> }) {
  const [code, setCode] = useState("");
  const [failure, setFailure] = useState<unknown>(error);
  const [busy, setBusy] = useState(false);
  const messages: Record<string, string> = {
    setup_code_invalid: t("Enter a valid setup code."),
    setup_code_rate_limited: t("Too many setup code attempts. Try again in a minute."),
    setup_code_unavailable: t("Setup code access is unavailable."),
  };
  const message = failure instanceof ApiError ? messages[failure.code] : undefined;
  return (
    <main className="relative grid min-h-screen place-items-center bg-bg-subtle p-4 max-md:pt-16">
      <div className="absolute right-4 top-4">
        <LanguagePicker side="bottom" className="h-8 px-2 text-xs max-md:min-h-10" />
      </div>
      <Card className="w-full max-w-sm p-5 shadow-lg sm:p-7">
        <EtherLogo className="mx-auto mb-6 w-48" />
        <h1 className="text-xl font-semibold">{t("Enter setup code")}</h1>
        <p className="mt-2 text-sm text-fg-muted">
          {t("Find your code in setup-code.txt in Ether's data directory.")}
        </p>
        <form
          className="mt-5 space-y-4"
          onSubmit={async (e) => {
            e.preventDefault();
            setBusy(true);
            setFailure(null);
            try {
              await api.redeemSetupCode(code);
              await onReady();
            } catch (err) {
              setFailure(err);
            } finally {
              setBusy(false);
            }
          }}
        >
          <div className="space-y-2">
            <Label htmlFor="setup-code">{t("Setup code")}</Label>
            <Input
              id="setup-code"
              type="password"
              autoComplete="off"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              required
            />
          </div>
          {failure ? (
            <Alert variant="destructive" role="alert">
              <AlertDescription>{message ?? errorMessage(failure)}</AlertDescription>
            </Alert>
          ) : null}
          <Button type="submit" className="w-full max-md:min-h-10" disabled={busy || !code.trim()}>
            {t("Continue")}
          </Button>
        </form>
      </Card>
    </main>
  );
}
