import { Progress } from "@braedonsaunders/appkit-ui";
import { Check, CircleAlert } from "lucide-react";
import { t } from "../i18n";
import type { DatabaseStage, DatabaseWork } from "../lib/database";

const stages = ["backup", "prepare", "copy", "verify", "restart"] as const;

export function databaseMoveStageLabel(stage: DatabaseStage) {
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
      return t("Restart Ether");
  }
}

export function DatabaseMoveProgress({
  stage,
  tables = 0,
  total = 0,
  rows = 0,
  state = "running",
  message,
}: DatabaseWork & { state?: "running" | "complete" | "failed"; message?: string }) {
  const step = stages.indexOf(stage);

  return (
    <div className="divide-y divide-border" aria-live="polite">
      {state === "failed" && (
        <div className="flex items-start gap-3 px-4 py-4 text-sm sm:px-6" role="alert">
          <CircleAlert className="mt-0.5 shrink-0 text-danger" size={16} aria-hidden />
          <div className="min-w-0 space-y-1">
            <p className="font-medium text-danger">{t("The database move stopped")}</p>
            {message && <p className="break-words text-fg-muted">{t(message)}</p>}
            <p className="text-fg-muted">{t("Ether is still using SQLite. Your data is safe.")}</p>
          </div>
        </div>
      )}
      {state === "complete" && (
        <div className="flex items-center gap-3 px-4 py-4 text-sm font-medium sm:px-6">
          <Check className="shrink-0 text-success" size={16} aria-hidden />
          {t("Ether now uses PostgreSQL.")}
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
                {databaseMoveStageLabel(key)}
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
            </div>
            {state === "running" && stage === "copy" && key === "copy" && total > 0 && (
              <>
                <Progress
                  aria-label={databaseMoveStageLabel(key)}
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
