import {
  Alert,
  AlertDescription,
  Button,
  Input,
  Select,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { ArrowRight, Database } from "lucide-react";
import { useState } from "react";
import {
  DatabaseMoveProgress,
  databaseMoveStageLabel,
} from "../../components/DatabaseMoveProgress";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Field, SecretInput, Segmented } from "../../components/fields";
import { LevelBadge } from "../../components/status";
import { t } from "../../i18n";
import { ApiError, errorMessage } from "../../lib/api";
import { databaseApi, type DatabaseAttempt } from "../../lib/database";
import { formatBytes } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import { startupStatus } from "../../lib/ops";
import { DatabaseMaintenanceTask } from "./MaintenanceSchedule";
import { DatabaseRecovery } from "./DatabaseRecovery";

type Phase = "connection" | "review" | "progress";

const initialDetails = {
  host: "",
  port: "5432",
  name: "ether",
  user: "ether",
  password: "",
  tls: "verify-full",
  url: "",
};

export function DatabaseSettings() {
  const status = useAsync(databaseApi.status, []);
  const [live, setLive] = useState<DatabaseAttempt>();
  const [open, setOpen] = useState<boolean>();
  const [phase, setPhase] = useState<Phase>();
  const [details, setDetails] = useState(initialDetails);
  const [useURL, setUseURL] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const attempt = live ?? status.data?.move;
  // A restore can make SQLite active again while the previous move is still recorded.
  const move =
    attempt?.kind === "move" && !(attempt.state === "complete" && status.data?.moveAvailable)
      ? attempt
      : undefined;
  const running = move?.state === "running";
  const shownPhase = phase ?? (move ? "progress" : "connection");

  useInterval(
    () => {
      void databaseApi.status().then(
        (data) => {
          status.setData(data);
          if (busy && data.move.state !== "running") return;
          setLive(undefined);
          if (data.move.state === "idle" || data.move.kind !== "move") {
            setPhase("review");
            setError(t("Ether could not start the move. Test the connection and try again."));
          }
        },
        async (err: unknown) => {
          if (!(err instanceof ApiError) || err.status !== 503) return;
          const work = await startupStatus().then(
            (s) => s.databaseMove,
            () => undefined,
          );
          if (work?.kind === "move") setLive({ ...work, state: "running" });
        },
      );
    },
    running ? 1200 : null,
  );

  const url = URL.canParse(details.url.trim()) ? new URL(details.url.trim()) : null;
  const host = details.host.trim();
  const port = Number(details.port);
  const valid = useURL
    ? !!url?.hostname && (url.protocol === "postgres:" || url.protocol === "postgresql:")
    : Boolean(
        host &&
        Number.isInteger(port) &&
        port > 0 &&
        port <= 65535 &&
        details.name.trim() &&
        details.user.trim(),
      );
  const connection = useURL
    ? details.url.trim()
    : `postgresql://${encodeURIComponent(details.user.trim())}:${encodeURIComponent(details.password)}@${host.includes(":") && !host.startsWith("[") ? `[${host}]` : host}:${port}/${encodeURIComponent(details.name.trim())}?sslmode=${details.tls}`;

  const update = (key: keyof typeof initialDetails, value: string) =>
    setDetails((previous) => ({ ...previous, [key]: value }));

  const start = () => {
    setPhase("connection");
    setDetails(initialDetails);
    setUseURL(false);
    setError("");
    setOpen(true);
  };

  const submit = async (apply: boolean) => {
    setBusy(true);
    setError("");
    if (apply) {
      setPhase("progress");
      setLive({ kind: "move", state: "running", stage: "backup" });
    }
    try {
      if (apply) {
        await databaseApi.move(connection);
        setDetails(initialDetails);
      } else {
        await databaseApi.check(connection);
        setPhase("review");
      }
    } catch (err) {
      if (apply && err instanceof ApiError && (err.status === 0 || err.status === 503)) return;
      setError(errorMessage(err));
      if (apply) {
        setLive(undefined);
        setPhase("review");
        const data = await databaseApi.status().catch(() => undefined);
        if (data) {
          status.setData(data);
          if (data.move.state === "failed" && data.move.stage === "backup") setPhase("progress");
        }
      }
    } finally {
      setBusy(false);
    }
  };

  const data = status.data;
  if (!data)
    return status.error ? (
      <ErrorPanel error={status.error} onRetry={status.reload} />
    ) : (
      <LoadingRows rows={2} />
    );
  const health =
    data.health === "ok" ? t("Healthy") : data.health ? t("Needs attention") : t("Not reported");
  const moveStatus =
    move?.state === "running"
      ? t("Moving to PostgreSQL · {stage}", {
          stage:
            move.stage === "copy" && move.total
              ? t("Copying {done}/{total}", { done: move.tables ?? 0, total: move.total })
              : databaseMoveStageLabel(move.stage),
        })
      : move?.state === "failed"
        ? move.message
          ? t("Last move failed: {reason}", { reason: t(move.message) })
          : t("Last move failed")
        : undefined;

  return (
    <div className="space-y-6">
      <SettingsSection title={t("Database")}>
        <div className="flex flex-wrap items-center justify-between gap-4 px-5 py-4">
          <div className="min-w-0 flex-1 space-y-2">
            <div className="flex flex-wrap items-center gap-x-6 gap-y-3">
              <div className="flex items-center gap-3">
                <div className="grid size-9 place-items-center rounded-lg bg-bg-subtle text-fg-muted">
                  <Database size={18} aria-hidden />
                </div>
                <span className="text-sm font-semibold">
                  {data.engine === "postgres" ? "PostgreSQL" : "SQLite"}
                </span>
              </div>
              <div className="flex items-baseline gap-2 text-sm">
                <span className="text-fg-muted">{t("Size")}</span>
                <span className="tabular-nums">
                  {data.sizeBytes == null ? t("Not reported") : formatBytes(data.sizeBytes)}
                </span>
              </div>
              {!running && (
                <LevelBadge level={data.health === "ok" ? "ok" : "warn"} label={health} />
              )}
            </div>
            {moveStatus && (
              <p
                role="status"
                className={`break-words text-sm font-medium ${move?.state === "failed" ? "text-danger" : "text-fg"}`}
              >
                {moveStatus}
              </p>
            )}
          </div>
          {move ? (
            <Button
              variant="outline"
              size="sm"
              onClick={() => {
                setPhase("progress");
                setOpen(true);
              }}
            >
              {running
                ? t("View progress")
                : move.state === "failed"
                  ? t("View failed move")
                  : t("View completed move")}
            </Button>
          ) : data.moveAvailable ? (
            <Button variant="outline" size="sm" onClick={start}>
              {t("Move to PostgreSQL")} <ArrowRight size={15} aria-hidden />
            </Button>
          ) : null}
        </div>
        {data.environmentUrl && (
          <div className="space-y-2 border-t border-border px-4 py-3">
            <Field
              label="ETHER_DATABASE_URL"
              htmlFor="effective-database-url"
              hint={t("Set by your environment. The password is hidden.")}
            >
              <Input id="effective-database-url" value={data.environmentUrl} readOnly />
            </Field>
          </div>
        )}
      </SettingsSection>
      <DatabaseRecovery />
      <DatabaseMaintenanceTask />
      <Drawer
        open={open ?? Boolean(move)}
        onClose={() => setOpen(false)}
        title={t("Move to PostgreSQL")}
        size="md"
        bodyClassName={
          shownPhase === "progress"
            ? "overflow-y-auto [scrollbar-gutter:stable_both-edges]"
            : undefined
        }
        footer={
          <div className="flex w-full flex-wrap items-center justify-end gap-2">
            {running && (
              <p className="mr-auto text-sm text-fg-muted">
                {t("The move continues in the background.")}
              </p>
            )}
            <Button variant="outline" onClick={() => setOpen(false)}>
              {shownPhase === "progress" ? t("Close") : t("Cancel")}
            </Button>
            {shownPhase === "connection" && (
              <Button disabled={!valid || busy} onClick={() => void submit(false)}>
                {busy ? t("Checking…") : t("Test connection")}
              </Button>
            )}
            {shownPhase === "review" && (
              <Button disabled={busy} onClick={() => void submit(true)}>
                {t("Move to PostgreSQL")}
              </Button>
            )}
            {shownPhase === "progress" && move?.state === "failed" && data.moveAvailable && (
              <Button onClick={start}>{t("Try again")}</Button>
            )}
          </div>
        }
      >
        {error && shownPhase !== "progress" && (
          <Alert className="mb-4" variant="destructive" role="alert">
            <AlertDescription>{t(error)}</AlertDescription>
          </Alert>
        )}
        {shownPhase === "connection" && (
          <div className="space-y-4">
            <Segmented
              ariaLabel={t("Connection")}
              value={useURL ? "link" : "details"}
              onChange={(value) => setUseURL(value === "link")}
              options={[
                { value: "details", label: t("Connection details") },
                { value: "link", label: t("Link") },
              ]}
            />
            {useURL ? (
              <Field label={t("Database connection link")} htmlFor="move-db-url">
                <SecretInput
                  id="move-db-url"
                  value={details.url}
                  onChange={(v) => update("url", v)}
                />
              </Field>
            ) : (
              <>
                <div className="grid grid-cols-[1fr_6rem] gap-3">
                  <Field label={t("Database host")} htmlFor="move-db-host">
                    <Input
                      id="move-db-host"
                      value={details.host}
                      onChange={(e) => update("host", e.target.value)}
                    />
                  </Field>
                  <Field label={t("Port")} htmlFor="move-db-port">
                    <Input
                      id="move-db-port"
                      inputMode="numeric"
                      value={details.port}
                      onChange={(e) => update("port", e.target.value)}
                    />
                  </Field>
                </div>
                <Field label={t("Database name")} htmlFor="move-db-name">
                  <Input
                    id="move-db-name"
                    value={details.name}
                    onChange={(e) => update("name", e.target.value)}
                  />
                </Field>
                <Field label={t("Database user")} htmlFor="move-db-user">
                  <Input
                    id="move-db-user"
                    value={details.user}
                    onChange={(e) => update("user", e.target.value)}
                  />
                </Field>
                <Field label={t("Database password")} htmlFor="move-db-password">
                  <SecretInput
                    id="move-db-password"
                    value={details.password}
                    onChange={(v) => update("password", v)}
                  />
                </Field>
                <Field label={t("Database encryption")} htmlFor="move-db-tls">
                  <Select
                    id="move-db-tls"
                    value={details.tls}
                    onChange={(e) => update("tls", e.target.value)}
                  >
                    <option value="verify-full">{t("Verify TLS certificate and hostname")}</option>
                    <option value="require">{t("TLS without certificate verification")}</option>
                    <option value="disable">
                      {t("No TLS (credentials are sent unencrypted)")}
                    </option>
                  </Select>
                </Field>
              </>
            )}
          </div>
        )}

        {shownPhase === "review" && (
          <div className="space-y-4">
            <div className="flex items-center justify-between gap-2">
              <LevelBadge level="ok" label={t("The database is reachable and empty.")} />
              <Button size="sm" variant="outline" onClick={() => setPhase("connection")}>
                {t("Edit")}
              </Button>
            </div>
            <p className="break-all text-sm font-medium">
              {useURL
                ? `${url?.pathname.slice(1) ?? ""} · ${url?.host ?? ""}`
                : `${details.name} · ${details.host}:${details.port}`}
            </p>
            <p className="text-sm text-fg-muted">
              {t("Ether makes a backup first. Playback and background work pause during the move.")}
            </p>
          </div>
        )}

        {shownPhase === "progress" && move && <DatabaseMoveProgress {...move} />}
      </Drawer>
    </div>
  );
}
