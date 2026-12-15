import { Button, Input, Select } from "@braedonsaunders/appkit-ui";
import { useId, useState, type FormEvent } from "react";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { kindInfo, useDebridKinds } from "./debrid-kinds";

const maxBytes = 1024 * 1024;
const sources = [
  { id: "decypharr", name: "Decypharr", file: "config.json" },
  { id: "sabnzbd", name: "SABnzbd", file: "sabnzbd.ini" },
  { id: "nzbget", name: "NZBGet", file: "nzbget.conf" },
] as const;

type ImportRow = {
  index: number;
  kind: "debrid" | "usenet";
  name: string;
  debridKind?: string;
  host?: string;
  port?: number;
  tls?: boolean;
  connections?: number;
  priority: number;
  backfill?: boolean;
  backbone?: string;
  enabled: boolean;
  secret?: string;
  username?: string;
  duplicate?: boolean;
  present?: boolean;
  problem?: string;
};

type Preview = { token: string; rows: ImportRow[] };
type Result = {
  index: number;
  status: "added" | "present" | "failed";
  reason?: string;
  id?: string;
};

function importError(error: unknown) {
  switch (error instanceof ApiError ? error.code : "") {
    case "import_owner":
    case "unauthorized":
      return t("Your session has expired. Sign in again.");
    case "import_size":
      return t("Use a configuration under 1 MiB with at most 64 accounts.");
    case "import_url":
      return t("Enter an HTTP or HTTPS address for NZBGet.");
    case "import_auth":
      return t("Login rejected. Check the username and password.");
    case "import_connect":
      return t("Could not read NZBGet settings. Check its address and credentials.");
    case "import_empty":
      return t("No accounts found in this configuration.");
    case "import_format":
      return t("Check that the configuration matches the selected app.");
    case "import_expired":
      return t("This preview expired. Load the configuration again.");
    case "import_busy":
      return t("Try again in a few minutes.");
    default:
      return t("Import failed");
  }
}

function rowProblem(reason?: string) {
  switch (reason) {
    case "operator_policy":
      return t("Disabled by operator policy");
    case "unsupported":
      return t("This debrid service is unsupported.");
    case "key":
      return t("An API key is required.");
    case "host":
      return t("Check the provider settings in the source configuration.");
    case "port":
      return t("The port must be between 1 and 65535.");
    case "connections":
      return t("Connections must be between 0 and 500.");
    case "credentials":
      return t("Check the provider settings in the source configuration.");
    case "masked":
      return t("NZBGet masked the password. Use its configuration file or an administrator login.");
    case "config":
    case "settings":
      return t("Check the provider settings in the source configuration.");
    case "auth":
      return t("Login rejected. Check the username and password.");
    case "debrid_auth":
      return t("Source rejected the API key");
    case "debrid_check":
      return t("Check the API key and subscription, then try again.");
    case "dns":
      return t("Host not found (DNS lookup failed). Check the hostname.");
    case "unreachable":
      return t("Connection refused. Check the host and port.");
    case "timeout":
      return t("Connection timed out. Check the host and port.");
    case "tls":
      return t("TLS connection failed. Check the port and TLS setting.");
    case "unavailable":
      return t("The provider refused the connection. Check the address and try again.");
    case "protocol":
      return t("The server did not respond as an NNTP provider.");
    case "save":
      return t("Could not save the account.");
    default:
      return t("Check failed");
  }
}

function ImportAccount({
  row,
  result,
  done,
  checked,
  disabled,
  onCheck,
}: {
  row: ImportRow;
  result?: Result;
  done: boolean;
  checked: boolean;
  disabled: boolean;
  onCheck: (checked: boolean) => void;
}) {
  const kinds = useDebridKinds();
  const service = row.debridKind ? kindInfo(kinds, row.debridKind)?.label : undefined;
  const name = service && row.name === row.debridKind ? service : row.name;
  const status =
    result?.status ??
    (row.problem ? "failed" : row.present ? "present" : row.duplicate ? "duplicate" : null);
  const id = useId();
  return (
    <li className="flex min-w-0 items-start gap-3 rounded-lg border border-border bg-surface p-3 sm:p-4">
      {!done ? (
        <input
          type="checkbox"
          id={id}
          className="mt-1 size-4 shrink-0 accent-primary"
          checked={checked}
          disabled={disabled || Boolean(row.problem)}
          onChange={(event) => onCheck(event.currentTarget.checked)}
        />
      ) : null}
      <div className="min-w-0 flex-1 space-y-1.5">
        <p className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <label
            className="break-words text-sm font-semibold text-fg [overflow-wrap:anywhere]"
            htmlFor={done ? undefined : id}
          >
            {name || t("Usenet provider")}
          </label>
          <span className="text-xs text-fg-muted">
            {row.kind === "debrid"
              ? service && service !== name
                ? service
                : t("Debrid")
              : t("Usenet")}
          </span>
        </p>
        {row.kind === "usenet" ? (
          <p className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-fg-muted">
            {row.host && row.host !== name ? <span className="break-all">{row.host}</span> : null}
            {row.port ? (
              <span>
                {t("Port")}: {row.port}
                {row.tls ? " · TLS" : ""}
              </span>
            ) : null}
            <span>
              {t("Connections")}: {row.connections ?? 0}
            </span>
            <span>
              {t("Priority")}: {row.priority}
            </span>
            <span>{row.backfill ? t("Backfill") : t("Primary")}</span>
          </p>
        ) : null}
        <p className="flex flex-wrap gap-x-3 gap-y-1 break-all text-xs text-fg-muted">
          {row.username ? (
            <span>
              {t("Username")}: <span className="font-mono">{row.username}</span>
            </span>
          ) : null}
          {row.secret ? (
            <span>
              {row.kind === "debrid" ? t("API key") : t("Password")}:{" "}
              <span className="font-mono">{row.secret}</span>
            </span>
          ) : null}
          {row.backbone ? (
            <span>
              {t("Backbone")}: {row.backbone}
            </span>
          ) : null}
          {!row.enabled ? <span>{t("Disabled")}</span> : null}
        </p>
        {status === "added" ? <p className="text-sm text-success">{t("Added")}</p> : null}
        {status === "present" ? (
          <p className="text-sm text-fg-muted">{t("Already present")}</p>
        ) : null}
        {status === "duplicate" ? <p className="text-sm text-fg-muted">{t("Duplicate")}</p> : null}
        {status === "failed" ? (
          <p className="text-sm text-danger">
            {t("Failed: {message}", { message: rowProblem(result?.reason ?? row.problem) })}
          </p>
        ) : null}
      </div>
    </li>
  );
}

