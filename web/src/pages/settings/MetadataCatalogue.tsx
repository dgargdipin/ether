import { useAppOptional } from "../../app-context";
import { Badge, SettingsSection } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../components/Drawer";
import { secretConfigured } from "../../components/IntegrationAccount";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationTab } from "../../components/IntegrationTab";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { IntegrationMark } from "../../components/integration-brands";
import { MetadataKeyFields } from "../../components/MetadataKeyFields";
import type { TestState } from "../../components/fields";
import { t, tx } from "../../i18n";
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
  builtInAvailable = false,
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
  /** This build carries a key, so a cleared key falls back to it (TheTVDB). */
  builtInAvailable?: boolean;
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
    source === "tvdb"
      ? "catalog.tvdbDisabled"
      : source === "fanart"
        ? "catalog.fanartDisabled"
        : "catalog.tmdbDisabled",
  );
  const ready = bundled || fromEnvironment || secretConfigured(storedKey);
  const effectiveKey = key ?? storedKey;
  const allowEmptyTest = (bundled && enabled) || fromEnvironment;
  const busy = saving || test.status === "running";
  const switchLocked =
    locked ||
    switchFixed ||
    (source === "tvdb" && (fromEnvironment || hasDefault)) ||
    (source === "fanart" && fromEnvironment);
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

  const keyDescription = fromEnvironment
    ? t("Set by the {name} environment variable, which takes precedence over a key saved here.", {
        name: provider.environment,
      })
    : keyFixed
      ? t("Fixed by operator policy")
      : bundled || builtInAvailable
        ? t("Ether includes a key. You can use your own.")
        : t("Use your own key");
  const emptyKeyDisconnects =
    ((source === "tvdb" && !hasDefault && !builtInAvailable) || source === "fanart") &&
    enabled &&
    !fromEnvironment &&
    !effectiveKey.trim();
  const fields = (
    <>
      {!manage && <p className="mb-3 text-sm text-fg-muted">{keyDescription}</p>}
      {!manage && endpointNote && <div className="mb-3">{endpointNote}</div>}
      <MetadataKeyFields
        rowDescription={
          manage ? (
            <div className="space-y-1">
              <p>{keyDescription}</p>
              {endpointNote}
              {emptyKeyDisconnects && <p>{t("Saving an empty key disconnects this source.")}</p>}
              {saveFailed && (
                <p role="alert" className="text-danger">
                  {t("Couldn't save the change")}
                </p>
              )}
            </div>
          ) : undefined
        }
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
      {!manage && emptyKeyDisconnects ? (
        <p className="mt-3 text-sm text-fg-muted">
          {t("Saving an empty key disconnects this source.")}
        </p>
      ) : null}
      {!manage && saveFailed ? (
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
        attribution={<MetadataAttribution source={source} />}
        onToggle={(next) => void toggle(next)}
        disabled={switchLocked || busy}
      >
        <SettingsSection
          title={t("API key")}
          footer={
            key !== null && key !== storedKey && !keyFixed && !fromEnvironment ? (
              <IntegrationSetupFooter
                disabled={locked || busy}
                saveLabel={t("Save")}
                onCancel={() => setKey(null)}
                onSave={() => void save()}
              />
            ) : null
          }
        >
          {fields}
        </SettingsSection>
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

const attributionLink = (href: string, name: string) => (
  <a className="underline" href={href} target="_blank" rel="noreferrer">
    {name}
  </a>
);

/** The credit each source's terms ask for, on the source's own page beside its logo. */
export function MetadataAttribution({ source }: { source: BuiltinMetadataSource }) {
  return (
    <p className="text-xs text-fg-muted">
      {source === "tmdb"
        ? tx("This product uses the {tmdb} API but is not endorsed or certified by TMDB.", {
            tmdb: attributionLink("https://www.themoviedb.org", "TMDB"),
          })
        : source === "tvdb"
          ? tx(
              "Metadata provided by {tvdb}. Please consider adding missing information or subscribing.",
              {
                tvdb: attributionLink("https://thetvdb.com/subscribe", "TheTVDB"),
              },
            )
          : tx("Artwork provided by {fanart}.", {
              fanart: attributionLink("https://fanart.tv", "Fanart.tv"),
            })}
    </p>
  );
}
