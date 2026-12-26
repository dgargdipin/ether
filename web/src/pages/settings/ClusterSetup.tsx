import type { ReactNode } from "react";
import { Alert, AlertDescription, AlertTitle, Button, Checkbox } from "@braedonsaunders/appkit-ui";
import { Check, Database, Network, Plus, Server } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { Drawer } from "../../components/Drawer";
import {
  blankPostgresConnection,
  PostgresConnectionForm,
  postgresConnectionUrl,
  postgresConnectionValid,
} from "../../components/PostgresConnectionForm";
import { Field, SecretInput } from "../../components/fields";
import { t, t as translateSetupMessage, tx } from "../../i18n";
import { api, ApiError, errorMessage } from "../../lib/api";
import { startupStatus } from "../../lib/ops";
import { phaseText } from "../../lib/startup-text";
import type { ClusterSetupRequest } from "../../lib/types";

export function ClusterSetup({
  available,
  backingUp = false,
  onComplete,
  existingDatabase,
}: {
  available: boolean;
  backingUp?: boolean;
  existingDatabase?: { canPromote: boolean; onAdd: () => void };
  onComplete: () => void;
}) {
  const [mode, setMode] = useState<"create" | "join" | null>(null);
  const close = useCallback(() => setMode(null), []);
  const app = useAppOptional();
  const configured = app?.boot.setupComplete ?? true;
  return (
    <>
      <div className="grid auto-rows-fr gap-4 md:grid-cols-2">
        <SetupCard
          icon={<Database size={24} aria-hidden />}
          title={existingDatabase ? t("Add another machine") : t("Create a cluster")}
          description={
            existingDatabase
              ? t("Use this machine’s database for the new cluster.")
              : t("Start a cluster with an empty PostgreSQL database.")
          }
          note={
            existingDatabase
              ? !existingDatabase.canPromote &&
                t("Your environment controls whether this server can join a cluster.")
              : !configured &&
                tx("{finishSetup} before creating a cluster.", {
                  finishSetup: (
                    <Link className="underline" to="/setup">
                      {t("Finish this server’s setup")}
                    </Link>
                  ),
                })
          }
        >
          {existingDatabase ? (
            <Button
              disabled={backingUp || !existingDatabase.canPromote}
              onClick={existingDatabase.onAdd}
            >
              <Plus size={14} /> {t("Add node")}
            </Button>
          ) : (
            <Button
              disabled={backingUp || !available || !configured}
              onClick={() => setMode("create")}
            >
              {t("Create cluster")}
            </Button>
          )}
        </SetupCard>
        <SetupCard
          icon={<Network size={24} aria-hidden />}
          title={t("Join an existing cluster")}
          description={t("Use a join token from another machine.")}
        >
          <Button
            variant="outline"
            disabled={backingUp || !available}
            onClick={() => setMode("join")}
          >
            {t("Join cluster")}
          </Button>
        </SetupCard>
      </div>
      {!available ? (
        <Alert variant="warning">
          <AlertDescription>
            {t(
              "Guided setup is unavailable because this deployment controls its database through the environment.",
            )}
          </AlertDescription>
        </Alert>
      ) : null}
      {mode ? (
        <SetupWizard mode={mode} configured={configured} onClose={close} onComplete={onComplete} />
      ) : null}
    </>
  );
}

function SetupCard({
  icon,
  title,
  description,
  note,
  children,
}: {
  icon: ReactNode;
  title: string;
  description: string;
  note?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="flex flex-col items-start gap-4 rounded-xl border border-border bg-surface p-6">
      <div className="text-primary">{icon}</div>
      <div className="space-y-1">
        <h2 className="text-base font-semibold text-fg">{title}</h2>
        <p className="text-sm text-fg-muted">{description}</p>
        {note && <p className="text-xs text-fg-muted">{note}</p>}
      </div>
      <div className="mt-auto">{children}</div>
    </div>
  );
}

