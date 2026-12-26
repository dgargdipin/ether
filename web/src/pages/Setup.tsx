import { restoreApi, type RestoreState } from "../lib/ops";
import { RestoreDrawer, type RestoreSource } from "./settings/RestoreDrawer";
import { environmentLockNote, SchemaField } from "./settings/SchemaForm";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  Checkbox,
  Input,
  SearchSelect,
  Spinner,
  Switch,
  WizardLayout,
  cn,
} from "@braedonsaunders/appkit-ui";
import { Check, ExternalLink, KeyRound, Newspaper, Plus, Trash2 } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { useAppOptional } from "../app-context";
import { RestartButton } from "../components/RestartDrawer";
import { EtherMark } from "../components/brand";
import { IntegrationAppCard } from "../components/IntegrationAppCard";
import { MetadataKeyFields } from "../components/MetadataKeyFields";
import {
  EmbyMark,
  householdIcon,
  JellyfinMark,
  PlexMark,
  SiloMark,
} from "../components/integration-brands";
import { StremioMark } from "./sources/marks";
import { ErrorPanel, MutationError } from "../components/feedback";
import {
  Field,
  NumberInput,
  PasswordInput,
  SecretInput,
  TestButton,
  type TestState,
} from "../components/fields";
import { useAsync } from "../lib/hooks";
import {
  builtinMetadataSources,
  metadataSources,
  type BuiltinMetadataSource,
} from "../lib/metadataSources";
import { loadLocale, localized, rememberLocale, t, tn, tx } from "../i18n";
import { api, apiFetch, ApiError, errorMessage, getToken, newId, setToken } from "../lib/api";
import { databaseApi, type DatabaseAttempt, type DatabaseInfo } from "../lib/database";
import {
  blankPostgresConnection,
  postgresConnectionUrl,
  type PostgresConnection,
} from "../components/PostgresConnectionForm";
import { usePageTitle } from "../lib/document-title";
import { formatBytes } from "../lib/format";
import type { DebridProvider, DiskInfo, EtherConfig, Indexer, UsenetProvider } from "../lib/types";
import { appInstalled, appLabel, appPurpose, appRank } from "./apps/catalog";
import { claimFailureMessage } from "./apps/plex-account";
import { CachePresetCards, cachePresetKey, presetForFreeBytes } from "./cache/presets";
import { ProwlarrImport } from "../components/ProwlarrImport";
import {
  debridPlaybackNote,
  kindInfo,
  kindLabel,
  kindOptions,
  useDebridKinds,
} from "./sources/debrid-kinds";
import { ProviderImportDrawer } from "./sources/ProviderImport";
import { addonUrlHasDebridKey, isStremio, normalizeAddonUrl } from "./sources/Indexers";
import { LanguageStep } from "./setup/LanguageStep";
import { StarterBundlesCard } from "./setup/StarterBundlesCard";
import { SetupReady, connectDevicePath } from "./setup/SetupReady";
import { SetupChoice } from "./setup/SetupChoice";
import {
  DatabaseStep,
  databaseAttemptRunning,
  databaseStepMode,
  databaseStepReady,
  useDatabaseSwitch,
  type DatabaseChoice,
} from "./setup/DatabaseStep";
import {
  draftConnections,
  indexerConnection,
  prioritizeNewRows,
  rebaseSetupDraft,
  sameValue,
  setupStepDraft,
} from "./setup/draft";
export { connectDevicePath };
import {
  householdLanguageFor,
  projectHouseholdRules,
  type HouseholdLanguage,
} from "./setup/language";
import { normalizeRules, type StreamRules } from "./viewers/shared";
import { MIN_LOCAL_PASSWORD } from "./me/SignInMethods";

export type WizardStepId =
  "language" | "apps" | "account" | "database" | "sources" | "indexers" | "cache" | "catalog";

/** Survives a remount after the owner account is created so the visit does not start over. */
export const SETUP_STEP_KEY = "ether.setup.step";

const OPTIONAL_STEPS = ["sources", "indexers"] as const;
type OptionalStep = (typeof OPTIONAL_STEPS)[number];
const DEFERRED_KEY = "ether.setup.deferred";
const SKIPPED_KEY = "ether.setup.skipped";

function checkpoint(key: string, value?: string) {
  try {
    if (value === undefined) sessionStorage.removeItem(key);
    else sessionStorage.setItem(key, value);
  } catch {
    // The wizard can continue with its in-memory progress.
  }
}

function clearCheckpoints() {
  for (const key of [SETUP_STEP_KEY, SKIPPED_KEY, DEFERRED_KEY]) checkpoint(key);
}

function deferredSteps(): OptionalStep[] {
  try {
    const values: unknown = JSON.parse(sessionStorage.getItem(DEFERRED_KEY) ?? "[]");
    return OPTIONAL_STEPS.filter((id) => Array.isArray(values) && values.includes(id));
  } catch {
    return [];
  }
}
const SETUP_METADATA_SOURCES = ["tmdb", "tvdb"] as const;

const STEP_COPY = localized(() => ({
  languageTitle: t("Language"),
  languageHeading: t("Choose a language"),
  appsTitle: t("Apps"),
  appsHeading: t("Where will your household watch?"),
  plexTitle: "Plex",
  plexHeading: t("Sign in to plex.tv and claim this server"),
  accountTitle: t("Account"),
  accountHeading: t("Create your owner account"),
  databaseTitle: t("Database"),
  databaseHeading: t("Where should Ether keep its data?"),
  sourcesTitle: t("Sources"),
  sourcesHeading: t("Where Ether streams from"),
  indexersTitle: t("Indexers"),
  indexersHeading: t("Indexers and addons"),
  cacheTitle: t("Cache"),
  cacheHeading: t("Cache folder and disk budget"),
  catalogTitle: t("Catalogue"),
  catalogHeading: t("Where should Ether get movie and TV details?"),
}));

const FALLBACK_APPS = [
  { id: "plex", name: "Plex" },
  { id: "jellyfin", name: "Jellyfin" },
  { id: "emby", name: "Emby" },
  { id: "stremio", name: "Stremio" },
  { id: "silo", name: "Silo" },
  { id: "dlna", name: "DLNA" },
  { id: "webdav", name: "Files (WebDAV)" },
  { id: "m3u", name: "M3U & XMLTV" },
];

export interface SetupApp {
  id: string;
  name: string;
  description: string;
}

export function wizardSteps(
  plexClaimNow: boolean,
): { id: WizardStepId; title: string; heading: string }[] {
  return [
    { id: "language", title: STEP_COPY.languageTitle, heading: STEP_COPY.languageHeading },
    { id: "apps", title: STEP_COPY.appsTitle, heading: STEP_COPY.appsHeading },
    plexClaimNow
      ? { id: "account", title: STEP_COPY.plexTitle, heading: STEP_COPY.plexHeading }
      : { id: "account", title: STEP_COPY.accountTitle, heading: STEP_COPY.accountHeading },
    // After the owner account, so the owner's sign-in survives the restart,
    // and before Sources, so the switch copies an almost empty database.
    { id: "database", title: STEP_COPY.databaseTitle, heading: STEP_COPY.databaseHeading },
    { id: "sources", title: STEP_COPY.sourcesTitle, heading: STEP_COPY.sourcesHeading },
    { id: "indexers", title: STEP_COPY.indexersTitle, heading: STEP_COPY.indexersHeading },
    { id: "cache", title: STEP_COPY.cacheTitle, heading: STEP_COPY.cacheHeading },
    { id: "catalog", title: STEP_COPY.catalogTitle, heading: STEP_COPY.catalogHeading },
  ];
}

function storedStep(): number {
  try {
    const n = Number(sessionStorage.getItem(SETUP_STEP_KEY));
    return Number.isInteger(n) && n >= 0 && n < wizardSteps(true).length ? n : 0;
  } catch {
    return 0;
  }
}

export function appCatalog(
  list:
    { descriptor: { id: string; name: string }; status?: { webPlayerReady?: boolean } }[] | null,
): SetupApp[] {
  const rows = (
    list?.length
      ? list
          .filter(appInstalled)
          .map((item) => ({ id: item.descriptor.id, name: item.descriptor.name }))
      : FALLBACK_APPS
  )
    .slice()
    .sort((a, b) => appRank(a.id) - appRank(b.id));
  return rows.map((row) => {
    return {
      id: row.id,
      name: appLabel(row.id, row.name),
      description: appPurpose(row.id),
    };
  });
}

export function selectionFrom(cfg: EtherConfig, ids: string[]): Record<string, boolean> {
  return Object.fromEntries(ids.map((id) => [id, Boolean(cfg.frontends?.[id]?.enabled)]));
}

/** Enabled flags change without dropping settings or front ends the wizard did not list. */
export function mergeFrontendSelection(
  cfg: EtherConfig,
  ids: string[],
  selected: Record<string, boolean>,
): EtherConfig {
  const prev = cfg.frontends ?? {};
  const frontends: NonNullable<EtherConfig["frontends"]> = { ...prev };
  for (const id of ids) {
    const prior = prev[id];
    frontends[id] = prior
      ? { ...prior, enabled: Boolean(selected[id]) }
      : { enabled: Boolean(selected[id]) };
  }
  return { ...cfg, frontends };
}

function blankProvider(): UsenetProvider {
  return {
    id: newId("prov"),
    name: "",
    host: "",
    port: 563,
    tls: true,
    username: "",
    password: "",
    connections: 20,
    priority: 0,
    backfill: false,
    metered: false,
    enabled: true,
  };
}
function blankDebrid(): DebridProvider {
  return {
    id: newId("deb"),
    name: "",
    kind: "realdebrid",
    apiKey: "",
    priority: 0,
    enabled: true,
  };
}

/** How an indexer row is searched; maps onto Indexer.kind and protocol. */
type IndexerType = "newznab" | "torznab" | "stremio";
const INDEXER_TYPES: { value: IndexerType; label: string; hint: string }[] = localized(() => [
  {
    value: "stremio",
    label: t("Stremio addon (torrents)"),
    hint: t("A link from a torrent addon, such as Torrentio. No account."),
  },
  {
    value: "torznab",
    label: t("Torznab (torrents)"),
    hint: t("A torrent search from Prowlarr, Jackett, or another app."),
  },
  {
    value: "newznab",
    label: t("Newznab (Usenet)"),
    hint: t("A Usenet search. Use this with a Usenet provider."),
  },
]);
function indexerType(ix: Indexer): IndexerType {
  if (isStremio(ix)) return "stremio";
  return ix.protocol === "torrent" ? "torznab" : "newznab";
}
function withIndexerType(ix: Indexer, type: IndexerType): Indexer {
  if (type === "stremio") return { ...ix, kind: "stremio", protocol: "torrent", apiKey: "" };
  return { ...ix, kind: "", protocol: type === "torznab" ? "torrent" : "usenet" };
}

