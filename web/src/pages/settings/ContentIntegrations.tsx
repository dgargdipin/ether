import { Badge, Button, SettingsSection, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { useState, type ReactNode } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationGroup } from "../../components/IntegrationGroup";
import { IntegrationTab } from "../../components/IntegrationTab";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { formatNumber, relativeTime } from "../../lib/format";
import { SourceIcon } from "../libraries/CatalogueSources";
import type { CatalogueSource, ContentIntegration } from "../libraries/api";
import { usePluginOptions } from "../plugins/options";
import { toFieldDef, type RawField } from "../plugins/types";
import { SchemaGroups, type FieldDef } from "./SchemaForm";

export interface ContentServiceKind {
  key: string;
  label: string;
  itemCount?: number;
}

export type ContentService = CatalogueSource & {
  service: ContentIntegration;
  kinds?: ContentServiceKind[];
};
export const contentServiceTab = (id: string) => `content-${id.replaceAll(":", "~")}`;

function mergeHealth(a: string, b: string): string {
  if (a === "error" || b === "error") return "error";
  if (a === "loading" || b === "loading") return "loading";
  if (a === "ok" || b === "ok") return "ok";
  return a || b;
}

/**
 * Collapse per-kind catalogue entries into one integration per pluginId:key,
 * and fold any remaining uncovered media kinds of a single-integration plugin
 * into that integration's card so one source never splits into two cards.
 */
export function groupContentIntegrations(sources: CatalogueSource[]): {
  displayedContentServices: ContentService[];
  plainPluginSources: CatalogueSource[];
} {
  const contentServices = sources.filter((source): source is ContentService => !!source.service);
  const catalogGroups = new Map<string, ContentService[]>();
  const catalogKeysByPlugin = new Map<string, Set<string>>();
  const coveredPluginKinds = new Set<string>();

  for (const source of contentServices) {
    if (source.service.role !== "catalog") continue;
    const providerKey = `${source.pluginId ?? ""}:${source.service.key}`;
    const list = catalogGroups.get(providerKey);
    if (list) list.push(source);
    else catalogGroups.set(providerKey, [source]);
    if (source.pluginId) {
      let keys = catalogKeysByPlugin.get(source.pluginId);
      if (!keys) {
        keys = new Set();
        catalogKeysByPlugin.set(source.pluginId, keys);
      }
      keys.add(source.service.key);
      if (source.kindKey) coveredPluginKinds.add(`${source.pluginId}:${source.kindKey}`);
    }
  }

  const foldedPlainIds = new Set<string>();
  const mergedCatalog: ContentService[] = [];

  for (const entries of catalogGroups.values()) {
    const first = entries[0]!;
    const pluginId = first.pluginId;
    const uncovered =
      pluginId && catalogKeysByPlugin.get(pluginId)?.size === 1
        ? sources.filter(
            (s) =>
              s.group === "plugin" &&
              s.pluginId === pluginId &&
              !s.service &&
              !(s.kindKey && coveredPluginKinds.has(`${pluginId}:${s.kindKey}`)),
          )
        : [];
    for (const u of uncovered) foldedPlainIds.add(u.id);

    const serviceSynced =
      Boolean(first.service.lastSync) ||
      entries.some((e) => e.health === "ok" || e.itemCount !== undefined);

    const kindsByKey = new Map<string, ContentServiceKind>();
    for (const entry of entries) {
      const key = entry.kindKey ?? entry.id;
      if (!kindsByKey.has(key)) {
        kindsByKey.set(key, {
          key,
          label: entry.kindLabel ?? entry.name,
          itemCount: entry.itemCount,
        });
      }
    }
    for (const u of uncovered) {
      const key = u.kindKey ?? u.id;
      if (!kindsByKey.has(key)) {
        const itemCount =
          u.itemCount !== undefined && (u.itemCount > 0 || u.health === "ok" || serviceSynced)
            ? u.itemCount
            : undefined;
        kindsByKey.set(key, {
          key,
          label: u.kindLabel ?? u.name,
          itemCount,
        });
      }
    }
    const kinds = [...kindsByKey.values()];
    const countedKinds = kinds.filter((k) => k.itemCount !== undefined);
    const itemCount =
      countedKinds.length > 0
        ? countedKinds.reduce((sum, k) => sum + k.itemCount!, 0)
        : first.service.itemCount;

    const librariesById = new Map<number, { id: number; name: string }>();
    for (const item of [...entries, ...uncovered]) {
      for (const lib of item.libraries) {
        if (!librariesById.has(lib.id)) librariesById.set(lib.id, lib);
      }
    }

    const mediaTypes = [...new Set([...entries, ...uncovered].flatMap((item) => item.mediaTypes))];

    let health = first.health;
    for (const entry of entries.slice(1)) health = mergeHealth(health, entry.health);
    for (const u of uncovered) {
      if (u.health === "error") health = mergeHealth(health, "error");
    }

    mergedCatalog.push({
      ...first,
      logo: entries.find((e) => e.logo)?.logo ?? uncovered.find((u) => u.logo)?.logo ?? first.logo,
      mediaTypes,
      health,
      itemCount,
      libraries: [...librariesById.values()],
      kinds,
    });
  }

  const otherServicesByProvider = new Map<string, ContentService>();
  for (const source of contentServices) {
    if (source.service.role === "catalog") continue;
    const key = `${source.pluginId ?? ""}:${source.service.key}`;
    if (!otherServicesByProvider.has(key)) otherServicesByProvider.set(key, source);
  }

  const plainPluginSources = sources.filter(
    (source) =>
      Boolean(source.pluginId) &&
      !source.service &&
      !foldedPlainIds.has(source.id) &&
      !(
        source.group === "plugin" &&
        source.kindKey &&
        coveredPluginKinds.has(`${source.pluginId}:${source.kindKey}`)
      ),
  );

  return {
    displayedContentServices: [...mergedCatalog, ...otherServicesByProvider.values()],
    plainPluginSources,
  };
}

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

