import type { AdminsRole, AdminsState } from "./admins";
import type {
  ActivityDay,
  AddonCatalogImportList,
  AddonCatalogImportRequest,
  AddonCatalogImportResult,
  AddonCatalogPreview,
  CollectionPreview,
  CollectionSpec,
  CollectionOrder,
  CollectionTemplate,
  CollectionTemplateBundle,
  CollectionTemplateBundleApplyResult,
  CollectionTemplateBundlePreview,
  CollectionUsage,
  FacetName,
  FacetValue,
  LookupKind,
  LookupResult,
  RankerInsight,
  RowInsight,
  TasteOverride,
  TasteProfile,
  TitleCard,
  TitleDetail,
  TitleLibraryStatus,
  Viewer,
  ViewerDetail,
} from "./contract";
import {
  type FacetValueOption,
  type PageDoc,
  type PageImpact,
  type PageKey,
  type PagePreview,
  type PageRow,
  type PageSummary,
  type PreviewRequest,
  type RowPage,
  type RowPreview,
  type SourcesDoc,
  pagePath,
} from "./pages";
import type {
  Bootstrap,
  ClusterSetupRequest,
  ClusterSetupStatus,
  ClusterSettings,
  ClusterStatus,
  ClusterControl,
  ClusterRolePreflight,
  ClusterControlRequest,
  CreatedJoinToken,
  DashboardData,
  DebridProvider,
  DebridStatus,
  DiskInfo,
  UploadBudgetStatus,
  EtherConfig,
  ConfigResponse,
  EtherUser,
  FieldError,
  CatalogEntry,
  IdentityRule,
  IdentityTestResult,
  Indexer,
  IndexerTestResult,
  IndexerOrder,
  IndexerPreviewRequest,
  LLMModel,
  LLMProvider,
  LogSnapshot,
  AuditLogPage,
  QualityAnswer,
  QualityDevices,
  QualityQuestion,
  QualitySummary,
  RequestPreview,
  SiteDefinition,
  SiteTestResult,
  SiteTestStatus,
  SiteUpdateReport,
  SetupStatus,
  SourceStartup,
  SystemLoad,
  TestResult,
  ProviderSpeedResult,
  UpdateNotes,
  UpdateStatus,
  UsenetProvider,
} from "./types";
import { getLocale, t } from "../i18n";

export interface SupportDevice {
  id: string;
  name?: string;
  model?: string;
  product?: string;
  version?: string;
  lastSeen: string;
}

export interface SupportCapture {
  /** The owner-recorded problem a finished recording became. */
  problemId?: string;
  autoFinished?: boolean;
  id: string;
  state: string;
  deviceConfirmed: boolean;
  startedAt: string;
  deadline: string;
  finishedAt?: string;
  category: string;
  note?: string;
  device?: SupportDevice;
  discovery?: SupportDevice[];
  observations: {
    at: string;
    kind: string;
    textKey?: string;
    count?: number;
    status?: number;
    route?: string;
    uncorrelated?: boolean;
    beforeRecording?: boolean;
    code?: string;
    durationMs?: number;
    outcome?: string;
  }[];
  hypotheses: { code: string; text: string; at?: string }[];
  coverage: { collector: string; status: string; detail: string }[];
  preview?: {
    files?: string[];
    identity: {
      usernamesIncluded: boolean;
      addressesIncluded: boolean;
      usernames?: string[];
      addresses?: string[];
      titlesIncluded: boolean;
      explanation: string;
    };
    note?: string;
    redaction: string;
  };
}

export interface SupportStart extends Partial<SupportFinish> {
  deviceId?: string;
  category?: string;
  note?: string;
}

export interface SupportFinish {
  includeTitles: boolean;
  includeUsernames: boolean;
  includeAddresses: boolean;
}

// The console keeps an Ether-issued session that only opens this API and can
// be revoked, never the owner's plex.tv account token.
const TOKEN_KEY = "ether-admin-session";
/** The header the console authenticates with. */
export const SESSION_HEADER = "X-Ether-Admin-Token";

// Earlier consoles stored the plex.tv account token under this key; drop it so
// a browser never keeps that credential at rest.
try {
  localStorage.removeItem("ether-admin-token");
} catch {
  // Storage is unavailable; there is nothing to remove.
}

// A browser may allow reads while rejecting writes (quota/privacy settings).
// Keep the current tab's explicit sign-in/sign-out authoritative in that case.
let sessionToken = "";
let sessionOnly = false;
const tokenListeners = new Set<(token: string) => void>();

export function onTokenChange(fn: (token: string) => void): () => void {
  tokenListeners.add(fn);
  return () => {
    tokenListeners.delete(fn);
  };
}

export function getToken(): string {
  if (sessionOnly) return sessionToken;
  try {
    sessionToken = localStorage.getItem(TOKEN_KEY) ?? "";
  } catch {
    // The current tab can still authenticate without persistent storage.
  }
  return sessionToken;
}
export function setToken(token: string): void {
  const prev = getToken();
  sessionToken = token;
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token);
    else localStorage.removeItem(TOKEN_KEY);
    sessionOnly = false;
  } catch {
    sessionOnly = true;
  }
  if (token !== prev) {
    for (const fn of [...tokenListeners]) {
      try {
        fn(token);
      } catch {
        // Ignore listener errors so credential storage always succeeds.
      }
    }
  }
}

export type CollectionBulkAction = "delete" | "rebuild";
export const MAX_BULK_COLLECTIONS = 500;

export type CollectionBulkResult =
  { id: string; ok: true } | { id: string; ok: false; reason: string };

export const CONFIG_SAVED = "ether:config-saved";
export const WEB_PLAYER_CHANGED = "ether:web-player-changed";
export const CONFIG_SAVE_FAILURE = "ether:config-save-failure";

export class ApiError extends Error {
  status: number;
  code: string;
  fields?: FieldError[];
  configSaveFailure = false;
  phase?: string;
  /** The parsed error response, for endpoints that explain more (e.g. flow validation). */
  body?: unknown;
  constructor(status: number, code: string, message: string, fields?: FieldError[]) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.fields = fields;
  }
}

export function isAbort(err: unknown): boolean {
  return err instanceof DOMException && err.name === "AbortError";
}

export const API_BASE = "/ether/api";

