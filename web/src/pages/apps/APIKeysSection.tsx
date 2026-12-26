import { Button, Input, SettingsSection, confirmDialog } from "@braedonsaunders/appkit-ui";
import { Plus } from "lucide-react";
import { useEffect, useState } from "react";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { formatDateTime } from "../../lib/format";

export interface FrontendAPIKey {
  id: number;
  appName: string;
  createdAt: string;
  lastUsed?: string;
}

interface CreatedFrontendAPIKey extends FrontendAPIKey {
  secret: string;
}

/** List, create, and revoke controls for Jellyfin and Emby owner API keys. */
export function APIKeysSection({ id }: { id: "jellyfin" | "emby" }) {
  const [keys, setKeys] = useState<FrontendAPIKey[] | null>(null);
  const [error, setError] = useState<unknown>();
  const [revoking, setRevoking] = useState<number>();
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [name, setName] = useState("");
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState<unknown>();
  const [created, setCreated] = useState<CreatedFrontendAPIKey>();

  useEffect(() => {
    let live = true;
    void apiFetch<FrontendAPIKey[]>(`/frontends/${id}/api-keys`)
      .then((data) => {
        if (live) setKeys(Array.isArray(data) ? data : []);
      })
      .catch((err) => {
        if (live) {
          setKeys([]);
          setError(err);
        }
      });
    return () => {
      live = false;
    };
  }, [id]);

  function openCreate() {
    setName("");
    setCreated(undefined);
    setCreateError(undefined);
    setDrawerOpen(true);
  }

  function closeCreate() {
    if (creating) return;
    setDrawerOpen(false);
    setCreated(undefined);
    setCreateError(undefined);
  }

  async function createKey() {
    const trimmed = name.trim();
    if (!trimmed || creating) return;
    setCreating(true);
    setCreateError(undefined);
    try {
      const result = await apiFetch<CreatedFrontendAPIKey>(`/frontends/${id}/api-keys`, {
        method: "POST",
        body: JSON.stringify({ appName: trimmed }),
      });
      const item: FrontendAPIKey = {
        id: result.id,
        appName: result.appName,
        createdAt: result.createdAt,
      };
      setKeys((old) => (old ? [...old, item] : [item]));
      setCreated(result);
      setName("");
    } catch (err) {
      setCreateError(err);
    } finally {
      setCreating(false);
    }
  }

  async function revoke(key: FrontendAPIKey) {
    if (
      !(await confirmDialog({
        title: t("Revoke this API key?"),
        message: t("Tools using {name} will lose access right away.", { name: key.appName }),
        confirmLabel: t("Revoke"),
        tone: "danger",
      }))
    ) {
      return;
    }
    setRevoking(key.id);
    setError(undefined);
    try {
      await apiFetch(`/frontends/${id}/api-keys/${key.id}`, { method: "DELETE" });
      setKeys((old) => (old ? old.filter((item) => item.id !== key.id) : old));
    } catch (err) {
      setError(err);
    } finally {
      setRevoking(undefined);
    }
  }

  return (
    <>
      <SettingsSection>
        <SettingsRow
          setting={`${id}-api-keys`}
          title={<h2 className="font-semibold">{t("API keys")}</h2>}
          className="max-sm:flex-row max-sm:items-center"
          control={
            <Button type="button" variant="outline" size="sm" onClick={openCreate}>
              <Plus size={14} aria-hidden />
              {t("Create key")}
            </Button>
          }
        />
        {error != null ? (
          <div className="px-5 py-4">
            <ErrorPanel error={error} />
          </div>
        ) : null}
        {keys === null ? null : keys.length === 0 ? (
          <p className="px-5 py-4 text-sm text-fg-muted">{t("No API keys yet.")}</p>
        ) : (
          keys.map((key) => {
            const createdLabel = t("Created {time}", { time: formatDateTime(key.createdAt) });
            const lastUsed = t("Last used {time}", {
              time: key.lastUsed ? formatDateTime(key.lastUsed) : t("Never"),
            });
            return (
              <SettingsRow
                key={key.id}
                title={key.appName}
                description={`${createdLabel} · ${lastUsed}`}
                control={
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={revoking === key.id}
                    onClick={() => void revoke(key)}
                  >
                    {t("Revoke")}
                  </Button>
                }
              />
            );
          })
        )}
      </SettingsSection>

      <Drawer
        open={drawerOpen}
        onClose={closeCreate}
        title={t("Create API key")}
        size="md"
        footer={
          created ? (
            <div className="flex w-full justify-end">
              <Button type="button" onClick={closeCreate}>
                {t("Done")}
              </Button>
            </div>
          ) : (
            <div className="flex w-full flex-wrap justify-end gap-2">
              <Button type="button" variant="outline" disabled={creating} onClick={closeCreate}>
                {t("Cancel")}
              </Button>
              <Button
                type="button"
                disabled={creating || !name.trim()}
                onClick={() => void createKey()}
              >
                {creating ? t("Creating…") : t("Create key")}
              </Button>
            </div>
          )
        }
      >
        {created ? (
          <div className="space-y-2.5">
            <p className="text-sm font-medium text-fg">{created.appName}</p>
            <div className="flex items-center justify-between gap-2 rounded-lg border border-border bg-bg-subtle px-3 py-2">
              <code className="min-w-0 flex-1 break-all font-mono text-xs text-fg select-all">
                {created.secret}
              </code>
              <CopyButton value={created.secret} label={t("Copy API key")} />
            </div>
            <p className="text-xs text-fg-muted">
              {t("Copy this key now. It won't be shown again.")}
            </p>
          </div>
        ) : (
          <form
            className="space-y-4"
            onSubmit={(e) => {
              e.preventDefault();
              void createKey();
            }}
          >
            <div className="space-y-2">
              <label htmlFor={`${id}-api-key-name`} className="block text-sm font-medium text-fg">
                {t("Name")}
              </label>
              <Input
                id={`${id}-api-key-name`}
                aria-label={t("Name")}
                maxLength={128}
                autoComplete="off"
                autoFocus
                placeholder={t("Radarr, Wizarr, or script")}
                value={name}
                disabled={creating}
                onChange={(e) => {
                  setName(e.currentTarget.value);
                  if (createError != null) setCreateError(undefined);
                }}
              />
            </div>
            {createError != null ? <ErrorPanel error={createError} /> : null}
          </form>
        )}
      </Drawer>
    </>
  );
}
