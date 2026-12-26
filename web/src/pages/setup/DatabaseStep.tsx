import { Alert, AlertDescription, AlertTitle, Input } from "@braedonsaunders/appkit-ui";
import { Database, HardDrive } from "lucide-react";
import { useEffect, useRef } from "react";
import { DatabaseMoveProgress } from "../../components/DatabaseMoveProgress";
import { Field, TestButton, type TestState } from "../../components/fields";
import {
  PostgresConnectionForm,
  postgresConnectionValid,
  type PostgresConnection,
} from "../../components/PostgresConnectionForm";
import { t } from "../../i18n";
import { ApiError } from "../../lib/api";
import { databaseApi, type DatabaseAttempt, type DatabaseInfo } from "../../lib/database";
import { startupStatus } from "../../lib/ops";
import { SetupChoice } from "./SetupChoice";

export type DatabaseChoice = "builtin" | "postgres";

/** What the wizard can do on the database step of this server. */
export type DatabaseStepMode =
  /** ETHER_DATABASE_URL opens PostgreSQL: nothing to choose. */
  | "environment"
  /** The server already uses PostgreSQL. */
  | "postgres"
  /** SQLite, and the server's database settings rule out a switch. */
  | "fixed"
  | "choose";

export function databaseStepMode(info: DatabaseInfo): DatabaseStepMode {
  if (info.environmentUrl) return "environment";
  if (info.engine === "postgres") return "postgres";
  return info.moveAvailable ? "choose" : "fixed";
}

/** Whether the database step may be left: a PostgreSQL choice needs a passing test first. */
export function databaseStepReady(opts: {
  mode: DatabaseStepMode;
  choice: DatabaseChoice;
  connection: PostgresConnection;
  test: TestState;
  switching: boolean;
}): boolean {
  if (opts.switching) return false;
  if (opts.mode !== "choose" || opts.choice === "builtin") return true;
  return postgresConnectionValid(opts.connection) && opts.test.status === "ok";
}

/** A move this wizard started (or found running), shown until it settles. */
export function databaseAttemptRunning(attempt?: DatabaseAttempt): attempt is DatabaseAttempt & {
  state: "running";
} {
  return attempt?.kind === "move" && attempt.state === "running";
}

/**
 * Follows a running switch: the database endpoint while Ether answers, and
 * the startup status while it restarts on the new database.
 */
export function useDatabaseSwitch(
  running: boolean,
  onProgress: (attempt: DatabaseAttempt) => void,
  onSettled: (info: DatabaseInfo) => void,
) {
  const callbacks = useRef({ onProgress, onSettled });
  callbacks.current = { onProgress, onSettled };
  useEffect(() => {
    if (!running) return;
    const controller = new AbortController();
    const { signal } = controller;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const info = await databaseApi.status(signal);
        if (signal.aborted) return;
        if (databaseAttemptRunning(info.move)) callbacks.current.onProgress(info.move);
        else {
          callbacks.current.onSettled(info);
          return;
        }
      } catch (err) {
        if (signal.aborted) return;
        if (err instanceof ApiError && (err.status === 0 || err.status === 503)) {
          const work = await startupStatus(signal).then(
            (status) => status.databaseMove,
            () => undefined,
          );
          if (!signal.aborted && work?.kind === "move")
            callbacks.current.onProgress({ ...work, state: "running" });
        }
      }
      if (!signal.aborted) timer = setTimeout(() => void poll(), 1200);
    };
    void poll();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [running]);
}

export function DatabaseStep({
  info,
  choice,
  onChoice,
  connection,
  onConnection,
  test,
  onTest,
  attempt,
}: {
  info: DatabaseInfo;
  choice: DatabaseChoice;
  onChoice: (choice: DatabaseChoice) => void;
  connection: PostgresConnection;
  onConnection: (connection: PostgresConnection) => void;
  test: TestState;
  onTest: () => void;
  /** The switch in progress, or the last one when it failed. */
  attempt?: DatabaseAttempt;
}) {
  const mode = databaseStepMode(info);
  const builtinLine = t("Works for most homes, with nothing to set up.");
  const postgresLine = t("For very large libraries or a future cluster.");

  if (databaseAttemptRunning(attempt))
    return (
      <div className="space-y-3">
        <div className="overflow-hidden rounded-xl border border-border bg-surface">
          <DatabaseMoveProgress {...attempt} />
        </div>
        <p className="text-sm text-fg-muted" role="status">
          {t(
            "The connection may be unavailable while data is copied. This page reconnects automatically.",
          )}
        </p>
      </div>
    );

  if (mode === "environment")
    return (
      <SetupChoice
        pressed
        disabled
        onClick={() => {}}
        logo={<Database size={22} aria-hidden />}
        title="PostgreSQL"
        line={postgresLine}
      >
        <Field
          label="ETHER_DATABASE_URL"
          htmlFor="setup-database-url"
          hint={t("Set by your environment. The password is hidden.")}
        >
          <Input id="setup-database-url" value={info.environmentUrl} readOnly />
        </Field>
      </SetupChoice>
    );

  if (mode === "postgres")
    return (
      <SetupChoice
        pressed
        disabled
        onClick={() => {}}
        logo={<Database size={22} aria-hidden />}
        title="PostgreSQL"
        line={postgresLine}
        note={t("Ether now uses PostgreSQL.")}
      />
    );

  if (mode === "fixed")
    return (
      <SetupChoice
        pressed
        disabled
        onClick={() => {}}
        logo={<HardDrive size={22} aria-hidden />}
        title={t("Built-in (recommended)")}
        line={builtinLine}
        note={t("This server's database settings do not allow this change.")}
      />
    );

  const failure = attempt?.kind === "move" && attempt.state === "failed" ? attempt : undefined;
  return (
    <div className="space-y-4">
      {failure ? (
        <Alert variant="destructive" role="alert">
          <AlertTitle>{t("The database move stopped")}</AlertTitle>
          <AlertDescription>
            {failure.message ? <p>{t(failure.message)}</p> : null}
            <p>{t("Ether is still using SQLite. Your data is safe.")}</p>
          </AlertDescription>
        </Alert>
      ) : null}
      <SetupChoice
        pressed={choice === "builtin"}
        onClick={() => onChoice("builtin")}
        logo={<HardDrive size={22} aria-hidden />}
        title={t("Built-in (recommended)")}
        line={builtinLine}
      />
      <SetupChoice
        pressed={choice === "postgres"}
        onClick={() => onChoice("postgres")}
        logo={<Database size={22} aria-hidden />}
        title="PostgreSQL"
        line={postgresLine}
        note={t("Use an empty PostgreSQL 14 or newer database. Ether moves to it in seconds.")}
      >
        <PostgresConnectionForm
          idPrefix="setup-database"
          value={connection}
          onChange={onConnection}
        />
        <TestButton
          label={t("Test connection")}
          state={test.status === "fail" ? { status: "fail" } : test}
          disabled={!postgresConnectionValid(connection)}
          onTest={onTest}
        />
        {test.status === "fail" && test.message ? (
          <p className="text-sm text-danger" role="alert">
            {t(test.message)}
          </p>
        ) : null}
      </SetupChoice>
    </div>
  );
}
