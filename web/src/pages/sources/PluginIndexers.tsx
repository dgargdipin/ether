import { PluginConnections } from "../../components/ProxyRules";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { ExternalLink, Puzzle } from "lucide-react";
import { Link } from "react-router-dom";
import { TestButton, type TestState } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import type { Indexer, IndexerOrder, PluginIndexerRow } from "../../lib/types";
import type { DragHandleProps } from "../../components/Sortable";
import { SourceCard } from "./cards";
import { RecordDrawer } from "./form";
import {
  abilityLabel,
  classBadgeLabel,
  limitsSummary,
  normalizeClass,
  type PluginRecord,
} from "./PluginSources";

/**
 * Sources › Indexers is one list: the owner's indexers and the release
 * sources installed plugins add, in the one order searches use. A plugin
 * row is the same card as a native row; a small Plugin badge says where it
 * comes from, and only the controls the plugin honours are offered.
 */
export type IndexerListRow =
  | { kind: "indexer"; id: string; ix: Indexer; index: number }
  | { kind: "plugin"; id: string; source: PluginIndexerRow };

/**
 * The rows in search order. The server's order is authoritative; until it
 * loads (or for an owner row saved since) owner rows follow by priority.
 */
export function mergeIndexerRows(
  indexers: Indexer[],
  order: IndexerOrder | null | undefined,
): IndexerListRow[] {
  const owner = new Map(
    indexers.map((ix, index) => [ix.id, { kind: "indexer" as const, id: ix.id, ix, index }]),
  );
  const plugins = new Map(
    (order?.plugins ?? []).map((source) => [
      source.id,
      { kind: "plugin" as const, id: source.id, source },
    ]),
  );
  const out: IndexerListRow[] = [];
  const seen = new Set<string>();
  for (const id of order?.order ?? []) {
    const row = owner.get(id) ?? plugins.get(id);
    if (row && !seen.has(id)) {
      seen.add(id);
      out.push(row);
    }
  }
  const rest = [...owner.values()]
    .filter((row) => !seen.has(row.id))
    .sort((a, b) => a.ix.priority - b.ix.priority || a.index - b.index);
  return [...out, ...rest];
}

/**
 * The priority a new owner indexer takes: after every row the owner has
 * placed, so it lands at the end of the list (plugin sources never
 * positioned stay after it, as they always were).
 */
export function nextIndexerPriority(
  indexers: Indexer[],
  order: IndexerOrder | null | undefined,
): number {
  let max = -1;
  for (const ix of indexers) max = Math.max(max, ix.priority);
  for (const p of order?.plugins ?? []) if (p.placed) max = Math.max(max, p.priority);
  return max + 1;
}

/** The source's type tag, as native rows show Newznab or Torznab. */
export function pluginSourceTypeLabel(source: PluginIndexerRow): string {
  const cls = normalizeClass(source.class);
  if (cls === "direct" && (source.abilities ?? []).includes("file")) return t("Local folders");
  return classBadgeLabel(cls);
}

/** Says where a row comes from without making it look foreign. */
export function PluginBadge({ name }: { name: string }) {
  return (
    <Badge
      variant="outline"
      className="gap-1 text-fg-muted"
      title={t("Added by the {name} plugin", { name })}
    >
      <Puzzle size={11} aria-hidden />
      {t("Plugin")}
    </Badge>
  );
}

/** Health worth showing beside a plugin row; a healthy plugin shows none, like native rows. */
export function PluginHealthBadge({ plugin }: { plugin?: PluginRecord }) {
  switch (plugin?.health ?? plugin?.state) {
    case "attention":
    case "faulted":
    case "error":
    case "Quarantined":
    case "quarantined":
      return <Badge variant="destructive">{t("Needs attention")}</Badge>;
    case "degraded":
    case "Degraded":
    case "backoff":
      return <Badge variant="warning">{t("Degraded")}</Badge>;
    default:
      return null;
  }
}

export function PluginIndexerCard({
  source,
  position,
  plugin,
  details,
  status,
  tested,
  order,
  handle,
  onEdit,
}: {
  source: PluginIndexerRow;
  position: number;
  plugin?: PluginRecord;
  /** Usage and live status, rendered exactly as for native rows. */
  details?: React.ReactNode;
  status?: React.ReactNode;
  tested?: { ok: boolean; message?: string };
  order: React.ReactNode;
  handle?: DragHandleProps;
  onEdit: () => void;
}) {
  const abilities = (source.abilities ?? []).map(abilityLabel);
  const lastError = plugin?.healthReason || plugin?.lastError;
  return (
    <SourceCard
      name={source.name}
      position={position}
      description={
        <div className="space-y-1">
          <p>
            {[
              position === 1 ? t("Searched first") : t("Priority {number}", { number: position }),
              ...abilities,
            ]
              .filter(Boolean)
              .join(" · ")}
          </p>
          {details}
        </div>
      }
      notice={tested?.ok ? (tested.message ?? null) : null}
      problem={tested && !tested.ok && tested.message ? tested.message : (lastError ?? null)}
      meta={
        <>
          <Badge variant="outline">{pluginSourceTypeLabel(source)}</Badge>
          <PluginBadge name={source.name} />
          {!source.enabled ? <Badge variant="secondary">{t("Disabled")}</Badge> : null}
          {source.enabled ? <PluginHealthBadge plugin={plugin} /> : null}
          {source.enabled ? status : null}
          {tested ? (
            <Badge variant={tested.ok ? "success" : "destructive"} title={tested.message}>
              {tested.ok ? t("Test passed") : t("Test failed")}
            </Badge>
          ) : null}
        </>
      }
      order={order}
      handle={handle}
      editLabel={t("Edit {name}", { name: source.name })}
      onEdit={onEdit}
    />
  );
}

