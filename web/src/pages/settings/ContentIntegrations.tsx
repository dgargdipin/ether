import { Badge, Button, SettingsSection, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { useState, type ReactNode } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationGroup } from "../../components/IntegrationGroup";
import { IntegrationTab } from "../../components/IntegrationTab";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { formatNumber, relativeTime } from "../../lib/format";
import { SourceIcon } from "../libraries/CatalogueSources";
import type { CatalogueSource, ContentIntegration } from "../libraries/api";
import { SchemaGroups, type FieldDef } from "./SchemaForm";

export type ContentService = CatalogueSource & { service: ContentIntegration };
export const contentServiceTab = (id: string) => `content-${id.replaceAll(":", "~")}`;

function endpoint({ pluginId, service }: ContentService) {
  return `/plugins/${encodeURIComponent(pluginId!)}/content-integrations/${encodeURIComponent(service.key)}`;
}

function statusLabel(source: ContentService) {
  if (!source.enabled) return t("Off");
  if (source.health === "loading")
    return source.service.lastSync ? t("Refreshing…") : t("Importing…");
  if (source.health === "error") return t("Needs attention");
  return source.health === "ok" ? t("Ready") : t("On");
}

function statusVariant(source: ContentService) {
  if (source.enabled && source.health === "ok") return "success";
  if (source.enabled && source.health === "error") return "warning";
  return "secondary";
}

function ServiceFields({
  source,
  values,
  onChange,
}: {
  source: ContentService;
  values: Record<string, unknown>;
  onChange: (values: Record<string, unknown>) => void;
}) {
  const fields = (source.service.fields ?? []).map(
    (field) =>
      ({
        ...field,
        kind: field.kind === "switch" ? "bool" : field.kind,
        environmentLock: source.service.locks?.[String(field.key)],
      }) as FieldDef,
  );
  if (!fields.length) return null;
  return (
    <SchemaGroups
      groups={[{ id: "integration", title: t("Settings"), fields }]}
      value={values}
      onChange={onChange}
      prefix=""
      errors={{}}
      showUnknownFields={false}
    />
  );
}

function editableValues(source: ContentService, values: Record<string, unknown>) {
  return Object.fromEntries(
    Object.entries(values).filter(([key, value]) => !source.service.locks?.[key] && value !== null),
  );
}

async function update(
  source: ContentService,
  patch: { enabled?: boolean; settings?: Record<string, unknown> },
) {
  await apiFetch(endpoint(source), { method: "PUT", body: JSON.stringify(patch) });
}

export function ContentIntegrationCards({
  services,
  reload,
  groupTitle,
  children,
  footer,
}: {
  services: ContentService[];
  reload: () => void;
  groupTitle: string;
  children?: ReactNode;
  footer?: ReactNode;
}) {
  const navigate = useNavigate();
  const [setup, setSetup] = useState<ContentService | null>(null);
  const [values, setValues] = useState<Record<string, unknown>>({});
  const [busy, setBusy] = useState("");

  const openSetup = (source: ContentService) => {
    setValues(source.service.values ?? {});
    setSetup(source);
  };
  async function toggle(source: ContentService, enabled: boolean) {
    if (enabled && !source.service.configured) {
      openSetup(source);
      return;
    }
    setBusy(source.id);
    try {
      await update(source, { enabled });
      reload();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy("");
    }
  }
  async function finishSetup(source: ContentService) {
    setBusy(source.id);
    try {
      await update(source, { enabled: true, settings: editableValues(source, values) });
      setSetup(null);
      reload();
      navigate(`/services/${contentServiceTab(source.id)}`);
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy("");
    }
  }

  return (
    <>
      <IntegrationGroup title={groupTitle} footer={footer}>
        {children}
        {services.map((source) => (
          <IntegrationAppCard
            key={source.id}
            identity={{ id: source.id, name: source.name }}
            logo={<SourceIcon source={source} size={40} />}
            description={source.service.description}
            details={
              source.service.role === "catalog" && source.itemCount !== undefined
                ? t("{count} titles", { count: formatNumber(source.itemCount) })
                : undefined
            }
            status={<Badge variant={statusVariant(source)}>{statusLabel(source)}</Badge>}
            enabled={source.enabled}
            busy={busy === source.id}
            disabled={!!busy || !!source.service.locks?.enabled}
            onToggle={(enabled) => void toggle(source, enabled)}
            configureHref={
              source.service.configured ? `/services/${contentServiceTab(source.id)}` : undefined
            }
            configureLabel={
              source.service.configured
                ? t("Manage {app}", { app: source.name })
                : t("Set up {app}", { app: source.name })
            }
            onConfigure={source.service.configured ? undefined : () => openSetup(source)}
          />
        ))}
      </IntegrationGroup>
      {setup && (
        <Drawer
          open
          onClose={() => setSetup(null)}
          title={t("Set up {app}", { app: setup.name })}
          footer={
            <Button
              disabled={
                !!busy ||
                setup.service.requiredFields?.some(
                  (key) => values[key] == null || values[key] === "",
                )
              }
              onClick={() => void finishSetup(setup)}
            >
              {t("Save and enable")}
            </Button>
          }
        >
          <p className="mb-4 text-sm text-fg-muted">{setup.service.description}</p>
          <ServiceFields source={setup} values={values} onChange={setValues} />
        </Drawer>
      )}
    </>
  );
}

