import { pollPlexLink } from "./plex-link";
import { t } from "../../i18n";
import { formatDateTime } from "../../lib/format";
import { useCallback, useEffect, useRef, useState, type ReactNode, type FormEvent } from "react";
import {
  Alert,
  AlertDescription,
  Button,
  EmptyState,
  Input,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { ChevronRight, KeyRound, MonitorSmartphone } from "lucide-react";
import { Drawer } from "../../components/Drawer";
import { LoadingRows } from "../../components/feedback";
import { PasswordInput } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";

export const MIN_LOCAL_PASSWORD = 12;

type Method = { id: number; provider: string; display: string };
type Device = {
  hash: string;
  surface: string;
  client: string;
  product: string;
  version: string;
  lastUsed: string | number;
};

function providerLabel(provider: string): string {
  switch (provider.toLowerCase()) {
    case "plex":
      return t("Plex");
    case "local":
      return t("Username & password");
    case "invite":
      return t("Joined with an invite link");
    default:
      return provider;
  }
}

function deviceName(device: Device): string {
  return device.client || device.product || device.surface || t("Device");
}

function lastUsedLabel(value: string | number): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return t("Last used {when}", { when: formatDateTime(date) });
}

function SectionBlock({
  grouped,
  title,
  description,
  footer,
  children,
}: {
  grouped: boolean;
  title?: string;
  description?: string;
  footer?: ReactNode;
  children: ReactNode;
}) {
  if (!grouped) {
    return (
      <SettingsSection title={title} description={description} footer={footer}>
        {children}
      </SettingsSection>
    );
  }
  return (
    <section>
      {title || description ? (
        <div className="px-5 pt-4 pb-2">
          {title ? (
            <h3 className="text-xs font-semibold uppercase tracking-wide text-fg-subtle">
              {title}
            </h3>
          ) : null}
          {description ? <p className="mt-0.5 text-sm text-fg-muted">{description}</p> : null}
        </div>
      ) : null}
      <div className="divide-y divide-border">{children}</div>
      {footer ? (
        <div className="flex items-center justify-end gap-2 px-5 py-3">{footer}</div>
      ) : null}
    </section>
  );
}

