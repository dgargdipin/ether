import {
  Alert,
  AlertDescription,
  AlertTitle,
  Button,
  Card,
  Input,
  Label,
  Spinner,
  Tabs,
  ThemeToggle,
  confirmDialog,
} from "@braedonsaunders/appkit-ui";
import { Archive, FileUp, LifeBuoy, LogIn, RotateCcw } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { EtherMark } from "../components/brand";
import { Disclosure } from "../components/Disclosure";
import { MutationError } from "../components/feedback";
import { PasswordInput } from "../components/fields";
import { DatabaseMoveProgress } from "../components/DatabaseMoveProgress";
import {
  RestoreProgress,
  ServerProgress,
  StartFailure,
  useServerReconnect,
} from "../components/ServerProgress";
import { t, tx } from "../i18n";
import { LanguagePicker } from "../i18n/react";
import { ApiError } from "../lib/api";
import { usePageTitle } from "../lib/document-title";
import { formatBytes, formatDateTime, relativeTime } from "../lib/format";
import {
  isEncryptedBackup,
  isPasswordError,
  newerBackupWarning,
  recoveryApi,
  restoreErrorMessage,
  type LocalBackup,
  type RecoveryAccess,
  type RecoveryBackups,
  type StagedBackup,
  type StartupStatus,
} from "../lib/ops";
import { phaseText, restoreRestartFailureReason, stopDetail } from "../lib/startup-text";

const SIGN_IN_TIMEOUT_MS = 10 * 60 * 1000;

type RestoreFailure =
  { kind: "restart"; status: StartupStatus } | { kind: "request"; error: unknown };

/**
 * The page a browser sees while Ether starts: waiting for its database,
 * updating it, restoring a backup, or a start that failed (with what to do,
 * and on a standalone server a restore from here). It hands over to the
 * console as soon as the server is ready.
 */
