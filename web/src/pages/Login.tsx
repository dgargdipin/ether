import { Alert, AlertDescription, Button, Card, Input, Label } from "@braedonsaunders/appkit-ui";
import { ChevronRight, KeyRound } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { EtherLogo } from "../components/brand";
import { ContactOwnerHint, ServerOwnerCard, useOwnerContact } from "../components/ContactLinks";
import { PasswordInput } from "../components/fields";
import { t, tx } from "../i18n";
import { LanguagePicker } from "../i18n/react";
import { api, ApiError, errorMessage, setToken } from "../lib/api";
import type { Bootstrap } from "../lib/types";

import OwnerResetForm from "./OwnerResetForm";

const SIGN_IN_TIMEOUT_MS = 10 * 60 * 1000;
const POLL_MS = 2000;

/**
 * Owner sign-in is required on every connection, including localhost.
 */
export default function Login({ boot, onReady }: { boot: Bootstrap; onReady: () => void }) {
  // Offer only the methods the server explicitly advertises.
  const methods = boot.signInMethods ?? [];
  const localEnabled = methods.includes("local");
  const plexEnabled = methods.includes("plex");
  const ownerContact = useOwnerContact();
  const [error, setError] = useState<unknown>(null);
  const [pending, setPending] = useState<{ code: string; authUrl: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [resetting, setResetting] = useState(false);
  const startReset = async () => {
    setError(null);
    setBusy(true);
    try {
      await api.requestOwnerReset();
      if (!cancelled.current) {
        setPassword("");
        setResetting(true);
      }
    } catch (err) {
      if (!cancelled.current) setError(err);
    } finally {
      if (!cancelled.current) setBusy(false);
    }
  };
  const localSignIn = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(null);
    setBusy(true);
    try {
      const result = await api.localSignIn(username, password);
      if (!cancelled.current) {
        setToken(result.token);
        onReady();
      }
    } catch (err) {
      if (!cancelled.current) setError(err);
    } finally {
      if (!cancelled.current) setBusy(false);
    }
  };
  const cancelled = useRef(false);
  const popupRef = useRef<Window | null>(null);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
      popupRef.current?.close();
      popupRef.current = null;
    };
  }, []);

  const signIn = async () => {
    setError(null);
    setBusy(true);
    // Open the window inside the click so popup blockers allow it.
    const popup = window.open("", "plex-sign-in", "width=560,height=720");
    popupRef.current = popup;
    try {
      const pin = await api.signInStart();
      if (cancelled.current) return;
      setPending({ code: pin.code, authUrl: pin.authUrl });
      if (popup) popup.location.href = pin.authUrl;
      const deadline = Date.now() + SIGN_IN_TIMEOUT_MS;
      while (!cancelled.current && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, POLL_MS));
        if (cancelled.current) return;
        const res = await api.signInPoll(pin.handle);
        if (cancelled.current) return;
        if (res.done && res.token) {
          setToken(res.token);
          popup?.close();
          onReady();
          return;
        }
      }
      if (!cancelled.current) setError(new Error(t("Sign-in timed out. Try again.")));
    } catch (err) {
      if (cancelled.current) return;
      popup?.close();
      setError(
        err instanceof ApiError && err.code === "not_owner"
          ? new Error(
              t(
                "That Plex account doesn't own this server. Sign in with the account that set Ether up.",
              ),
            )
          : err,
      );
    } finally {
      popup?.close();
      if (popupRef.current === popup) popupRef.current = null;
      if (!cancelled.current) {
        setBusy(false);
        setPending(null);
      }
    }
  };

  return (
    <main className="relative grid min-h-screen place-items-center bg-bg-subtle p-4 max-md:pt-16">
      <div className="absolute right-4 top-4">
        <LanguagePicker side="bottom" className="h-8 px-2 text-xs max-md:min-h-10" />
      </div>
      <Card className="reveal w-full max-w-sm p-5 shadow-lg sm:p-7">
        <div className="mb-6 flex flex-col items-center text-center">
          <EtherLogo className="w-48" />
          <h1 className="sr-only">{boot.serverName || "Ether"}</h1>
          {!resetting ? (
            <p className="mt-4 text-sm text-fg-muted">{t("Sign in to Ether")}</p>
          ) : null}
        </div>
        {resetting ? (
          <OwnerResetForm onBack={() => setResetting(false)} onReady={onReady} />
        ) : (
          <>
            {error ? (
              <Alert variant="destructive" className="mb-4" role="alert">
                <AlertDescription>{errorMessage(error)}</AlertDescription>
              </Alert>
            ) : null}
            {localEnabled ? (
              <form onSubmit={(e) => void localSignIn(e)} className="mt-5 space-y-3">
                <Label htmlFor="local-username">{t("Username")}</Label>
                <Input
                  id="local-username"
                  autoComplete="username"
                  value={username}
                  onChange={(e) => setUsername(e.currentTarget.value)}
                />
                <Label htmlFor="local-password">{t("Password")}</Label>
                <PasswordInput
                  id="local-password"
                  autoComplete="current-password"
                  value={password}
                  onChange={(e) => setPassword(e.currentTarget.value)}
                />
                <Button
                  type="submit"
                  size="lg"
                  className="w-full"
                  disabled={busy || !username || !password}
                >
                  {t("Sign in")}
                </Button>
              </form>
            ) : null}
            {localEnabled && boot.ownerResetAvailable ? (
              <a
                href="#owner-reset"
                className="mt-3 inline-block text-sm text-primary underline underline-offset-4 aria-disabled:opacity-50 max-md:inline-flex max-md:min-h-10 max-md:items-center"
                aria-disabled={busy}
                onClick={(event) => {
                  event.preventDefault();
                  if (!busy) void startReset();
                }}
              >
                {t("Forgot your sign-in?")}
              </a>
            ) : null}
            {plexEnabled ? (
              <>
                <Button
                  type="button"
                  size="lg"
                  variant={localEnabled ? "outline" : undefined}
                  className="mt-5 w-full"
                  onClick={() => void signIn()}
                  disabled={busy}
                >
                  {pending ? t("Waiting for Plex…") : t("Sign in with Plex")}
                </Button>
                {pending ? (
                  <p className="mt-3 text-center text-xs text-fg-muted">
                    {tx("Finish signing in in the Plex window. No window? {link}.", {
                      link: (
                        <a
                          className="font-medium text-primary underline-offset-4 hover:underline"
                          href={pending.authUrl}
                          target="_blank"
                          rel="noreferrer"
                        >
                          {t("Open the Plex sign-in page")}
                        </a>
                      ),
                    })}
                  </p>
                ) : null}
                <TokenFallback onReady={onReady} />
              </>
            ) : null}
            {!localEnabled && !plexEnabled ? (
              <div className="mt-5">
                <ContactOwnerHint
                  text={t("No sign-in method is available. Contact the server owner.")}
                  contact={ownerContact}
                />
              </div>
            ) : ownerContact ? (
              <div className="mt-5">
                <ServerOwnerCard contact={ownerContact} />
              </div>
            ) : null}
            <p className="mt-6 text-center text-xs text-fg-subtle">
              {t("Only the owner can access this console.")}
            </p>
          </>
        )}
      </Card>
    </main>
  );
}