function SetupWizard({
  mode,
  configured,
  onClose,
  onComplete,
}: {
  mode: "create" | "join";
  configured: boolean;
  onClose: () => void;
  onComplete: () => void;
}) {
  const [step, setStep] = useState(0);
  const [connection, setConnection] = useState(blankPostgresConnection);
  const [token, setToken] = useState("");
  const [override, setOverride] = useState("");
  const [replace, setReplace] = useState(false);
  const [busy, setBusy] = useState(false);
  const [waiting, setWaiting] = useState(false);
  const [backingUp, setBackingUp] = useState(false);
  const applying = busy && step === 1;
  const [error, setError] = useState("");
  const [message, setMessage] = useState(() => t("Waiting for Ether to reconnect…"));
  const create = mode === "create";
  const request: ClusterSetupRequest = {
    mode,
    databaseUrl: create ? postgresConnectionUrl(connection) : override.trim(),
    token: create ? "" : token.trim(),
    replace,
  };
  const valid = create ? postgresConnectionValid(connection) : Boolean(token.trim());

  useEffect(() => {
    if (!waiting && !applying) return;
    const controller = new AbortController();
    const { signal } = controller;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const state = await api.clusterSetupStatus(signal);
        if (signal.aborted) return;
        setBackingUp(state.state === "backing_up");
        if (waiting && state.state === "complete") {
          onComplete();
          onClose();
          return;
        }
        if (waiting && state.state === "idle") {
          setWaiting(false);
          setStep(0);
          setError(t("No setup is pending. Check the connection and try again."));
          return;
        }
        if (waiting && state.state === "failed") {
          setWaiting(false);
          setStep(0);
          setError(
            state.message
              ? translateSetupMessage(state.message, state.params)
              : t("Cluster setup failed. Try again."),
          );
          return;
        }
        if (state.state !== "backing_up" && state.message)
          setMessage(translateSetupMessage(state.message));
      } catch (e) {
        // A joined server now requires the cluster owner's credential.
        if (!signal.aborted && e instanceof ApiError && (e.status === 401 || e.status === 403)) {
          window.location.reload();
          return;
        }
        if (e instanceof ApiError && e.status === 503) {
          try {
            const status = await startupStatus(signal);
            if (!signal.aborted && !status.ready) setMessage(phaseText(status).detail);
          } catch {
            // Keep the last reported step while the connection is unavailable.
          }
        }
      }
      if (!signal.aborted) timer = setTimeout(poll, 2000);
    };
    void poll();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [applying, waiting, onClose, onComplete]);

  const check = async () => {
    setBusy(true);
    setError("");
    try {
      await api.checkClusterSetup(request);
      setStep(1);
    } catch (e) {
      setError(translateSetupMessage(errorMessage(e)));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    setBusy(true);
    setError("");
    try {
      await api.applyClusterSetup(request);
      setConnection((current) => ({ ...current, password: "" }));
      setToken("");
      setOverride("");
      setWaiting(true);
      setStep(2);
    } catch (e) {
      // A response can be lost as the listener restarts; reconnect before retrying.
      if (e instanceof ApiError && e.status === 0) {
        setWaiting(true);
        setStep(2);
      } else setError(translateSetupMessage(errorMessage(e)));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Drawer
      open
      onClose={() => {
        if (!busy && !waiting) onClose();
      }}
      title={create ? t("Create cluster") : t("Join cluster")}

      size="lg"
      footer={
        waiting ? (
          <Button variant="outline" onClick={() => window.location.reload()}>
            {t("Reconnect")}
          </Button>
        ) : (
          <div className="flex w-full items-center justify-between gap-2">
            <Button
              variant="outline"
              disabled={busy}
              onClick={() => (step ? setStep(0) : onClose())}
            >
              {step ? t("Back") : t("Cancel")}
            </Button>
            <Button
              disabled={busy || !valid || (step === 1 && !create && configured && !replace)}
              onClick={() => void (step === 0 ? check() : apply())}
            >
              {busy
                ? step === 0
                  ? t("Checking…")
                  : t("Preparing…")
                : step === 0
                  ? t("Test connection and continue")
                  : create
                    ? t("Create cluster and restart")
                    : t("Join cluster and restart")}
            </Button>
          </div>
        )
      }
    >
      <div className="space-y-6">
        <ol aria-label={t("Cluster setup progress")} className="grid grid-cols-3 gap-2 text-xs">
          {[t("Connect"), t("Review"), t("Start")].map((label, index) => (
            <li
              key={index}
              aria-current={step === index ? "step" : undefined}
              className={`flex items-center gap-2 border-t-2 pt-3 ${step >= index ? "border-primary text-fg" : "border-border text-fg-muted"}`}
            >
              <span className="grid size-5 place-items-center rounded-full bg-bg-subtle">
                {step > index ? <Check size={12} /> : index + 1}
              </span>
              {label}
            </li>
          ))}
        </ol>
        {error ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        {applying && backingUp ? (
          <p className="text-sm text-fg-muted" role="status">
            {t("Creating a backup of this server…")}
          </p>
        ) : null}
        {step === 0 ? (
          create ? (
            <>
              <div>
                <h3 className="font-medium text-fg">{t("Connect your database")}</h3>
                <p className="mt-1 text-sm text-fg-muted">
                  {t(
                    "Use an empty PostgreSQL 14 or newer database that every server in the cluster can reach.",
                  )}
                </p>
              </div>
              <PostgresConnectionForm
                idPrefix="cluster"
                value={connection}
                onChange={setConnection}
              />
            </>
          ) : (
            <>
              <div>
                <h3 className="font-medium text-fg">{t("Connect to your cluster")}</h3>
                <p className="mt-1 text-sm text-fg-muted">
                  {t(
                    "On an existing node, open Cluster → Create join token. Copy the token here. It includes the database connection and works once.",
                  )}
                </p>
              </div>
              <Field label={t("Join token")} htmlFor="cluster-token">
                <SecretInput id="cluster-token" value={token} onChange={setToken} />
              </Field>
              <Field
                label={t("Database URL override (optional)")}
                htmlFor="cluster-override"
                hint={t("Only needed if this node reaches PostgreSQL at a different address.")}
              >
                <SecretInput id="cluster-override" value={override} onChange={setOverride} />
              </Field>
              {configured ? (
                <label className="flex items-start gap-3 text-sm">
                  <Checkbox checked={replace} onChange={(e) => setReplace(e.target.checked)} />
                  <span>
                    {t(
                      "Replace this server’s identity and shared settings with the cluster’s. Keep its local data in an automatic backup.",
                    )}
                  </span>
                </label>
              ) : null}
            </>
          )
        ) : step === 1 ? (
          <>
            <Alert variant="success">
              <AlertTitle>{t("Connection verified")}</AlertTitle>
              <AlertDescription>
                {create
                  ? t("The database is reachable and empty.")
                  : t("The cluster is reachable and the join token is valid.")}
              </AlertDescription>
            </Alert>
            <h3 className="font-medium text-fg">
              {create ? t("Ready to create your cluster") : t("Ready to join this cluster")}
            </h3>
            <ol className="list-decimal space-y-3 pl-5 text-sm text-fg-muted">
              <li>
                {t(
                  "Create a portable backup of this server’s database, settings and credential key.",
                )}
              </li>
              <li>
                {t(
                  "Stop this server and its background work safely. Active streams must finish before setup can proceed.",
                )}
              </li>
              <li>
                {create
                  ? t("Move your data to {database} on {host}. Keep the same server identity.", {
                      database: connection.name,
                      host: connection.host,
                    })
                  : t(
                      "Adopt the cluster’s identity, viewers and settings. This server’s existing history is not merged.",
                    )}
              </li>
              <li>
                {t("Restart Ether automatically and reconnect this page.")}{" "}
                {create
                  ? t("Then create a join token to add your next machine.")
                  : t("Sign in with the cluster owner’s Plex account if prompted.")}
              </li>
            </ol>
            <p className="text-xs text-fg-muted">
              {t(
                "Local port, cache paths and transcoding settings stay on this machine. The original SQLite database stays in your data directory.",
              )}
            </p>
          </>
        ) : (
          <div className="space-y-4 py-8 text-center" role="status">
            <Server size={36} className="mx-auto animate-pulse text-primary" />
            <h3 className="text-base font-semibold text-fg">{t("Starting your cluster node")}</h3>
            <p className="text-sm text-fg-muted">
              {backingUp ? t("Creating a backup of this server…") : message}
            </p>
            <p className="text-xs text-fg-muted">
              {t(
                "The connection may be unavailable while data is copied. This page reconnects automatically.",
              )}
            </p>
          </div>
        )}
      </div>
    </Drawer>
  );
}