/** True for URLs on this console's own API, the only place the session goes. */
export function isConsoleApiUrl(url: string): boolean {
  try {
    const u = new URL(url, globalThis.location.href);
    return u.origin === globalThis.location.origin && u.pathname.startsWith(API_BASE + "/");
  } catch {
    return false;
  }
}

/** hls.js xhrSetup: sends the session to this console's API and nowhere else. */
export function sessionXhrSetup(xhr: XMLHttpRequest, url: string): void {
  const token = getToken();
  if (token && isConsoleApiUrl(url)) xhr.setRequestHeader(SESSION_HEADER, token);
}

/**
 * Marks a console request as an API call. An auth proxy in front of the
 * console (oauth2-proxy, Authelia) then answers an expired session with 401
 * instead of redirecting to its sign-in page; a polled redirect would start a
 * new proxy sign-in on every tick.
 */
export const API_CALL_HEADERS = {
  Accept: "application/json",
  "X-Requested-With": "XMLHttpRequest",
} as const;

function isProxyRedirect(response: Response): boolean {
  // A manual redirect hides the destination from JavaScript. Console JSON
  // endpoints don't redirect to sign-in, so let the browser navigate instead.
  return (
    response.type === "opaqueredirect" ||
    (response.redirected && new URL(response.url).origin !== window.location.origin)
  );
}

function authHeaders(init: RequestInit, withSession = true): Headers {
  const headers = new Headers(init.headers);
  const token = getToken();
  if (withSession) {
    headers.set("X-Requested-With", API_CALL_HEADERS["X-Requested-With"]);
    if (token) headers.set(SESSION_HEADER, token);
  }
  const method = (init.method ?? "GET").toUpperCase();
  if (method !== "GET" && method !== "HEAD") {
    headers.set("X-Ether-Request", "1");
    if (init.body != null && !(init.body instanceof FormData) && !headers.has("Content-Type"))
      headers.set("Content-Type", "application/json");
  }
  return headers;
}

export async function apiFetch<T>(
  path: string,
  init: RequestInit = {},
  read?: (res: Response) => Promise<T>,
): Promise<T> {
  let res: Response;
  try {
    const headers = authHeaders(init);
    if (!headers.has("Accept")) headers.set("Accept", API_CALL_HEADERS.Accept);
    headers.set("X-Ether-Scoped-Artwork", "1");
    res = await fetch(API_BASE + path, { redirect: "manual", ...init, headers });
  } catch (e) {
    if (isAbort(e)) throw e;
    throw new ApiError(
      0,
      "network",
      t("Could not reach the Ether server: {error}", { error: (e as Error).message }),
    );
  }
  if (isProxyRedirect(res)) throw new ApiError(401, "proxy_redirect", res.statusText);
  if (res.ok && read) return read(res);
  const text = await res.text();
  let data: unknown = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (!res.ok) {
    const body = data as {
      code?: string;
      error?:
        | string
        | {
            code?: string;
            message?: string;
            fields?: FieldError[];
            phase?: string;
            minEther?: string;
            params?: Record<string, string>;
          };
    } | null;
    const rawErr = body?.error;
    const errObj = typeof rawErr === "object" && rawErr !== null ? rawErr : null;
    const errMsg =
      errObj?.code === "plugin_needs_newer_ether" && typeof errObj.minEther === "string"
        ? t("This plugin needs Ether {version} or later. Update Ether and try again.", {
            version: errObj.minEther,
          })
        : typeof rawErr === "string"
          ? rawErr
          : (errObj?.message ?? t("Request failed ({status})", { status: res.status }));
    const errCode = errObj?.code ?? body?.code ?? "http";
    const fields = errObj?.fields?.map((field) =>
      field.field === "server.trustedProxyCIDRs"
        ? { ...field, message: t("Enter a specific proxy IP address, subnet, or host name.") }
        : field.field === "server.homeNetworks" &&
            (field.message ===
              "enter a specific IP address, subnet, or fully qualified host name" ||
              field.message ===
                "Enter a specific address, such as 192.168.7.129, 192.168.7.0/24, or home.example.com.")
          ? {
              ...field,
              message: t(
                "Enter a specific address, such as 192.168.7.129, 192.168.7.0/24, or home.example.com.",
              ),
            }
          : field,
    );
    const setupParams =
      errCode === "database_move" || errCode === "cluster_setup" ? errObj?.params : undefined;
    const error = new ApiError(
      res.status,
      errCode,
      setupParams ? t(errMsg, setupParams) : errMsg,
      fields,
    );
    error.phase = errObj?.phase;
    error.body = data;
    if (
      fields?.length &&
      /^(PUT|PATCH)$/.test(init.method ?? "") &&
      /^\/config(?:\/|$)/.test(path)
    ) {
      error.configSaveFailure = true;
      window.dispatchEvent(new CustomEvent(CONFIG_SAVE_FAILURE, { detail: error }));
    }
    throw error;
  }
  if (/^(PUT|PATCH)$/.test(init.method ?? "") && /^\/config(?:\/|$)/.test(path)) {
    window.dispatchEvent(new Event(CONFIG_SAVED));
  }
  if (
    /^(PUT|PATCH)$/.test(init.method ?? "") &&
    /^\/frontends\/(?:vela|jellyfin)\/(?:enabled|settings)$/.test(path)
  ) {
    window.dispatchEvent(new Event(WEB_PLAYER_CHANGED));
  }
  return data as T;
}

/**
 * Fetch a streaming console API response (Ask Ether turns) with the same
 * session and CSRF headers as apiFetch. The caller owns the Response body.
 */
export async function apiStream(path: string, init: RequestInit = {}): Promise<Response> {
  const headers = authHeaders(init);
  if (!headers.has("Accept")) headers.set("Accept", "text/event-stream, application/json");
  return fetch(API_BASE + path, { ...init, headers });
}

let routeImagesThroughFetch = false;

/** Load /ether/api images through fetch() even without a token (mock mode). */
export function routeApiImagesThroughFetch(on: boolean): void {
  routeImagesThroughFetch = on;
}

/** True when an image URL must be fetched with headers rather than put in an <img>. */
export function imageNeedsFetch(src: string | null | undefined): boolean {
  if (!src) return false;
  if (routeImagesThroughFetch && src.startsWith("/vela/v0/branding/")) return true;
  return Boolean(src.startsWith(API_BASE) && (routeImagesThroughFetch || getToken()));
}

