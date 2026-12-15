import { Button } from "@braedonsaunders/appkit-ui";
import { CheckCircle2, Copy, LoaderCircle } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { copyText } from "../../components/CopyButton";
import { t } from "../../i18n";
import { librariesApi, type SetupPairingSession } from "./api";

type PairingState =
  | { status: "idle" | "starting" | "start-failed" }
  | {
      status: "pending" | "reconnecting";
      session: SetupPairingSession;
      expiresAt: number;
      detail?: string;
    }
  | { status: "paired" | "expired" | "failed"; detail?: string };

export function useSetupPairing(
  plugin: string,
  step: string | undefined,
  locale: string,
  onPaired: (key: string, detail?: string) => void,
) {
  const [state, setState] = useState<PairingState>({ status: "idle" });
  const active = useRef<AbortController | null>(null);
  const completed = useRef(onPaired);
  completed.current = onPaired;

  useEffect(() => {
    setState({ status: "idle" });
    return () => {
      active.current?.abort();
      active.current = null;
    };
  }, [plugin, step]);

  async function start(saveFields: () => Promise<boolean>) {
    if (!step || active.current) return;
    const controller = new AbortController();
    const { signal } = controller;
    active.current = controller;
    let pollTimer: ReturnType<typeof setTimeout>;
    let expiryTimer: ReturnType<typeof setTimeout>;
    signal.addEventListener(
      "abort",
      () => {
        clearTimeout(pollTimer);
        clearTimeout(expiryTimer);
        if (active.current === controller) active.current = null;
      },
      { once: true },
    );
    const finish = (result: PairingState) => {
      if (signal.aborted) return;
      controller.abort();
      setState(result);
    };

    setState({ status: "starting" });
    try {
      if (!(await saveFields())) {
        finish({ status: "idle" });
        return;
      }
    } catch (error) {
      finish({ status: "idle" });
      throw error;
    }
    if (signal.aborted) return;

    let session: SetupPairingSession;
    try {
      session = await librariesApi.startSetupPairing(plugin, step, locale, signal);
    } catch {
      finish({ status: "start-failed" });
      return;
    }
    if (signal.aborted) return;

    const stepKey = step;
    const expiresAt = Date.now() + session.expiresInMs;
    const deadline = performance.now() + session.expiresInMs;
    let interval = (session.intervalSeconds || 5) * 1000;
    let delay = interval;
    expiryTimer = setTimeout(() => finish({ status: "expired" }), session.expiresInMs);
    setState({ status: "pending", session, expiresAt });

    async function poll() {
      if (signal.aborted) return;
      if (performance.now() >= deadline) {
        finish({ status: "expired" });
        return;
      }
      try {
        const { status, detail, retryAfterSeconds } = await librariesApi.pollSetupPairing(
          plugin,
          stepKey,
          locale,
          session.ticket,
          signal,
        );
        if (signal.aborted) return;
        if (status !== "pending") {
          finish({ status, detail });
          if (status === "paired") completed.current(stepKey, detail);
          return;
        }
        interval = Math.max(interval, (retryAfterSeconds ?? 0) * 1000);
        delay = interval;
        setState({ status, session, expiresAt, detail });
      } catch {
        if (signal.aborted) return;
        delay = Math.max(interval, Math.min(delay * 2, 30_000));
        setState({ status: "reconnecting", session, expiresAt });
      }
      pollTimer = setTimeout(() => void poll(), delay);
    }
    pollTimer = setTimeout(() => void poll(), delay);
  }

  return {
    state,
    start,
    cancel: () => {
      active.current?.abort();
      setState({ status: "idle" });
    },
  };
}

export function SetupPairingPanel({
  state,
  complete,
  locale,
}: {
  state: PairingState;
  complete: boolean;
  locale: string;
}) {
  const paired = complete || state.status === "paired";
  let status: string;
  if (paired) status = t("Device paired");
  else if (state.status === "starting") status = t("Getting a pairing code…");
  else if (state.status === "start-failed") status = t("Could not get a pairing code.");
  else if (state.status === "expired") status = t("This code has expired.");
  else if (state.status === "failed") status = t("Pairing did not work.");
  else if (state.status === "pending") status = t("Waiting for your device…");
  else if (state.status === "reconnecting") status = t("Could not check pairing. Trying again…");
  else status = "";

  const challenge = !paired && "session" in state ? state : null;
  return (
    <>
      {challenge ? (
        <div className="flex flex-wrap items-center gap-x-5 gap-y-3">
          <img
            src={challenge.session.qr}
            alt={t("Pairing QR code")}
            className="size-40 rounded-lg bg-white"
            width={160}
            height={160}
          />
          <div className="min-w-0 flex-1 basis-48 space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              <code dir="ltr" className="break-all text-2xl font-semibold tracking-wider">
                {challenge.session.code}
              </code>
              <Button
                type="button"
                size="icon"
                variant="ghost"
                className="size-8"
                aria-label={t("Copy pairing code")}
                onClick={() => void copyText(challenge.session.code)}
              >
                <Copy size={15} aria-hidden />
              </Button>
            </div>
            <p className="text-sm text-fg-muted">
              {t("Scan the QR code or open the link and enter the code.")}
            </p>
            <a
              className="block break-all text-sm underline underline-offset-4"
              href={challenge.session.verificationUrl}
              target="_blank"
              rel="noopener noreferrer"
            >
              {challenge.session.verificationUrl}
            </a>
            <p className="text-sm text-fg-muted">
              {t("Code expires at {time}", {
                time: new Intl.DateTimeFormat(locale, { timeStyle: "short" }).format(
                  challenge.expiresAt,
                ),
              })}
            </p>
          </div>
        </div>
      ) : null}
      <div role="status" aria-live="polite" className="text-sm empty:hidden">
        {status ? (
          <p className="flex items-center gap-2">
            {paired ? (
              <CheckCircle2 size={16} className="shrink-0 text-success" aria-hidden />
            ) : challenge || state.status === "starting" ? (
              <LoaderCircle size={16} className="shrink-0 motion-safe:animate-spin" aria-hidden />
            ) : null}
            {status}
          </p>
        ) : null}
        {state.status !== "paired" && "detail" in state && state.detail ? (
          <p className="whitespace-pre-wrap text-fg-muted">{state.detail}</p>
        ) : null}
      </div>
    </>
  );
}
