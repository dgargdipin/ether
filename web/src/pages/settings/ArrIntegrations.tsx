import { Badge, Button, Input, toast } from "@braedonsaunders/appkit-ui";
import { Plus } from "lucide-react";
import { useId, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { Field, TestButton, type TestState } from "../../components/fields";
import { IntegrationGroup } from "../../components/IntegrationGroup";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";

type ArrKind = "radarr" | "sonarr";
interface Connection {
  id: string;
  kind: ArrKind;
  name: string;
  url: string;
  apiKey: string;
  readOnly?: boolean;
}

const endpoint = "/arr-integrations";
const brands = { radarr: "Radarr", sonarr: "Sonarr" } as const;

export function ArrIntegrations() {
  const [query, setQuery] = useSearchParams();
  const [adding, setAdding] = useState<ArrKind | null>(null);
  const connections = useAsync((signal) => apiFetch<Connection[]>(endpoint, { signal }), []);
  const selected = connections.data?.find((row) => row.id === query.get("arr"));
  const close = () => {
    setAdding(null);
    if (query.has("arr")) {
      const next = new URLSearchParams(query);
      next.delete("arr");
      setQuery(next, { replace: true });
    }
  };
  const changed = async (saved?: Connection) => {
    await connections.reload();
    setAdding(null);
    const next = new URLSearchParams(query);
    if (saved) next.set("arr", saved.id);
    else next.delete("arr");
    setQuery(next, { replace: true });
  };
  return (
    <>
      <IntegrationGroup
        title={t("Library sources")}
        footer={
          connections.error ? (
            <ErrorPanel error={connections.error} onRetry={() => void connections.reload()} />
          ) : null
        }
      >
        {(["radarr", "sonarr"] as const).map((kind) => (
          <IntegrationAppCard
            key={kind}
            identity={{ id: kind, name: brands[kind] }}
            description={t("Use {app} as a library source.", { app: brands[kind] })}
            details={
              <ul className="mt-2 space-y-2">
                {connections.data
                  ?.filter((row) => row.kind === kind)
                  .map((row) => (
                    <li key={row.id} className="flex flex-wrap items-center justify-between gap-2">
                      <span className="break-all text-fg">{row.name}</span>
                      <Button
                        size="sm"
                        variant="outline"
                        aria-label={t("Manage {app}", { app: row.name })}
                        onClick={() => {
                          const next = new URLSearchParams(query);
                          next.set("arr", row.id);
                          setQuery(next);
                        }}
                      >
                        {row.readOnly ? t("View") : t("Manage")}
                      </Button>
                    </li>
                  ))}
              </ul>
            }
            action={
              <Button size="sm" variant="outline" onClick={() => setAdding(kind)}>
                <Plus size={14} /> {t("Add {name}", { name: brands[kind] })}
              </Button>
            }
          />
        ))}
      </IntegrationGroup>
      {selected || adding ? (
        <ArrConnectionDrawer
          key={selected?.id ?? adding}
          kind={selected?.kind ?? adding!}
          connection={selected}
          onClose={close}
          onChanged={changed}
        />
      ) : null}
    </>
  );
}

function ArrConnectionDrawer({
  kind,
  connection,
  onClose,
  onChanged,
}: {
  kind: ArrKind;
  connection?: Connection;
  onClose: () => void;
  onChanged: (saved?: Connection) => Promise<void>;
}) {
  const [draft, setDraft] = useState(() => ({
    id: connection?.id ?? "",
    kind,
    name: connection?.name ?? brands[kind],
    url: connection?.url ?? "",
    apiKey: connection?.apiKey ?? "",
  }));
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [busy, setBusy] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [error, setError] = useState<unknown>();
  const fieldId = useId();
  const brand = brands[kind];
  const ready = Boolean(draft.name.trim() && draft.url.trim() && draft.apiKey.trim());
  const locked = busy || test.status === "running";
  const edit = (field: "name" | "url" | "apiKey", value: string) => {
    setDraft((prev) => ({ ...prev, [field]: value }));
    setTest({ status: "idle" });
    setError(undefined);
  };
  const runTest = async () => {
    setTest({ status: "running" });
    try {
      const { count } = await apiFetch<{ count: number }>(`${endpoint}/test`, {
        method: "POST",
        body: JSON.stringify(draft),
      });
      setTest({
        status: "ok",
        message:
          kind === "radarr"
            ? tn(count, "{count} movie", "{count} movies")
            : tn(count, "{count} show", "{count} shows"),
      });
    } catch (e) {
      setTest({ status: "fail", message: errorMessage(e) });
    }
  };
  const save = async (remove = false) => {
    setBusy(true);
    setError(undefined);
    try {
      const path = connection ? `${endpoint}/${encodeURIComponent(connection.id)}` : endpoint;
      if (remove) {
        await apiFetch(path, { method: "DELETE" });
        await onChanged();
      } else {
        const saved = await apiFetch<Connection>(path, {
          method: connection ? "PUT" : "POST",
          body: JSON.stringify(draft),
        });
        await onChanged(saved);
      }
      toast.success(
        remove
          ? t("Removed {name}", { name: draft.name })
          : t("Saved {name}", { name: draft.name }),
      );
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Drawer
      open
      title={connection ? `${brand} — ${connection.name}` : t("Add {name}", { name: brand })}
      onClose={onClose}
      footer={
        connection?.readOnly ? (
          <div className="flex justify-end">
            <Button variant="ghost" onClick={onClose}>
              {t("Close")}
            </Button>
          </div>
        ) : (
          <IntegrationSetupFooter
            onCancel={onClose}
            onSave={() => void save()}
            disabled={locked || removing}
            saveDisabled={!ready}
            saveLabel={t("Save")}
          />
        )
      }
    >
      <div className="space-y-4">
        {connection?.readOnly ? (
          <Badge variant="secondary">{t("From the server configuration")}</Badge>
        ) : null}
        <Field label={t("Name")} htmlFor={`${fieldId}-name`}>
          <Input
            id={`${fieldId}-name`}
            value={draft.name}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("name", e.target.value)}
          />
        </Field>
        <Field label={t("Server URL")} htmlFor={`${fieldId}-url`}>
          <Input
            id={`${fieldId}-url`}
            type="url"
            value={draft.url}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("url", e.target.value)}
          />
        </Field>
        <Field label={t("API key")} htmlFor={`${fieldId}-key`}>
          <Input
            id={`${fieldId}-key`}
            type="password"
            autoComplete="new-password"
            value={draft.apiKey}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("apiKey", e.target.value)}
          />
        </Field>
        <TestButton
          state={test}
          disabled={!ready || busy || removing}
          onTest={() => void runTest()}
        />
        {error ? <MutationError error={error} /> : null}
        {connection && !connection.readOnly ? (
          <div className="border-t border-border pt-4">
            {removing ? (
              <div className="space-y-2">
                <p className="text-sm text-fg-muted">
                  {t("Libraries using this connection will stop syncing.")}
                </p>
                <div className="flex gap-2">
                  <Button
                    size="sm"
                    variant="ghost"
                    disabled={busy}
                    onClick={() => setRemoving(false)}
                  >
                    {t("Cancel")}
                  </Button>
                  <Button
                    size="sm"
                    variant="destructive"
                    disabled={busy}
                    onClick={() => void save(true)}
                  >
                    {t("Remove connection")}
                  </Button>
                </div>
              </div>
            ) : (
              <Button
                size="sm"
                variant="outline"
                disabled={locked}
                onClick={() => setRemoving(true)}
              >
                {t("Remove connection")}
              </Button>
            )}
          </div>
        ) : null}
      </div>
    </Drawer>
  );
}
