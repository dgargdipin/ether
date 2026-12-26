import { Progress } from "@braedonsaunders/appkit-ui";
import { Check, CircleAlert } from "lucide-react";
import { t } from "../i18n";
import type { DatabaseStage, DatabaseWork } from "../lib/database";

const allStages = ["backup", "prepare", "copy", "verify", "restart"] as const;

export function databaseMoveStageLabel(
  stage: DatabaseStage,
  kind: DatabaseWork["kind"] = "promote",
) {
  switch (stage) {
    case "backup":
      return t("Back up database");
    case "prepare":
      return t("Prepare PostgreSQL");
    case "copy":
      return t("Copy data");
    case "verify":
      return t("Verify data");
    case "restart":
      // A move switches the running server over; joining a cluster restarts it.
      return kind === "move" ? t("Switch to PostgreSQL") : t("Restart Ether");
  }
}

/** One line naming what a finished move had to clean, if anything. */
export function databaseMoveCleanup({ cleaned = 0, merged = 0 }: DatabaseWork) {
  const parts = [];
  if (cleaned > 0)
    parts.push(
      t("Text values cleaned of characters PostgreSQL cannot store: {count}", { count: cleaned }),
    );
  if (merged > 0)
    parts.push(
      t("Rows merged because they matched another row after cleaning: {count}", {
        count: merged,
      }),
    );
  return parts.length ? parts.join(" · ") : undefined;
}

export function DatabaseMoveProgress({
  state = "running",
  message,
  params,
  firstRun = false,
  ...work
}: DatabaseWork & {
  state?: "running" | "complete" | "failed";
  message?: string;
  params?: Record<string, string>;
}) {
  const { kind, stage, tables = 0, total = 0, rows = 0 } = work;
  // A move copies while Ether keeps serving and makes no backup: SQLite
  // stays as it was at the switch (see the move handler).
  const stages: readonly DatabaseStage[] =
    kind === "move" || firstRun ? allStages.filter((key) => key !== "backup") : allStages;
  const step = stages.indexOf(stage);
  const cleanup = state === "complete" ? databaseMoveCleanup(work) : undefined;

  return (
    <div className="divide-y divide-border" aria-live="polite">
      {state === "failed" && (
        <div className="flex items-start gap-3 px-4 py-4 text-sm sm:px-6" role="alert">
          <CircleAlert className="mt-0.5 shrink-0 text-danger" size={16} aria-hidden />
          <div className="min-w-0 space-y-1">
            <p className="font-medium text-danger">{t("The database move stopped")}</p>
            {message && <p className="break-words text-fg-muted">{t(message, params)}</p>}
            <p className="text-fg-muted">{t("Ether is still using SQLite. Your data is safe.")}</p>
          </div>
        </div>
      )}
      {state === "complete" && (
        <div className="flex items-start gap-3 px-4 py-4 text-sm sm:px-6">
          <Check className="mt-0.5 shrink-0 text-success" size={16} aria-hidden />
          <div className="min-w-0 space-y-1">
            <p className="font-medium">{t("Ether now uses PostgreSQL.")}</p>
            {cleanup && <p className="break-words text-fg-muted">{cleanup}</p>}
          </div>
        </div>
      )}
      <ol className="divide-y divide-border">
        {stages.map((key, i) => (
          <li
            key={key}
            className="space-y-2 px-4 py-3 text-sm sm:px-6"
            aria-current={i === step && state !== "complete" ? "step" : undefined}
          >
            <div className="flex items-center justify-between gap-3">
              <span
                className={i === step && state !== "complete" ? "font-semibold" : "text-fg-muted"}
              >
                {databaseMoveStageLabel(key, kind)}
              </span>
              {(i < step || state === "complete") && (
                <Check className="text-success" size={16} aria-label={t("Done")} />
              )}
              {state === "failed" && i === step && (
                <CircleAlert className="text-danger" size={16} aria-label={t("Failed")} />
              )}
              {state === "running" && stage === "copy" && key === "copy" && total > 0 && (
                <span className="tabular-nums text-fg-muted">
                  {t("{done} of {total} tables copied", { done: tables, total })}
                </span>
              )}
              {state === "running" && stage === "verify" && key === "verify" && total > 0 && (
                <span className="tabular-nums text-fg-muted">
                  {t("{done} of {total} tables checked", { done: tables, total })}
                </span>
              )}
            </div>
            {state === "running" && stage === "copy" && key === "copy" && total > 0 && (
              <>
                <Progress
                  aria-label={databaseMoveStageLabel(key, kind)}
                  value={(tables / total) * 100}
                  className="h-1.5"
                />
                {rows > 0 && (
                  <p className="text-xs text-fg-muted">
                    {t("Rows copied in the current table: {count}", { count: rows })}
                  </p>
                )}
              </>
            )}
          </li>
        ))}
      </ol>
    </div>
  );
}