const TORRENTIO_URL = "https://torrentio.strem.fun/manifest.json";

function setupAppLogo(id: string) {
  switch (id) {
    case "plex":
      return <PlexMark />;
    case "jellyfin":
      return <JellyfinMark />;
    case "emby":
      return <EmbyMark />;
    case "silo":
      return <SiloMark />;
    case "stremio":
      return <StremioMark />;
    default:
      return householdIcon(id);
  }
}

function indexerNameFromUrl(url: string): string {
  try {
    const host = new URL(url.includes("://") ? url : `https://${url}`).hostname;
    const label = host.split(".").find((part) => part && part !== "www") ?? "";
    if (!label) return "";
    return label.charAt(0).toUpperCase() + label.slice(1);
  } catch {
    return "";
  }
}

function blankIndexer(type: IndexerType = "newznab"): Indexer {
  return withIndexerType(
    {
      id: newId("idx"),
      name: "",
      url: "",
      apiKey: "",
      dailyLimit: 0,
      dailyGrabs: 0,
      priority: 0,
      enabled: true,
      movieCategories: null,
      tvCategories: null,
    },
    type,
  );
}

/** An indexer as saved and tested: addon links are read as https. */
function normalizedIndexer(ix: Indexer): Indexer {
  return isStremio(ix) ? { ...ix, url: normalizeAddonUrl(ix.url), protocol: "torrent" } : ix;
}

/**
 * The draft as saved: rows added but never filled in are dropped, so an
 * empty row can't fail validation and block the step.
 */
export function savedDraft(cfg: EtherConfig): EtherConfig {
  const blank = (...v: (string | undefined)[]) => v.every((x) => !x?.trim());
  return {
    ...cfg,
    usenet: {
      ...cfg.usenet,
      providers: (cfg.usenet.providers ?? []).filter(
        (p) => !blank(p.name, p.host, p.username, p.password),
      ),
    },
    indexers: (cfg.indexers ?? [])
      .filter((ix) => !blank(ix.name, ix.url, ix.apiKey))
      .map(normalizedIndexer),
    ...(cfg.debrid && {
      debrid: {
        ...cfg.debrid,
        providers: (cfg.debrid.providers ?? []).filter((d) => !blank(d.name, d.apiKey)),
      },
    }),
  };
}

/** Whether a wizard step may be left: required steps must be complete and tested (or explicitly skipped). */
export function canAdvance(
  step: WizardStepId,
  opts: {
    /** Plex claim, or the local owner when Plex was not selected. */
    accountReady: boolean;
    providers: UsenetProvider[];
    indexers: Indexer[];
    providerTests: Record<string, TestState>;
    indexerTests: Record<string, TestState>;
    metadataReady?: boolean;
    /** The database choice is made (and a PostgreSQL connection tested). */
    databaseReady?: boolean;
    /** Debrid accounts and their tests (absent on servers without debrid). */
    debrid?: DebridProvider[];
    debridTests?: Record<string, TestState>;
    skipped: Record<string, boolean>;
    /** Indexer id to URL already saved on the server. Unchanged rows count as tested. */
    savedIndexers?: Record<string, string>;
  },
): boolean {
  switch (step) {
    case "language":
    case "apps":
    case "cache":
      return true;
    case "account":
      return opts.accountReady;
    case "sources": {
      // A debrid account, a Usenet provider, or a torrent addon. Skip only skips the test.
      const usenet = opts.providers.filter((p) => p.enabled);
      const debrid = (opts.debrid ?? []).filter((d) => d.enabled && d.kind && d.apiKey.trim());
      const addons = opts.indexers.filter((i) => i.enabled && isStremio(i) && i.url.trim());
      const present = usenet.length + debrid.length + addons.length > 0;
      if (!present) return false;
      if (opts.skipped[step]) return true;
      // Addon links are tested on the indexer step, where their fields are.
      return (
        usenet.every((p) => p.host.trim() && opts.providerTests[p.id]?.status === "ok") &&
        debrid.every((d) => opts.debridTests?.[d.id]?.status === "ok")
      );
    }
    case "indexers": {
      const enabled = opts.indexers.filter((i) => i.enabled);
      if (enabled.length === 0) return false;
      if (opts.skipped[step]) return true;
      return enabled.every((i) => {
        const url = i.url.trim();
        if (!url) return false;
        return (
          indexerStatus(i, opts.indexerTests[i.id], opts.savedIndexers?.[i.id] === url).status ===
          "ok"
        );
      });
    }
    case "catalog":
      return opts.metadataReady !== false;
    case "database":
      return opts.databaseReady !== false;
    default:
      return true;
  }
}

function indexerStatus(row: Indexer, test: TestState | undefined, saved: boolean): TestState {
  if (!row.enabled) return { status: "idle" };
  if (test && test.status !== "idle") return test;
  return { status: saved ? "ok" : "idle" };
}

function SetupDebridAddress({
  value,
  address,
  onChange,
}: {
  value?: string;
  address?: { url: string; locked?: boolean };
  onChange: (value: string) => void;
}) {
  return (
    <Field label={t("Service address")}>
      <Input
        aria-label={t("Service address")}
        value={(address?.locked ? address.url : (value ?? address?.url)) ?? ""}
        readOnly={address?.locked}
        placeholder={address?.url ?? "https://debridge.example.com"}
        spellCheck={false}
        onChange={(e) => onChange(e.currentTarget.value)}
      />
      {address && (address.locked || !value?.trim()) && (
        <span className="flex flex-wrap gap-1">
          <Badge variant="secondary">{t("Built in")}</Badge>
          {address.locked && <Badge variant="secondary">{t("Locked")}</Badge>}
        </span>
      )}
    </Field>
  );
}