function TokenFallback({ onReady }: { onReady: () => void }) {
  const [value, setValue] = useState("");
  const [error, setError] = useState<unknown>(null);
  const [checking, setChecking] = useState(false);
  const cancelled = useRef(false);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setChecking(true);
    setError(null);
    const token = value.trim();
    try {
      // The pasted Plex token is exchanged for a console session and never
      // stored in the browser.
      const { token: session } = await api.createSession(token);
      if (cancelled.current) return;
      setToken(session);
      onReady();
    } catch (err) {
      if (cancelled.current) return;
      setError(
        err instanceof ApiError && err.status === 401
          ? new Error(t("That token was not accepted as the owner token."))
          : err,
      );
    } finally {
      if (!cancelled.current) setChecking(false);
    }
  };
  return (
    <details className="group mt-5 rounded-lg border border-border-subtle px-3 py-2">
      <summary className="flex cursor-pointer list-none items-center gap-1.5 text-xs font-medium text-fg-muted hover:text-fg max-md:min-h-10">
        <ChevronRight size={14} className="transition-transform group-open:rotate-90" aria-hidden />
        {t("Use a Plex token instead")}
      </summary>
      <form onSubmit={submit} className="mt-3 space-y-3">
        {error ? (
          <p className="text-xs text-danger" role="alert">
            {errorMessage(error)}
          </p>
        ) : null}
        <div className="space-y-1.5">
          <Label htmlFor="owner-token" className="text-xs">
            {t("Owner token (X-Plex-Token)")}
          </Label>
          <PasswordInput
            id="owner-token"
            value={value}
            onChange={(e) => setValue(e.currentTarget.value)}
            autoComplete="off"
          />
        </div>
        <Button
          type="submit"
          variant="outline"
          size="sm"
          className="w-full"
          disabled={checking || !value.trim()}
        >
          <KeyRound size={14} /> {checking ? t("Checking…") : t("Unlock")}
        </Button>
      </form>
    </details>
  );
}
