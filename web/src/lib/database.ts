import { apiFetch } from "./api";

export type DatabaseStage = "backup" | "prepare" | "copy" | "verify" | "restart";

export interface DatabaseWork {
  kind: "move" | "promote";
  stage: DatabaseStage;
  tables?: number;
  total?: number;
  rows?: number;
}

export type DatabaseAttempt =
  | { state: "idle"; kind?: undefined }
  | (DatabaseWork & { state: "running" | "failed" | "complete"; message?: string });

export interface DatabaseInfo {
  engine: "sqlite" | "postgres";
  sizeBytes: number | null;
  health?: string;
  environmentUrl?: string;
  moveAvailable: boolean;
  move: DatabaseAttempt;
}

export const databaseApi = {
  status: (signal?: AbortSignal) => apiFetch<DatabaseInfo>("/database", { signal }),
  check: (databaseUrl: string) =>
    apiFetch("/database/check", { method: "POST", body: JSON.stringify({ databaseUrl }) }),
  move: (databaseUrl: string) =>
    apiFetch("/database/move", { method: "POST", body: JSON.stringify({ databaseUrl }) }),
  promote: () => apiFetch("/database/promote", { method: "POST", body: "{}" }),
};
