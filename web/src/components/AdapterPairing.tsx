import { Button, Input, Label } from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useId, useState } from "react";
import { t } from "../i18n";
import { CopyButton } from "./CopyButton";

type AdapterMeta = {
  name: string;
  logo?: string;
  auth?: string;
  protocolHint?: string;
  pairing?: boolean;
  paired?: boolean;
  pending?: { code: string; deviceName: string; client: string; expiresAt: string }[];
};

type PairingCode = { code: string; expiresAt: string; url?: string; qr?: string };

export function useConnectApps(base: string, token: string, surface?: string) {
  const [apps, setApps] = useState<string[]>([]);
  const [adapters, setAdapters] = useState<Record<string, AdapterMeta>>({});
  const [error, setError] = useState("");
  const [loaded, setLoaded] = useState(false);
  const [refreshKey, setRefreshKey] = useState(0);
  const refreshApps = useCallback(() => setRefreshKey((key) => key + 1), []);
  useEffect(() => {
    const controller = new AbortController();
    const query = surface ? `?pairingSurface=${encodeURIComponent(surface)}` : "";
    let refresh: number | undefined;
    function load(background = false) {
      void fetch(`/ether/api${base}/apps${query}`, {
        headers: { Authorization: `Bearer ${token}` },
        signal: controller.signal,
      })
        .then((response) =>
          response.ok
            ? (response.json() as Promise<{
                apps: string[];
                adapters?: Record<string, AdapterMeta>;
              }>)
            : Promise.reject(),
        )
        .then((result) => {
          if (controller.signal.aborted) return;
          setError("");
          setLoaded(true);
          setApps(Array.isArray(result.apps) ? result.apps : []);
          const next =
            result.adapters && typeof result.adapters === "object" ? result.adapters : {};
          setAdapters(next);
          if (surface || Object.values(next).some((adapter) => adapter.pairing)) {
            refresh = window.setTimeout(() => load(true), 10000);
          }
        })
        .catch(() => {
          if (controller.signal.aborted) return;
          if (background || surface) refresh = window.setTimeout(() => load(true), 10000);
          if (!background || surface) setError(t("The request could not be completed. Try again."));
        });
    }
    load();
    return () => {
      controller.abort();
      window.clearTimeout(refresh);
    };
  }, [base, token, surface, refreshKey]);
  return { apps, adapters, error, loaded, refreshApps };
}

export function PairingRequests({
  base,
  surface,
  token,
  pending = [],
  refreshApps,
  disabled = false,
}: {
  base: string;
  surface: string;
  token: string;
  pending?: AdapterMeta["pending"];
  refreshApps: () => void;
  disabled?: boolean;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function decide(code: string, action: "approve" | "deny") {
    setBusy(true);
    setError("");
    try {
      const response = await fetch(
        `/ether/api${base}/apps/${encodeURIComponent(surface)}?pairing=${action}`,
        {
          method: "POST",
          headers: {
            Authorization: `Bearer ${token}`,
            "Content-Type": "application/json",
            "X-Ether-Request": "1",
          },
          body: JSON.stringify({ code }),
        },
      );
      if (!response.ok) throw new Error();
    } catch {
      setError(t("The request could not be completed. Try again."));
    } finally {
      refreshApps();
      setBusy(false);
    }
  }
  return (
    <>
      {pending.map(({ code, deviceName, client }) => (
        <div
          key={code}
          className="flex w-full flex-wrap items-center justify-between gap-3 border-t border-border pt-3"
        >
          <div className="min-w-0 [overflow-wrap:anywhere] text-sm text-fg-muted">
            <div>
              {t("Waiting for approval")}
              {": "}
              {deviceName || client || t("Unknown device")}
            </div>
            <div>
              {t("Code on the device")}
              {": "}
              <span className="font-mono text-fg">{code}</span>
            </div>
          </div>
          <div className="flex flex-wrap gap-2">
            <Button
              size="sm"
              variant="outline"
              disabled={busy || disabled}
              onClick={() => void decide(code, "deny")}
            >
              {t("Deny")}
            </Button>
            <Button
              size="sm"
              disabled={busy || disabled}
              onClick={() => void decide(code, "approve")}
            >
              {t("Approve")}
            </Button>
          </div>
        </div>
      ))}
      {error && <p role="alert">{error}</p>}
    </>
  );
}

export function ConnectionQR({ src, compact = false }: { src: string; compact?: boolean }) {
  const [visible, setVisible] = useState(false);
  const size = compact ? 112 : 192;
  return (
    <div
      hidden={!visible}
      className={`rounded-xl border border-border bg-white ${compact ? "p-2" : "p-4"}`}
    >
      <img
        src={src}
        alt={t("QR code for the server address")}
        width={size}
        height={size}
        className="mx-auto block h-auto max-w-full"
        onLoad={(event) => setVisible(event.currentTarget.naturalWidth > 1)}
        onError={() => setVisible(false)}
      />
    </div>
  );
}

export function PairingCodeField({
  base,
  surface,
  token,
  showAddress = false,
}: {
  base: string;
  surface: string;
  token: string;
  showAddress?: boolean;
}) {
  const [pairingCode, setPairingCode] = useState<PairingCode>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => {
    if (!pairingCode) return;
    const timer = window.setTimeout(
      () => setPairingCode(undefined),
      Math.max(0, Date.parse(pairingCode.expiresAt) - Date.now()),
    );
    return () => window.clearTimeout(timer);
  }, [pairingCode]);
  async function create() {
    setError("");
    setBusy(true);
    try {
      const response = await fetch(
        `/ether/api${base}/apps/${encodeURIComponent(surface)}?pairing=code`,
        { method: "POST", headers: { Authorization: `Bearer ${token}`, "X-Ether-Request": "1" } },
      );
      if (!response.ok) throw new Error();
      setPairingCode((await response.json()) as PairingCode);
    } catch {
      setError(t("The request could not be completed. Try again."));
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="space-y-2">
      {pairingCode ? (
        <div className="flex flex-col items-start gap-4 min-[480px]:flex-row min-[480px]:flex-wrap">
          <div className="w-full min-w-0 space-y-3 min-[480px]:flex-1 min-[480px]:basis-44">
            <ConnectionField label={t("One-time code")} value={pairingCode.code} />
            {showAddress && pairingCode.url && (
              <div className="space-y-1">
                <p className="text-sm font-medium">{t("Server address")}</p>
                <div className="flex items-center gap-2">
                  <p className="min-w-0 flex-1 break-all text-sm">{pairingCode.url}</p>
                  <CopyButton label={t("Server address")} value={pairingCode.url} />
                </div>
              </div>
            )}
          </div>
          {showAddress && pairingCode.qr && <ConnectionQR src={pairingCode.qr} compact />}
        </div>
      ) : (
        <Button
          className="max-w-full whitespace-normal"
          variant="outline"
          disabled={busy}
          onClick={() => void create()}
        >
          {t("Create one-time code")}
        </Button>
      )}
      {error && <p role="alert">{error}</p>}
    </div>
  );
}

export function ConnectionField({ label, value }: { label: string; value: string }) {
  const id = useId();
  return (
    <div className="min-w-0 space-y-2">
      <Label htmlFor={id}>{label}</Label>
      <div className="flex min-w-0 items-center gap-2">
        <Input
          id={id}
          readOnly
          value={value}
          className="min-w-0 flex-1 font-mono text-sm"
          onFocus={(event) => event.currentTarget.select()}
        />
        <CopyButton label={`${t("Copy")}: ${label}`} value={value} />
      </div>
    </div>
  );
}
