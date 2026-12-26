import type { DatabaseWork } from "./database";
import { t } from "../i18n";
import { API_BASE, API_CALL_HEADERS, ApiError, apiFetch, getToken, SESSION_HEADER } from "./api";

// ---- Startup status ---------------------------------------------------------

/** What a starting (or stopping) server is doing; see internal/startup. */
export type StartupPhase =
  | "starting"
  | "restoring"
  | "waiting_database"
  | "waiting_cluster"
  | "backing_up"
  | "migrating"
  | "importing"
  | "rebuilding"
  | "checking_integrity"
  | "starting_services"
  | "ready"
  | "stopping"
  | "failed";

export type StartupFailureCode =
  | "database_unreachable"
  | "database_rejected"
  | "database_corrupt"
  | "migration_failed"
  | "credential_key"
  | "restore_failed"
  | "restore_unfinished"
  | "restore_unfinished_updated"
  | "config"
  | "unknown";

export interface StartupStatus {
  databaseMove?: DatabaseWork;
  phase: StartupPhase;
  ready: boolean;
  message: string;
  task?: string;
  completed?: number;
  total?: number;
  step?: number;
  steps?: number;
  /** When this start began (a new process or an in-process restart). */
  started: string;
  since: string;
  elapsedSeconds: number;
  stoppingStarted?: string;
  stopWork?: { kind: string };
  attempt?: number;
  retryAt?: string;
  database?: { kind: "sqlite" | "postgres"; host?: string };
  /** The error itself is the owner's: recoveryApi.details after signing in. */
  failure?: { code: StartupFailureCode; recoverable?: boolean };
  restoring?: string;
  backupCheck?: { completed: number; total: number };
  restoreFailed?: boolean;
  version?: string;
}