export default function Startup({ onReady }: { onReady: () => void }) {
  const state = useServerReconnect({ baseline: null });
  const status = state.status;
  const [restoring, setRestoring] = useState(false);
  const [restoreFailure, setRestoreFailure] = useState<RestoreFailure | null>(null);
  useEffect(() => {
    if (state.step === "done") setRestoreFailure(null);
  }, [state.step]);
  useEffect(() => {
    if (state.step !== "done" || (restoring && status?.restoreFailed)) return;
    // A beat on "ready" so the hand-over reads as a transition, not a flash.
    const id = window.setTimeout(onReady, 600);
    return () => window.clearTimeout(id);
  }, [state.step, onReady, restoring, status?.restoreFailed]);

  const failed = state.step === "failed";
  const recoverable = failed && Boolean(status?.failure?.recoverable);
  // The owner's sign-in outlives retries, as the server's does.
  const [token, setToken] = useState("");
  const [granted, setGranted] = useState(false);
  // Why the start failed: only the signed-in owner can read it.
  const [detail, setDetail] = useState("");
  const [setting, setSetting] = useState("");
  const [settingBusy, setSettingBusy] = useState(false);
  const [settingError, setSettingError] = useState<unknown>(null);
  const attempt = status?.started;
  useEffect(() => {
    setSetting("");
    setSettingError(null);
    setSettingBusy(false);
    if (!recoverable || (!token && !granted)) {
      setDetail("");
      return;
    }
    let live = true;
    recoveryApi.details(token).then(
      (d) => {
        if (live) {
          setDetail(d.detail);
          setSetting(d.setting ?? "");
        }
      },
      (e) => {
        if (!live) return;
        setDetail("");
        // An expired sign-in asks for a new one.
        if (e instanceof ApiError && e.status === 401) {
          setToken("");
          setGranted(false);
        }
      },
    );
    return () => {
      live = false;
    };
  }, [recoverable, token, granted, attempt]);
  const settingName =
    setting === "server.nodeRoles"
      ? t("Node roles")
      : setting === "server.internalAddress"
        ? t("Internal address")
        : "";
  const resetSetting = async () => {
    if (!attempt || settingBusy) return;
    setSettingBusy(true);
    setSettingError(null);
    try {
      await recoveryApi.resetSetting(setting, attempt, token);
    } catch {
      setSettingError(new Error(t("Ether couldn't save the setting and retry.")));
      setSettingBusy(false);
    }
  };
  const waitingForDatabase =
    status?.phase === "waiting_database" && !status.databaseMove && !restoring;
  usePageTitle([
    failed ? t("Couldn't start") : state.step === "stopping" ? t("Stopping Ether") : t("Starting"),
  ]);
  if (waitingForDatabase) return <DatabaseUnavailable host={status.database?.host} />;
  const headline = !status
    ? t("Connecting to Ether…")
    : state.step === "done"
      ? t("Ether is ready")
      : failed
        ? t("Ether couldn't start")
        : phaseText(status).title;

  const failureReason =
    restoreFailure?.kind === "restart"
      ? restoreRestartFailureReason(restoreFailure.status)
      : restoreFailure?.kind === "request"
        ? restoreErrorMessage(restoreFailure.error)
        : undefined;
  const failureNextStep =
    restoreFailure?.kind === "request" && isPasswordError(restoreFailure.error)
      ? t("Check the backup password and try again, or choose another backup below.")
      : restoreFailure
        ? t("Choose another backup below or upload a downloaded backup.")
        : undefined;

  return (
    <main className="relative min-h-screen bg-bg-subtle">
      <StartupAppearance />
      <div className="mx-auto flex min-h-screen w-full max-w-lg flex-col justify-center px-4 py-16">
        <div className="reveal mb-6 flex flex-col items-center text-center">
          <EtherMark size={48} motion={failed || state.step === "done" ? "static" : "loop"} />
          <h1 className="mt-5 text-xl font-semibold tracking-tight text-fg" aria-live="polite">
            {headline}
          </h1>
          <p className="mt-1 text-sm text-fg-muted" aria-live="polite">
            {failed
              ? t("Here's what happened and how to fix it.")
              : state.step === "stopping" && status
                ? stopDetail(status)
                : t("The console opens by itself as soon as Ether is ready.")}
          </p>
        </div>
        {restoring ? null : failed && status && restoreFailure ? (
          <StartFailure
            status={status}
            detail={restoreFailure.kind === "restart" && recoverable ? detail : undefined}
            title={t("The restore couldn't finish")}
            body={failureReason}
            nextStep={failureNextStep}
          />
        ) : failed && status ? (
          <StartFailure status={status} detail={recoverable ? detail : undefined} />
        ) : (
          <Card className="reveal p-5 shadow-lg sm:p-6">
            {state.step !== "stopping" && status?.databaseMove?.kind === "move" ? (
              <DatabaseMoveProgress {...status.databaseMove} />
            ) : status ? (
              <ServerProgress kind="startup" state={state} />
            ) : (
              <div className="flex items-center gap-3 text-sm text-fg-muted" role="status">
                <Spinner size={16} label={t("Connecting to Ether…")} />
                {state.step === "starting"
                  ? t("Waiting for Ether to answer…")
                  : t("Connecting to Ether…")}
              </div>
            )}
          </Card>
        )}
        {!restoring && recoverable && settingName ? (
          <Card className="mt-4 space-y-3 p-5">
            <p className="text-sm text-fg">
              {t("Setting that stopped Ether: {name}", { name: settingName })}
            </p>
            <MutationError error={settingError} />
            <Button disabled={settingBusy} onClick={() => void resetSetting()}>
              {settingBusy ? t("Starting Ether…") : t("Turn this off and retry")}
            </Button>
          </Card>
        ) : null}
        {restoring || recoverable ? (
          <Recovery
            token={token}
            onToken={setToken}
            onGranted={setGranted}
            status={status}
            restoring={restoring}
            setRestoring={setRestoring}
            restoreError={restoreFailure?.kind === "request" ? restoreFailure.error : null}
            onRestoreFailure={setRestoreFailure}
            onReady={onReady}
          />
        ) : null}
        {status?.version ? (
          <p className="mt-6 text-center text-xs text-fg-subtle">
            {t("Ether {version}", { version: status.version })}
          </p>
        ) : null}
      </div>
    </main>
  );
}

function StartupAppearance() {
  return (
    <div className="absolute right-4 top-4 flex items-center gap-1">
      <ThemeToggle
        collapsed
        labels={{
          label: t("Theme"),
          light: t("Light"),
          dark: t("Dark"),
          system: t("System"),
          current: (mode) =>
            t("Theme: {mode}", {
              mode: mode === "light" ? t("Light") : mode === "dark" ? t("Dark") : t("System"),
            }),
        }}
      />
      <LanguagePicker side="bottom" className="h-8 px-2 text-xs max-md:min-h-10" />
    </div>
  );
}