type SetupOptions = Record<string, { value: string; label: string }[]>;

function hasSetupOptions(source: ContentService) {
  return Boolean(
    source.service.testRoute && source.service.fields?.some((field) => field.optionsFrom),
  );
}

async function testSetup(source: ContentService) {
  const result = await apiFetch<{ ok: boolean; options?: SetupOptions }>(
    `${endpoint(source)}/test`,
    {
      method: "POST",
    },
  );
  if (result.ok) toast.success(t("Connection works"));
  else toast.error(t("Connection test failed"));
  return result.options ?? {};
}

function ServiceFields({
  source,
  values,
  onChange,
  options,
}: {
  source: ContentService;
  options?: SetupOptions;
  values: Record<string, unknown>;
  onChange: (values: Record<string, unknown>) => void;
}) {
  const searchOptions = usePluginOptions(source.pluginId ?? "");
  // Plugins describe these fields in their settings schema (title,
  // description, enum), the same shape the Plugins page reads.
  const fields = (source.service.fields ?? []).flatMap((field) => {
    const def = toFieldDef(
      {
        ...(field as RawField),
        options:
          (field.optionsFrom ? options?.[String(field.optionsFrom)] : undefined) ??
          (field as RawField).options,
        kind: field.kind === "switch" ? "bool" : (field.kind as string | undefined),
      },
      {},
      null,
      values[String(field.key)],
    );
    if (!def) return [];
    const lockedDef: FieldDef = {
      ...def,
      environmentLock: source.service.locks?.[String(field.key)],
    };
    return [
      lockedDef.kind === "text" || lockedDef.kind === "secret"
        ? { ...lockedDef, wide: false }
        : lockedDef,
    ];
  });
  if (!fields.length) return null;
  return (
    <SchemaGroups
      key={JSON.stringify(source.service.values)}
      groups={[{ id: "integration", title: t("Settings"), fields }]}
      value={values}
      onChange={onChange}
      prefix=""
      errors={{}}
      loadOptions={source.pluginId ? searchOptions : undefined}
      searchOptions={source.pluginId ? searchOptions : undefined}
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
  const [options, setOptions] = useState<SetupOptions>({});

  const openSetup = (source: ContentService) => {
    setValues(source.service.values ?? {});
    setOptions({});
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
  async function loadSetupChoices(source: ContentService) {
    setBusy(source.id);
    try {
      await update(source, { enabled: false, settings: editableValues(source, values) });
      setValues((current) => maskSavedSecrets(source, current));
      setOptions(await testSetup(source));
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
          <ServiceFields source={setup} values={values} onChange={setValues} options={options} />
          {hasSetupOptions(setup) && (
            <Button
              variant="outline"
              disabled={!!busy || setup.service.requiredFields?.some((key) => !values[key])}
              onClick={() => void loadSetupChoices(setup)}
            >
              {t("Test connection")}
            </Button>
          )}
        </Drawer>
      )}
    </>
  );
}

function maskSavedSecrets(source: ContentService, values: Record<string, unknown>) {
  const secretKeys = new Set(
    (source.service.fields ?? [])
      .filter((field) => field.kind === "secret")
      .map((field) => field.key),
  );
  return Object.fromEntries(
    Object.entries(values).map(([key, value]) => [
      key,
      secretKeys.has(key) && value ? "Saved" : value,
    ]),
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
  const [options, setOptions] = useState<SetupOptions>({});
  const dirty = JSON.stringify(values) !== JSON.stringify(source.service.values ?? {});
  const locked = Object.keys(source.service.locks ?? {}).length > 0;
  const countedKinds = (source.kinds ?? []).filter((kind) => kind.itemCount !== undefined);
  const kindBreakdown =
    (source.kinds?.length ?? 0) > 1 && countedKinds.length > 0
      ? countedKinds.map((kind) => `${kind.label}: ${formatNumber(kind.itemCount!)}`).join(" · ")
      : undefined;
  const hasCatalogueRows =
    source.itemCount !== undefined ||
    Boolean(source.service.lastSync) ||
    source.libraries.length > 0;

  async function perform(action: () => Promise<void>, reloadAfter = true) {
    setBusy(true);
    try {
      await action();
      if (reloadAfter) reload();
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
      description={source.service.description}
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
            onClick={() => {
              const saveForChoices = hasSetupOptions(source) && dirty;
              // Reloading changed settings remounts this panel and drops the new choices.
              void perform(async () => {
                if (saveForChoices) {
                  await update(source, { settings: editableValues(source, values) });
                  setValues((current) => maskSavedSecrets(source, current));
                }
                setOptions(await testSetup(source));
              }, !saveForChoices);
            }}
          >
            {t("Test connection")}
          </Button>
        ) : undefined
      }
    >
      {source.service.role === "catalog" && (
        <SettingsSection
          title={t("Catalogue")}
          className={!hasCatalogueRows ? "[&>div:first-child]:border-b-0" : undefined}
        >
          {source.itemCount !== undefined && (
            <SettingsRow
              title={t("Titles")}
              description={kindBreakdown}
              control={
                <span className="text-sm text-fg-muted tabular-nums">
                  {formatNumber(source.itemCount)}
                </span>
              }
            />
          )}
          {source.service.lastSync && (
            <SettingsRow
              title={t("Last synced")}
              control={
                <span className="text-sm text-fg-muted">
                  {relativeTime(source.service.lastSync)}
                </span>
              }
            />
          )}
          {source.libraries.length > 0 && (
            <SettingsRow
              title={source.libraries.length === 1 ? t("Library") : t("Libraries")}
              control={
                <div className="flex flex-wrap items-center justify-end gap-x-3 gap-y-1 text-sm">
                  {source.libraries.map((library) => (
                    <Link
                      key={library.id}
                      to={`/libraries/${library.id}`}
                      className="text-primary hover:underline"
                    >
                      {library.name}
                    </Link>
                  ))}
                </div>
              }
            />
          )}
        </SettingsSection>
      )}
      <ServiceFields source={source} values={values} onChange={setValues} options={options} />
      {dirty && (
        <Button
          disabled={busy}
          onClick={() =>
            void perform(async () => {
              await update(source, { settings: editableValues(source, values) });
              setValues((current) => maskSavedSecrets(source, current));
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