/** The public, read-only startup status. Network failures throw ApiError(0). */
export async function startupStatus(signal?: AbortSignal): Promise<StartupStatus> {
  let res: Response;
  try {
    res = await fetch(API_BASE + "/startup-status", {
      cache: "no-store",
      headers: API_CALL_HEADERS,
      redirect: "manual",
      signal,
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") throw e;
    throw new ApiError(0, "network", t("Can't reach Ether"));
  }
  if (!res.ok) throw new ApiError(res.status, "http", t("Can't reach Ether"));
  return (await res.json()) as StartupStatus;
}

// ---- Restart ---------------------------------------------------------------

type RestartManager =
  "systemd" | "launchd" | "windows-service" | "service" | "container" | "terminal";

export interface RestartInfo {
  method: "supervisor" | "in-place" | "spawn";
  manager: RestartManager;
  /** Playback sessions, transcodes and live TV viewers a restart interrupts. */
  active: number;
  /** Playback sessions (normalizeSessions reads them). */
  sessions: unknown;
  waiting?: { reason: string; requested: string } | null;
  clustered: boolean;
}

export const restartApi = {
  status: () => apiFetch<RestartInfo>("/server/restart/"),
  restart: (whenIdle: boolean) =>
    apiFetch<RestartInfo>("/server/restart/", {
      method: "POST",
      body: JSON.stringify({ whenIdle }),
    }),
  cancel: () => apiFetch<{ cancelled: boolean }>("/server/restart/", { method: "DELETE" }),
};

// ---- Guided restore ----------------------------------------------------------

/** Whether a restore/upload error is specifically about the backup password. */
export function isPasswordError(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    (error.code === "bad_password" ||
      error.code === "password_required" ||
      error.code === "weak_password")
  );
}

/**
 * Plain-language message for any restore, upload, or backup export failure.
 * Never exposes raw server error strings such as "checksum mismatch".
 */
export function restoreErrorMessage(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 0 || error.code === "network") {
      return t("Can't reach Ether. Check that the server is running and try again.");
    }
    switch (error.code) {
      case "bad_password":
        return t("That password didn't unlock this backup. Check the password and try again.");
      case "password_required":
        return t("Enter the password chosen when this backup was downloaded.");
      case "weak_password":
        return t("Choose a backup password of at least 12 characters.");
      case "encrypted_required":
      case "encrypted_only":
        return t("Choose a backup downloaded from Ether (an .etherbackup file).");
      case "corrupt":
      case "invalid_backup":
        return t("The backup file is damaged or incomplete.");
      case "owner_required":
      case "unauthorized":
        return t("Sign in as the server owner to restore a backup.");
      case "busy":
        return t("Another restore is already in progress. Wait for it to finish and try again.");
      case "restore_in_progress":
        return t("A restore is already being applied. Wait for Ether to restart.");
      case "not_found":
        return t("That backup is no longer available on this server.");
      case "on_other_node":
        return t(
          "That backup is stored on another node. Download or restore it from that node's admin page.",
        );
      case "start_fresh_other_nodes":
        return t("Remove the other computers from this cluster before starting fresh.");
      case "start_fresh_pending":
        return t("Finish or cancel the pending recovery before starting fresh.");
      case "start_fresh_unavailable":
        return t("Start fresh is unavailable on this server.");
      case "start_fresh_failed":
        return t("Ether couldn't prepare to start fresh. Your server was kept as it was.");
      case "guided_restore":
        return t("This server is part of a cluster. Use the guided cluster restore steps instead.");
      case "staged_expired":
        return t("This prepared backup is no longer available. Choose the backup again.");
      case "restart_unavailable":
        return t(
          "Ether can't restart itself on this server. Restart Ether manually to apply the backup.",
        );
      case "restart_failed":
        return t(
          "Ether couldn't restart to apply the backup. Try again or restart Ether manually.",
        );
      case "running":
        return t("Ether is already running. Restore the backup from Maintenance in the console.");
      case "starting":
        return t("Ether is already starting again. Wait a moment and try again.");
      case "csrf":
      case "bad_json":
        return t("The restore request wasn't accepted. Refresh the page and try again.");
      case "report":
        return t("Ether couldn't read the restore report.");
      case "backups":
        return t("Ether couldn't read the backups folder on this server.");
      default: {
        const msg = error.message.toLowerCase();
        if (msg.includes("wrong password")) {
          return t("That password didn't unlock this backup. Check the password and try again.");
        }
        if (
          msg.includes("unsupported backup encryption") ||
          msg.includes("unsupported backup manifest")
        ) {
          return t("This backup was created with a format this version of Ether doesn't support.");
        }
        if (msg.includes("no longer available") || msg.includes("no such prepared backup")) {
          return t("This prepared backup is no longer available. Choose the backup again.");
        }
        if (msg.includes("no restore to undo")) {
          return t("There is no recent restore to undo.");
        }
        if (msg.includes("credential key")) {
          return t("This backup is missing the key needed to unlock its saved settings.");
        }
        if (msg.includes("too large")) {
          return t("This backup is too large to process.");
        }
        if (
          msg.includes("checksum") ||
          msg.includes("corrupt") ||
          msg.includes("damaged") ||
          msg.includes("incomplete") ||
          msg.includes("eof") ||
          msg.includes("gzip") ||
          msg.includes("tar") ||
          msg.includes("manifest") ||
          msg.includes("invalid") ||
          msg.includes("unexpected") ||
          msg.includes("truncat") ||
          msg.includes("not an ether database") ||
          msg.includes("integrity") ||
          msg.includes("vault") ||
          msg.includes("bundle") ||
          msg.includes("media does not match") ||
          msg.includes("has no database") ||
          msg.includes("has no settings")
        ) {
          return t("The backup file is damaged or incomplete.");
        }
        return t("The backup couldn't be checked. Choose another backup or try again.");
      }
    }
  }
  if (error instanceof Error && error.message) return error.message;
  return t("The backup couldn't be checked. Choose another backup or try again.");
}

/** A validated backup waiting in a staging folder. */
export interface BackupMediaCoverage {
  onairSkipped?: boolean;
  onairMissing?: number;
}

export function newerBackupWarning(backup: StagedBackup): string | undefined {
  if (backup.newerEther || backup.newerSchema) {
    return t(
      "This backup needs a newer version of Ether. Update Ether before restoring it. If you continue, Ether may not start.",
    );
  }
}

export interface StagedBackup extends BackupMediaCoverage {
  etherVersion?: string;
  newerEther?: boolean;
  newerSchema?: boolean;
  id: string;
  kind: "snapshot" | "upload" | "undo";
  source: string;
  created: string;
  /** A cluster's dump: imported into this server's own database. */
  logical?: boolean;
  size: number;
  /** The staging folder (shown for a cluster's guided restore). */
  path: string;
}

export interface RestoreReport extends BackupMediaCoverage {
  status: "restored" | "failed";
  /** The backup was in place but couldn't start, so the original data was put back. */
  rolledBack?: boolean;
  kind?: "snapshot" | "upload" | "undo" | "start_fresh";
  source: string;
  backupCreated?: string;
  restoredAt: string;
  rollback?: string;
  rollbackPath?: string;
  files?: string[];
  logical?: boolean;
  imported?: boolean;
  integrity?: { ok: boolean; findings?: string[]; checked: string };
  error?: string;
  errorCode?: string;
}