export function DatabaseUnavailable({ host }: { host?: string }) {
  const title = t("Ether can't reach its database");
  usePageTitle([title]);
  return (
    <main className="relative grid min-h-screen place-items-center bg-bg-subtle px-4 py-16">
      <StartupAppearance />
      <div className="flex w-full max-w-lg flex-col items-center gap-3 text-center" role="status">
        <EtherMark size={48} motion="static" />
        <h1 className="mt-2 text-xl font-semibold tracking-tight text-fg">{title}</h1>
        {host ? (
          <p className="break-all text-sm text-fg-muted">
            {t("Database address: {host}", { host })}
          </p>
        ) : null}
        <p className="text-sm text-fg-muted">{t("Ether will keep trying to connect.")}</p>
      </div>
    </main>
  );
}

type Method = "local" | "plex" | "code";

/**
 * Restore from the startup page: the console can't open, so the backups
 * kept on this server (or a downloaded one) are restored from here, or the
 * last restore undone. The owner signs in first, with their local
 * password, Plex, or the one-time recovery code Ether wrote to its data
 * folder; before setup is finished the local network needs none.
 */
function Recovery({
  token,
  onToken: setToken,
  onGranted,
  status,
  restoring,
  setRestoring,
  restoreError,
  onRestoreFailure,
  onReady,
}: {
  token: string;
  status: StartupStatus | null;
  restoring: boolean;
  setRestoring: (active: boolean) => void;
  restoreError: unknown;
  onRestoreFailure: (failure: RestoreFailure | null) => void;
  onReady: () => void;
  onToken: (token: string) => void;
  onGranted: (granted: boolean) => void;
}) {
  const [access, setAccess] = useState<RecoveryAccess | null>(null);
  const [method, setMethod] = useState<Method>("local");
  const [data, setData] = useState<{
    snapshots: LocalBackup[];
    undo: RecoveryBackups["undo"];
  } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [action, setAction] = useState<string | null>(null);
  const [upload, setUpload] = useState<number | null>(null);
  const busy = action !== null;
  const [file, setFile] = useState<File | null>(null);
  const [password, setPassword] = useState("");
  const [baseline, setBaseline] = useState<string | null>(null);
  const [started, setStarted] = useState(false);
  const restartFailed =
    started &&
    status?.started !== baseline &&
    (status?.phase === "failed" || (status?.ready && status.restoreFailed));

  useEffect(() => {
    if (!restartFailed || status?.phase !== "failed") return;
    onRestoreFailure({ kind: "restart", status });
    setAction(null);
    setStarted(false);
    setRestoring(false);
  }, [restartFailed, status, setRestoring, onRestoreFailure]);

  useEffect(() => {
    recoveryApi.access().then((a) => {
      setAccess(a);
      onGranted(Boolean(a.granted));
      setMethod(a.local ? "local" : a.plex ? "plex" : "code");
    }, setError);
  }, [onGranted]);
  const allowed = Boolean(access?.granted || token);
  useEffect(() => {
    if (!allowed) return;
    recoveryApi.backups(token).then(setData, setError);
  }, [allowed, token]);

  const run = async (choice: string, fn: () => Promise<boolean>) => {
    if (busy) return;
    setAction(choice);
    setRestoring(true);
    setBaseline(status?.started ?? null);
    onRestoreFailure(null);
    try {
      if (await fn()) {
        setStarted(true);
      } else {
        setAction(null);
        setRestoring(false);
      }
    } catch (e) {
      onRestoreFailure({ kind: "request", error: e });
      setAction(null);
      setRestoring(false);
    } finally {
      setUpload(null);
    }
  };

  const progress = (choice: string) =>
    action === choice && restoring && !restartFailed ? (
      <div className="w-full">
        <RestoreProgress
          status={status}
          upload={upload}
          starting={started || status?.phase !== "failed"}
        />
      </div>
    ) : null;

  const confirmRestore = async (backup: StagedBackup) => {
    const message = t(
      "Ether puts the backup from {date} in place and starts again. The current data is kept in a rollback folder.",
      { date: formatDateTime(backup.created) },
    );
    const warning = newerBackupWarning(backup);
    const ok = await confirmDialog({
      title: t("Restore this backup?"),
      message: warning ? (
        <>
          {message}
          <p className="mt-2 font-medium">{warning}</p>
        </>
      ) : (
        message
      ),
      confirmLabel: t("Restore and start"),
    });
    if (!ok) {
      await recoveryApi.discard(backup.id, token).catch(() => undefined);
      return false;
    }
    await recoveryApi.apply(backup.id, token);
    return true;
  };

  const restoreSnapshot = (b: LocalBackup) =>
    run(b.name, async () => confirmRestore(await recoveryApi.stageSnapshot(b.name, token)));

  const undo = async () => {
    const ok = await confirmDialog({
      title: t("Undo the last restore?"),
      message: t(
        "Ether puts back the data it had before the last restore and starts again. The restored data is kept in a rollback folder.",
      ),
      confirmLabel: t("Undo and start"),
    });
    if (ok)
      await run("undo", async () => {
        await recoveryApi.undo(token);
        return true;
      });
  };

  const restoreUpload = () =>
    run("upload", async () => {
      if (!file) return false;
      if (!(await isEncryptedBackup(file)))
        throw new Error(t("Choose a backup downloaded from Ether (an .etherbackup file)."));
      setUpload(0);
      return confirmRestore(await recoveryApi.stageUpload(file, password, token, setUpload));
    });

  const methods: { value: Method; label: string }[] = access
    ? [
        ...(access.local ? [{ value: "local" as const, label: t("Password") }] : []),
        ...(access.plex ? [{ value: "plex" as const, label: "Plex" }] : []),
        ...(access.code ? [{ value: "code" as const, label: t("Recovery code") }] : []),
      ]
    : [];

  return (
    <section
      aria-labelledby="recovery-title"
      className="reveal mt-4 overflow-hidden rounded-xl border border-border bg-surface shadow-sm"
    >
      <div className="flex items-start gap-3 border-b border-border px-5 py-4">
        <span
          aria-hidden
          className="grid size-9 shrink-0 place-items-center rounded-lg bg-primary-subtle text-primary"
        >
          <LifeBuoy size={18} />
        </span>
        <div className="min-w-0">
          <h2 id="recovery-title" className="text-sm font-semibold text-fg">
            {t("Restore from a backup")}
          </h2>
          <p className="mt-0.5 text-sm text-fg-muted">
            {t(
              "Put a working backup in place and start again. The current data is kept in a rollback folder, so nothing is lost.",
            )}
          </p>
        </div>
      </div>
      <div className="space-y-4 px-5 py-4">
        {restartFailed && status?.ready ? (
          <Alert variant="destructive" role="alert">
            <AlertTitle>{t("The restore couldn't finish")}</AlertTitle>
            <AlertDescription>
              <span className="block">
                {t(
                  "The restored backup couldn't start, so Ether put your previous data back. Choose another backup below, upload a downloaded backup, or return to Ether.",
                )}
              </span>
              <Button className="mt-3" size="sm" onClick={onReady}>
                {t("Back to Ether")}
              </Button>
            </AlertDescription>
          </Alert>
        ) : null}
        <MutationError error={error} />
        {!access ? (
          <div className="flex items-center gap-2 text-sm text-fg-muted" role="status">
            <Spinner size={14} label={t("Loading")} /> {t("Loading…")}
          </div>
        ) : !allowed ? (
          <div className="space-y-4">
            <p className="text-sm text-fg-muted">{t("Sign in as the owner to restore.")}</p>
            {methods.length > 1 ? (
              <Tabs
                tabs={methods}
                value={method}
                onValueChange={(v) => {
                  setMethod(v as Method);
                  setError(null);
                }}
                className="w-full"
              />
            ) : null}
            {method === "local" ? (
              <LocalSignIn onToken={setToken} onError={setError} />
            ) : method === "plex" ? (
              <PlexSignIn onToken={setToken} onError={setError} />
            ) : (
              <CodeSignIn onToken={setToken} onError={setError} />
            )}
          </div>
        ) : (
          <>
            {data === null ? (
              <div className="flex items-center gap-2 text-sm text-fg-muted" role="status">
                <Spinner size={14} label={t("Loading")} /> {t("Loading backups…")}
              </div>
            ) : (
              <>
                {data.undo ? (
                  <div className="flex flex-wrap items-center gap-3 rounded-lg border border-primary/30 bg-primary-subtle px-3 py-2.5">
                    <RotateCcw size={16} className="shrink-0 text-primary" aria-hidden />
                    <div className="min-w-0 flex-1">
                      <p className="text-sm font-medium text-fg">{t("Undo the last restore")}</p>
                      <p className="text-xs text-fg-muted">
                        {t("Restored {when} from {backup}", {
                          when: relativeTime(data.undo.restoredAt),
                          backup: data.undo.source,
                        })}
                      </p>
                    </div>
                    {progress("undo") ?? (
                      <Button
                        size="sm"
                        variant="outline"
                        className="max-md:min-h-10"
                        disabled={busy}
                        onClick={() => void undo()}
                      >
                        {t("Undo restore")}
                      </Button>
                    )}
                  </div>
                ) : null}
                {data.snapshots.length ? (
                  <ul
                    aria-label={t("Backups on this server")}
                    className="divide-y divide-border-subtle overflow-hidden rounded-lg border border-border"
                  >
                    {data.snapshots.slice(0, 6).map((b, i) => (
                      <li key={b.name} className="flex flex-wrap items-center gap-3 px-3 py-2.5">
                        <Archive size={16} className="shrink-0 text-fg-subtle" aria-hidden />
                        <div className="min-w-0 flex-1">
                          <p className="text-sm font-medium text-fg">
                            {formatDateTime(b.created)}
                            {b.etherVersion
                              ? ` · ${t("Ether {version}", { version: b.etherVersion })}`
                              : null}
                          </p>
                          <p className="text-xs text-fg-muted">
                            {i === 0 ? (
                              <span className="font-medium text-success">{t("Newest")} · </span>
                            ) : null}
                            {relativeTime(b.created)} · {formatBytes(b.size)}
                          </p>
                        </div>
                        {progress(b.name) ?? (
                          <Button
                            size="sm"
                            className="max-md:min-h-10"
                            variant={i === 0 && !data.undo ? "default" : "outline"}
                            disabled={busy}
                            aria-label={t("Restore the backup from {date}", {
                              date: formatDateTime(b.created),
                            })}
                            onClick={() => void restoreSnapshot(b)}
                          >
                            <RotateCcw size={14} /> {t("Restore")}
                          </Button>
                        )}
                      </li>
                    ))}
                  </ul>
                ) : (
                  <p className="text-sm text-fg-muted">
                    {t("No backups are kept on this server. Upload one you downloaded earlier.")}
                  </p>
                )}
              </>
            )}
            <Disclosure label={t("Upload a downloaded backup")} flush>
              <form
                className="space-y-3"
                onSubmit={(e) => {
                  e.preventDefault();
                  void restoreUpload();
                }}
              >
                <label className="relative flex cursor-pointer items-center gap-2 rounded-md border border-dashed border-border-strong bg-bg-subtle px-3 py-3 text-sm text-fg-muted hover:bg-surface-hover focus-within:ring-2 focus-within:ring-ring/50">
                  <FileUp size={16} aria-hidden />
                  <span className="truncate">{file ? file.name : t("Choose backup file")}</span>
                  <input
                    type="file"
                    accept=".etherbackup"
                    disabled={busy}
                    className="sr-only"
                    aria-label={t("Choose backup file")}
                    onChange={(e) => setFile(e.currentTarget.files?.[0] ?? null)}
                  />
                </label>
                <div className="space-y-1.5">
                  <label htmlFor="recovery-password" className="text-sm font-medium text-fg">
                    {t("Backup password")}
                  </label>
                  <PasswordInput
                    id="recovery-password"
                    autoComplete="off"
                    disabled={busy}
                    aria-invalid={isPasswordError(restoreError) ? true : undefined}
                    value={password}
                    onChange={(e) => setPassword(e.currentTarget.value)}
                  />
                </div>
                {progress("upload") ?? (
                  <Button type="submit" disabled={busy || !file || !password}>
                    {t("Restore and start")}
                  </Button>
                )}
              </form>
            </Disclosure>
          </>
        )}
      </div>
    </section>
  );
}

