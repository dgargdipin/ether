import { useAppOptional } from "../../app-context";
import { useState } from "react";
import { MetadataKeyFields } from "../../components/MetadataKeyFields";
import type { TestState } from "../../components/fields";
import { builtinMetadataSources, type MetadataEndpointOverride } from "../../lib/metadataSources";
import { Button, SettingsSection } from "@braedonsaunders/appkit-ui";
import { MoreOptions } from "../../components/ConfigSection";
import { Segmented } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch, ApiError } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import { CATALOG } from "./schema";
import { SchemaField, type FieldGroup } from "./SchemaForm";
import { CatalogPickers, isCatalogPicker } from "../libraries/browser/CatalogPickers";
import { UpcomingEpisodeSettings } from "../libraries/browser/HomeReleaseSettings";
import "../libraries/browser/catalog.css";
type Obj = Record<string, unknown>;
function briefGroup(g: FieldGroup): FieldGroup {
  return {
    ...g,
    description: undefined,
    fields: g.fields.map((f) =>
      "help" in f && typeof f.help === "string" && f.help.length > 90
        ? { ...f, help: undefined }
        : f,
    ),
  };
}

/** Off / Some / Most for catalog.minPopularity + catalog.minVotes. Some is the default. */
const OBSCURE_PRESETS = {
  off: { minPopularity: 0, minVotes: 0 },
  some: { minPopularity: 5, minVotes: 100 },
  most: { minPopularity: 15, minVotes: 500 },
} as const;
type ObscurePreset = keyof typeof OBSCURE_PRESETS;

function obscurePreset(draft: Obj): ObscurePreset | "custom" {
  const pop = Number(draft.minPopularity ?? 0);
  const votes = Number(draft.minVotes ?? 0);
  for (const [key, v] of Object.entries(OBSCURE_PRESETS))
    if (v.minPopularity === pop && v.minVotes === votes) return key as ObscurePreset;
  return "custom";
}

interface CatalogJobs {
  sync?: { running: boolean; titlesSeen: number; failed: boolean; finished: boolean };
  retier?: { pending: boolean; running: boolean; planned: boolean; scanned: number; total: number };
}

function ObscureTitles({
  draft,
  onChange,
  progress,
  onResume,
  disabled,
}: {
  draft: Obj;
  onChange: (next: Obj) => void;
  progress?: CatalogJobs["retier"];
  onResume: () => void;
  disabled: boolean;
}) {
  const preset = obscurePreset(draft);
  return (
    <SettingsRow
      setting="hide-obscure-titles"
      title={t("Hide obscure titles")}
      description={
        <div className="space-y-1">
          <p>
            {t(
              "Hidden titles are still found by search. Lowering the bar fills in the library over time.",
            )}
          </p>
          {preset === "custom" && <p>{t("Custom limits are set under More options.")}</p>}
          {progress?.running ? (
            <p role="status">
              {progress.planned
                ? t("Applying… {scanned} of {total}", {
                    scanned: formatNumber(progress.scanned, 0),
                    total: formatNumber(progress.total, 0),
                  })
                : t("Preparing…")}
            </p>
          ) : progress?.pending ? (
            <Button variant="outline" size="sm" onClick={onResume} disabled={disabled}>
              {t("Resume applying browse limits")}
            </Button>
          ) : null}
        </div>
      }
      control={
        <Segmented
          ariaLabel={t("Hide obscure titles")}
          value={preset === "custom" ? "" : preset}
          onChange={(v) => onChange({ ...draft, ...OBSCURE_PRESETS[v as ObscurePreset] })}
          options={[
            { value: "off", label: t("Off") },
            { value: "some", label: t("Some") },
            { value: "most", label: t("Most") },
          ]}
        />
      }
    />
  );
}