export default function SignInMethods({
  base,
  token,
  owner = false,
  self = !owner,
  showInvite = false,
  beforeDevices,
  quickConnect,
  grouped = false,
}: {
  base: string;
  token: string;
  owner?: boolean;
  /** True when showing the signed-in person's own account rather than another viewer. */
  self?: boolean;
  beforeDevices?: ReactNode;
  quickConnect?: ReactNode;
  grouped?: boolean;
  /** Invite links mint a new viewer account and stay off individual viewer profiles. */
  showInvite?: boolean;
}) {
  const [methods, setMethods] = useState<Method[]>([]);
  const [devices, setDevices] = useState<Device[]>([]);
  const [selectedDevice, setSelectedDevice] = useState<Device | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [username, setUsername] = useState("");
  const [hasPassword, setHasPassword] = useState(false);
  const [currentPassword, setCurrentPassword] = useState("");
  const [password, setPassword] = useState("");
  const [invite, setInvite] = useState("");
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  const [pinURL, setPinURL] = useState("");
  const cancelled = useRef(false);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);
  const call = useCallback(
    async <T,>(path: string, body?: unknown): Promise<T> => {
      const res = await fetch(`/ether/api${base}${path}`, {
        method: body === undefined ? "GET" : "POST",
        headers: {
          ...(token ? { Authorization: `Bearer ${token}` } : {}),
          ...(body === undefined
            ? {}
            : { "Content-Type": "application/json", "X-Ether-Request": "1" }),
        },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      });
      if (!res.ok) throw new Error(t("The request could not be completed. Try again."));
      return res.json() as Promise<T>;
    },
    [base, token],
  );
  const load = useCallback(async () => {
    const [a, b] = await Promise.all([
      call<{ identities: Method[]; hasPassword?: boolean }>("/identities"),
      call<{ devices: Device[] }>("/devices"),
    ]);
    setMethods(a.identities ?? []);
    setHasPassword(a.hasPassword ?? false);
    setDevices(b.devices ?? []);
  }, [call]);
  useEffect(() => {
    let cancelled = false;
    load()
      .catch(() => {
        if (!cancelled) setError(t("Sign-in methods and devices could not be loaded."));
      })
      .finally(() => {
        if (!cancelled) setLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [load]);
  const localName = methods.find((m) => m.provider === "local")?.display ?? "";
  async function update(e: FormEvent) {
    e.preventDefault();
    if (password.length < MIN_LOCAL_PASSWORD) {
      setError(t("Password must be at least 12 characters."));
      return;
    }
    setBusy(true);
    setError("");
    setMessage("");
    try {
      await call("/password", {
        username: localName || username.trim(),
        password,
        ...(hasPassword ? { currentPassword } : {}),
      });
      setCurrentPassword("");
      setPassword("");
      setMessage(t("Password saved."));
      await load();
    } catch {
      setError(t("The request could not be completed. Try again."));
    } finally {
      setBusy(false);
    }
  }
  async function revoke(hash: string) {
    setBusy(true);
    setError("");
    try {
      await call("/devices/revoke", { hash });
      setSelectedDevice(null);
      await load();
    } catch {
      setError(t("The request could not be completed. Try again."));
    } finally {
      setBusy(false);
    }
  }
  async function linkPlex() {
    setBusy(true);
    setError("");
    setMessage("");
    const popup = window.open("", "_blank", "width=560,height=720");
    try {
      const pin = await call<{ handle: string; authUrl: string }>("/link/plex", {});
      if (cancelled.current) return;
      setPinURL(pin.authUrl);
      if (popup) {
        popup.opener = null;
        popup.location.href = pin.authUrl;
      }
      const deadline = Date.now() + 10 * 60 * 1000;
      while (!cancelled.current && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 2000));
        if (cancelled.current) return;
        const result = await pollPlexLink(call, pin.handle);
        if (result.done) {
          await load();
          setMessage(t("Plex account linked."));
          return;
        }
      }
      if (!cancelled.current) setError(t("Sign-in timed out. Try again."));
    } catch {
      if (!cancelled.current) setError(t("The Plex account could not be linked."));
    } finally {
      popup?.close();
      if (!cancelled.current) {
        setPinURL("");
        setBusy(false);
      }
    }
  }
  async function makeInvite() {
    setBusy(true);
    setError("");
    try {
      const result = await call<{ url: string }>("/invite", {});
      setInvite(new URL(result.url, window.location.origin).href);
    } catch {
      setError(t("The request could not be completed. Try again."));
    } finally {
      setBusy(false);
    }
  }
  const passwordTooShort = password !== "" && password.length < MIN_LOCAL_PASSWORD;
  // An accepted invite is how the account was made, not a way to sign in:
  // viewers don't see it, and the owner sees it once however many were used.
  const shown = methods.filter(
    (m, index) =>
      m.provider !== "invite" ||
      (owner && methods.findIndex((other) => other.provider === "invite") === index),
  );
  const plexLinked = methods.some((m) => m.provider === "plex");
  const selectedDeviceLastUsed = selectedDevice ? lastUsedLabel(selectedDevice.lastUsed) : "";
  return (
    <div className={grouped ? "divide-y divide-border" : "space-y-6"}>
      {error && !selectedDevice ? (
        <div className={grouped ? "px-5 py-3" : undefined}>
          <Alert variant="destructive" role="alert">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        </div>
      ) : null}
      {message ? (
        <div className={grouped ? "px-5 py-3" : undefined}>
          <Alert role="status">
            <AlertDescription>{message}</AlertDescription>
          </Alert>
        </div>
      ) : null}
      <SectionBlock
        grouped={grouped}
        title={grouped ? undefined : t("Sign-in methods")}
        description={
          grouped
            ? undefined
            : owner && !self
              ? t("Accounts that can sign in as this viewer.")
              : t("Accounts that can sign in as you.")
        }
        footer={
          !owner && !plexLinked ? (
            <div className="flex flex-wrap items-center gap-3">
              {!grouped ? (
                <span className="mr-auto text-sm text-fg-muted">
                  {t("Link Plex to sign in here with your Plex account next time.")}
                </span>
              ) : null}
              {pinURL ? (
                <a href={pinURL} target="_blank" rel="noreferrer" className="text-sm text-primary">
                  {t("Open Plex sign-in")}
                </a>
              ) : null}
              <Button
                variant="outline"
                type="button"
                disabled={busy}
                onClick={() => void linkPlex()}
              >
                {t("Link Plex account")}
              </Button>
            </div>
          ) : null
        }
      >
        {!loaded ? (
          <div className="px-5 py-4">
            <LoadingRows rows={2} />
          </div>
        ) : shown.length ? (
          shown.map((method) =>
            method.provider === "invite" ? (
              <SettingsRow key={method.id} title={providerLabel(method.provider)} />
            ) : (
              <SettingsRow
                key={method.id}
                title={method.display || providerLabel(method.provider)}
                description={method.display ? providerLabel(method.provider) : undefined}
              />
            ),
          )
        ) : (
          <div className="px-5 py-6">
            <EmptyState icon={<KeyRound />} title={t("No sign-in method yet")} />
          </div>
        )}
      </SectionBlock>
      {quickConnect}
      {!owner ? (
        <form onSubmit={update}>
          <SectionBlock
            grouped={grouped}
            title={t("Password")}
            description={
              grouped
                ? undefined
                : localName
                  ? t(
                      "Sign in here and in the Jellyfin and Emby apps with this username and password. Saving replaces your current password.",
                    )
                  : t(
                      "Choose a username and password to sign in here and in the Jellyfin and Emby apps.",
                    )
            }
            footer={
              <Button
                type="submit"
                disabled={!loaded || busy || passwordTooShort || (hasPassword && !currentPassword)}
              >
                {hasPassword ? t("Change password") : t("Set password")}
              </Button>
            }
          >
            <SettingsRow setting="me-account-username" stacked title={t("Username")}>
              <Input
                id={`${base}-username`}
                aria-label={t("Username")}
                value={localName || username}
                readOnly={Boolean(localName)}
                onChange={(e) => setUsername(e.currentTarget.value)}
                autoComplete="username"
                required
              />
            </SettingsRow>
            {hasPassword ? (
              <SettingsRow
                setting="me-account-current-password"
                stacked
                title={t("Current password")}
              >
                <PasswordInput
                  id={`${base}-current-password`}
                  aria-label={t("Current password")}
                  value={currentPassword}
                  onChange={(e) => setCurrentPassword(e.currentTarget.value)}
                  autoComplete="current-password"
                  required
                />
              </SettingsRow>
            ) : null}
            <SettingsRow
              setting="me-account-new-password"
              stacked
              title={t("New password")}
              description={t("Use at least 12 characters.")}
            >
              <PasswordInput
                id={`${base}-password`}
                aria-label={t("New password")}
                aria-invalid={passwordTooShort || undefined}
                minLength={MIN_LOCAL_PASSWORD}
                value={password}
                onChange={(e) => setPassword(e.currentTarget.value)}
                autoComplete="new-password"
                required
              />
              {passwordTooShort ? (
                <p className="mt-1 text-xs text-danger" role="alert">
                  {t("Password must be at least 12 characters.")}
                </p>
              ) : null}
            </SettingsRow>
          </SectionBlock>
        </form>
      ) : null}
      {showInvite ? (
        <SectionBlock
          grouped={grouped}
          title={t("Invite")}
          footer={
            <Button
              variant="outline"
              type="button"
              disabled={busy}
              onClick={() => void makeInvite()}
            >
              {t("Create invite link")}
            </Button>
          }
        >
          {invite ? (
            <SettingsRow title={t("Invite link")} description={invite} />
          ) : (
            <div className="px-5 py-4 text-sm text-fg-muted">
              {t("A new link is created when you ask for one. It is shown here once.")}
            </div>
          )}
        </SectionBlock>
      ) : null}
      {beforeDevices}
      <SectionBlock grouped={grouped} title={t("Devices")}>
        {!loaded ? (
          <div className="px-5 py-4">
            <LoadingRows rows={2} />
          </div>
        ) : devices.length ? (
          devices.map((device) => {
            const name = deviceName(device);
            const used = lastUsedLabel(device.lastUsed);
            const detail = [device.surface && device.surface !== name ? device.surface : "", used]
              .filter(Boolean)
              .join(" · ");
            return (
              <button
                key={device.hash}
                type="button"
                className="flex w-full min-w-0 items-center justify-between gap-4 px-5 py-4 text-left transition-colors hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-primary"
                onClick={() => {
                  setError("");
                  setSelectedDevice(device);
                }}
              >
                <span className="min-w-0 space-y-0.5">
                  <span className="block text-sm font-medium text-fg">{name}</span>
                  {detail ? <span className="block text-sm text-fg-muted">{detail}</span> : null}
                </span>
                <ChevronRight size={16} aria-hidden="true" className="shrink-0 text-fg-subtle" />
              </button>
            );
          })
        ) : (
          <p className="flex items-center gap-2 px-5 py-4 text-sm text-fg-muted">
            <MonitorSmartphone size={16} />
            {t("No devices.")}
          </p>
        )}
      </SectionBlock>
      <Drawer
        open={Boolean(selectedDevice)}
        onClose={() => {
          if (!busy) setSelectedDevice(null);
        }}
        title={selectedDevice ? deviceName(selectedDevice) : ""}
        size="md"
        footer={
          selectedDevice ? (
            <>
              <Button
                variant="outline"
                type="button"
                disabled={busy}
                onClick={() => setSelectedDevice(null)}
              >
                {t("Cancel")}
              </Button>
              <Button
                variant="destructive"
                type="button"
                disabled={busy}
                onClick={() => void revoke(selectedDevice.hash)}
              >
                {t("Revoke")}
              </Button>
            </>
          ) : undefined
        }
      >
        {selectedDevice ? (
          <div className="space-y-4">
            <dl className="space-y-2 text-sm">
              {selectedDevice.surface ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("App")}</dt>
                  <dd className="font-medium text-fg">{selectedDevice.surface}</dd>
                </div>
              ) : null}
              {selectedDevice.product &&
              selectedDevice.product !== deviceName(selectedDevice) &&
              selectedDevice.product !== selectedDevice.surface ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("Device")}</dt>
                  <dd className="font-medium text-fg">{selectedDevice.product}</dd>
                </div>
              ) : null}
              {selectedDevice.version ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("Version")}</dt>
                  <dd className="font-medium text-fg">{selectedDevice.version}</dd>
                </div>
              ) : null}
              {selectedDeviceLastUsed ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("Last used")}</dt>
                  <dd className="font-medium text-fg">{selectedDeviceLastUsed}</dd>
                </div>
              ) : null}
            </dl>
            <p className="text-sm text-fg-muted">
              {t("Revoking this device signs it out. It will need to sign in again.")}
            </p>
            {error ? (
              <Alert variant="destructive" role="alert">
                <AlertDescription>{error}</AlertDescription>
              </Alert>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </div>
  );
}