type SignInProps = { onToken: (token: string) => void; onError: (e: unknown) => void };

/** The owner's local username and password. */
function LocalSignIn({ onToken, onError }: SignInProps) {
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        setBusy(true);
        onError(null);
        recoveryApi
          .signInLocal(username, password)
          .then(
            (r) => onToken(r.token),
            (err) =>
              onError(
                err instanceof ApiError && err.status === 401
                  ? new Error(t("That username and password don't match the owner's."))
                  : err instanceof ApiError && err.status === 429
                    ? new Error(t("Too many attempts. Wait a few minutes, then try again."))
                    : err,
              ),
          )
          .finally(() => setBusy(false));
      }}
    >
      <div className="space-y-1.5">
        <Label htmlFor="recovery-username">{t("Username")}</Label>
        <Input
          id="recovery-username"
          autoComplete="username"
          value={username}
          onChange={(e) => setUsername(e.currentTarget.value)}
        />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="recovery-owner-password">{t("Password")}</Label>
        <PasswordInput
          id="recovery-owner-password"
          autoComplete="current-password"
          value={password}
          onChange={(e) => setPassword(e.currentTarget.value)}
        />
      </div>
      <Button type="submit" disabled={busy || !username || !password}>
        <LogIn size={15} /> {busy ? t("Signing in…") : t("Sign in")}
      </Button>
    </form>
  );
}