export function ContentIntegrationPanel({
  source,
  reload,
}: {
  source: ContentService;
  reload: () => void;
}) {
  const navigate = useNavigate();
  const [values, setValues] = useState(source.service.values ?? {});
  const [busy, setBusy] = useState(false);
  const dirty = JSON.stringify(values) !== JSON.stringify(source.service.values ?? {});
  const locked = Object.keys(source.service.locks ?? {}).length > 0;

  async function perform(action: () => Promise<void>) {
    setBusy(true);
    try {
      await action();
      reload();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  }

  return (
    <IntegrationTab
      id={source.id}
      name={source.name}
      logo={<SourceIcon source={source} size={40} />}
      enabled={source.enabled}
      statusLabel={statusLabel(source)}
      statusVariant={statusVariant(source)}
      toggleHelp={source.service.locks?.enabled}
      disabled={busy || !!source.service.locks?.enabled}
      onToggle={(enabled) => void perform(() => update(source, { enabled }))}
      test={
        source.service.testRoute ? (
          <Button
            variant="outline"
            disabled={busy}
            onClick={() =>
              void perform(async () => {
                const result = await apiFetch<{ ok: boolean }>(`${endpoint(source)}/test`, {
                  method: "POST",
                });
                if (result.ok) toast.success(t("Connection works"));
                else toast.error(t("Connection test failed"));
              })
            }
          >
            {t("Test connection")}
          </Button>
        ) : undefined
      }
    >
      {source.service.role === "catalog" && (
        <SettingsSection title={t("Catalogue")}>
          <p>{source.service.description}</p>
          {source.itemCount !== undefined && (
            <p>{t("{count} titles", { count: formatNumber(source.itemCount) })}</p>
          )}
          {source.service.lastSync && (
            <p>{t("Last synced {when}", { when: relativeTime(source.service.lastSync) })}</p>
          )}
          {source.libraries.map((library) => (
            <Link
              key={library.id}
              to={`/libraries/${library.id}`}
              className="text-primary hover:underline"
            >
              {library.name}
            </Link>
          ))}
        </SettingsSection>
      )}
      <ServiceFields source={source} values={values} onChange={setValues} />
      {dirty && (
        <Button
          disabled={busy}
          onClick={() =>
            void perform(async () => {
              await update(source, { settings: editableValues(source, values) });
              // Drop typed credentials as soon as the server has accepted them.
              const secretKeys = new Set(
                (source.service.fields ?? [])
                  .filter((field) => field.kind === "secret")
                  .map((field) => field.key),
              );
              setValues((current) =>
                Object.fromEntries(
                  Object.entries(current).map(([key, value]) => [
                    key,
                    secretKeys.has(key) && value ? "Saved" : value,
                  ]),
                ),
              );
            })
          }
        >
          {t("Save settings")}
        </Button>
      )}
      <Button
        variant="outline"
        disabled={busy || locked}
        onClick={() =>
          void perform(async () => {
            if (
              !(await confirmDialog({
                title: t("Delete integration settings?"),
                message: t("This turns the integration off and removes its saved settings."),
                confirmLabel: t("Delete"),
              }))
            )
              return;
            await apiFetch(endpoint(source), { method: "DELETE" });
            navigate("/services/overview");
          })
        }
      >
        {t("Delete")}
      </Button>
    </IntegrationTab>
  );
}