/** Fetch an authenticated console image, keeping the response headers. */
export async function apiImage(url: string, signal?: AbortSignal): Promise<Response> {
  const res = await fetch(url, { headers: authHeaders({}, isConsoleApiUrl(url)), signal });
  if (!res.ok)
    throw new ApiError(
      res.status,
      "http",
      t("Image request failed ({status})", { status: res.status }),
    );
  return res;
}

// TMDB is the only external image origin the console loads directly.
function remoteArtworkSource(src: string, includeTMDB = false): string | undefined {
  if (!globalThis.location) return;
  try {
    const url = new URL(src, globalThis.location.href);
    if (url.protocol !== "http:" && url.protocol !== "https:") return;
    if (
      url.origin === globalThis.location.origin ||
      (!includeTMDB && url.origin === "https://image.tmdb.org")
    )
      return;
    return url.href;
  } catch {
    return;
  }
}

const remoteArtworkProxy = API_BASE + "/image/remote";

function scopedArtworkRequest(src: string) {
  if (!src.startsWith(remoteArtworkProxy + "?")) return;
  const query = new URLSearchParams(src.slice(remoteArtworkProxy.length + 1));
  return { url: query.get("url"), plugin: query.get("plugin"), proof: query.get("proof") };
}

export function consoleImageNeedsFetch(src: string | null | undefined): boolean {
  return Boolean(
    src && (scopedArtworkRequest(src) || remoteArtworkSource(src) || imageNeedsFetch(src)),
  );
}

/** Load remote artwork through Ether, with the same session and CSRF headers as JSON calls. */
export async function consoleImage(
  src: string,
  signal?: AbortSignal,
  resourceToken?: string,
): Promise<Response> {
  const remote = remoteArtworkSource(src, resourceToken !== undefined);
  const proxyBody = scopedArtworkRequest(src) ?? (remote ? { url: remote } : undefined);
  if (!proxyBody && !resourceToken) return apiImage(src, signal);
  const withSession = Boolean(proxyBody) || isConsoleApiUrl(src);
  const headers = resourceToken && withSession ? { [SESSION_HEADER]: resourceToken } : undefined;
  const request: RequestInit = proxyBody
    ? { method: "POST", body: JSON.stringify(proxyBody), headers, signal }
    : { headers, signal };
  const res = await fetch(proxyBody ? remoteArtworkProxy : src, {
    ...request,
    redirect: "error",
    headers: authHeaders(request, withSession),
  });
  if (!res.ok)
    throw new ApiError(
      res.status,
      "http",
      t("Image request failed ({status})", { status: res.status }),
    );
  return res;
}

/** Fetch an authenticated binary resource (artwork) as a Blob. */
export async function apiBlob(url: string, signal?: AbortSignal): Promise<Blob> {
  return (await apiImage(url, signal)).blob();
}

function send<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  return apiFetch<T>(path, {
    method,
    body: body === undefined ? undefined : JSON.stringify(body),
    signal,
  });
}
const post = <T>(path: string, body?: unknown, signal?: AbortSignal) =>
  send<T>("POST", path, body ?? {}, signal);
const put = <T>(path: string, body: unknown) => send<T>("PUT", path, body);

function qs(params: Record<string, string | number | undefined | null>): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params))
    if (v !== undefined && v !== null && v !== "") q.set(k, String(v));
  const s = q.toString();
  return s ? `?${s}` : "";
}

export interface SignInLockout {
  key: string;
  namespace: string;
  scope: string;
  remoteIp?: string;
  identity?: string;
  app?: string;
  attempts: number;
  limit: number;
  remainingMs: number;
  expiresAt: string;
}

export type TestFn = () => Promise<TestResult>;

function withIndexerTestNote<T extends IndexerTestResult>(res: T): T {
  if (!res.ok || !res.note) return res;
  const time = new Intl.DateTimeFormat(getLocale(), {
    month: "short",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
    timeZone: "UTC",
    timeZoneName: "short",
  }).format(new Date(res.note.dailyCapResetAt * 1000));
  return {
    ...res,
    message: t(
      "Connected. Ether has used up its daily cap. Searches resume at {time} or when you raise the cap.",
      { time },
    ),
  };
}

