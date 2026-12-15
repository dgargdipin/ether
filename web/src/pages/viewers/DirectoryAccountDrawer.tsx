import { Button, Input, Label, Select } from "@braedonsaunders/appkit-ui";
import { useState, type FormEvent } from "react";
import { Drawer } from "../../components/Drawer";
import { viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import type { Viewer } from "../../lib/contract";

export interface DirectoryAccountStatus {
  canLink: boolean;
  providers: { id: string; name: string }[];
  link?: { pluginId: string; display: string };
}

interface Account {
  active: boolean;
  externalId: string;
  displayName: string;
  email: string;
}

export function directoryAccountPath(id: number) {
  return `/viewers/${id}/directory-account`;
}

export function DirectoryAccountDrawer({
  viewer,
  status,
  onClose,
  onChange,
}: {
  viewer: Viewer;
  status: DirectoryAccountStatus;
  onClose: () => void;
  onChange: () => Promise<void>;
}) {
  const [pluginId, setPluginId] = useState(status.providers[0]?.id ?? "");
  const [query, setQuery] = useState(viewer.username);
  const [account, setAccount] = useState<Account>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [confirmUnlink, setConfirmUnlink] = useState(false);
  const path = directoryAccountPath(viewer.id);
  const linked = status.link;
  const providerName = status.providers.find((p) => p.id === linked?.pluginId)?.name;
  const name = viewerName(viewer);

  async function search(event: FormEvent) {
    event.preventDefault();
    setAccount(undefined);
    setError("");
    setBusy(true);
    try {
      setAccount(
        await apiFetch<Account>(`${path}/search`, {
          method: "POST",
          body: JSON.stringify({ pluginId, username: query.trim() }),
        }),
      );
    } catch {
      setError(t("Could not search the directory."));
    } finally {
      setBusy(false);
    }
  }

  async function save() {
    setError("");
    setBusy(true);
    try {
      await apiFetch(path, {
        method: linked ? "DELETE" : "PUT",
        body: JSON.stringify(linked ? {} : { pluginId, externalId: account?.externalId }),
      });
      setConfirmUnlink(false);
      setAccount(undefined);
      await onChange();
      if (linked) onClose();
    } catch (err) {
      setError(
        err instanceof ApiError && err.status === 409
          ? t("The account is already linked or its group does not allow sign-in.")
          : t("Could not change the directory account."),
      );
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open
      onClose={onClose}
      title={linked ? t("Directory account") : t("Link to directory account")}
    >
      <div className="space-y-5">
        {linked ? (
          <>
            <div className="space-y-1 rounded-lg border border-border bg-bg-subtle p-4">
              <p className="text-sm font-semibold">
                {t("{name} signs in with a directory account", { name })}
              </p>
              {linked.display && <p className="break-all text-sm">{linked.display}</p>}
              <p className="text-sm text-fg-muted">{providerName ?? linked.pluginId}</p>
            </div>
            {confirmUnlink && (
              <p className="text-sm text-fg-muted">
                {t(
                  "Unlinking signs them out and restores their local sign-in and limits. Send a new invite if they need a password.",
                )}
              </p>
            )}
            <div className="flex justify-end gap-2">
              <Button
                variant="ghost"
                onClick={confirmUnlink ? () => setConfirmUnlink(false) : onClose}
              >
                {confirmUnlink ? t("Cancel") : t("Done")}
              </Button>
              <Button
                variant="outline"
                disabled={busy}
                onClick={() => (confirmUnlink ? void save() : setConfirmUnlink(true))}
              >
                {t("Unlink directory account")}
              </Button>
            </div>
          </>
        ) : (
          <>
            <p className="text-sm text-fg-muted">
              {t(
                "{name} keeps their history, lists and devices. Directory groups set what they can watch.",
                { name },
              )}
            </p>
            <form className="space-y-4" onSubmit={search}>
              <div>
                <Label htmlFor="directory-provider">{t("Sign-in provider")}</Label>
                <Select
                  sheetTitle={t("Sign-in provider")}
                  aria-label={t("Sign-in provider")}
                  id="directory-provider"
                  value={pluginId}
                  disabled={busy}
                  onChange={(event) => {
                    setPluginId(event.currentTarget.value);
                    setAccount(undefined);
                    setError("");
                  }}
                >
                  {status.providers.map((provider) => (
                    <option key={provider.id} value={provider.id}>
                      {provider.name}
                    </option>
                  ))}
                </Select>
              </div>
              <div>
                <Label htmlFor="directory-username">{t("Directory username")}</Label>
                <div className="flex gap-2">
                  <Input
                    id="directory-username"
                    value={query}
                    maxLength={128}
                    autoComplete="off"
                    disabled={busy}
                    onChange={(event) => {
                      setQuery(event.currentTarget.value);
                      setAccount(undefined);
                      setError("");
                    }}
                  />
                  <Button
                    type="submit"
                    variant="outline"
                    disabled={busy || !query.trim() || !pluginId}
                  >
                    {t("Search")}
                  </Button>
                </div>
              </div>
            </form>
            {account?.active && account.externalId ? (
              <div className="space-y-3 rounded-lg border border-border bg-bg-subtle p-4">
                <div className="space-y-1">
                  <p className="break-all text-sm font-semibold">
                    {account.displayName || query.trim()}
                  </p>
                  {account.email && (
                    <p className="break-all text-sm text-fg-muted">{account.email}</p>
                  )}
                </div>
                <p className="text-sm text-fg-muted">
                  {t(
                    "Linking signs them out. They can sign back in with their directory password.",
                  )}
                </p>
                <Button disabled={busy} onClick={() => void save()}>
                  {t("Link this account")}
                </Button>
              </div>
            ) : account ? (
              <p role="status" className="text-sm text-fg-muted">
                {t("No active account found. Check the username.")}
              </p>
            ) : null}
          </>
        )}
        {error && (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        )}
      </div>
    </Drawer>
  );
}
