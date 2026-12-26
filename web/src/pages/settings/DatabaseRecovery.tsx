import { Alert, AlertDescription, Badge, Button } from "@braedonsaunders/appkit-ui";
import { Check } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { ErrorPanel } from "../../components/feedback";
import { LevelBadge } from "../../components/status";
import { t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { formatDateTime, isPlainObject } from "../../lib/format";
import { databaseHealth, type HealthItem } from "../../lib/health";
import { useAsync, useInterval } from "../../lib/hooks";

type Status = { value: unknown };

/** The database section of the server status, which the Database page reads once. */
export function useDatabaseStatus() {
  return useAsync((signal) => apiFetch<Status>("/status/database", { signal }), []);
}

export type DatabaseStatus = ReturnType<typeof useDatabaseStatus>;

/**
 * The database health line, whether it says a step of an update did not work
 * (its details then hold what the server reported for that step), and whether
 * it says an update is still finishing with nothing wrong.
 */
export function databaseStatusHealth(value: unknown): {
  health: HealthItem | null;
  updateStuck: boolean;
  updateFinishing: boolean;
  checkDeferred: boolean;
} {
  const health = databaseHealth(value);
  const db = isPlainObject(value) ? value : {};
  const upgrade = isPlainObject(db.upgrade) ? db.upgrade : null;
  const failed = Array.isArray(upgrade?.failed) ? upgrade.failed : [];
  const updateStuck =
    (health?.level === "warn" || health?.level === "error") &&
    failed.some((line) => typeof line === "string" && health.details.includes(line));
  // With an update running, an "ok" line is always the health drawer's "Finishing update".
  const updateFinishing = upgrade !== null && health?.level === "ok";
  const checkDeferred = isPlainObject(db.check) && db.check.deferred === true;
  return { health, updateStuck, updateFinishing, checkDeferred };
}

export function DatabaseRecovery() {
  return <DatabaseCheck status={useDatabaseStatus()} />;
}

/** How often the Database page reads the status again while a check or an update runs. */
const DATABASE_POLL_MS = 2000;

/**
 * The database check of the Database page, from a status the page already holds.
 *
 * "Check again" starts the check the database maintenance task runs, in the
 * background. The server answers at once with the check running ("check"),
 * and the page reads the status again until it is done: on a large database
 * it takes minutes. The server reports when an update defers the check.
 */
export function DatabaseCheck({ status }: { status: DatabaseStatus }) {
  const [starting, setStarting] = useState(false);
  const [checkError, setCheckError] = useState<unknown>(null);
  const value = status.data?.value;
  const db = isPlainObject(value) ? value : {};
  const integrity = isPlainObject(db.integrity) ? db.integrity : {};
  const serverCheck = isPlainObject(db.check) ? db.check : {};
  const running = serverCheck.state === "running";
  const checkFailed =
    serverCheck.state === "failed"
      ? typeof serverCheck.error === "string"
        ? serverCheck.error
        : ""
      : null;
  const checking = starting || running;
  const {
    health,
    updateStuck,
    updateFinishing,
    checkDeferred: deferred,
  } = databaseStatusHealth(value);
  const canCheck = !checking && !deferred;
  useInterval(
    () => {
      void apiFetch<Status>("/status/database").then(
        (next) => status.setData(next),
        () => undefined,
      );
    },
    running || deferred || updateFinishing || updateStuck ? DATABASE_POLL_MS : null,
  );
  const awaitingCheck =
    !deferred &&
    db.engine !== "postgres" &&
    db.clustered === false &&
    (!health || health.level === "unknown");
  const schedule = useAsync(
    (signal) => (awaitingCheck ? api.maintenanceStatus(signal) : Promise.resolve(null)),
    [awaitingCheck],
  );
  const task = awaitingCheck && schedule.data?.tasks?.find(({ id }) => id === "database");
  const issue = db.clustered !== true && integrity.skipped !== true && integrity.ok === false;
  const findings = Array.isArray(integrity.findings)
    ? integrity.findings.filter((line): line is string => typeof line === "string")
    : [];
  const check = async () => {
    if (!canCheck) return;
    setStarting(true);
    setCheckError(null);
    try {
      status.setData(await apiFetch<Status>("/status/database/check", { method: "POST" }));
    } catch (error) {
      setCheckError(error);
    } finally {
      setStarting(false);
    }
  };
  // A check that could not finish leaves the last result in place: the badge
  // shows that result, and the line below says which check it came from.
  const couldNotRun = checkFailed !== null && !checking;
  const keptChecked = couldNotRun && integrity.checked ? integrity.checked : null;
  const neverChecked = couldNotRun && !keptChecked;
  const healthy = health?.level === "ok" && !status.error && !checkError && !neverChecked;
  const needsAttention = issue || health?.level === "error" || health?.level === "warn";
  const label =
    checking || status.loading
      ? t("Checking…")
      : status.error || checkError
        ? t("Needs attention")
        : neverChecked
          ? t("Not checked")
          : needsAttention
            ? t("Needs attention")
            : healthy && db.clustered !== true && db.engine !== "postgres"
              ? t("Healthy")
              : (health?.summary ?? t("Not checked"));
  // While an update finishes, or a step of it did not work, the check shows the
  // health drawer's badge for it, as the Database card does.
  const updateBadge =
    (updateFinishing || updateStuck) && !checking && !status.loading && !status.error && !checkError
      ? health
      : null;
  const checkedTitle = integrity.checked
    ? `${t("Checked")}: ${formatDateTime(integrity.checked)}`
    : undefined;
  const showDetails =
    status.error || checkError || couldNotRun || needsAttention || db.clustered === true;
  return (
    <section
      className="rounded-xl border border-border bg-surface"
      aria-label={t("Database check")}
    >
      <div className="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
        <h3 className="text-sm font-semibold">{t("Database check")}</h3>
        <div className="flex flex-wrap items-center gap-3">
          <span role="status" title={checkedTitle}>
            {updateBadge ? (
              <LevelBadge level={updateBadge.level} label={updateBadge.statusLabel} />
            ) : (
              <Badge
                variant={
                  checking || status.loading
                    ? "secondary"
                    : healthy
                      ? "success"
                      : needsAttention || status.error || checkError
                        ? "warning"
                        : "secondary"
                }
              >
                {healthy && !checking ? <Check size={13} aria-hidden /> : null}
                {label}
              </Badge>
            )}
          </span>
          {deferred ? (
            <span className="text-sm text-fg-muted">
              {t("The database check will run after the update finishes.")}
            </span>
          ) : running ? (
            <span className="text-sm text-fg-muted">
              {t("This can take a few minutes. Everything keeps working meanwhile.")}
            </span>
          ) : !checking && task ? (
            task.running ? (
              <span className="text-sm text-fg-muted">{t("Checking…")}</span>
            ) : task.nextRun ? (
              <span className="text-sm text-fg-muted">
                {t("Next check: {time} (when no one is watching)", {
                  time: formatDateTime(task.nextRun),
                })}
              </span>
            ) : null
          ) : null}
          {db.clustered === false ? (
            <Button size="sm" variant="ghost" disabled={!canCheck} onClick={() => void check()}>
              {t("Check again")}
            </Button>
          ) : null}
        </div>
      </div>
      {showDetails ? (
        <div className="space-y-3 border-t border-border p-5 text-sm">
          {status.error ? (
            <ErrorPanel error={status.error} onRetry={() => void status.reload()} />
          ) : null}
          {needsAttention ? (
            <Alert variant="warning">
              <AlertDescription>
                <p className="font-medium">{health?.summary}</p>
                {db.clustered === true || updateStuck
                  ? health?.details
                      .filter((line) => !issue || !findings.includes(line))
                      .map((line, i) => (
                        <p
                          className={
                            updateStuck ? "break-words text-xs text-fg-muted" : "break-words"
                          }
                          key={i}
                        >
                          {line}
                        </p>
                      ))
                  : null}
                {updateStuck && health?.note ? (
                  <p className="text-xs text-fg-subtle">{health.note}</p>
                ) : null}
              </AlertDescription>
            </Alert>
          ) : null}
          {db.clustered === true ? (
            <Link to="/cluster" className="underline">
              {t("Cluster")}
            </Link>
          ) : null}
          {issue ? (
            <>
              <ul className="list-disc space-y-1 pl-5 break-words font-mono text-xs">
                {findings.map((line, i) => (
                  <li key={i}>{line}</li>
                ))}
              </ul>
              {!deferred ? (
                <p>
                  {t(
                    "Check again before choosing recovery. If the issue persists, preserve your data folder and use a known-good backup from before the issue. Restoring replaces current data; review the restore plan first.",
                  )}
                </p>
              ) : null}
              <p className="text-fg-muted">
                {t(
                  "Creating a snapshot does not repair the database. Without a known-good backup, preserve the data folder and seek help with the findings before attempting recovery.",
                )}
              </p>
            </>
          ) : null}
          {couldNotRun ? (
            <Alert variant="warning">
              <AlertDescription>
                <p className="font-medium">
                  {keptChecked
                    ? t("The latest check could not finish. Showing the result from {time}.", {
                        time: formatDateTime(keptChecked),
                      })
                    : t("The latest check could not finish.")}
                </p>
                {checkFailed ? (
                  <p className="break-words text-xs text-fg-muted">{checkFailed}</p>
                ) : null}
              </AlertDescription>
            </Alert>
          ) : null}
          {checkError ? (
            <ErrorPanel error={checkError} onRetry={canCheck ? () => void check() : undefined} />
          ) : null}
        </div>
      ) : null}
    </section>
  );
}
