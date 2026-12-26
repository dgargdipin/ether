import { Button, Switch, toast } from "@braedonsaunders/appkit-ui";
import { ChevronDown } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { TestButton, type TestState } from "../../../components/fields";
import { Section } from "../../../components/layout";
import { useViewers } from "../../../components/pickers";
import { SaveBarHost, type DrawerSaveFooter } from "../../../components/SaveBar";
import { SettingsRow } from "../../../components/SettingsRow";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { ApiError, apiFetch, errorMessage } from "../../../lib/api";
import { SchemaGroups } from "../../settings/SchemaForm";
import {
  FolderGrantsPicker,
  LocalHostGrantsPicker,
  OperatorHostGrantsPicker,
  ViewerGrantsPicker,
} from "../PermissionSheet";
import { RuntimeLimitsEditor } from "../RuntimeLimitsEditor";
import { loadPluginStaticOptions, usePluginOptions } from "../options";
import { AddonSettings } from "./AddonSettings";
import { settingsQuarantineReason } from "./health";
import {
  buildGrantItems,
  mapApiFieldErrors,
  schemaToFieldGroups,
  type PluginDetail,
  type PluginGrants,
} from "../types";

/**
 * How the plugin is set up: its own settings, who and what it may use,
 * and, out of the way, auto-update, permissions and runtime limits.
 */