/** Plex sign-in, accepted for the account that owns the server. */
function PlexSignIn({ onToken, onError }: SignInProps) {
  const [busy, setBusy] = useState(false);
  const [pending, setPending] = useState<{ authUrl: string } | null>(null);
  const cancelled = useRef(false);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);
  const signIn = async () => {
    onError(null);
    setBusy(true);
    const popup = window.open("", "plex-sign-in", "width=560,height=720");
    try {
      const pin = await recoveryApi.signInStart();
      setPending({ authUrl: pin.authUrl });
      if (popup) popup.location.href = pin.authUrl;
      const deadline = Date.now() + SIGN_IN_TIMEOUT_MS;
      while (!cancelled.current && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 2000));
        const res = await recoveryApi.signInPoll(pin.handle);
        if (res.done && res.token) {
          onToken(res.token);
          return;
        }
      }
      if (!cancelled.current) onError(new Error(t("Sign-in timed out. Try again.")));
    } catch (e) {
      onError(
        e instanceof ApiError && e.code === "not_owner"
          ? new Error(
              t(
                "That Plex account doesn't own this server. Sign in with the account that set Ether up.",
              ),
            )
          : e,
      );
    } finally {
      popup?.close();
      if (!cancelled.current) {
        setPending(null);
        setBusy(false);
      }
    }
  };
  return (
    <div className="space-y-3">
      <p className="text-sm text-fg-muted">
        {t("Sign in with the Plex account that owns this server.")}
      </p>
      <Button disabled={busy} onClick={() => void signIn()}>
        <LogIn size={15} />
        {pending ? t("Waiting for Plex…") : t("Sign in with Plex")}
      </Button>
      {pending ? (
        <p className="text-xs text-fg-muted">
          {tx("Finish signing in in the Plex window. No window? {link}.", {
            link: (
              <a
                className="font-medium text-primary underline-offset-4 hover:underline"
                href={pending.authUrl}
                target="_blank"
                rel="noreferrer"
              >
                {t("Open the Plex sign-in page")}
              </a>
            ),
          })}
        </p>
      ) : null}
    </div>
  );
}