export default function Setup() {
  const debridKindList = useDebridKinds();
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const resumePending = useRef(params.get("resume") === "1");
  const [finishReview, setFinishReview] = useState(false);
  const app = useAppOptional();
  const capabilities = app?.boot.capabilities;
  const allowsPersistentCache =
    capabilities?.["cache.persistent"] !== false &&
    !app?.boot.locked?.some((path) => path.startsWith("cache."));
  const presets = app?.boot.setupPresets;
  const locked = app?.boot.locked;
  const [providerTests, setProviderTests] = useState<Record<string, TestState>>({});
  const [indexerTests, setIndexerTests] = useState<Record<string, TestState>>({});
  const [debridTests, setDebridTests] = useState<Record<string, TestState>>({});
  const requests = useRef(new Map<string, symbol>());
  const beginRequest = useCallback((key: string) => {
    const id = Symbol();
    requests.current.set(key, id);
    return () => requests.current.get(key) === id;
  }, []);

  const [cfg, setConfigState] = useState<EtherConfig | null>(null);
  const draftRef = useRef<EtherConfig | null>(null);
  const savedConfig = useRef<EtherConfig | null>(null);
  const presetChanges = useRef(new Map<string, Indexer | null>());
  const setCfg = useCallback((update: EtherConfig | ((draft: EtherConfig) => EtherConfig)) => {
    const draft = draftRef.current;
    const next = typeof update === "function" ? draft && update(draft) : update;
    const before = draftConnections(draft);
    const after = draftConnections(next);
    for (const [key, value] of before) {
      if (sameValue(value, after.get(key))) continue;
      requests.current.delete(key);
      const rowID = key.slice(key.indexOf(":") + 1);
      const clear = key.startsWith("provider:")
        ? setProviderTests
        : key.startsWith("indexer:")
          ? setIndexerTests
          : setDebridTests;
      clear((tests) => {
        if (!(rowID in tests)) return tests;
        const nextTests = { ...tests };
        delete nextTests[rowID];
        return nextTests;
      });
    }
    draftRef.current = next;
    setConfigState(next);
  }, []);
  const acceptConfig = useCallback(
    (fresh: EtherConfig, ancestor = savedConfig.current) => {
      savedConfig.current = fresh;
      setCfg((draft) => (ancestor ? rebaseSetupDraft(ancestor, draft, fresh) : fresh));
    },
    [setCfg],
  );
  const [languageChoice, setLanguageChoice] = useState<HouseholdLanguage | null>(null);
  const languageBaseline = useRef<HouseholdLanguage | null>(null);
  const [householdRules, setHouseholdRules] = useState<StreamRules | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [step, setStepState] = useState(storedStep);
  const [deferred, setDeferred] = useState(deferredSteps);
  const recordDeferred = (id: OptionalStep, defer: boolean) => {
    const next = deferred.filter((s) => s !== id);
    if (defer) next.push(id);
    checkpoint(DEFERRED_KEY, JSON.stringify(next));
    setDeferred(next);
  };
  const [apps, setApps] = useState<SetupApp[]>(() =>
    appCatalog(null).filter((item) => capabilities?.[`frontend:${item.id}`] !== false),
  );
  const [frontends, setFrontends] = useState<Record<string, boolean>>({});
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [importing, setImporting] = useState(false);
  const [writing, setWriting] = useState(false);
  const [providerImport, setProviderImport] = useState(false);
  const pendingImport = useRef<Promise<void> | null>(null);
  const importNeedsRefresh = useRef(false);
  const [cacheRestartRequired, setCacheRestartRequired] = useState(false);
  const [skipped, setSkipped] = useState<Record<string, boolean>>(() => {
    try {
      const raw = sessionStorage.getItem(SKIPPED_KEY);
      return raw ? (JSON.parse(raw) as Record<string, boolean>) : {};
    } catch {
      return {};
    }
  });
  const setStep = (n: number) => {
    requests.current.delete("preset");
    const nextStep = Math.max(0, Math.min(n, wizardSteps(true).length - 1));
    checkpoint(SETUP_STEP_KEY, String(nextStep));
    setStepState(nextStep);
    if (params.has("resume")) {
      const nextParams = new URLSearchParams(params);
      nextParams.delete("resume");
      setParams(nextParams, { replace: true });
    }
  };
  const [metadataConfigured, setMetadataConfigured] = useState(false);
  const [tmdbEnabled, setTmdbEnabled] = useState<boolean | null>(null);
  const [tvdbBuiltIn, setTvdbBuiltIn] = useState<boolean | null>(null);
  const [metadataKeys, setMetadataKeys] = useState<Partial<Record<BuiltinMetadataSource, string>>>(
    {},
  );
  useEffect(() => {
    void api
      .bootstrap()
      .then((boot) => {
        setLocalDone(Boolean(boot.ownerConfigured));
        if (!boot.ownerConfigured) return;
        void api
          .viewers()
          .then((list) => {
            const owner = list.find((viewer) => viewer.isOwner);
            if (owner) {
              setOwnerName(owner.title || owner.username);
              setOwnerId(owner.id);
            }
          })
          .catch(() => {});
      })
      .catch(() => {});
  }, []);
  const [optTests, setOptTests] = useState<Record<string, TestState>>({});
  const [pin, setPin] = useState<{ id: string; code: string; authUrl: string } | null>(null);
  const [pinDone, setPinDone] = useState(false);
  const [localDone, setLocalDone] = useState(false);
  const [ownerName, setOwnerName] = useState("");
  const [ownerId, setOwnerId] = useState<number>();
  const [editingIndexers, setEditingIndexers] = useState<Record<string, boolean>>({});
  const [localUsername, setLocalUsername] = useState("");
  const [localPassword, setLocalPassword] = useState("");
  const [localPasswordAgain, setLocalPasswordAgain] = useState("");
  const [plexLater, setPlexLater] = useState(false);
  const [cacheVolume, setCacheVolume] = useState("");
  const [serverSteps, setServerSteps] = useState<Record<string, boolean>>({});
  const [finished, setFinished] = useState(false);
  const codeLocked = !!app?.boot?.environmentLocks?.["plex.claimCode"];
  const [claimCode, setClaimCode] = useState("");
  const [claimMsg, setClaimMsg] = useState("");
  const [plexRecovery, setPlexRecovery] = useState(false);
  const [claimFailed, setClaimFailed] = useState(false);
  const [disk, setDisk] = useState<DiskInfo | null>(null);
  const pollRef = useRef<number | null>(null);
  const mounted = useRef(false);
  const claiming = useRef(false);

  const [databaseInfo, setDatabaseInfo] = useState<DatabaseInfo | null>(null);
  // Decided on the first load of a first run and kept, so finishing setup or
  // a status read that fails later never shifts the steps under the owner.
  const [databaseStepShown, setDatabaseStepShown] = useState(false);
  const [databaseChoice, setDatabaseChoice] = useState<DatabaseChoice>("builtin");
  const [databaseConnection, setDatabaseConnection] =
    useState<PostgresConnection>(blankPostgresConnection);
  const [databaseTest, setDatabaseTest] = useState<TestState>({ status: "idle" });
  const [databaseAttempt, setDatabaseAttempt] = useState<DatabaseAttempt>();

  const [freshRestore, setFreshRestore] = useState<RestoreState | null>(null);
  const [undoFresh, setUndoFresh] = useState<RestoreSource | null>(null);
  const firstFreshLoad = useRef(false);
  const [startingFresh, setStartingFresh] = useState(false);

  const load = useCallback(() => {
    const current = beginRequest("load");
    Promise.all([
      api.getConfig(),
      api.setupStatus(),
      apiFetch<
        { descriptor: { id: string; name: string }; status?: { webPlayerReady?: boolean } }[]
      >("/frontends").catch(() => null),
      apiFetch<Partial<StreamRules>>("/stream-preferences/0").catch(() => null),
      restoreApi.state().catch(() => null),
      databaseApi.status().catch(() => null),
    ])
      .then(([c, status, list, rules, restore, database]) => {
        if (!current()) return;
        if (database) setDatabaseInfo(database);
        // The database is chosen on a first run only; later, Maintenance › Database moves it.
        setDatabaseStepShown((shown) => shown || (!c.setupComplete && database !== null));
        // A switch running or stopped before this visit shows its progress or its reason.
        if (database?.move.kind === "move" && database.engine === "sqlite") {
          if (database.move.state === "running" || database.move.state === "failed")
            setDatabaseAttempt(database.move);
          if (database.move.state === "running") setDatabaseChoice("postgres");
        }
        const catalog = appCatalog(list).filter(
          (item) => capabilities?.[`frontend:${item.id}`] !== false,
        );
        const fresh = Boolean(status.identityPreserved);
        setStartingFresh(fresh);
        if (fresh && !firstFreshLoad.current) {
          firstFreshLoad.current = true;
          const stamp = restore?.report?.restoredAt ?? "pending";
          let remembered = false;
          try {
            remembered = sessionStorage.getItem("ether.setup.fresh") === stamp;
            sessionStorage.setItem("ether.setup.fresh", stamp);
          } catch {
            // Continue with the in-memory wizard.
          }
          if (!remembered) {
            clearCheckpoints();
            setSkipped({});
            setStep(0);
            resumePending.current = false;
          }
        }
        setFreshRestore(restore);
        setApps(catalog);
        setFrontends(
          selectionFrom(
            c,
            catalog.map((item) => item.id),
          ),
        );
        const normalized = normalizeRules(rules);
        setHouseholdRules(rules === null ? null : normalized);
        if (!languageBaseline.current) {
          const choice = householdLanguageFor({
            setupComplete: c.setupComplete,
            catalogLanguage: c.catalog.language,
            catalogRegion: c.catalog.region,
            audioLanguages: normalized.audioLanguages,
            subtitleLanguages: normalized.subtitleLanguages,
            preferOriginal: normalized.preferOriginal,
          });
          languageBaseline.current = choice;
          setLanguageChoice(choice);
        }
        const catalogStep = status.steps.find((item) => item.id === "catalog");
        setMetadataConfigured(Boolean(catalogStep?.complete));
        setCacheVolume(status.cacheVolume ?? "");
        setServerSteps(Object.fromEntries(status.steps.map((item) => [item.id, item.complete])));
        if (status.setupComplete && status.cacheRestartRequired) setCacheRestartRequired(true);
        if (resumePending.current) {
          // Server status is authoritative; a stored wizard position can be stale.
          const deferred = deferredSteps();
          const missing = status.steps.find(
            (item) => item.required && !item.complete && !deferred.some((id) => id === item.id),
          );
          if (missing) {
            const id = missing.id === "plex" ? "account" : missing.id;
            const next = wizardSteps(true)
              .filter((item) => !fresh || item.id !== "account")
              .findIndex((item) => item.id === id);
            if (next < 0) throw new Error(t("Finish the remaining setup step in Settings."));
            setStep(next);
          } else {
            setFinishReview(true);
          }
          resumePending.current = false;
        }
        if (draftRef.current) acceptConfig(c);
        else {
          savedConfig.current = c;
          setCfg(c);
        }
        setPinDone(Boolean(c.plex.token));
        setLoadError(null);
      })
      .catch((error) => {
        if (current()) setLoadError(error);
      });
  }, [acceptConfig, beginRequest, setCfg]);
  useEffect(() => {
    mounted.current = true;
    load();
    return () => {
      mounted.current = false;
      requests.current.clear();
      claiming.current = false;
      if (pollRef.current) window.clearInterval(pollRef.current);
      pollRef.current = null;
    };
  }, [load]);

  const refreshDisk = useCallback(
    (path: string) => {
      const current = beginRequest("disk");
      setDisk(null);
      api
        .disk(path)
        .then((info) => {
          if (current()) setDisk(info);
        })
        .catch(() => {
          if (current()) setDisk(null);
        });
    },
    [beginRequest],
  );
  const plexSelected = Boolean(frontends.plex);
  const showLocalOwner = !plexSelected || plexLater;
  const steps = wizardSteps(plexSelected && !plexLater).filter(
    (item) =>
      (allowsPersistentCache || item.id !== "cache") &&
      (!startingFresh || item.id !== "account") &&
      (item.id !== "database" || (databaseStepShown && databaseInfo !== null)),
  );
  const stepId = steps[step]?.id ?? "apps";
  const activeStepTitle =
    !cfg || cacheRestartRequired || finished || finishReview ? null : steps[step]?.title;
  usePageTitle([t("Setup"), activeStepTitle]);
  useEffect(() => {
    checkpoint(SKIPPED_KEY, JSON.stringify(skipped));
  }, [skipped]);
  useEffect(() => {
    if (stepId !== "cache" || !cfg || !disk) return;
    if (cachePresetKey(cfg.cache)) return;
    const untouched = !cfg.cache.mode && cfg.cache.budgetBytes === 50 * 1024 ** 3;
    if (!untouched) return;
    const preset = presetForFreeBytes(disk.freeBytes);
    if (!preset) return;
    setCfg({ ...cfg, cache: { ...cfg.cache, ...preset.values } });
  }, [stepId, disk, cfg]);
  useEffect(() => {
    if (stepId === "cache" && cfg) refreshDisk(cfg.cache.dir);
    return () => {
      requests.current.delete("disk");
    };
  }, [stepId, cfg?.cache.dir]);

  const claimServer = async (code?: string) => {
    if (!mounted.current || claiming.current) return;
    claiming.current = true;
    const current = beginRequest("claim");
    setSaving(true);
    setError(null);
    try {
      try {
        await api.claim(code);
        if (!current()) return;
        setClaimCode("");
        setClaimMsg(t("Server claimed to your Plex account."));
        setClaimFailed(false);
      } catch (e) {
        if (!current()) return;
        const msg = claimFailureMessage(e);
        setClaimMsg(msg);
        setClaimFailed(true);
        setError(new Error(msg));
      }
      // PIN approval and claiming update the server, not the wizard's draft.
      // Refresh only Plex so the next full-config save retains those credentials.
      const { plex } = await api.getConfig();
      if (!current()) return;
      if (savedConfig.current) acceptConfig({ ...savedConfig.current, plex });
      // Do not allow the old draft token to be saved if refreshing the
      // newly stored credentials failed.
      setPlexRecovery(false);
    } catch (e) {
      if (current()) {
        setClaimFailed(true);
        setError(e);
      }
    } finally {
      if (current()) {
        claiming.current = false;
        setSaving(false);
      }
    }
  };

  const startPin = async () => {
    // A saved token may have been revoked at plex.tv. Reauthorize without
    // clearing the owner, machine identity, or unrelated setup settings.
    setPlexRecovery(true);
    setClaimFailed(false);
    setClaimMsg("");
    const current = beginRequest("pin");
    if (pollRef.current) window.clearInterval(pollRef.current);
    pollRef.current = null;
    setSaving(true);
    setError(null);
    try {
      const p = await api.pinStart();
      if (!current()) return;
      setPin(p);
      window.open(p.authUrl, "_blank", "noopener,noreferrer");
      let polling = false;
      pollRef.current = window.setInterval(async () => {
        if (!current() || polling) return;
        polling = true;
        try {
          const { done } = await api.pinPoll(p.id);
          if (!current() || !done) return;
          if (pollRef.current) window.clearInterval(pollRef.current);
          pollRef.current = null;
          setPin(null);
          setPinDone(true);
          setClaimMsg(t("Signed in. Claiming this server…"));
          await claimServer();
        } catch (e) {
          if (!current()) return;
          if (pollRef.current) window.clearInterval(pollRef.current);
          pollRef.current = null;
          setPin(null);
          setError(e);
        } finally {
          polling = false;
        }
      }, 2000);
    } catch (e) {
      if (current()) setError(e);
    } finally {
      if (current()) setSaving(false);
    }
  };

  const runTest = async (
    kind: "provider" | "indexer" | "debrid" | "opt",
    key: string,
    fn: () => Promise<{ ok: boolean; error?: string; message?: string; durationMs: number }>,
  ) => {
    const setMap =
      kind === "provider"
        ? setProviderTests
        : kind === "indexer"
          ? setIndexerTests
          : kind === "debrid"
            ? setDebridTests
            : setOptTests;
    const current = beginRequest(`${kind}:${key}`);
    setMap((m) => ({ ...m, [key]: { status: "running" } }));
    try {
      const r = await fn();
      if (!current()) return;
      setMap((m) => ({
        ...m,
        [key]: r.ok
          ? { status: "ok", durationMs: r.durationMs, message: r.message }
          : {
              status: "fail",
              message:
                kind === "opt" ? t("Could not verify the API key.") : (r.error ?? t("failed")),
            },
      }));
    } catch (e) {
      if (!current()) return;
      setMap((m) => ({
        ...m,
        [key]: {
          status: "fail",
          message: kind === "opt" ? t("Could not verify the API key.") : (e as Error).message,
        },
      }));
    }
  };

  const switchingDatabase = databaseAttemptRunning(databaseAttempt);
  useDatabaseSwitch(switchingDatabase, setDatabaseAttempt, (info) => {
    setDatabaseInfo(info);
    setDatabaseTest({ status: "idle" });
    if (info.engine === "postgres") {
      // Ether restarted on PostgreSQL; the wizard carries on against it.
      setDatabaseAttempt(undefined);
      setDatabaseConnection(blankPostgresConnection());
      load();
      setStep(step + 1);
    } else {
      setDatabaseAttempt(info.move.kind === "move" ? info.move : undefined);
    }
  });
  const changeDatabaseConnection = (next: PostgresConnection) => {
    requests.current.delete("database-test");
    setDatabaseConnection(next);
    setDatabaseTest({ status: "idle" });
  };
  const testDatabase = async () => {
    const current = beginRequest("database-test");
    const started = performance.now();
    setDatabaseTest({ status: "running" });
    try {
      await databaseApi.check(postgresConnectionUrl(databaseConnection));
      if (current())
        setDatabaseTest({ status: "ok", durationMs: Math.round(performance.now() - started) });
    } catch (e) {
      if (current()) setDatabaseTest({ status: "fail", message: errorMessage(e) });
    }
  };
  const databaseMode = databaseInfo ? databaseStepMode(databaseInfo) : "fixed";
  const switchesDatabase =
    stepId === "database" && databaseMode === "choose" && databaseChoice === "postgres";

  const metadata = useAsync(
    (signal) => (stepId === "catalog" ? metadataSources(signal) : Promise.resolve([])),
    [stepId],
  );
  const tmdb = metadata.data?.find((source) => source.id === "tmdb");
  const tvdb = metadata.data?.find((source) => source.id === "tvdb");
  // The key this build carries waits for the owner to turn TheTVDB on.
  const tvdbBundled = !!tvdb?.bundled && tvdb.keySource === "built-in" && !tvdb.hasDefault;
  const tvdbConfigured =
    Boolean(cfg?.catalog.tvdbKey?.trim()) || (tvdbBuiltIn ?? Boolean(tvdb?.configured));
  const effectiveIndexers = (cfg?.indexers ?? []).map((row) =>
    cfg?.prowlarr?.disabled && (row.prowlarrImport || row.id.startsWith("prowlarr-"))
      ? { ...row, enabled: false }
      : row,
  );
  const savedRows = new Map((savedConfig.current?.indexers ?? []).map((row) => [row.id, row]));
  const savedIndexerURLs: Record<string, string> = {};
  for (const row of effectiveIndexers) {
    const saved = savedRows.get(row.id);
    if (
      row.enabled &&
      saved?.enabled &&
      sameValue(indexerConnection(row), indexerConnection(saved))
    ) {
      savedIndexerURLs[row.id] = row.url.trim();
    }
  }
  const advanceOk = cfg
    ? canAdvance(stepId, {
        accountReady: showLocalOwner
          ? localDone ||
            (localUsername.trim() !== "" &&
              localPassword.length >= MIN_LOCAL_PASSWORD &&
              localPassword === localPasswordAgain)
          : Boolean(cfg.plex.claimed && cfg.plex.token) && !plexRecovery && !claimFailed,
        providers: cfg.usenet.providers ?? [],
        indexers: effectiveIndexers,
        providerTests,
        indexerTests,
        debrid: cfg.debrid?.providers ?? [],
        debridTests,
        metadataReady: Object.values(metadataKeys).some((key) => key?.trim())
          ? SETUP_METADATA_SOURCES.every(
              (source) => !metadataKeys[source]?.trim() || optTests[source]?.status === "ok",
            )
          : tmdbEnabled === false
            ? tvdbConfigured
            : tmdbEnabled === true || metadataConfigured,
        databaseReady: databaseStepReady({
          mode: databaseMode,
          choice: databaseChoice,
          connection: databaseConnection,
          test: databaseTest,
          switching: switchingDatabase,
        }),
        skipped,
        savedIndexers: savedIndexerURLs,
      })
    : false;
  if (loadError && !cfg)
    return (
      <div className="p-6">
        <ErrorPanel error={loadError} onRetry={load} />
      </div>
    );
  if (!cfg)
    return (
      <div className="grid flex-1 place-items-center">
        <Spinner size={22} label={t("Loading configuration")} />
      </div>
    );

  if (cacheRestartRequired)
    return (
      <div className="mx-auto w-full max-w-2xl space-y-4 p-6">
        <EtherMark size={40} />
        <h1 className="text-xl font-semibold">{t("Restart Ether to use your cache folder")}</h1>
        <p>{t("Setup is saved. Restart Ether once to start using the cache folder you chose.")}</p>
        <p className="text-sm text-fg-muted">
          {tx(
            "Your selected media cache folder is {folder}. The running server keeps using its previous folder until it restarts. Existing cached media stays in its original folder; it is not moved automatically.",
            { folder: <code>{cfg.cache.dir}</code> },
          )}
        </p>
        <p className="text-sm text-fg-muted">
          {t(
            "Posters and other artwork remain in the configuration folder's cache. They are separate from the media cache.",
          )}
        </p>
        <div className="flex flex-wrap gap-2 pt-2">
          <RestartButton
            variant="default"
            size="md"
            context={t("Restarting puts your new cache folder to work.")}
          />
          <Button className="px-4 py-2" variant="outline" onClick={() => navigate("/cache")}>
            {t("Open cache settings")}
          </Button>
        </div>
      </div>
    );

  const providers = cfg.usenet.providers ?? [];
  const indexers = cfg.indexers ?? [];
  const torrentio = effectiveIndexers.find(
    (item) => item.enabled && isStremio(item) && normalizedIndexer(item).url === TORRENTIO_URL,
  );
  const setProviders = (list: UsenetProvider[]) =>
    setCfg((current) => ({
      ...current,
      usenet: {
        ...current.usenet,
        providers: prioritizeNewRows(current.usenet.providers ?? [], list),
      },
    }));
  const setIndexers = (update: Indexer[] | ((rows: Indexer[]) => Indexer[])) =>
    setCfg((current) => {
      const rows = current.indexers ?? [];
      const indexers = prioritizeNewRows(
        rows,
        typeof update === "function" ? update(rows) : update,
      );
      const remaining = new Set(indexers.map((row) => row.id));
      for (const [id, pending] of presetChanges.current) {
        if (pending && !remaining.has(id)) presetChanges.current.delete(id);
      }
      return { ...current, indexers };
    });
  const patchProvider = (i: number, p: Partial<UsenetProvider>) =>
    setProviders(providers.map((x, j) => (j === i ? { ...x, ...p } : x)));
  const patchIndexer = (i: number, p: Partial<Indexer>) =>
    setIndexers(indexers.map((x, j) => (j === i ? { ...x, ...p } : x)));
  const debridSupported = cfg.debrid !== undefined;
  const debrid = cfg.debrid?.providers ?? [];
  const setDebrid = (list: DebridProvider[]) =>
    setCfg((current) => ({
      ...current,
      debrid: {
        ...(current.debrid ?? { cachedOnly: true, removeUncached: true, providers: [] }),
        providers: prioritizeNewRows(current.debrid?.providers ?? [], list),
      },
    }));
  const patchDebrid = (i: number, d: Partial<DebridProvider>) =>
    setDebrid(debrid.map((x, j) => (j === i ? { ...x, ...d } : x)));
  // Debrid streams torrents, Usenet providers stream Newznab results.
  const hasDebrid = debrid.some((d) => d.enabled);
  const hasUsenet = providers.some((p) => p.enabled);
  const newIndexerType: IndexerType = hasDebrid && !hasUsenet ? "stremio" : "newznab";
  const alreadySetUp = Boolean(app?.boot.setupComplete || cfg.setupComplete);
  const exitSetup = () => {
    clearCheckpoints();
    navigate("/server");
  };

  function refreshImport(ids: string[] = []) {
    importNeedsRefresh.current = true;
    const previous = pendingImport.current;
    const current = beginRequest("import");
    const request = (async () => {
      await previous?.catch(() => {});
      const saved = await api.getConfig();
      if (!current()) return;
      acceptConfig(saved);
      const imported = new Set(ids);
      const draftValues = draftConnections(draftRef.current);
      const savedValues = draftConnections(saved);
      const passed = (kind: string, rows: { id: string }[]) =>
        Object.fromEntries(
          rows
            .filter(({ id }) => {
              const key = `${kind}:${id}`;
              return imported.has(id) && sameValue(draftValues.get(key), savedValues.get(key));
            })
            .map(({ id }) => [id, { status: "ok" as const }]),
        );
      setProviderTests((tests) => ({
        ...tests,
        ...passed("provider", saved.usenet.providers ?? []),
      }));
      setDebridTests((tests) => ({ ...tests, ...passed("debrid", saved.debrid?.providers ?? []) }));
    })();
    pendingImport.current = request;
    void request.then(
      () => {
        if (current()) importNeedsRefresh.current = false;
      },
      (error) => {
        if (current()) setError(error);
      },
    );
    return request;
  }

  const next = async (opts?: { defer?: boolean; skipMetadata?: boolean }) => {
    if (writing || saving || importing || providerImport) return;
    const current = beginRequest("save");
    requests.current.delete("preset");
    setWriting(true);
    setSaving(true);
    setError(null);
    try {
      if (opts?.defer && (stepId === "sources" || stepId === "indexers")) {
        recordDeferred(stepId, true);
        setStep(step + 1);
        return;
      }
      if (stepId === "database") {
        // The database is not part of the settings this wizard saves.
        if (!switchesDatabase) {
          setStep(step + 1);
          return;
        }
        // The same move as Maintenance › Database. The server answers once the
        // switch is queued; the watcher follows it and continues the wizard.
        try {
          const queued = await databaseApi.move(postgresConnectionUrl(databaseConnection));
          if (!current()) return;
          setDatabaseAttempt(queued as DatabaseAttempt);
        } catch (e) {
          if (!current()) return;
          // The reply can be lost as Ether stops to switch; follow the switch.
          if (e instanceof ApiError && (e.status === 0 || e.status === 503))
            setDatabaseAttempt({
              kind: "move",
              state: "running",
              stage: "prepare",
              firstRun: true,
            });
          else throw e;
        }
        return;
      }
      if (stepId === "account" && showLocalOwner && !localDone) {
        const { token } = await api.localSetup(localUsername.trim(), localPassword);
        if (!current()) return;
        setToken(token);
        setLocalPassword("");
        setLocalPasswordAgain("");
        setLocalDone(true);
        setOwnerName((name) => name || localUsername.trim());
        const status = await api.setupStatus();
        setServerSteps(Object.fromEntries(status.steps.map((item) => [item.id, item.complete])));
      }
      await pendingImport.current?.catch(() => {});
      if (!current()) return;
      if (importNeedsRefresh.current) await refreshImport();
      if (!current()) return;
      const base = savedConfig.current!;
      const changes = new Map(presetChanges.current);
      const snapshot = setupStepDraft(stepId, base, draftRef.current!, changes);
      let draft = snapshot;
      if (stepId === "catalog") {
        const catalog = { ...draft.catalog };
        if (tmdbEnabled !== null) catalog.tmdbDisabled = !tmdbEnabled;
        if (tvdbBuiltIn !== null) {
          catalog.tvdbBuiltIn = tvdbBuiltIn;
          if (tvdbBuiltIn) catalog.tvdbDisabled = false;
        }
        for (const source of opts?.skipMetadata ? [] : SETUP_METADATA_SOURCES) {
          if (metadata.data?.some((item) => item.id === source && item.keySource === "environment"))
            continue;
          const key = metadataKeys[source]?.trim();
          if (key && optTests[source]?.status === "ok") {
            catalog[builtinMetadataSources[source].key] = key;
            if (source === "tmdb") catalog.tmdbDisabled = false;
          }
        }
        draft = { ...draft, catalog };
      }
      if (stepId === "language" && languageChoice) {
        const baseline = languageBaseline.current;
        const audioEdited = baseline?.audio !== languageChoice.audio;
        const subtitleEdited = baseline?.subtitle !== languageChoice.subtitle;
        let rules = householdRules;
        if (!rules && (audioEdited || subtitleEdited)) {
          rules = normalizeRules(await apiFetch<Partial<StreamRules>>("/stream-preferences/0"));
          setHouseholdRules(rules);
        }
        draft = {
          ...draft,
          catalog: {
            ...draft.catalog,
            language: languageChoice.metadata,
            region: languageChoice.region,
          },
        };
        if (rules) {
          const audio =
            audioEdited ||
            (!base.setupComplete && !rules.preferOriginal && !rules.audioLanguages.length);
          const subtitle =
            subtitleEdited || (!base.setupComplete && !rules.subtitleLanguages.length);
          if (audio || subtitle) {
            const saved = normalizeRules(
              await apiFetch<Partial<StreamRules>>("/stream-preferences/0", {
                method: "PUT",
                body: JSON.stringify(
                  projectHouseholdRules(rules, languageChoice, { audio, subtitle }),
                ),
              }),
            );
            setHouseholdRules(saved);
          }
        }
        rememberLocale(languageChoice.console);
        await loadLocale(languageChoice.console);
      }
      const cleaned = savedDraft(draft);
      const payload =
        stepId === "apps"
          ? mergeFrontendSelection(
              draft,
              apps.map((item) => item.id),
              frontends,
            )
          : setupStepDraft(
              stepId,
              base,
              cleaned,
              new Map(
                [...changes].map(([id, row]) => [
                  id,
                  row ? (cleaned.indexers?.find((ix) => ix.id === id) ?? null) : null,
                ]),
              ),
            );
      if (!current()) return;
      const saved = await api.putConfig(payload);
      if (!current()) return;
      acceptConfig(saved, snapshot);
      if (stepId === "language") languageBaseline.current = languageChoice;
      if (stepId === "sources" || stepId === "indexers") presetChanges.current.clear();
      if (stepId === "sources" || stepId === "indexers") recordDeferred(stepId, false);
      if (step < steps.length - 1) setStep(step + 1);
      else if (opts?.skipMetadata) setFinishReview(true);
      else await finish();
    } catch (e) {
      if (current()) setError(e);
    } finally {
      if (current()) {
        setSaving(false);
        setWriting(false);
      }
    }
  };

  const finish = async () => {
    const current = beginRequest("finish");
    const status = await api.setupComplete(deferred);
    if (!current()) return;
    const catalog = status.steps.find((item) => item.id === "catalog");
    if (catalog) setMetadataConfigured(Boolean(catalog.complete));
    setServerSteps(Object.fromEntries(status.steps.map((item) => [item.id, item.complete])));
    clearCheckpoints();
    await app?.reloadBoot();
    if (!current()) return;
    if (status.cacheRestartRequired) setCacheRestartRequired(true);
    else setFinished(true);
  };

  const plexSigned = pinDone || Boolean(cfg.plex.claimed && cfg.plex.token);
  const passwordLongEnough = localPassword.length >= MIN_LOCAL_PASSWORD;
  const passwordsMatch = passwordLongEnough && localPassword === localPasswordAgain;

  if (finished) return <SetupReady initialConfig={cfg} metadataAvailable={metadataConfigured} />;

  if (finishReview)
    return (
      <div className="mx-auto w-full max-w-2xl space-y-4 p-6">
        <EtherMark size={40} />
        <h1 className="text-xl font-semibold">{t("Ready to finish setup")}</h1>
        <p>{t("Finish setup to leave setup mode. Your settings are saved.")}</p>
        <MutationError error={error} />
        <div className="flex flex-wrap gap-2">
          <Button
            variant="ghost"
            disabled={saving}
            onClick={() => {
              setError(null);
              setFinishReview(false);
              setStep(steps.length - 1);
            }}
          >
            {t("Back")}
          </Button>
          <Button
            disabled={saving}
            onClick={async () => {
              setSaving(true);
              setError(null);
              try {
                await finish();
              } catch (e) {
                setError(e);
              } finally {
                setSaving(false);
              }
            }}
          >
            {t("Finish setup")}
          </Button>
          {alreadySetUp ? (
            <Button variant="outline" disabled={saving} onClick={exitSetup}>
              {t("Exit setup")}
            </Button>
          ) : null}
        </div>
      </div>
    );

  return (
    <WizardLayout
      header={
        <div>
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex items-center gap-3">
              <EtherMark size={32} />
              <div>
                <h1 className="text-lg font-semibold text-fg">{t("Set up Ether")}</h1>
                <p className="text-sm text-fg-muted">
                  {t("Complete the steps below to set up your household.")}
                </p>
              </div>
            </div>
            {startingFresh && freshRestore?.freshUndo && freshRestore.undoRestoredAt ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  const restoredAt = freshRestore.undoRestoredAt;
                  if (restoredAt) setUndoFresh({ kind: "undo", restoredAt });
                }}
              >
                {t("Undo restore")}
              </Button>
            ) : null}
            <RestoreDrawer source={undoFresh} oneClick onClose={() => setUndoFresh(null)} />
            {alreadySetUp ? (
              <Button
                variant="outline"
                size="sm"
                className="max-md:min-h-10"
                disabled={saving}
                onClick={exitSetup}
              >
                {t("Exit setup")}
              </Button>
            ) : null}
          </div>
          <ol className="mt-4 flex gap-1.5" aria-label={t("Setup progress")}>
            {steps.map((s, i) => {
              const later = s.id === "account" && plexSelected && plexLater && !plexSigned;
              const accountDone = s.id === "account" && (localDone || plexSigned);
              const recorded = s.id !== "account" && (!(s.id in serverSteps) || serverSteps[s.id]);
              const done = i < step && (accountDone || recorded);
              const isDeferred = deferred.some((id) => id === s.id);
              const label = later
                ? `${s.title}. ${t("Plex later")}`
                : isDeferred
                  ? `${s.title}. ${t("Skipped")}`
                  : s.title;
              return (
                <li key={i} className="min-w-0 flex-1">
                  <button
                    type="button"
                    disabled={
                      i > step || saving || importing || providerImport || switchingDatabase
                    }
                    onClick={() => setStep(i)}
                    aria-current={i === step ? "step" : undefined}
                    title={label}
                    aria-label={s.id === "language" ? s.heading : label}
                    className={cn(
                      "w-full min-w-0 text-left disabled:cursor-not-allowed max-md:min-h-10",
                      i <= step ? "text-fg" : "text-fg-subtle",
                    )}
                  >
                    <span
                      className={cn(
                        "block h-1 rounded-full",
                        i < step ? "bg-primary" : i === step ? "bg-primary/60" : "bg-border",
                      )}
                    />
                    <span className="mt-1.5 flex min-w-0 items-start gap-1 text-xs font-medium">
                      {done ? (
                        <Check size={12} className="mt-0.5 shrink-0 text-primary" />
                      ) : (
                        <span className="shrink-0 tabular-nums">{i + 1}.</span>
                      )}
                      <span className="hidden min-w-0 break-words whitespace-normal leading-snug sm:block">
                        {s.title}
                        {isDeferred && (
                          <span className="mt-0.5 block font-normal text-fg-muted">
                            {t("Skipped")}
                          </span>
                        )}
                        {later ? (
                          <span className="mt-0.5 block font-normal text-fg-muted">
                            {t("Plex later")}
                          </span>
                        ) : null}
                      </span>
                    </span>
                  </button>
                </li>
              );
            })}
          </ol>
        </div>
      }
      footer={
        <div className="flex flex-col gap-1">
          <div className="flex flex-wrap items-center gap-3">
            <Button
              className="px-4 py-2 max-md:min-h-10"
              variant="ghost"
              disabled={step === 0 || saving || importing || providerImport || switchingDatabase}
              onClick={() => setStep(step - 1)}
            >
              {t("Back")}
            </Button>
            {stepId === "sources" || stepId === "indexers" ? (
              <label className="flex items-center gap-2 text-xs text-fg-muted max-md:min-h-10">
                <Checkbox
                  disabled={saving || importing || providerImport}
                  checked={Boolean(skipped[stepId])}
                  onChange={(e) => setSkipped({ ...skipped, [stepId]: e.currentTarget.checked })}
                />
                {t("Skip the connection test")}
              </label>
            ) : null}
            <span className="flex-1" />
            {stepId === "sources" || stepId === "indexers" ? (
              <Button
                variant="ghost"
                className="max-md:min-h-10"
                disabled={saving || importing || providerImport || (!localDone && !plexSigned)}
                onClick={() => void next({ defer: true })}
              >
                {t("Skip this step")}
              </Button>
            ) : stepId === "catalog" ? (
              <Button
                variant="ghost"
                className="max-md:min-h-10"
                disabled={saving}
                onClick={() => void next({ skipMetadata: true })}
              >
                {t("Skip for now")}
              </Button>
            ) : null}
            <Button
              className="px-4 py-2 shrink-0 max-md:min-h-10"
              disabled={!advanceOk || saving || importing || providerImport}
              onClick={() => void next()}
            >
              {saving || switchingDatabase
                ? t("Saving…")
                : step === steps.length - 1
                  ? t("Finish setup")
                  : switchesDatabase
                    ? t("Move to PostgreSQL")
                    : t("Save and continue")}
            </Button>
          </div>
        </div>
      }
    >
      <h2 className="text-base font-semibold text-fg">
        {stepId === "account" && showLocalOwner && localDone
          ? t("Owner account")
          : steps[step]?.heading}
      </h2>
      <MutationError error={error} />

      <fieldset disabled={writing} inert={writing} className="min-w-0 space-y-4">
        {stepId === "language" && languageChoice ? (
          <LanguageStep
            choice={languageChoice}
            onChange={(next) =>
              setLanguageChoice((current) =>
                typeof next === "function" ? current && next(current) : next,
              )
            }
          />
        ) : null}
        {stepId === "database" && databaseInfo ? (
          <DatabaseStep
            info={databaseInfo}
            choice={databaseChoice}
            onChoice={setDatabaseChoice}
            connection={databaseConnection}
            onConnection={changeDatabaseConnection}
            test={databaseTest}
            onTest={() => void testDatabase()}
            attempt={databaseAttempt}
          />
        ) : null}
        {stepId === "apps" ? (
          <div className="space-y-4">
            <p className="text-sm text-fg-muted">
              {t(
                "Choose the apps your household uses. You can skip Sources or Indexers during setup and configure them later.",
              )}
            </p>
            <p className="text-sm text-fg-muted">
              {t(
                "People at home use the address on each app. People away from home use Plex, or a private network tool (Tailscale).",
              )}
            </p>
            {apps.length > 0 && apps.every(({ id }) => !frontends[id]) ? (
              <Alert variant="warning" role="status">
                <AlertDescription>
                  {t("No apps are enabled. You can turn them on later from Apps.")}
                </AlertDescription>
              </Alert>
            ) : null}
            <div className="grid gap-4 md:grid-cols-2">
              {apps.map((item) => (
                <IntegrationAppCard
                  key={item.id}
                  identity={{ id: item.id, name: item.name }}
                  description={item.description}
                  logo={setupAppLogo(item.id)}
                  enabled={Boolean(frontends[item.id])}
                  disabled={saving || locked?.includes(`frontends.${item.id}.enabled`)}
                  busy={saving}
                  onToggle={(enabled) => setFrontends({ ...frontends, [item.id]: enabled })}
                />
              ))}
            </div>
          </div>
        ) : null}
        {stepId === "account" && showLocalOwner ? (
          <div className="space-y-4">
            {plexSelected && plexLater ? (
              <p className="text-sm text-fg-muted">
                {t(
                  "Plex comes later. This login is only for Ether. You will connect Plex from Apps.",
                )}
              </p>
            ) : null}
            {localDone ? (
              <p className="flex flex-wrap items-center gap-2 text-sm text-fg">
                <Check size={14} className="text-primary" />
                {ownerName ? t("Owner: {name}", { name: ownerName }) : t("Owner account")}
                <Link
                  className="font-medium underline"
                  to={ownerId ? `/viewers/${ownerId}` : "/viewers"}
                >
                  {t("Change")}
                </Link>
              </p>
            ) : (
              <>
                <Field label={t("Username")} htmlFor="setup-owner-username">
                  <Input
                    id="setup-owner-username"
                    autoComplete="username"
                    value={localUsername}
                    onChange={(e) => setLocalUsername(e.currentTarget.value)}
                  />
                </Field>
                <Field
                  label={t("Password")}
                  htmlFor="setup-owner-password"
                  hint={t("Use at least 12 characters.")}
                  error={
                    localPassword !== "" && !passwordLongEnough
                      ? t("Password must be at least 12 characters.")
                      : undefined
                  }
                >
                  <PasswordInput
                    id="setup-owner-password"
                    autoComplete="new-password"
                    minLength={MIN_LOCAL_PASSWORD}
                    value={localPassword}
                    onChange={(e) => setLocalPassword(e.currentTarget.value)}
                  />
                </Field>
                <Field label={t("Password again")} htmlFor="setup-owner-password-again">
                  <PasswordInput
                    id="setup-owner-password-again"
                    autoComplete="new-password"
                    minLength={MIN_LOCAL_PASSWORD}
                    value={localPasswordAgain}
                    onChange={(e) => setLocalPasswordAgain(e.currentTarget.value)}
                  />
                </Field>
                <p className="text-sm text-fg-muted">
                  {tn(
                    3 -
                      [
                        localUsername.trim(),
                        passwordLongEnough ? "ok" : "",
                        passwordsMatch ? "ok" : "",
                      ].filter(Boolean).length,
                    "{n} required field left",
                    "{n} required fields left",
                    {
                      n:
                        3 -
                        [
                          localUsername.trim(),
                          passwordLongEnough ? "ok" : "",
                          passwordsMatch ? "ok" : "",
                        ].filter(Boolean).length,
                    },
                  )}
                </p>
              </>
            )}
          </div>
        ) : null}
        {stepId === "account" && plexSelected && !plexLater ? (
          <div className="space-y-4">
            <p className="text-sm text-fg-muted">
              {t("Sign in to plex.tv so Plex apps can find Ether.")}
            </p>
            <p className="text-sm text-fg-muted">
              {t(
                "This is a separate server. It does not change an existing Plex Media Server or the people who share it.",
              )}
            </p>
            {plexSigned && !plexRecovery && !claimFailed ? (
              <Alert variant="success">
                <AlertDescription>
                  {cfg.plex.ownerUsername
                    ? t("Signed in as {user}.", { user: cfg.plex.ownerUsername })
                    : t("Signed in.")}{" "}
                  {claimMsg}
                  {cfg.plex.claimedFromEnvironment ? (
                    <p>{environmentLockNote("ETHER_PLEX_CLAIM")}</p>
                  ) : null}
                </AlertDescription>
              </Alert>
            ) : null}
            {pin ? (
              <div className="space-y-3 rounded-xl border border-border bg-surface p-4">
                <p className="text-sm text-fg">
                  {t(
                    "A plex.tv window opened. Sign in there and allow Ether; this page continues on its own.",
                  )}
                </p>
                <div className="flex flex-wrap items-center gap-3 text-sm text-fg-muted">
                  <Button
                    className="px-4 py-2"
                    variant="outline"
                    size="sm"
                    onClick={() => window.open(pin.authUrl, "_blank", "noopener,noreferrer")}
                  >
                    {t("Open plex.tv sign-in")} <ExternalLink size={13} />
                  </Button>
                  <span className="inline-flex items-center gap-2">
                    {t("Waiting for approval")} <Spinner size={13} label={t("Waiting")} />
                  </span>
                </div>
                {/* Short PINs can also be typed at plex.tv/link; strong ones cannot. */}
                {pin.code.length <= 8 ? (
                  <p className="text-sm text-fg-muted">
                    {tx("Or enter {code} at plex.tv/link.", {
                      code: <span className="font-mono font-semibold text-fg">{pin.code}</span>,
                    })}
                  </p>
                ) : null}
              </div>
            ) : (
              <Button className="px-4 py-2" disabled={saving} onClick={() => void startPin()}>
                {plexSigned ? t("Reconnect") : t("Sign in to plex.tv")}
              </Button>
            )}
            {!plexSigned && !pin ? (
              <>
                <SchemaField
                  def={{ key: "claimCode", label: t("Plex claim code"), kind: "secret" }}
                  path="plex.claimCode"
                  value={codeLocked ? "••••••••" : claimCode}
                  onChange={(value) => setClaimCode(String(value))}
                />
                {!codeLocked ? (
                  <Button
                    className="px-4 py-2"
                    variant="outline"
                    disabled={saving || !claimCode.trim()}
                    onClick={() => void claimServer(claimCode)}
                  >
                    {t("Claim with code")}
                  </Button>
                ) : null}
              </>
            ) : null}
            {claimMsg && (!cfg.plex.claimed || claimFailed) ? (
              <p className="text-sm text-fg-muted">{claimMsg}</p>
            ) : null}
            {plexSigned && (!cfg.plex.claimed || claimFailed) && !pin ? (
              <Button
                className="px-4 py-2"
                variant="outline"
                disabled={saving}
                onClick={() => void claimServer()}
              >
                {t("Claim server")}
              </Button>
            ) : null}
            <div className="flex flex-wrap gap-3">
              <Button
                className="px-4 py-2"
                variant="outline"
                disabled={saving}
                onClick={() => setPlexLater(true)}
              >
                {t("Connect Plex later")}
              </Button>
            </div>
          </div>
        ) : null}

        {stepId === "sources" ? (
          <div className="space-y-3">
            {getToken() ? (
              <Button variant="outline" disabled={saving} onClick={() => setProviderImport(true)}>
                {t("Import")}
              </Button>
            ) : null}
            <ProviderImportDrawer
              open={providerImport}
              onClose={() => setProviderImport(false)}
              onImported={refreshImport}
            />
            {debridSupported ? (
              <SetupChoice
                pressed={debrid.length > 0}
                logo={<KeyRound size={18} />}
                title={t("Debrid service")}
                line={t("Real-Debrid, TorBox, AllDebrid… (fast, paid)")}
                onClick={() => {
                  if (debrid.length === 0) {
                    setDebrid([blankDebrid()]);
                    return;
                  }
                  if (debrid.every((row) => row.apiKey.trim() === "")) setDebrid([]);
                }}
              >
                {debrid.map((d, i) => (
                  <fieldset
                    key={d.id || i}
                    className="rounded-xl border border-border bg-surface p-4"
                  >
                    <legend className="px-1 text-sm font-medium text-fg">
                      {kindLabel(debridKindList, d.kind)}
                    </legend>
                    <div className="grid gap-3 sm:grid-cols-2">
                      <Field label={t("Service")}>
                        <SearchSelect
                          ariaLabel={t("Debrid service")}
                          placeholder={t("Select…")}
                          searchPlaceholder={t("Search…")}
                          noMatchesLabel={t("No matches")}
                          selectLabel={t("Select")}
                          closeLabel={t("Close")}
                          value={d.kind}
                          options={kindOptions(debridKindList, d.kind)}
                          onChange={(v) =>
                            patchDebrid(i, {
                              kind: v as DebridProvider["kind"],
                              baseUrl: undefined,
                            })
                          }
                        />
                      </Field>
                      {kindInfo(debridKindList, d.kind)?.needsBaseUrl ? (
                        <SetupDebridAddress
                          value={d.baseUrl}
                          address={app?.boot.debridDefaultUrls?.[d.kind]}
                          onChange={(baseUrl) => patchDebrid(i, { baseUrl })}
                        />
                      ) : null}
                      {d.kind ? (
                        <Field
                          label={t("API token")}
                          hint={debridPlaybackNote(kindInfo(debridKindList, d.kind))}
                        >
                          <SecretInput
                            ariaLabel={t("API token")}
                            value={d.apiKey}
                            onChange={(v) => patchDebrid(i, { apiKey: v })}
                          />
                          {kindInfo(debridKindList, d.kind)?.tokenUrl ? (
                            <a
                              className="text-sm text-primary underline"
                              href={kindInfo(debridKindList, d.kind)?.tokenUrl}
                              target="_blank"
                              rel="noreferrer"
                            >
                              {t("Find your {service} API token", {
                                service: kindLabel(debridKindList, d.kind),
                              })}
                            </a>
                          ) : null}
                        </Field>
                      ) : null}
                    </div>
                    <div className="mt-3 flex flex-wrap items-center justify-between gap-2">
                      <label className="flex items-center gap-2 text-sm text-fg">
                        <Switch
                          checked={d.enabled}
                          onChange={(e) => patchDebrid(i, { enabled: e.currentTarget.checked })}
                        />{" "}
                        {t("Enabled")}
                      </label>
                      <span className="flex items-center gap-2">
                        <TestButton
                          state={debridTests[d.id] ?? { status: "idle" }}
                          onTest={() => void runTest("debrid", d.id, () => api.testDebrid(d))}
                        />
                        <Button
                          className="px-4 py-2"
                          variant="ghost"
                          size="sm"
                          onClick={() => setDebrid(debrid.filter((_, j) => j !== i))}
                        >
                          <Trash2 size={14} /> {t("Remove")}
                        </Button>
                      </span>
                    </div>
                  </fieldset>
                ))}
                <Button
                  className="px-4 py-2"
                  variant="outline"
                  onClick={() => setDebrid([...debrid, blankDebrid()])}
                >
                  <Plus size={15} /> {t("Add debrid account")}
                </Button>
              </SetupChoice>
            ) : null}
            <SetupChoice
              pressed={providers.length > 0}
              logo={<Newspaper size={18} />}
              title={t("Usenet provider")}
              line={t("NZB login from a provider you pay")}
              onClick={() => {
                if (providers.length === 0) {
                  setProviders([blankProvider()]);
                  return;
                }
                if (
                  providers.every(
                    (row) => !row.host.trim() && !row.username.trim() && !row.name.trim(),
                  )
                ) {
                  setProviders([]);
                }
              }}
            >
              <h3 className="text-sm font-semibold text-fg">{t("Usenet providers")}</h3>
              {providers.map((p, i) => (
                <fieldset
                  key={p.id || i}
                  className="rounded-xl border border-border bg-surface p-4"
                >
                  <legend className="px-1 text-sm font-medium text-fg">
                    {p.name || t("Provider {number}", { number: i + 1 })}
                  </legend>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <Field label={t("Name")}>
                      <Input
                        value={p.name}
                        onChange={(e) => patchProvider(i, { name: e.currentTarget.value })}
                      />
                    </Field>
                    <Field label={t("Host")}>
                      <Input
                        value={p.host}
                        placeholder="news.example.com"
                        onChange={(e) => patchProvider(i, { host: e.currentTarget.value })}
                      />
                    </Field>
                    <Field label={t("Port")}>
                      <NumberInput
                        aria-label={t("Port")}
                        value={p.port}
                        min={1}
                        max={65535}
                        onChange={(n) => patchProvider(i, { port: n })}
                      />
                    </Field>
                    <Field label={t("Connections")}>
                      <NumberInput
                        aria-label={t("Connections")}
                        value={p.connections}
                        min={0}
                        max={500}
                        onChange={(n) => patchProvider(i, { connections: n })}
                      />
                    </Field>
                    <Field label={t("Username")}>
                      <Input
                        value={p.username}
                        autoComplete="username"
                        onChange={(e) => patchProvider(i, { username: e.currentTarget.value })}
                      />
                    </Field>
                    <Field label={t("Password")}>
                      <SecretInput
                        ariaLabel={t("Password")}
                        value={p.password}
                        onChange={(v) => patchProvider(i, { password: v })}
                      />
                    </Field>
                  </div>
                  <div className="mt-3 flex flex-wrap gap-5 text-sm text-fg">
                    <label className="flex items-center gap-2">
                      <Switch
                        checked={p.tls}
                        onChange={(e) => patchProvider(i, { tls: e.currentTarget.checked })}
                      />{" "}
                      SSL / TLS
                    </label>
                    <label className="flex items-center gap-2">
                      <Switch
                        checked={p.backfill}
                        onChange={(e) => patchProvider(i, { backfill: e.currentTarget.checked })}
                      />{" "}
                      {t("Backfill only")}
                    </label>
                    <label className="flex items-center gap-2">
                      <Checkbox
                        checked={p.metered ?? false}
                        onChange={(e) => patchProvider(i, { metered: e.currentTarget.checked })}
                      />
                      <span>
                        {t("Metered (block) account")}
                        <span className="block text-fg-subtle">
                          {t(
                            "Ether only uses this account for throughput help when playback is about to stop.",
                          )}
                        </span>
                      </span>
                    </label>
                    <label className="flex items-center gap-2">
                      <Switch
                        checked={p.enabled}
                        onChange={(e) => patchProvider(i, { enabled: e.currentTarget.checked })}
                      />{" "}
                      {t("Enabled")}
                    </label>
                  </div>
                  <div className="mt-3 flex flex-wrap items-center justify-between gap-2">
                    <TestButton
                      state={providerTests[p.id] ?? { status: "idle" }}
                      onTest={() => void runTest("provider", p.id, () => api.testUsenet(p))}
                    />
                    <Button
                      className="px-4 py-2"
                      variant="ghost"
                      size="sm"
                      onClick={() => setProviders(providers.filter((_, j) => j !== i))}
                    >
                      <Trash2 size={14} /> {t("Remove")}
                    </Button>
                  </div>
                </fieldset>
              ))}
              <Button
                className="px-4 py-2"
                variant="outline"
                onClick={() => setProviders([...providers, blankProvider()])}
              >
                <Plus size={15} /> {t("Add provider")}
              </Button>
            </SetupChoice>
            {(!presets || presets.includes("torrentio")) && (
              <SetupChoice
                pressed={Boolean(torrentio)}
                logo={<StremioMark />}
                title="Torrentio"
                line={t("finds releases; needs debrid to play")}
                detail={t(
                  "Lookups go to torrentio.strem.fun. Prefer your own? Use Torznab (Prowlarr, Jackett, Zilean).",
                )}
                note={torrentio ? t("Added. You'll test it on the next step.") : undefined}
                onClick={async () => {
                  const current = beginRequest("preset");
                  if (torrentio) {
                    presetChanges.current.set(torrentio.id, null);
                    setIndexers((rows) => rows.filter((row) => row.id !== torrentio.id));
                    return;
                  }
                  try {
                    const preset = await api.setupPreset("torrentio");
                    if (!current()) return;
                    const row = { ...blankIndexer("stremio"), ...preset };
                    setIndexers((rows) => [...rows, row]);
                    const added = draftRef.current?.indexers?.find((item) => item.id === row.id);
                    if (added) presetChanges.current.set(row.id, added);
                    setEditingIndexers((editing) => ({ ...editing, [row.id]: true }));
                    void runTest("indexer", row.id, () => api.testIndexer(normalizedIndexer(row)));
                  } catch (error) {
                    if (current()) setError(error);
                  }
                }}
              />
            )}
          </div>
        ) : null}

        {stepId === "indexers" ? (
          <div className="space-y-4">
            <p className="text-sm text-fg-muted">
              {hasDebrid
                ? t(
                    "Add at least one torrent source for your debrid account: a Stremio stream addon's install link, or a Torznab URL from Prowlarr, Jackett or Zilean.",
                  )
                : t("Add at least one indexer.")}{" "}
              {hasUsenet && hasDebrid ? `${t("Add a Newznab indexer for Usenet too.")} ` : ""}
              {t("Ether handles service limits automatically.")}
            </p>
            {indexers.map((ix, i) => {
              const type = indexerType(ix);
              const addon = type === "stremio";
              const saved = Boolean(savedIndexerURLs[ix.id]);
              const effective = effectiveIndexers[i] ?? ix;
              const status = indexerStatus(effective, indexerTests[ix.id], saved);
              if (saved && status.status === "ok" && !editingIndexers[ix.id]) {
                return (
                  <fieldset
                    key={ix.id || i}
                    className="rounded-xl border border-border bg-surface p-4"
                  >
                    <legend className="px-1 text-sm font-medium text-fg">
                      {ix.name || t("Indexer {number}", { number: i + 1 })}
                    </legend>
                    <p className="flex flex-wrap items-center gap-2 text-sm text-fg">
                      <Check size={14} className="text-primary" />
                      {t("Done")}
                      <Button
                        className="px-4 py-2"
                        variant="link"
                        size="sm"
                        onClick={() => setEditingIndexers((open) => ({ ...open, [ix.id]: true }))}
                      >
                        {t("Change")}
                      </Button>
                    </p>
                  </fieldset>
                );
              }
              return (
                <fieldset
                  key={ix.id || i}
                  className="rounded-xl border border-border bg-surface p-4"
                >
                  <legend className="px-1 text-sm font-medium text-fg">
                    {ix.name || t("Indexer {number}", { number: i + 1 })}
                    {!effective.enabled && (
                      <Badge variant="secondary" className="ml-2">
                        {t("Disabled")}
                      </Badge>
                    )}
                  </legend>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <Field label={t("Type")}>
                      <SearchSelect
                        aria-label={t("Indexer type")}
                        placeholder={t("Select…")}
                        searchPlaceholder={t("Search…")}
                        noMatchesLabel={t("No matches")}
                        selectLabel={t("Select")}
                        closeLabel={t("Close")}
                        value={type}
                        options={INDEXER_TYPES}
                        onChange={(v) => {
                          setIndexers(
                            indexers.map((x, j) =>
                              j === i ? withIndexerType(x, v as IndexerType) : x,
                            ),
                          );
                        }}
                      />
                    </Field>
                    <p className="text-sm text-fg-muted sm:col-span-2">
                      {INDEXER_TYPES.find((item) => item.value === type)?.hint}
                    </p>
                    <Field label={t("Name")}>
                      <Input
                        value={ix.name}
                        onChange={(e) => patchIndexer(i, { name: e.currentTarget.value })}
                      />
                    </Field>
                    {addon ? (
                      <Field
                        label={t("Addon link")}
                        hint={t(
                          "The addon's install link (https:// or stremio://). It must expose torrent results, not only direct or proxied playback links. Ether checks your debrid accounts itself, so the link needs no debrid key.",
                        )}
                      >
                        <Input
                          value={ix.url}
                          placeholder="https://addon.example/manifest.json"
                          onChange={(e) => patchIndexer(i, { url: e.currentTarget.value })}
                          onBlur={() => {
                            if (ix.name.trim()) return;
                            const name = indexerNameFromUrl(ix.url);
                            if (name) patchIndexer(i, { name });
                          }}
                        />
                      </Field>
                    ) : (
                      <>
                        <Field label={t("Base URL")} hint={t("/api is added automatically.")}>
                          <Input
                            value={ix.url}
                            placeholder="https://indexer.example.com"
                            onChange={(e) => patchIndexer(i, { url: e.currentTarget.value })}
                            onBlur={() => {
                              if (ix.name.trim()) return;
                              const name = indexerNameFromUrl(ix.url);
                              if (name) patchIndexer(i, { name });
                            }}
                          />
                        </Field>
                        <Field label={t("API key")}>
                          <SecretInput
                            ariaLabel={t("API key")}
                            value={ix.apiKey}
                            onChange={(v) => patchIndexer(i, { apiKey: v })}
                          />
                        </Field>
                      </>
                    )}
                  </div>
                  {addon && addonUrlHasDebridKey(ix.url) ? (
                    <Alert variant="warning" role="status" className="mt-3">
                      <AlertDescription>
                        {t(
                          "This link includes a debrid API key. Ether checks your debrid accounts itself, so the addon doesn't need it; a key only adds cached hints.",
                        )}
                      </AlertDescription>
                    </Alert>
                  ) : null}
                  <div className="mt-3 flex flex-wrap items-center justify-between gap-2">
                    <label className="flex items-center gap-2 text-sm text-fg">
                      <Switch
                        checked={ix.enabled}
                        onChange={(e) => patchIndexer(i, { enabled: e.currentTarget.checked })}
                      />{" "}
                      {t("Enabled")}
                    </label>
                    <span className="flex items-center gap-2">
                      <TestButton
                        state={status}
                        onTest={() =>
                          void runTest("indexer", ix.id, () =>
                            api.testIndexer(normalizedIndexer(ix)),
                          )
                        }
                      />
                      <Button
                        className="px-4 py-2"
                        variant="ghost"
                        size="sm"
                        onClick={() => setIndexers(indexers.filter((_, j) => j !== i))}
                      >
                        <Trash2 size={14} /> {t("Remove")}
                      </Button>
                    </span>
                  </div>
                </fieldset>
              );
            })}
            <Button
              className="px-4 py-2"
              variant="outline"
              onClick={() => setIndexers([...indexers, blankIndexer(newIndexerType)])}
            >
              <Plus size={15} /> {t("Add indexer")}
            </Button>
            <details>
              <summary className="cursor-pointer text-sm font-medium text-fg max-md:inline-flex max-md:min-h-10 max-md:items-center">
                {t("Import from Prowlarr")}
              </summary>
              <div className="mt-4">
                <ProwlarrImport
                  onImporting={setImporting}
                  onImported={() => refreshImport().catch(() => {})}
                />
              </div>
            </details>
          </div>
        ) : null}

        {stepId === "cache" ? (
          <div className="space-y-5 rounded-xl border border-border bg-surface p-4">
            <Field
              label={t("Cache folder")}
              hint={t(
                "Posters and artwork stay in the configuration folder. Using your /cache folder.",
              )}
            >
              <div className="flex flex-wrap gap-2">
                <Input
                  className="min-w-44 flex-1"
                  value={cfg.cache.dir}
                  onChange={(e) =>
                    setCfg({ ...cfg, cache: { ...cfg.cache, dir: e.currentTarget.value } })
                  }
                />
                <Button
                  className="px-4 py-2"
                  variant="outline"
                  onClick={() => refreshDisk(cfg.cache.dir)}
                >
                  {t("Check space")}
                </Button>
                {cacheVolume && cfg.cache.dir !== cacheVolume ? (
                  <Button
                    className="px-4 py-2"
                    variant="outline"
                    onClick={() => {
                      setCfg({ ...cfg, cache: { ...cfg.cache, dir: cacheVolume } });
                      refreshDisk(cacheVolume);
                    }}
                  >
                    {t("Use {path}", { path: cacheVolume })}
                  </Button>
                ) : null}
              </div>
            </Field>
            {disk && cfg.cache.budgetBytes > disk.freeBytes ? (
              <Alert variant="warning">
                <AlertDescription>
                  {t("This budget is larger than the free space on this disk.")}
                </AlertDescription>
              </Alert>
            ) : null}
            {disk ? (
              <p className="text-sm text-fg-muted">
                {t("{free} free of {total} on this disk.", {
                  free: formatBytes(disk.freeBytes),
                  total: formatBytes(disk.totalBytes),
                })}{" "}
                {cachePresetKey(cfg.cache) === "everyday"
                  ? t("Everyday (32 GiB) is plenty to start; you have {free} free.", {
                      free: formatBytes(disk.freeBytes),
                    })
                  : t("Suggested because only {free} is free on this disk.", {
                      free: formatBytes(disk.freeBytes),
                    })}
              </p>
            ) : null}
            <CachePresetCards
              selected={cachePresetKey(cfg.cache)}
              onSelect={(preset) => setCfg({ ...cfg, cache: { ...cfg.cache, ...preset.values } })}
            />
          </div>
        ) : null}

        {stepId === "catalog" ? (
          <div className="space-y-6">
            <div className="grid gap-3 sm:grid-cols-2">
              {SETUP_METADATA_SOURCES.map((source) => {
                const provider = builtinMetadataSources[source];
                const status = source === "tmdb" ? tmdb : tvdb;
                const fromEnvironment = status?.keySource === "environment";
                const builtIn = status?.keySource === "built-in";
                const value = metadataKeys[source] ?? cfg.catalog[provider.key];
                return (
                  <section
                    key={source}
                    className="space-y-3 rounded-xl border border-border bg-surface p-4"
                  >
                    <div>
                      <h3 className="text-sm font-semibold text-fg">{provider.name}</h3>
                      <p className="text-sm text-fg-muted">{provider.description()}</p>
                      {builtIn ? <Badge variant="secondary">{t("Built in")}</Badge> : null}
                    </div>
                    {source === "tmdb" && tmdb?.keySource === "built-in" ? (
                      <div className="flex items-center justify-between gap-2 text-sm">
                        <span>{t("Use built-in TMDB")}</span>
                        <Switch
                          aria-label={t("Use built-in TMDB")}
                          checked={tmdbEnabled ?? tmdb.enabled}
                          disabled={saving}
                          onChange={(event) => setTmdbEnabled(event.currentTarget.checked)}
                        />
                      </div>
                    ) : null}
                    {source === "tvdb" && tvdbBundled && tvdb ? (
                      <div className="flex items-center justify-between gap-2 text-sm">
                        <span>{t("Use built-in TheTVDB")}</span>
                        <Switch
                          aria-label={t("Use built-in TheTVDB")}
                          checked={tvdbBuiltIn ?? tvdb.enabled}
                          disabled={saving}
                          onChange={(event) => setTvdbBuiltIn(event.currentTarget.checked)}
                        />
                      </div>
                    ) : null}
                    {fromEnvironment ? (
                      <p className="text-sm text-fg-muted">
                        {t(
                          "Set by the {name} environment variable, which takes precedence over a key saved here.",
                          { name: provider.environment },
                        )}
                      </p>
                    ) : null}
                    <MetadataKeyFields
                      source={source}
                      value={value}
                      test={optTests[source] ?? { status: "idle" }}
                      disabled={saving || metadata.loading}
                      readOnly={fromEnvironment}
                      allowEmptyTest={
                        fromEnvironment ||
                        (source === "tmdb" &&
                          tmdb?.keySource === "built-in" &&
                          (tmdbEnabled ?? tmdb.enabled)) ||
                        (source === "tvdb" && builtIn)
                      }
                      onChange={(key) => {
                        requests.current.delete(`opt:${source}`);
                        setMetadataKeys((current) => ({ ...current, [source]: key }));
                        setOptTests((current) => ({ ...current, [source]: { status: "idle" } }));
                      }}
                      onTest={() =>
                        void runTest("opt", source, () =>
                          provider.test(fromEnvironment ? "" : value.trim()),
                        )
                      }
                    />
                  </section>
                );
              })}
            </div>
            <StarterBundlesCard initialHome={!alreadySetUp && !startingFresh} />
            <Alert variant="info">
              <AlertDescription>
                {t(
                  "Finishing setup locks this admin page to your owner account. You can reopen setup later from General.",
                )}
              </AlertDescription>
            </Alert>
          </div>
        ) : null}
        {stepId === "language" ? (
          <p className="pt-2 text-center text-xs text-fg-muted">
            <Button className="px-4 py-2" variant="link" onClick={() => navigate("/cluster")}>
              {t("Join a cluster instead")}
            </Button>
          </p>
        ) : null}
      </fieldset>
    </WizardLayout>
  );
}