export function TmdbCatalogueSettings({
  draft,
  onChange,
  errors,
  bundled,
  fromEnvironment = false,
  customEndpoint,
  disabled,
  active,
  configured,
}: {
  draft: Obj;
  onChange: (value: Obj) => void;
  errors: Record<string, string>;
  bundled: boolean;
  /** The key comes from ETHER_TMDB_API_KEY and overrides the saved key. */
  fromEnvironment?: boolean;
  /** Environment base URL override, when active. */
  customEndpoint?: MetadataEndpointOverride;
  disabled: boolean;
  active: boolean;
  configured: boolean;
}) {
  const keyFixed = useAppOptional()?.boot.locked?.includes("catalog.tmdbKey");
  const jobs = useAsync(
    async (signal) => {
      if (!active) return undefined;
      const res = await apiFetch<{ value: CatalogJobs | null }>("/status/catalog-jobs", { signal });
      return res.value ?? undefined;
    },
    [active],
  );
  useInterval(() => void jobs.reload(), active ? 2500 : null);
  const [starting, setStarting] = useState<"sync" | "retier" | null>(null);
  const [failed, setFailed] = useState<"sync" | "retier" | "running" | null>(null);
  const sync = jobs.data?.sync;
  const start = async (job: "sync" | "retier") => {
    setStarting(job);
    setFailed(null);
    try {
      await apiFetch(`/catalog/${job}`, { method: "POST" });
    } catch (e) {
      setFailed(e instanceof ApiError && e.code === "catalog_sync_running" ? "running" : job);
    } finally {
      await jobs.reload();
      setStarting(null);
    }
  };
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const key = String(draft.tmdbKey ?? "");
  const groups = [...CATALOG, UpcomingEpisodeSettings].map(briefGroup);
  return (
    <div className="min-w-0 space-y-5">
      <SettingsSection title={t("API key")}>
        {fromEnvironment ? (
          <p className="text-sm text-fg-muted">
            {t(
              "Set by the {name} environment variable, which takes precedence over a key saved here.",
              { name: builtinMetadataSources.tmdb.environment },
            )}
          </p>
        ) : keyFixed ? (
          <p className="text-sm text-fg-muted">{t("Fixed by operator policy")}</p>
        ) : bundled ? (
          <p className="text-sm text-fg-muted">{t("Built in")}</p>
        ) : null}
        {customEndpoint ? (
          <p className="[overflow-wrap:anywhere] text-xs text-fg-muted">
            {t("Using custom endpoint ({variable}): {url}", {
              variable: customEndpoint.variable,
              url: customEndpoint.url,
            })}
          </p>
        ) : null}
        <MetadataKeyFields
          source="tmdb"
          value={key}
          test={test}
          disabled={disabled}
          readOnly={fromEnvironment || keyFixed}
          allowEmptyTest={bundled || fromEnvironment}
          onChange={(value) => {
            setTest({ status: "idle" });
            onChange({ ...draft, tmdbKey: value });
          }}
          onTest={async () => {
            setTest({ status: "running" });
            const failed: TestState = {
              status: "fail",
              message: t("Could not verify the API key."),
            };
            try {
              const r = await builtinMetadataSources.tmdb.test(fromEnvironment ? "" : key.trim());
              setTest(r.ok ? { status: "ok", durationMs: r.durationMs } : failed);
            } catch {
              setTest(failed);
            }
          }}
        />
      </SettingsSection>
      <SettingsSection title={t("Catalogue")}>
        <SettingsRow
          title={t("Full re-sync")}
          description={
            <div className="space-y-1">
              <p>{t("Refresh the entire TMDB catalogue.")}</p>
              {sync?.running ? (
                <p role="status">
                  {t("Syncing… {titles} titles checked", {
                    titles: formatNumber(sync.titlesSeen, 0),
                  })}
                </p>
              ) : failed === "running" ? (
                <p role="status">{t("A catalogue sync is already running.")}</p>
              ) : failed === "sync" || sync?.failed ? (
                <p role="alert" className="text-danger">
                  {t("Sync failed")}
                </p>
              ) : (
                sync?.finished && <p role="status">{t("Sync complete")}</p>
              )}
            </div>
          }
          control={
            <Button
              variant="outline"
              size="sm"
              onClick={() => void start("sync")}
              disabled={disabled || !configured || starting !== null || !!sync?.running}
            >
              {t("Full re-sync")}
            </Button>
          }
        />
      </SettingsSection>
      {groups.map((g, i) => (
        <SettingsSection key={g.id ?? i} title={g.title}>
          {g.id === "browsable" ? (
            <>
              <ObscureTitles
                draft={draft}
                onChange={onChange}
                progress={jobs.data?.retier}
                onResume={() => void start("retier")}
                disabled={disabled || starting !== null}
              />
              {failed === "retier" && (
                <p role="alert" className="text-sm text-danger">
                  {t("Could not resume applying browse limits.")}
                </p>
              )}
            </>
          ) : null}
          {g.fields.map((f, j) =>
            f.kind === "group" || isCatalogPicker(f.key) ? null : (
              <SchemaField
                key={`${f.key}-${j}`}
                def={f}
                value={draft[f.key]}
                path={`catalog.${f.key}`}
                errors={errors}
                onChange={(v) => onChange({ ...draft, [f.key]: v })}
              />
            ),
          )}
          {g.fields.some((f) => isCatalogPicker(f.key)) ? (
            <CatalogPickers
              language={draft.language}
              region={draft.region}
              refreshInterval={draft.refreshInterval}
              onChange={(key, value) => onChange({ ...draft, [key]: value })}
            />
          ) : null}
          {g.more?.length ? (
            <MoreOptions
              setting={g.id}
              label={t("More options: {title}", { title: g.title ?? "" })}
            >
              {g.more.map((f, j) => (
                <SchemaField
                  key={`more-${f.key}-${j}`}
                  def={f}
                  value={draft[f.key]}
                  path={`catalog.${f.key}`}
                  errors={errors}
                  onChange={(v) => onChange({ ...draft, [f.key]: v })}
                />
              ))}
            </MoreOptions>
          ) : null}
        </SettingsSection>
      ))}
    </div>
  );
}
