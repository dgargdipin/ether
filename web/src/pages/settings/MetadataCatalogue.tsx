import { useAppOptional } from "../../app-context";
import { Badge } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../components/Drawer";
import { secretConfigured } from "../../components/IntegrationAccount";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationTab } from "../../components/IntegrationTab";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { IntegrationMark } from "../../components/integration-brands";
import { MetadataKeyFields } from "../../components/MetadataKeyFields";
import type { TestState } from "../../components/fields";
import { t } from "../../i18n";
import {
  builtinMetadataSources,
  type BuiltinMetadataSource,
  type MetadataEndpointOverride,
} from "../../lib/metadataSources";

export function MetadataCatalogue({
  source,
  identity,
  storedKey,
  bundled,
  hasDefault = false,
  fromEnvironment = false,
  customEndpoint,
  enabled,
  onSetEnabled,
  locked,
  onSave,
  manage = false,
}: {
  source: BuiltinMetadataSource;
  identity: { id: string; name: string };
  storedKey: string;
  bundled: boolean;
  hasDefault?: boolean;
  /** The environment supplies and locks the key. */
  fromEnvironment?: boolean;
  /** Environment base URL override, when active. */
  customEndpoint?: MetadataEndpointOverride;
  enabled: boolean;
  onSetEnabled: (enabled: boolean) => Promise<void>;
  locked: boolean;
  onSave: (key: string) => Promise<void>;
  manage?: boolean;
}) {
  const [key, setKey] = useState<string | null>(null);
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [saving, setSaving] = useState(false);
  const [saveFailed, setSaveFailed] = useState(false);
  const provider = builtinMetadataSources[source];
  const policyLocks = useAppOptional()?.boot.locked;
  const keyFixed = policyLocks?.includes(`catalog.${provider.key}`);
  const switchFixed = policyLocks?.includes(
    source === "tvdb" ? "catalog.tvdbDisabled" : "catalog.tmdbDisabled",
  );
  const ready = bundled || fromEnvironment || secretConfigured(storedKey);
  const effectiveKey = key ?? storedKey;
  const allowEmptyTest = (bundled && enabled) || fromEnvironment;
  const busy = saving || test.status === "running";
  const switchLocked =
    locked || switchFixed || (source === "tvdb" && (fromEnvironment || hasDefault));
  const actionLabel = enabled
    ? t("Manage {app}", { app: provider.name })
    : t("Set up {app}", { app: provider.name });

  function openDrawer() {
    setKey(storedKey);
    setTest({ status: "idle" });
    setSaveFailed(false);
  }

  async function save() {
    if (key === null) return;
    setSaving(true);
    setSaveFailed(false);
    try {
      await onSave(key.trim());
      setKey(null);
    } catch {
      setSaveFailed(true);
    } finally {
      setSaving(false);
    }
  }

  async function toggle(next: boolean) {
    if (next && !ready) {
      if (keyFixed) return;
      openDrawer();
      return;
    }
    setSaving(true);
    setSaveFailed(false);
    try {
      await onSetEnabled(next);
    } catch {
      setSaveFailed(true);
    } finally {
      setSaving(false);
    }
  }

  async function runTest() {
    if (!allowEmptyTest && !effectiveKey.trim()) return;
    setTest({ status: "running" });
    const failed: TestState = { status: "fail", message: t("Could not verify the API key.") };
    try {
      const result = await provider.test(fromEnvironment ? "" : effectiveKey.trim());
      setTest(result.ok ? { status: "ok", durationMs: result.durationMs } : failed);
    } catch {
      setTest(failed);
    }
  }

  const endpointNote = customEndpoint ? (
    <p className="[overflow-wrap:anywhere] text-xs text-fg-muted">
      {t("Using custom endpoint ({variable}): {url}", {
        variable: customEndpoint.variable,
        url: customEndpoint.url,
      })}
    </p>
  ) : null;

  const fields = (
    <>
      {fromEnvironment ? (
        <p className="mb-3 text-sm text-fg-muted">
          {t(
            "Set by the {name} environment variable, which takes precedence over a key saved here.",
            { name: provider.environment },
          )}
        </p>
      ) : keyFixed ? (
        <p className="mb-3 text-sm text-fg-muted">{t("Fixed by operator policy")}</p>
      ) : bundled ? (
        <div className="mb-3 flex flex-wrap items-center gap-2">
          <Badge variant="secondary">{t("Built in")}</Badge>
          <p className="text-sm text-fg-muted">{t("Use your own key")}</p>
        </div>
      ) : null}
      {customEndpoint ? <div className="mb-3">{endpointNote}</div> : null}
      <MetadataKeyFields
        source={source}
        value={effectiveKey}
        test={test}
        disabled={locked || saving}
        readOnly={fromEnvironment || keyFixed}
        allowEmptyTest={allowEmptyTest}
        onChange={(value) => {
          setKey(value);
          setTest({ status: "idle" });
        }}
        onTest={() => void runTest()}
      />
      {source === "tvdb" && enabled && !fromEnvironment && !hasDefault && !effectiveKey.trim() ? (
        <p className="mt-3 text-sm text-fg-muted">
          {t("Saving an empty key disconnects this source.")}
        </p>
      ) : null}
      {saveFailed ? (
        <p role="alert" className="mt-3 text-danger">
          {t("Couldn't save the change")}
        </p>
      ) : null}
    </>
  );

  if (manage) {
    return (
      <IntegrationTab
        id={source}
        name={provider.name}
        enabled={enabled}
        ready={ready}
        onToggle={(next) => void toggle(next)}
        disabled={switchLocked || busy}
      >
        <div className="rounded-xl border border-border bg-surface p-5">
          {fields}
          {key !== null && key !== storedKey && !keyFixed && !fromEnvironment ? (
            <IntegrationSetupFooter
              disabled={locked || busy}
              saveLabel={t("Save")}
              onCancel={() => setKey(null)}
              onSave={() => void save()}
            />
          ) : null}
        </div>
      </IntegrationTab>
    );
  }
  return (
    <>
      <IntegrationAppCard
        identity={identity}
        logo={<IntegrationMark id={source} />}
        description={provider.description()}
        enabled={enabled}
        onToggle={(next) => void toggle(next)}
        disabled={switchLocked}
        busy={busy}
        status={
          <Badge variant={enabled ? (ready ? "success" : "warning") : "secondary"}>
            {enabled
              ? source === "tvdb" && bundled
                ? t("Built in")
                : ready
                  ? t("On")
                  : t("Needs an API key")
              : t("Off")}
          </Badge>
        }
        configureLabel={actionLabel}
        configureHref={enabled ? `/services/${source}` : undefined}
        onConfigure={() => void toggle(true)}
        configureDisabled={switchLocked || (!ready && keyFixed)}
        details={
          (saveFailed && key === null) || endpointNote ? (
            <div className="space-y-1">
              {endpointNote}
              {saveFailed && key === null ? (
                <p role="alert" className="text-danger">
                  {t("Couldn't save the change")}
                </p>
              ) : null}
            </div>
          ) : null
        }
      />
      {key !== null ? (
        <Drawer
          open
          title={actionLabel}
          description={
            !enabled ? t("Save and enable turns this on. Cancel leaves it off.") : undefined
          }
          onClose={() => {
            if (!busy) setKey(null);
          }}
          footer={
            <IntegrationSetupFooter
              disabled={busy}
              saveDisabled={
                locked ||
                keyFixed ||
                (!enabled && switchFixed) ||
                fromEnvironment ||
                (enabled ? key.trim() === storedKey : !bundled && !key.trim())
              }
              saveLabel={enabled ? t("Save") : undefined}
              onCancel={() => setKey(null)}
              onSave={() => void save()}
            />
          }
        >
          {fields}
        </Drawer>
      ) : null}
    </>
  );
}