function applyImport(token: string, indexes: number[]) {
  return apiFetch<{ results: Result[] }>("/provider-import/apply", {
    method: "POST",
    body: JSON.stringify({ token, indexes }),
  });
}

export function ProviderImportDrawer({
  open,
  onClose,
  onImported,
}: {
  open: boolean;
  onClose: () => void;
  onImported: (ids: string[]) => void | Promise<void>;
}) {
  const [source, setSource] = useState<(typeof sources)[number]>(sources[0]);
  const [connect, setConnect] = useState(false);
  const [text, setText] = useState("");
  const [file, setFile] = useState<File>();
  const [url, setURL] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [preview, setPreview] = useState<Preview>();
  const [selected, setSelected] = useState<number[]>([]);
  const [results, setResults] = useState<Result[]>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const formId = useId();
  const isConnect = connect && source.id === "nzbget";
  const ready = isConnect ? Boolean(url.trim()) : Boolean(file || text.trim());

  function clearInput() {
    setText("");
    setFile(undefined);
    setURL("");
    setUsername("");
    setPassword("");
  }

  function clearPreview() {
    if (preview?.token) void applyImport(preview.token, []).catch(() => undefined);
    setPreview(undefined);
    setResults(undefined);
    setSelected([]);
    setError("");
  }

  function close() {
    if (busy) return;
    clearPreview();
    clearInput();
    setSource(sources[0]);
    setConnect(false);
    onClose();
  }

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busy || !ready) return;
    setError("");
    setBusy(true);
    try {
      const path = `/provider-import/preview?source=${source.id}`;
      const data = isConnect
        ? await apiFetch<Preview>(`${path}&mode=connect`, {
            method: "POST",
            body: JSON.stringify({ url, username, password }),
          })
        : await apiFetch<Preview>(path, {
            method: "POST",
            headers: { "Content-Type": "application/octet-stream" },
            body: file ?? new Blob([text]),
          });
      setPreview(data);
      setSelected(
        data.rows.filter((row) => !row.duplicate && !row.problem).map((row) => row.index),
      );
      clearInput();
    } catch (err) {
      setError(importError(err));
    } finally {
      setBusy(false);
    }
  }

  async function add() {
    if (!preview || busy || !selected.length) return;
    setError("");
    setBusy(true);
    try {
      const data = await applyImport(preview.token, selected);
      setResults(data.results);
      setPreview({ ...preview, token: "" });
      const ids = data.results.flatMap((result) =>
        result.status === "added" && result.id ? [result.id] : [],
      );
      if (ids.length) {
        try {
          await onImported(ids);
        } catch {
          setError(t("Accounts were added. Refresh to see them."));
        }
      }
    } catch (err) {
      setError(importError(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open={open}
      onClose={close}
      title={t("Import accounts")}
      size="lg"
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          {results === undefined ? (
            <Button variant="ghost" disabled={busy} onClick={preview ? clearPreview : close}>
              {preview ? t("Back") : t("Cancel")}
            </Button>
          ) : null}
          {results !== undefined ? (
            <Button onClick={close} disabled={busy}>
              {t("Done")}
            </Button>
          ) : preview ? (
            <Button onClick={() => void add()} disabled={busy || !selected.length}>
              {busy ? t("Testing…") : t("Add selected")}
            </Button>
          ) : (
            <Button type="submit" form={formId} disabled={busy || !ready}>
              {busy ? t("Loading…") : t("Preview")}
            </Button>
          )}
        </div>
      }
    >
      <div className="space-y-4" aria-busy={busy}>
        {error ? (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        ) : null}
        {preview ? (
          <>
            {results === undefined ? (
              <p className="text-sm text-fg-muted">
                {t("Select accounts to add. Ether checks them before saving.")}
              </p>
            ) : null}
            <ul className="space-y-2">
              {preview.rows
                .filter(
                  (row) =>
                    results === undefined ||
                    row.duplicate ||
                    row.problem ||
                    results.some((r) => r.index === row.index),
                )
                .map((row) => (
                  <ImportAccount
                    key={row.index}
                    row={row}
                    result={results?.find((r) => r.index === row.index)}
                    done={results !== undefined}
                    checked={selected.includes(row.index)}
                    disabled={busy}
                    onCheck={(checked) =>
                      setSelected((prev) =>
                        checked
                          ? [...prev, row.index]
                          : prev.filter((index) => index !== row.index),
                      )
                    }
                  />
                ))}
            </ul>
          </>
        ) : (
          <form id={formId} onSubmit={(event) => void submit(event)} className="space-y-5">
            <fieldset disabled={busy} className="space-y-5">
              <div className="space-y-2">
                <label htmlFor={`${formId}-source`} className="block text-sm font-medium text-fg">
                  {t("Source")}
                </label>
                <Select
                  sheetTitle={t("Source")}
                  aria-label={t("Source")}
                  id={`${formId}-source`}
                  disabled={busy}
                  value={source.id}
                  onChange={(event) => {
                    const choice = sources.find(({ id }) => id === event.currentTarget.value);
                    if (!choice) return;
                    clearInput();
                    setSource(choice);
                    setConnect(false);
                    setError("");
                  }}
                >
                  {sources.map(({ id, name }) => (
                    <option value={id} key={id}>
                      {name}
                    </option>
                  ))}
                </Select>
              </div>
              {source.id === "nzbget" ? (
                <div className="flex flex-wrap gap-2">
                  <Button
                    type="button"
                    variant={!connect ? "default" : "outline"}
                    aria-pressed={!connect}
                    onClick={() => {
                      clearInput();
                      setError("");
                      setConnect(false);
                    }}
                  >
                    {t("Configuration file")}
                  </Button>
                  <Button
                    type="button"
                    variant={connect ? "default" : "outline"}
                    aria-pressed={connect}
                    onClick={() => {
                      clearInput();
                      setError("");
                      setConnect(true);
                    }}
                  >
                    {t("Connect")}
                  </Button>
                </div>
              ) : null}
              {isConnect ? (
                <div className="space-y-3">
                  <label className="block space-y-1 text-sm font-medium text-fg">
                    <span>{t("NZBGet URL")}</span>
                    <Input
                      type="url"
                      value={url}
                      onChange={(event) => setURL(event.currentTarget.value)}
                      required
                      autoComplete="off"
                    />
                  </label>
                  <label className="block space-y-1 text-sm font-medium text-fg">
                    <span>{t("Username")}</span>
                    <Input
                      value={username}
                      onChange={(event) => setUsername(event.currentTarget.value)}
                      autoComplete="off"
                    />
                  </label>
                  <label className="block space-y-1 text-sm font-medium text-fg">
                    <span>{t("Password")}</span>
                    <Input
                      type="password"
                      value={password}
                      onChange={(event) => setPassword(event.currentTarget.value)}
                      autoComplete="new-password"
                    />
                  </label>
                </div>
              ) : (
                <div className="space-y-3">
                  <label className="block space-y-2 text-sm font-medium text-fg">
                    <span>{t("Paste {file}", { file: source.file })}</span>
                    <textarea
                      className="block min-h-32 w-full rounded-lg border border-border bg-surface p-3 font-mono text-sm text-fg"
                      value={text}
                      spellCheck={false}
                      autoComplete="off"
                      maxLength={maxBytes}
                      onChange={(event) => {
                        setFile(undefined);
                        setText(event.currentTarget.value);
                        setError("");
                      }}
                    />
                  </label>
                  <div className="flex flex-wrap items-center gap-2">
                    <label className="relative inline-flex cursor-pointer items-center rounded-md border border-border px-3 py-2 text-sm font-medium text-fg focus-within:outline">
                      {t("Upload file")}
                      <input
                        type="file"
                        className="sr-only"
                        accept=".json,.ini,.conf,.txt"
                        onChange={(event) => {
                          const input = event.currentTarget;
                          const picked = input.files?.[0];
                          input.value = "";
                          if (!picked) return;
                          if (picked.size > maxBytes) {
                            setError(
                              t("Use a configuration under 1 MiB with at most 64 accounts."),
                            );
                            return;
                          }
                          setError("");
                          setText("");
                          setFile(picked);
                        }}
                      />
                    </label>
                    {file ? (
                      <span className="break-all text-sm text-fg-muted">{file.name}</span>
                    ) : null}
                  </div>
                </div>
              )}
            </fieldset>
          </form>
        )}
      </div>
    </Drawer>
  );
}