export function PluginSetup({
  detail,
  drawerFooter,
  onDetail,
  onChanged,
  onError,
}: {
  detail: PluginDetail;
  drawerFooter?: DrawerSaveFooter;
  /** Reload the plugin after a change made here. */
  onDetail: () => Promise<void>;
  onChanged: () => void;
  onError: (e: unknown) => void;
}) {
  const { viewers } = useViewers();
  const { locale } = useLocale();
  const [draft, setDraft] = useState<Record<string, unknown>>({});
  const [integrationSettingPresence, setIntegrationSettingPresence] = useState<
    Record<string, boolean>
  >({});
  const [schema, setSchema] = useState<Record<string, unknown>>({});
  const [options, setOptions] = useState<
    Record<string, { value: string; label: string; hint?: string }[]>
  >({});
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [loaded, setLoaded] = useState(false);
  const [saving, setSaving] = useState(false);
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [more, setMore] = useState(false);
  const id = detail.id;

  const load = useCallback(async () => {
    try {
      const res = await apiFetch<{
        settings: Record<string, unknown>;
        schema: Record<string, unknown>;
        integrationSettingPresence?: Record<string, boolean>;
      }>(`/plugins/${encodeURIComponent(id)}/settings?locale=${encodeURIComponent(locale)}`);
      setDraft(res.settings ?? {});
      setIntegrationSettingPresence(res.integrationSettingPresence ?? {});
      const sch = res.schema ?? {};
      setSchema(sch);
      setOptions(await loadPluginStaticOptions(id, sch, locale));
    } catch {
      // A plugin that cannot answer keeps an empty form.
    } finally {
      setLoaded(true);
    }
  }, [id, locale]);
  const searchOptions = usePluginOptions(id);
  useEffect(() => {
    setLoaded(false);
    setOptions({});
    setFieldErrors({});
    setTest({ status: "idle" });
    void load();
  }, [load]);

  const save = async () => {
    setSaving(true);
    setFieldErrors({});
    onError(null);
    try {
      await apiFetch(`/plugins/${encodeURIComponent(id)}/settings`, {
        method: "PUT",
        body: JSON.stringify({ settings: draft }),
      });
      toast.success(t("Settings saved"));
      await load();
      await onDetail();
      onChanged();
    } catch (e) {
      onError(e);
      if (e instanceof ApiError && e.fields)
        setFieldErrors(mapApiFieldErrors(e.fields, "settings"));
    } finally {
      setSaving(false);
    }
  };

  const runTest = async () => {
    setTest({ status: "running" });
    const started = Date.now();
    try {
      const res = await apiFetch<{ ok: boolean; message?: string }>(
        `/plugins/${encodeURIComponent(id)}/test`,
        { method: "POST" },
      );
      setTest(
        res.ok
          ? { status: "ok", durationMs: Date.now() - started, message: res.message }
          : { status: "fail", message: res.message || t("Test failed") },
      );
      await onDetail();
    } catch (e) {
      setTest({ status: "fail", message: errorMessage(e) });
      void onDetail();
    }
  };

  const updateGrants = async (next: PluginGrants) => {
    onError(null);
    try {
      await apiFetch(`/plugins/${encodeURIComponent(id)}/grants`, {
        method: "PUT",
        body: JSON.stringify(next),
      });
      await onDetail();
      toast.success(t("Access updated"));
      onChanged();
    } catch (e) {
      onError(e);
    }
  };

  const toggleAutoUpdate = async (next: boolean) => {
    try {
      await apiFetch(`/plugins/${encodeURIComponent(id)}/auto-update`, {
        method: "PUT",
        body: JSON.stringify({ autoUpdate: next }),
      });
      await onDetail();
      onChanged();
    } catch (e) {
      onError(e);
    }
  };

  const groups = schemaToFieldGroups(schema, draft, options, viewers);
  const hasSettings = groups.length > 0;
  const quarantined = detail.healthDetail.reason === settingsQuarantineReason;
  const saveButton = (
    <Button type="button" size="sm" disabled={saving} onClick={() => void save()}>
      {saving ? t("Saving…") : t("Save settings")}
    </Button>
  );
  const grants = detail.permissions.grants ?? {};
  const revoked = new Set(grants.revoked ?? []);
  const grantItems = buildGrantItems(detail).filter((g) => g.revocable);
  const access = detail.permissions.needsViewers || detail.permissions.needsFolders;
  const showOperatorHosts =
    detail.permissions.needsOperatorHosts || (grants.operatorHosts?.length ?? 0) > 0;
  const canReachLocalHosts = detail.manifest.ether?.runtime?.kind !== "data";
  const hasRuntime = Boolean(
    detail.manifest.ether?.runtime?.kind && detail.manifest.ether.runtime.kind !== "data",
  );
  // Plugins with lists have a list size the owner can change, even plain add-ons.
  const hasUploadRoutes = Boolean(
    detail.manifest.ether?.contributes?.frontendAdapters?.some(
      (adapter) => adapter.uploadPaths?.length,
    ),
  );
  const hasDurableStorage = detail.permissions.declared?.storage === "durable";
  const hasRuntimeLimits =
    hasRuntime || Boolean(detail.listItems) || hasUploadRoutes || hasDurableStorage;
  // Updates come from where the plugin was installed; Studio builds and
  // add-ons that always follow their link have nothing to auto-update.
  const updatable = detail.sourceKind !== "studio" && !detail.stremioOnly;

  const runtimeEditor = (
    <RuntimeLimitsEditor
      key={detail.id}
      plugin={detail.id}
      limits={detail.runtimeLimits}
      requested={detail.manifest.ether?.runtime?.limits}
      storedItems={detail.impact.items}
      maxItems={detail.impact.maxItems}
      listItems={detail.listItems}
      listsOnly={!hasRuntime}
      hasUploadRoutes={hasUploadRoutes}
      hasDurableStorage={hasDurableStorage}
      hasMediaKinds={Boolean(detail.manifest.ether?.contributes?.mediaKinds?.length)}
      flush
      onSaved={() => {
        void onDetail();
        onChanged();
      }}
    />
  );
  const content = (
    <div className="space-y-5">
      {detail.host ? (
        <AddonSettings
          detail={detail}
          showEmpty={loaded && !hasSettings}
          onSaved={() => {
            void onDetail();
            onChanged();
          }}
        />
      ) : null}
      {!loaded || (detail.host && !hasSettings && !quarantined) ? null : hasSettings ? (
        <SchemaGroups
          groups={groups}
          value={draft}
          conditionValues={{ ...draft, ...integrationSettingPresence }}
          onChange={setDraft}
          errors={fieldErrors}
          prefix="settings"
          searchOptions={searchOptions}
          footer={
            <div className="flex w-full flex-wrap items-center justify-between gap-2">
              {!quarantined && <TestButton state={test} onTest={() => void runTest()} />}
              {saveButton}
            </div>
          }
        />
      ) : quarantined ? (
        <Section title={t("Settings")} footer={saveButton}>
          {null}
        </Section>
      ) : (
        <Section
          title={t("Settings")}
          footer={<TestButton state={test} onTest={() => void runTest()} />}
        >
          <p className="text-sm text-fg-muted">{t("Nothing to set up. It works as installed.")}</p>
        </Section>
      )}

      {access || showOperatorHosts || canReachLocalHosts ? (
        <div className="space-y-4">
          {detail.permissions.needsViewers ? (
            <ViewerGrantsPicker
              value={grants.viewers ?? []}
              onChange={(v) => void updateGrants({ ...grants, viewers: v })}
            />
          ) : null}
          {detail.permissions.needsFolders ? (
            <FolderGrantsPicker
              value={grants.folders ?? []}
              onChange={(f) => void updateGrants({ ...grants, folders: f })}
            />
          ) : null}
          {showOperatorHosts ? (
            <OperatorHostGrantsPicker
              exact={
                detail.permissions.declared?.tcp?.destinations.includes("operator") &&
                !detail.permissions.declared?.network?.includes("operator")
              }
              value={grants.operatorHosts ?? []}
              pending={detail.pendingOperatorHosts ?? []}
              revokeOnly={!detail.permissions.needsOperatorHosts}
              onChange={(operatorHosts) => void updateGrants({ ...grants, operatorHosts })}
            />
          ) : null}
          {canReachLocalHosts ? (
            <LocalHostGrantsPicker
              value={grants.localHosts ?? []}
              blocked={detail.blockedLocalHosts ?? []}
              onChange={(localHosts) => void updateGrants({ ...grants, localHosts })}
            />
          ) : null}
        </div>
      ) : null}

      {updatable || grantItems.length || hasRuntimeLimits ? (
        <section className="overflow-hidden rounded-xl border border-border bg-surface">
          <button
            type="button"
            aria-expanded={more}
            onClick={() => setMore((m) => !m)}
            className="flex w-full items-center justify-between px-5 py-3.5 text-left text-sm font-medium text-fg hover:bg-surface-hover"
          >
            {t("More options")}
            <ChevronDown
              size={16}
              className={more ? "rotate-180 transition-transform" : "transition-transform"}
              aria-hidden
            />
          </button>
          {more ? (
            <div className="divide-y divide-border border-t border-border">
              {updatable ? (
                <SettingsRow
                  setting="plugin-auto-update"
                  title={<label htmlFor="plugin-auto-update">{t("Auto-update")}</label>}
                  description={t("Install new versions that ask for no new access.")}
                  control={
                    <Switch
                      id="plugin-auto-update"
                      checked={detail.autoUpdate}
                      onChange={(e) => void toggleAutoUpdate(e.currentTarget.checked)}
                      aria-label={t("Auto-update")}
                    />
                  }
                />
              ) : null}
              {grantItems.map((g) => {
                const allowed = !revoked.has(g.key);
                return (
                  <SettingsRow
                    key={g.key}
                    setting="plugin-permission"
                    title={g.label}
                    description={allowed ? undefined : t("Blocked. Calls that need this fail.")}
                    control={
                      <Switch
                        checked={allowed}
                        aria-label={t("Allow: {permission}", { permission: g.label })}
                        onChange={(e) => {
                          const next = new Set(revoked);
                          if (e.currentTarget.checked) next.delete(g.key);
                          else next.add(g.key);
                          void updateGrants({ ...grants, revoked: [...next] });
                        }}
                      />
                    }
                  />
                );
              })}
              {hasRuntimeLimits ? (
                drawerFooter ? (
                  runtimeEditor
                ) : (
                  <SaveBarHost>{runtimeEditor}</SaveBarHost>
                )
              ) : null}
            </div>
          ) : null}
        </section>
      ) : null}
    </div>
  );
  return drawerFooter ? <SaveBarHost drawerFooter={drawerFooter}>{content}</SaveBarHost> : content;
}