export interface RestoreState {
  /** False on a cluster node: its shared database is restored by a guided procedure. */
  oneClick: boolean;
  report: RestoreReport | null;
  undoable: boolean;
  freshUndo?: boolean;
  undoRestoredAt?: string;
  pendingUnreadable?: boolean;
  pending?: { staged: string; kind: string; source: string; requested: string } | null;
}

const BACKUPS = "/adoption/backups";

/** Header values are Latin-1 only, so the password travels as base64 of UTF-8. */
function base64Utf8(s: string): string {
  let bin = "";
  for (const b of new TextEncoder().encode(s)) bin += String.fromCharCode(b);
  return btoa(bin);
}

/** The first bytes of every encrypted Ether backup. */
const ENCRYPTED_MAGIC = "ETHERBK1";

function readHead(file: Blob, n: number): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () =>
      resolve(String.fromCharCode(...new Uint8Array(reader.result as ArrayBuffer)));
    reader.onerror = () => reject(reader.error ?? new Error(t("Could not read the file")));
    reader.readAsArrayBuffer(file.slice(0, n));
  });
}

export async function isEncryptedBackup(file: Blob): Promise<boolean> {
  return (await readHead(file, ENCRYPTED_MAGIC.length)) === ENCRYPTED_MAGIC;
}

async function failure(res: Response): Promise<ApiError> {
  return requestFailure(res.status, await res.json().catch(() => null));
}

function requestFailure(status: number, data: unknown): ApiError {
  const payload = data as { error?: { code?: string; message?: string } } | null;
  return new ApiError(
    status,
    payload?.error?.code ?? "http",
    payload?.error?.message ?? t("Request failed ({status})", { status }),
  );
}

/** Uploads a backup file as a raw body (the only non-JSON body the API accepts). */
async function uploadBackup<T>(
  url: string,
  file: File,
  headers: Record<string, string>,
  onUpload?: (percent: number | null) => void,
): Promise<T> {
  const requestHeaders = {
    ...headers,
    "X-Ether-Request": "1",
    "X-Ether-Backup-Name": encodeURIComponent(file.name).slice(0, 200),
    "Content-Type": "application/octet-stream",
  };
  // The mock backend and console test harness intercept fetch.
  if (import.meta.env.MODE === "mock" || import.meta.env.MODE === "test") {
    onUpload?.(null);
    const res = await fetch(url, { method: "POST", body: file, headers: requestHeaders });
    if (!res.ok) throw await failure(res);
    return (await res.json()) as T;
  }
  return new Promise<T>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", url);
    for (const [name, value] of Object.entries(requestHeaders)) xhr.setRequestHeader(name, value);
    xhr.upload.onprogress = (event) => {
      const size = event.lengthComputable ? event.total : file.size;
      if (size > 0) onUpload?.(Math.min(100, Math.floor((100 * event.loaded) / size)));
    };
    xhr.upload.onload = () => onUpload?.(null);
    xhr.onerror = xhr.onabort = () => reject(new ApiError(0, "network", t("Can't reach Ether")));
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(JSON.parse(xhr.responseText) as T);
        } catch (error) {
          reject(error);
        }
        return;
      }
      let payload: unknown = null;
      try {
        payload = JSON.parse(xhr.responseText) as unknown;
      } catch {
        // Gateways can return a non-JSON error page.
      }
      reject(requestFailure(xhr.status, payload));
    };
    xhr.send(file);
  });
}