/** The one-time code Ether writes to its data folder and log while it can't start. */
function CodeSignIn({ onToken, onError }: SignInProps) {
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        setBusy(true);
        onError(null);
        recoveryApi
          .signInCode(code)
          .then(
            (r) => onToken(r.token),
            (err) =>
              onError(
                err instanceof ApiError && err.status === 401
                  ? new Error(t("That recovery code isn't right. Check recovery-code.txt again."))
                  : err instanceof ApiError && err.status === 429
                    ? new Error(t("Too many attempts. Wait a few minutes, then try again."))
                    : err,
              ),
          )
          .finally(() => setBusy(false));
      }}
    >
      <p className="text-sm text-fg-muted">
        {tx(
          "While it can't start, Ether writes a one-time code to {file} in its data folder and to its log. Whoever can open that folder can restore.",
          { file: <code className="whitespace-nowrap text-fg">recovery-code.txt</code> },
        )}
      </p>
      <div className="space-y-1.5">
        <Label htmlFor="recovery-code">{t("Recovery code")}</Label>
        <Input
          id="recovery-code"
          autoComplete="one-time-code"
          spellCheck={false}
          placeholder="XXXX-XXXX-XXXX"
          className="font-mono uppercase tracking-wider"
          value={code}
          onChange={(e) => setCode(e.currentTarget.value)}
        />
      </div>
      <Button type="submit" disabled={busy || code.replace(/[\s-]/g, "").length < 12}>
        {busy ? t("Checking…") : t("Continue")}
      </Button>
    </form>
  );
}

/** Whether a failed bootstrap means the server is starting (or restarting). */
export function isStarting(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    (error.status === 0 || (error.status === 503 && error.code === "starting"))
  );
}