export const api = {
  // ---- Bootstrap, sign-in, setup -----------------------------------------
  redeemSetupCode: (code: string) => post<{ ok: boolean }>("/setup/code", { code }),
  bootstrap: () => apiFetch<Bootstrap>("/bootstrap"),
  localSignIn: (username: string, password: string) =>
    post<{ token: string }>("/auth/local", { username, password }),
  requestOwnerReset: () => post<{ ok: boolean }>("/auth/owner-reset/request"),
  verifyOwnerReset: (code: string) =>
    post<{ token: string; username: string }>("/auth/owner-reset/verify", { code }),
  completeOwnerReset: (token: string, username: string, password: string) =>
    post<{ token: string }>("/auth/owner-reset/complete", { token, username, password }),
  localSetup: (username: string, password: string) =>
    post<{ token: string }>("/setup/local", { username, password }),
  signInStart: () => post<{ handle: string; code: string; authUrl: string }>("/auth/pin"),
  signInPoll: (handle: string) =>
    apiFetch<{ done: boolean; token?: string }>(`/auth/pin/${encodeURIComponent(handle)}`, {
      method: "POST",
    }),
  /** Exchanges a pasted owner Plex token for a console session. */
  createSession: (plexToken: string) =>
    apiFetch<{ done: boolean; token: string }>("/auth/session", {
      method: "POST",
      headers: { "X-Plex-Token": plexToken },
    }),
  /** Ends this console's session on the server. */
  signOut: () => apiFetch<{ ok: boolean }>("/auth/session", { method: "DELETE" }),
  listLockouts: async () =>
    (await apiFetch<{ lockouts: SignInLockout[] }>("/auth/lockouts")).lockouts ?? [],
  clearLockout: (key: string) =>
    apiFetch<{ ok: boolean; cleared: boolean }>(`/auth/lockouts/${encodeURIComponent(key)}`, {
      method: "DELETE",
    }),
  clearAllLockouts: () =>
    apiFetch<{ ok: boolean; cleared: number }>("/auth/lockouts", { method: "DELETE" }),
  setupStatus: () => apiFetch<SetupStatus>("/setup/status"),
  setupComplete: (skippedSteps: ("sources" | "indexers")[] = []) =>
    post<SetupStatus>("/setup/complete", { skippedSteps }),
  setupReopen: () => post<SetupStatus>("/setup/reopen"),
  pinStart: () => post<{ id: string; code: string; authUrl: string }>("/plex/pin"),
  pinPoll: (id: string) =>
    apiFetch<{ done: boolean }>(`/plex/pin/${encodeURIComponent(id)}`, { method: "POST" }),
  claim: (code?: string) =>
    post<{ ok: boolean }>("/plex/claim", code === undefined ? undefined : { code }),
  checkPlexRemote: () =>
    post<{
      state: string;
      reason?: string;
      address?: string;
      checkedAt?: string;
      complete: boolean;
    }>("/plex/remote/check"),
  syncPlexFriends: () => post<{ ok: boolean }>("/plex/friends/sync"),

  // ---- Config ---------------------------------------------------------------
  getConfig: async () => (await apiFetch<ConfigResponse>("/config")).config,
  getConfigDefaults: async () => (await apiFetch<ConfigResponse>("/config/defaults")).config,
  getConfigComparison: () =>
    apiFetch<{ config: EtherConfig; defaults: EtherConfig }>("/config?include=defaults"),
  getConfigResponse: (includeStreamLimit: boolean) =>
    apiFetch<ConfigResponse>(includeStreamLimit ? "/config?include=streamLimit" : "/config"),
  putConfig: async (config: EtherConfig) =>
    (await put<{ config: EtherConfig }>("/config", config)).config,
  getSection: <T>(section: string) =>
    apiFetch<{
      section: string;
      value: T;
      defaultUserAgent?: string;
      warnings?: FieldError[];
      environment?: {
        releaseBlocklistUrls?: boolean;
        operatorReleaseBlocklistUrls?: string[] | null;
        releaseHealthHubUrl?: boolean;
        operatorReleaseHealthHubUrl?: string;
        operatorReleaseHealthDefaults?: {
          lookup: boolean;
          report: boolean;
          playEvents: boolean;
        } | null;
      };
    }>(`/config/${section}`),
  putSection: (section: string, value: unknown) =>
    put<{ section: string; value: unknown }>(`/config/${section}`, value),

  // ---- Quality: who gets what -------------------------------------------------
  /** Device kinds, device types, apps and seen devices a rule can match. */
  qualityDevices: async (signal?: AbortSignal): Promise<QualityDevices> => {
    const [devices, catalogue] = await Promise.all([
      apiFetch<QualityDevices>("/quality/devices", { signal }),
      // The app catalogue knows which device types each app runs on, which
      // tells two rules for different devices apart. Optional: without it
      // an app is taken to run anywhere.
      apiFetch<{
        apps?: { protocol: string; name: string; devices?: string[] | null }[] | null;
      }>("/playback/policy", { signal }).catch(() => null),
    ]);
    const runsOn = new Map(
      (catalogue?.apps ?? []).map((a) => [`${a.protocol}:${a.name}`, a.devices ?? []]),
    );
    return {
      ...devices,
      apps:
        devices.apps?.map((a) =>
          a.devices?.length || !runsOn.get(a.id)?.length ? a : { ...a, devices: runsOn.get(a.id) },
        ) ?? null,
    };
  },
  qualitySummary: (
    params: { viewer?: number | string; device?: string } = {},
    signal?: AbortSignal,
  ) => apiFetch<QualitySummary>(`/quality/summary${qs(params)}`, { signal }),
  explainQuality: (question: QualityQuestion, signal?: AbortSignal) =>
    post<QualityAnswer>("/quality/explain", question, signal),

  // ---- Integration tests ----------------------------------------------------
  testProviderSpeed: (kind: "usenet" | "debrid", id: string, signal?: AbortSignal) =>
    post<ProviderSpeedResult>(`/test/${kind}/${encodeURIComponent(id)}/speed`, {}, signal),
  testUsenet: (p: UsenetProvider) => post<TestResult>("/test/usenet", p),
  setupPreset: (id: string) =>
    apiFetch<{ name: string; url: string }>(`/setup/presets/${encodeURIComponent(id)}`),
  testIndexer: (ix: Indexer) =>
    post<IndexerTestResult>("/test/indexer", ix).then(withIndexerTestNote),
  /** The one indexer search order: owner indexers and plugin sources together. */
  indexerOrder: (signal?: AbortSignal) => apiFetch<IndexerOrder>("/indexer-order", { signal }),
  saveIndexerOrder: (order: string[]) => put<IndexerOrder>("/indexer-order", { order }),
  previewIndexer: (req: IndexerPreviewRequest) => post<RequestPreview>("/indexer/preview", req),
  testIndexerIdentity: (indexerId: string, rules?: IdentityRule[]) =>
    post<IdentityTestResult>("/test/indexer-identity", {
      indexerId,
      ...(rules ? { rules } : {}),
    }).then(withIndexerTestNote),
  testDebrid: (p: DebridProvider) => post<TestResult>("/test/debrid", p),
  testTVDB: (key: string) => post<TestResult>("/test/tvdb", { key }),
  testFanart: (key: string) => post<TestResult>("/test/fanart", { key }),
  testTMDB: (key: string) => post<TestResult>("/test/tmdb", { key }),
  testIntroDB: (apiKey: string) => post<TestResult>("/test/introdb", { apiKey }),
  testOpenSubtitles: (cfg: EtherConfig["openSubtitles"]) =>
    post<TestResult>("/test/opensubtitles", cfg),
  testSubDL: (cfg: EtherConfig["subdl"]) => post<TestResult>("/test/subdl", cfg),
  testSubSource: (cfg: EtherConfig["subsource"]) => post<TestResult>("/test/subsource", cfg),
  testNapisy24: () => post<TestResult>("/test/napisy24", {}),
  testNapiProjekt: () => post<TestResult>("/test/napiprojekt", {}),
  testLLM: (cfg: EtherConfig["llm"]) => post<TestResult>("/test/llm", cfg),
  llmProviders: async () =>
    (await apiFetch<{ providers: LLMProvider[] }>("/llm/providers")).providers,
  /** Models for unsaved settings; a provider failure comes back as `error`. */
  llmModels: (cfg: EtherConfig["llm"], signal?: AbortSignal) =>
    post<{ models: LLMModel[]; error?: string }>("/llm/models", cfg, signal),
  testTrakt: (cfg: EtherConfig["trakt"]) => post<TestResult>("/test/trakt", cfg),
  outboundConnection: (
    target: { host: string; route: string; scheme: string; port: string },
    signal?: AbortSignal,
  ) =>
    apiFetch<{ proxy: string; rule: string; locked: string; unavailable: boolean }>(
      `/outbound/connection?${new URLSearchParams(target)}`,
      { signal },
    ),
  saveProxyRule: async (edit: import("./types").ProxyRuleEdit) =>
    (await put<{ config: EtherConfig }>("/outbound/rules", edit)).config,
  checkOutbound: (cfg: EtherConfig["outbound"]) =>
    post<{
      sourceIp?: string;
      sourceError?: string;
      publishedIp?: string;
      publishedError?: string;
      remoteAccess?: boolean;
      proxyEnabled?: boolean;
      plexTvIp?: string;
      plexTvError?: string;
    }>("/outbound/check", cfg),

  // ---- Built-in indexer sites ------------------------------------------------------
  sites: {
    definitions: async () =>
      (await apiFetch<{ definitions: SiteDefinition[] | null }>("/indexer-sites/definitions"))
        .definitions ?? [],
    upload: async (yaml: string) =>
      (await post<{ definition: SiteDefinition }>("/indexer-sites/definitions", { yaml }))
        .definition,
    remove: (id: string) =>
      apiFetch<{ removed: string }>(`/indexer-sites/definitions/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),
    catalog: async (refresh = false) =>
      (
        await apiFetch<{ entries: CatalogEntry[] | null }>(
          `/indexer-sites/catalog${refresh ? "?refresh=1" : ""}`,
        )
      ).entries ?? [],
    install: async (id: string) =>
      (await post<{ definition: SiteDefinition }>("/indexer-sites/catalog/install", { id }))
        .definition,
    update: () => post<SiteUpdateReport>("/indexer-sites/update"),
    test: (ix: Indexer) => post<SiteTestResult>("/indexer-sites/test", ix),
    status: async () =>
      (await apiFetch<{ statuses: SiteTestStatus[] | null }>("/indexer-sites/status")).statuses ??
      [],
  },

  // ---- Status ----------------------------------------------------------------
  dashboard: () => apiFetch<DashboardData>("/dashboard"),
  systemLoad: (signal?: AbortSignal) => apiFetch<SystemLoad>("/system/load", { signal }),
  debridStatus: async () =>
    (await apiFetch<{ value: DebridStatus | null }>("/status/debrid")).value,
  uploadBudgetStatus: async (signal?: AbortSignal) =>
    (await apiFetch<{ value: UploadBudgetStatus | null }>("/status/upload-budget", { signal }))
      .value,
  sourceStartup: async () =>
    (await apiFetch<{ value: { startup: SourceStartup[] } | null }>("/status/sources")).value
      ?.startup ?? [],
  disk: (path: string) => apiFetch<DiskInfo>(`/disk${qs({ path })}`),
  logs: (params: {
    limit?: number;
    level?: string;
    q?: string;
    category?: string;
    component?: string;
  }) => apiFetch<LogSnapshot>(`/logs${qs(params)}`),
  clearLogs: () => apiFetch<{ ok: boolean; oldestId?: number }>("/logs", { method: "DELETE" }),
  admins: () => apiFetch<AdminsState>("/admins"),
  saveAdminsRole: (role: Partial<AdminsRole>) =>
    role.id
      ? put<AdminsRole>(`/admins/roles/${role.id}`, role)
      : post<AdminsRole>("/admins/roles", role),
  deleteAdminsRole: (id: number) =>
    apiFetch<{ ok: boolean }>(`/admins/roles/${id}`, { method: "DELETE" }),
  setAdminsMember: (userId: number, roleId: number) =>
    put<{ ok: boolean }>(`/admins/members/${userId}`, { roleId }),
  removeAdminsMember: (userId: number) =>
    apiFetch<{ ok: boolean }>(`/admins/members/${userId}`, { method: "DELETE" }),
  auditlog: (
    params: {
      q?: string;
      /** Comma-separated categories; empty keeps all. */
      category?: string;
      before?: number;
      cursor?: string;
      limit?: number;
    },
    signal?: AbortSignal,
  ) => apiFetch<AuditLogPage>(`/audit-log${qs(params)}`, { signal }),
  supportDevices: () => apiFetch<{ devices: SupportDevice[] }>("/support/devices"),
  supportStart: (body: SupportStart) => post<SupportCapture>("/support/captures", body),
  supportGet: (id: string) =>
    apiFetch<SupportCapture>(`/support/captures/${encodeURIComponent(id)}`),
  supportSelect: (id: string, deviceId: string) =>
    post<SupportCapture>(`/support/captures/${encodeURIComponent(id)}/device`, { deviceId }),
  supportFlags: (id: string, body: SupportFinish) =>
    send<void>("PATCH", `/support/captures/${encodeURIComponent(id)}/flags`, body),
  supportFinish: (id: string, body: SupportFinish) =>
    post<SupportCapture>(`/support/captures/${encodeURIComponent(id)}/finish`, body),
  supportDiscard: (id: string) =>
    apiFetch<{ ok: boolean }>(`/support/captures/${encodeURIComponent(id)}`, { method: "DELETE" }),
  supportArchive: (id: string) =>
    apiFetch(`/support/captures/${encodeURIComponent(id)}/archive`, {}, (res) => res.blob()),

  maintenanceStatus: (signal?: AbortSignal) =>
    apiFetch<{ canRun: boolean; tasks: MaintenanceTask[] }>("/maintenance", { signal }),
  runMaintenance: (task: string, confirmed: boolean) =>
    post<{ confirmationRequired?: boolean }>(`/maintenance/${encodeURIComponent(task)}`, {
      confirmed,
    }),

  // ---- Updates -----------------------------------------------------------------
  resumeAutomaticUpdates: () => post<UpdateStatus>("/updates/resume-automatic", {}),
  checkUpdates: () => post<UpdateStatus>("/updates/check", {}),
  updateStatus: () => apiFetch<UpdateStatus>("/updates/"),
  updateNow: (force = false) => post<UpdateStatus>("/updates/apply", { force }),
  updateNotes: (version: string, signal?: AbortSignal) =>
    apiFetch<UpdateNotes>(`/updates/notes${qs({ version })}`, { signal }),
  dismissUpdateNotes: (version: string) => post<void>("/updates/notes/dismiss", { version }),
  velaNotes: (version: string, signal?: AbortSignal) =>
    post<UpdateNotes>("/vela/notes", { version }, signal),

  // ---- Cluster ---------------------------------------------------------------------
  clusterSetupStatus: (signal?: AbortSignal) =>
    apiFetch<ClusterSetupStatus>("/cluster/setup", { signal }),
  checkClusterSetup: (request: ClusterSetupRequest) =>
    post<{ ok: boolean }>("/cluster/setup/check", request),
  applyClusterSetup: (request: ClusterSetupRequest) =>
    post<{ state: string }>("/cluster/setup/apply", request),
  setClusterLiveTVNode: (nodeId: string) => send<void>("PATCH", "/cluster/live-tv", { nodeId }),
  updateClusterNode: (body: { weight?: number; draining?: boolean }) =>
    send<{ weight: number; draining: boolean }>("PATCH", "/cluster/node", body),
  clusterRolePreflight: (id: string, boot: string, signal?: AbortSignal, roles?: string) =>
    apiFetch<ClusterRolePreflight>(
      `/cluster/nodes/${encodeURIComponent(id)}/role-preflight${qs({ boot, roles })}`,
      { signal },
    ),
  clusterControl: (id: string, boot: string, signal?: AbortSignal) =>
    apiFetch<ClusterControl>(
      `/cluster/nodes/${encodeURIComponent(id)}/control?boot=${encodeURIComponent(boot)}`,
      { signal },
    ),
  updateClusterControl: (id: string, request: ClusterControlRequest) =>
    post<ClusterControl>(`/cluster/nodes/${encodeURIComponent(id)}/control`, request),
  removeClusterNode: (id: string) =>
    apiFetch<null>(`/cluster/nodes/${encodeURIComponent(id)}`, { method: "DELETE" }),
  clusterConsole: (signal?: AbortSignal) =>
    apiFetch<import("./types").ClusterConsole>("/cluster/console", { signal }),
  clusterStatus: (signal?: AbortSignal) => apiFetch<ClusterStatus>("/cluster/", { signal }),
  clusterSettings: (signal?: AbortSignal) =>
    apiFetch<ClusterSettings>("/cluster/settings", { signal }),
  createJoinToken: (ttlMinutes: number) =>
    post<CreatedJoinToken>("/cluster/join-tokens", { ttlMinutes }),
  revokeJoinToken: (id: string) =>
    apiFetch<null>(`/cluster/join-tokens/${encodeURIComponent(id)}`, { method: "DELETE" }),

  // ---- Users (limits) ----------------------------------------------------------
  users: async () => (await apiFetch<{ users: EtherUser[] | null }>("/users")).users ?? [],
  updateUser: async (id: number, patch: Partial<EtherUser>) =>
    (await send<{ user: EtherUser }>("PATCH", `/users/${id}`, patch)).user,

  // ---- Collection Studio ------------------------------------------------------
  collections: async () =>
    (
      await apiFetch<{ collections: CollectionSpec[] | null } | null>("/collections/list", {
        method: "POST",
      })
    )?.collections ?? [],
  collectionOrder: () => apiFetch<{ mode: CollectionOrder }>("/collections/order"),
  setCollectionOrder: (mode: CollectionOrder, ids?: string[]) =>
    put<{ mode: CollectionOrder }>("/collections/order", { mode, ids }),
  collection: (id: string) => apiFetch<CollectionSpec>(`/collections/${encodeURIComponent(id)}`),
  createCollection: (spec: CollectionSpec) => post<CollectionSpec>("/collections", spec),
  updateCollection: (id: string, spec: CollectionSpec) =>
    put<CollectionSpec>(`/collections/${encodeURIComponent(id)}`, spec),
  setCollectionFavorite: (id: string, favorite: boolean) =>
    put<null>(`/collections/${encodeURIComponent(id)}/favorite`, { favorite }),
  resetEtherCollection: (id: string) =>
    post<CollectionSpec>(`/collections/${encodeURIComponent(id)}/reset`),
  deleteCollection: (id: string) =>
    apiFetch<null>(`/collections/${encodeURIComponent(id)}`, { method: "DELETE" }),
  bulkCollections: (ids: string[], action: CollectionBulkAction) =>
    post<{ results: CollectionBulkResult[] }>("/collections/bulk", { ids, action }),
  previewCollection: (
    spec: CollectionSpec,
    signal?: AbortSignal,
    n?: number,
    compareBuild?: "true",
  ) => post<CollectionPreview>(`/collections/preview${qs({ n, compareBuild })}`, spec, signal),
  savedCollectionBuild: (id: string, signal?: AbortSignal) =>
    apiFetch<{ items: TitleCard[]; lastBuiltAt?: string }>(
      `/collections/${encodeURIComponent(id)}/saved-build`,
      { signal },
    ),
  /** The Recommendations pages and rows that show this collection ("Used on"). */
  collectionUsage: async (id: string, signal?: AbortSignal) =>
    (await api.collectionUsageDetails(id, signal))?.uses ?? [],
  collectionUsageDetails: (id: string, signal?: AbortSignal) =>
    apiFetch<CollectionUsage | null>(`/collections/${encodeURIComponent(id)}/usage`, { signal }),
  rebuildCollection: async (id: string) => {
    const job = await post<{ job: string; id: string }>(
      `/collections/${encodeURIComponent(id)}/rebuild`,
    );
    const path = `/collections/${encodeURIComponent(job.id)}/rebuild${qs({ job: job.job, wait: 1 })}`;
    for (;;) {
      const result = await apiFetch<
        { status: "running" } | { itemCount: number; lastBuiltAt: string }
      >(path);
      if ("itemCount" in result) return result;
    }
  },
  templates: async () =>
    (await apiFetch<{ templates: CollectionTemplate[] | null }>("/collections/templates"))
      .templates ?? [],
  templateBundles: async () =>
    (
      await apiFetch<{ bundles: CollectionTemplateBundle[] | null }>(
        "/collections/template-bundles",
      )
    ).bundles ?? [],
  previewTemplateBundle: (id: string) =>
    post<CollectionTemplateBundlePreview>(
      `/collections/template-bundles/${encodeURIComponent(id)}/preview`,
    ),
  applyTemplateBundle: (id: string, templateIds?: string[]) =>
    post<CollectionTemplateBundleApplyResult>(
      `/collections/template-bundles/${encodeURIComponent(id)}/apply`,
      templateIds === undefined ? undefined : { templateIds },
    ),
  addonCatalogImports: async (): Promise<AddonCatalogImportList> => {
    const res = await apiFetch<AddonCatalogImportList | null>("/collections/addon-imports");
    return {
      imports: res?.imports ?? [],
      availableAddons: res?.availableAddons ?? [],
    };
  },
  previewAddonCatalogImport: (req: { url?: string; addonId?: string; lan?: boolean }) =>
    post<AddonCatalogPreview>("/collections/addon-imports/preview", req),
  applyAddonCatalogImport: (req: AddonCatalogImportRequest) =>
    post<AddonCatalogImportResult>("/collections/addon-imports", req),
  syncAddonCatalogImport: (addonId: string) =>
    post<AddonCatalogImportResult>(
      `/collections/addon-imports/${encodeURIComponent(addonId)}/sync`,
    ),
  deleteAddonCatalogImport: (addonId: string, deleteCollections = false) =>
    apiFetch<null>(
      `/collections/addon-imports/${encodeURIComponent(addonId)}${qs({ deleteCollections: deleteCollections ? 1 : undefined })}`,
      { method: "DELETE" },
    ),
  artworkUrl: (id: string, w: number, version?: string) =>
    `${API_BASE}/collections/${encodeURIComponent(id)}/artwork${qs({ w, v: version })}`,

  // ---- Catalogue helpers ---------------------------------------------------------
  browseCatalog: (
    params: {
      libraryId?: number;
      noTotal?: string;
      cursor?: string;
      lexical?: string;
      after?: string;
      filter?: string;
      secondarySort?: string;
      secondaryDesc?: string;
      desc?: string;
      ruleVisibility?: string;
      rules?: string;
      ruleFallback?: string;
      q?: string;
      type?: string;
      genre?: string;
      decade?: string;
      waiting?: string;
      sort?: string;
      offset?: number;
      limit?: number;
    },
    signal?: AbortSignal,
  ) =>
    apiFetch<{
      items: TitleCard[];
      total: number;
      totalExact?: boolean;
      hasMore?: boolean;
      nextCursor?: string;
      titleQuery?: boolean;
    }>(`/catalog/browse${qs(params)}`, { method: "POST", signal }),
  searchCatalog: async (
    q: string,
    type?: string,
    limit = 24,
    signal?: AbortSignal,
    all?: boolean,
    includeEpisodes?: boolean,
  ) =>
    (
      await apiFetch<{ items: TitleCard[] | null }>(
        `/catalog/search${qs({ q, type, limit, all: all ? 1 : undefined, includeEpisodes: includeEpisodes ? 1 : undefined })}`,
        { method: "POST", signal },
      )
    ).items ?? [],
  facets: async (type: string, facet: FacetName) =>
    (
      await apiFetch<{ values: FacetValue[] | null }>(`/catalog/facets${qs({ type, facet })}`, {
        method: "POST",
      })
    ).values ?? [],
  lookup: async (kind: LookupKind, q: string, region?: string, signal?: AbortSignal) =>
    (
      await apiFetch<{ results: LookupResult[] | null }>(
        `/catalog/lookup${qs({ kind, q, region })}`,
        { signal },
      )
    ).results ?? [],
  title: (key: string, signal?: AbortSignal) =>
    apiFetch<TitleDetail>(`/catalog/title/${encodeURIComponent(key)}`, { method: "POST", signal }),
  titleLibrary: (key: string, signal?: AbortSignal) =>
    apiFetch<TitleLibraryStatus>(`/catalog/title/${encodeURIComponent(key)}/library`, { signal }),
  includeTitle: (key: string) =>
    put<TitleLibraryStatus>(`/catalog/title/${encodeURIComponent(key)}/library`, {}),
  removeIncludedTitle: (key: string) =>
    send<TitleLibraryStatus>("DELETE", `/catalog/title/${encodeURIComponent(key)}/library`),

  // ---- Viewers -------------------------------------------------------------------
  viewers: async () => (await apiFetch<{ viewers: Viewer[] | null }>("/viewers")).viewers ?? [],
  viewer: (id: number, signal?: AbortSignal) =>
    apiFetch<ViewerDetail>(`/viewers/${id}`, { signal }),
  taste: (id: number) => apiFetch<TasteProfile>(`/viewers/${id}/taste`),
  putOverrides: (id: number, overrides: TasteOverride[]) =>
    put<TasteProfile>(`/viewers/${id}/taste/overrides`, { overrides }),
  refreshViewer: (id: number) => post<null>(`/viewers/${id}/refresh`),

  // ---- Recommendations: pages of rows ------------------------------------------
  pages: () => apiFetch<PageSummary[]>("/pages"),
  page: (key: PageKey, signal?: AbortSignal) => apiFetch<PageDoc>(`${pagePath(key)}`, { signal }),
  /** Saves the whole page; the server answers 409 when someone else saved it first. */
  putPage: (page: RowPage, variant?: number) =>
    apiFetch<PageDoc>(`${pagePath(page.key)}${qs({ variant })}`, {
      method: "PUT",
      body: JSON.stringify(page),
      headers: { "If-Match": String(page.revision) },
    }),
  resetPage: (key: PageKey) => apiFetch<PageDoc>(`${pagePath(key)}`, { method: "DELETE" }),
  /** The page's default rows (Reset to default); nothing is saved. */
  pageTemplate: (key: PageKey) => apiFetch<RowPage>(`${pagePath(key)}/template`),
  pageSources: (key: PageKey, signal?: AbortSignal) =>
    apiFetch<SourcesDoc>(`${pagePath(key)}/sources`, { signal }).then((doc) => ({
      ...doc,
      sources: doc.sources.map((source) => {
        if (source.kind === "watchlist") {
          return {
            ...source,
            title: t("Watchlist"),
            description: t("Titles on the viewer’s watchlist."),
            params: source.params?.map((param) =>
              param.key === "splitByAvailability"
                ? { ...param, label: t("Split by availability") }
                : param,
            ),
          };
        }
        if (source.kind === "collection-cards") {
          return {
            ...source,
            title: t("Collections"),
            description: t("Show collections as clickable cards."),
          };
        }
        return source;
      }),
    })),
  previewPage: (key: PageKey, body: PreviewRequest, signal?: AbortSignal) =>
    post<PagePreview>(`${pagePath(key)}/preview`, body, signal),
  previewPageRow: (
    key: PageKey,
    body: PreviewRequest & { row: PageRow; collectionPage?: boolean },
    signal?: AbortSignal,
  ) => post<RowPreview>(`${pagePath(key)}/rows/preview`, body, signal),
  pageImpact: (key: PageKey, page: RowPage, signal?: AbortSignal) =>
    post<PageImpact>(`${pagePath(key)}/impact`, { page }, signal),
  facetValues: (library: number, facet: string, q: string, signal?: AbortSignal) =>
    apiFetch<{ values: FacetValueOption[] | null }>(
      `/row-sources/facets/${library}/${encodeURIComponent(facet)}${qs({ q })}`,
      { signal },
    ),

  // ---- Insights ---------------------------------------------------------------------
  rowInsights: async () =>
    (await apiFetch<{ rows: RowInsight[] | null }>("/insights/rows")).rows ?? [],
  /** The learned ranking model's state (bare or wrapped as { ranker }). */
  rankerInsight: async (): Promise<RankerInsight> => {
    const r = await apiFetch<RankerInsight | { ranker: RankerInsight }>("/insights/ranker");
    return "ranker" in r ? r.ranker : r;
  },
  activity: async () => {
    const tz = -new Date().getTimezoneOffset();
    return (
      (await apiFetch<{ days: ActivityDay[] | null }>(`/insights/activity?tz=${tz}`)).days ?? []
    );
  },
};

/**
 * A random v4 UUID. crypto.randomUUID only exists in secure contexts, and owners
 * open the console over plain HTTP on their LAN, so fall back to getRandomValues.
 */
export function uuid(): string {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  const b = crypto.getRandomValues(new Uint8Array(16));
  b[6] = (b[6]! & 0x0f) | 0x40;
  b[8] = (b[8]! & 0x3f) | 0x80;
  const h = Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

export function newId(prefix: string): string {
  const rand = Math.random().toString(36).slice(2, 8);
  return `${prefix}-${rand}`;
}

/** Turn any thrown value into a sentence for the owner. */
export function errorMessage(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 401) return t("Your session has expired. Sign in again.");
    if (err.code === "collection_favorite_sign_in") return t("Sign in to save favorites.");
    if (err.code === "ambiguous_profile")
      return t("More than one guide profile matches. Choose the profile again.");
    if (err.code === "invalid_favorite")
      return t("Choose whether to save this collection as a favorite.");
    if (err.code === "cache_file_retained")
      return t("This file contains saved data and cannot be cleared from the cache.");
    if (err.code === "cache_file_in_use")
      return t("This file is being played or cached right now. Try again when it is finished.");
    if (err.code === "cache_resume_warming_disabled") return t("Enable resume warming first.");
    if (err.code === "playback_active") return t("Stop playback before clearing the cache.");
    if (err.code === "unsafe_link_folder")
      return t("Choose a folder that leaves out Ether’s data folder and the drive’s top level.");
    if (err.code === "self_library_rule") return t("A library cannot use itself in a rule.");
    if (err.code === "plugin_review_changed")
      return t("Review this plugin again before installing it.");
    if (
      err.code?.startsWith("marketplace_") ||
      err.code === "signature_invalid" ||
      err.code === "refresh_failed"
    ) {
      switch (err.message) {
        case "Enter a marketplace link that ends in index.json.":
          return t("Enter a marketplace link that ends in index.json.");
        case "Enter the signing key in the link or in the signing key field.":
          return t("Enter the signing key in the link or in the signing key field.");
        case "Enter a valid marketplace signing key.":
          return t("Enter a valid marketplace signing key.");
        case "The official signing key only works with the official marketplace.":
          return t("The official signing key only works with the official marketplace.");
        case "This marketplace is already in the list.":
          return t("This marketplace is already in the list.");
        case "This setting is managed outside the console.":
          return t("This setting is managed outside the console.");
        case "Choose whether to show adult content.":
          return t("Choose whether to show adult content.");
        case "Could not verify the marketplace signature.":
          return t("Could not verify the marketplace signature.");
        case "Could not refresh one or more marketplaces.":
          return t("Could not refresh one or more marketplaces.");
        case "Could not load the marketplace.":
          return t("Could not load the marketplace.");
        case "Marketplace not found.":
          return t("Marketplace not found.");
        case "Plugin not found.":
          return t("Plugin not found.");
        case "Could not save marketplace settings.":
          return t("Could not save marketplace settings.");
      }
    }
    if (err.code === "marketplace_file_update")
      return t(
        "This plugin was installed from the Marketplace. To use this file, remove the plugin first, then install the file.",
      );
    if (err.code === "operator_policy") return t("Disabled by operator policy");
    if (err.code === "plex_required")
      return t("Create an owner account, or connect Plex, before finishing.");
    if (err.code === "node_still_live")
      return t("This node is still online. Stop it before removing it from the cluster.");
    if (err.code === "cannot_remove_self")
      return t("You cannot remove the node you are currently connected to.");
    if (err.code === "node_not_found") return t("This node has already been removed.");
    return err.message;
  }
  if (err instanceof Error) return err.message;
  return String(err);
}

export interface MaintenanceTask {
  id: string;
  lastRun?: string;
  nextRun?: string;
  running: boolean;
  queued?: boolean;
  failure?: string;
  failureCode?: string;
  failureProvider?: string;
}