export const restoreApi = {
  startFresh: () =>
    apiFetch<{ snapshot: string }>(`${BACKUPS}/start-fresh`, {
      method: "POST",
      body: JSON.stringify({ confirm: true }),
    }),
  state: () => apiFetch<RestoreState>(`${BACKUPS}/restore`),
  stageSnapshot: (name: string) =>
    apiFetch<StagedBackup>(`${BACKUPS}/restore/snapshot/${encodeURIComponent(name)}`, {
      method: "POST",
    }),
  /**
   * Validates an encrypted backup download with its password into a staging folder.
   */
  stageUpload: (file: File, password: string, onUpload?: (percent: number | null) => void) =>
    uploadBackup<StagedBackup>(
      API_BASE + `${BACKUPS}/restore`,
      file,
      {
        [SESSION_HEADER]: getToken(),
        "X-Ether-Backup-Password": base64Utf8(password),
      },
      onUpload,
    ),
  apply: (id: string, whenIdle: boolean) =>
    apiFetch<{ ok: boolean }>(`${BACKUPS}/restore/apply/${encodeURIComponent(id)}`, {
      method: "POST",
      body: JSON.stringify({ whenIdle }),
    }),
  discard: (id: string) =>
    apiFetch<{ ok: boolean }>(`${BACKUPS}/restore/staged/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  undo: (whenIdle: boolean) =>
    apiFetch<{ ok: boolean }>(`${BACKUPS}/restore/undo`, {
      method: "POST",
      body: JSON.stringify({ whenIdle }),
    }),
  dismiss: () => apiFetch<{ ok: boolean }>(`${BACKUPS}/restore/report`, { method: "DELETE" }),
};

// ---- Recovery from a failed start --------------------------------------------

const RECOVERY = API_BASE + "/startup/recovery";
const RECOVERY_TOKEN = "X-Ether-Recovery-Token";

async function recoveryFetch<T>(path: string, token: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  if (token) headers.set(RECOVERY_TOKEN, token);
  if ((init.method ?? "GET") !== "GET") headers.set("X-Ether-Request", "1");
  let res: Response;
  try {
    res = await fetch(RECOVERY + path, { ...init, headers, cache: "no-store" });
  } catch {
    throw new ApiError(0, "network", t("Can't reach Ether"));
  }
  if (!res.ok) throw await failure(res);
  return (await res.json()) as T;
}

export interface LocalBackup {
  etherVersion?: string;
  name: string;
  size: number;
  created: string;
}

/** How the owner may sign in on the startup page. */
export interface RecoveryAccess {
  /** False when this server's data can't be restored from the page (a cluster node). */
  available: boolean;
  /** Restore without signing in (setup isn't finished; local network). */
  granted?: boolean;
  /** The owner's local username and password can be checked. */
  local?: boolean;
  /** Plex sign-in for the owner's account. */
  plex?: boolean;
  /** The one-time recovery code (not through a reverse proxy). */
  code?: boolean;
}

export interface RecoveryBackups {
  snapshots: LocalBackup[];
  /** The last restore, which can be undone. */
  undo?: { source: string; restoredAt: string } | null;
}

/** Recovery tokens live in memory only: a failed start's sign-in, never a console session. */
export const recoveryApi = {
  access: () => recoveryFetch<RecoveryAccess>("/access", ""),
  signInLocal: (username: string, password: string) =>
    recoveryFetch<{ done: boolean; token: string }>("/local", "", {
      method: "POST",
      body: JSON.stringify({ username, password }),
      headers: { "Content-Type": "application/json" },
    }),
  signInCode: (code: string) =>
    recoveryFetch<{ done: boolean; token: string }>("/code", "", {
      method: "POST",
      body: JSON.stringify({ code }),
      headers: { "Content-Type": "application/json" },
    }),
  signInStart: () =>
    recoveryFetch<{ handle: string; code: string; authUrl: string }>("/pin", "", {
      method: "POST",
    }),
  signInPoll: (handle: string) =>
    recoveryFetch<{ done: boolean; token?: string }>(`/pin/${encodeURIComponent(handle)}`, "", {
      method: "POST",
    }),
  /** Why the start failed, for the signed-in owner. */
  details: (token: string) =>
    recoveryFetch<{ detail: string; setting?: string }>("/details", token),
  resetSetting: (setting: string, started: string, token: string) =>
    recoveryFetch<{ ok: boolean }>("/reset-setting", token, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ setting, started }),
    }),
  backups: (token: string) =>
    recoveryFetch<RecoveryBackups>("/backups", token).then((r) => ({
      snapshots: r.snapshots ?? [],
      undo: r.undo ?? null,
    })),
  stageSnapshot: (name: string, token: string) =>
    recoveryFetch<StagedBackup>(`/restore/snapshot/${encodeURIComponent(name)}?prepare=1`, token, {
      method: "POST",
    }),
  undo: (token: string) =>
    recoveryFetch<{ ok: boolean }>("/restore/undo", token, { method: "POST" }),
  apply: (id: string, token: string) =>
    recoveryFetch<StagedBackup>(`/restore/staged/${encodeURIComponent(id)}`, token, {
      method: "POST",
    }),
  discard: (id: string, token: string) =>
    recoveryFetch<{ ok: boolean }>(`/restore/staged/${encodeURIComponent(id)}`, token, {
      method: "DELETE",
    }),
  stageUpload: (
    file: File,
    password: string,
    token: string,
    onUpload?: (percent: number | null) => void,
  ) =>
    uploadBackup<StagedBackup>(
      RECOVERY + "/restore?prepare=1",
      file,
      {
        ...(token ? { [RECOVERY_TOKEN]: token } : {}),
        "X-Ether-Backup-Password": base64Utf8(password),
      },
      onUpload,
    ),
};