/**
 * A plugin row's drawer: the native drawer with what the plugin honours.
 * Enabled switches the plugin's streams role (its other roles stay as they
 * are); address, keys, categories, limits and removal belong to the plugin
 * and are not offered here.
 */
export function PluginIndexerDrawer({
  source,
  enabled,
  onEnabledChange,
  plugin,
  usage,
  testState,
  onTest,
  saving,
  error,
  onSave,
  onClose,
}: {
  source: PluginIndexerRow | null;
  enabled: boolean;
  onEnabledChange: (enabled: boolean) => void;
  plugin?: PluginRecord;
  usage?: React.ReactNode;
  testState: TestState;
  onTest: () => void;
  saving: boolean;
  error: unknown;
  onSave: () => void;
  onClose: () => void;
}) {
  const limits = limitsSummary(source?.limits);
  const abilities = source?.abilities ?? [];
  return (
    <RecordDrawer
      open={source !== null}
      onClose={onClose}
      title={source?.name ?? ""}
      description={source ? `${pluginSourceTypeLabel(source)} · ${t("Plugin")}` : undefined}
      enabled={enabled}
      onEnabledChange={source?.pluginEnabled ? onEnabledChange : undefined}
      onSave={onSave}
      saving={saving}
      saveDisabled={!source || !source.pluginEnabled || enabled === source.enabled}
      saveLabel={t("Save indexer")}
      error={error}
      tools={source ? <TestButton state={testState} onTest={onTest} /> : null}
    >
      {source ? (
        <>
          {!source.pluginEnabled ? (
            <Alert variant="info" role="status">
              <AlertDescription>
                {t("The {name} plugin is turned off. Turn it on in Plugins to search it.", {
                  name: source.name,
                })}
              </AlertDescription>
            </Alert>
          ) : null}
          <SettingsSection title={t("Source")}>
            <SettingsRow
              setting="plugin-indexer-type"
              title={t("Type")}
              control={<Badge variant="outline">{pluginSourceTypeLabel(source)}</Badge>}
            />
            {abilities.length > 0 ? (
              <SettingsRow
                setting="plugin-indexer-abilities"
                title={t("Abilities")}
                control={
                  <div className="flex flex-wrap gap-1.5 sm:justify-end">
                    {abilities.map((ab) => (
                      <Badge key={ab} variant="outline">
                        {abilityLabel(ab)}
                      </Badge>
                    ))}
                  </div>
                }
              />
            ) : null}
            <SettingsRow
              setting="plugin-indexer-limits"
              title={t("Limits")}

              control={
                <span className="text-xs text-fg-muted">
                  {limits.length > 0 ? limits.join(" · ") : t("Automatic limits")}
                </span>
              }
            />
            {usage ? (
              <SettingsRow
                setting="plugin-indexer-requests"
                title={t("Requests")}
                control={usage}
              />
            ) : null}
          </SettingsSection>
          <SettingsSection title={t("Plugin")}>
            <SettingsRow
              setting="plugin-indexer-added-by"
              title={t("Added by")}
              control={
                <span className="text-sm text-fg">
                  {source.name}
                  {source.version ? (
                    <span className="text-fg-muted"> · {source.version}</span>
                  ) : null}
                </span>
              }
            />
            <SettingsRow
              setting="plugin-indexer-plugin-id"
              title={t("Plugin ID")}
              control={<span className="font-mono text-xs text-fg-muted">{source.plugin}</span>}
            />
            {plugin?.healthReason || plugin?.lastError ? (
              <SettingsRow
                setting="plugin-indexer-status"
                title={t("Status")}
                control={
                  <span className="text-xs text-danger">
                    {plugin.healthReason || plugin.lastError}
                  </span>
                }
              />
            ) : null}
            <SettingsRow
              setting="plugin-indexer-settings"
              title={t("Settings")}

              control={
                <Button asChild variant="outline" size="sm">
                  <Link to={`/plugins/installed?plugin=${encodeURIComponent(source.plugin)}`}>
                    <ExternalLink size={13} /> {t("Manage in Plugins")}
                  </Link>
                </Button>
              }
            />
          </SettingsSection>
          <PluginConnections pluginId={source.plugin} />
        </>
      ) : null}
    </RecordDrawer>
  );
}
