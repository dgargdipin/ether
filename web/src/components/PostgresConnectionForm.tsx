import { Input, Select } from "@braedonsaunders/appkit-ui";
import { t } from "../i18n";
import { Field, SecretInput, Segmented } from "./fields";

/** The PostgreSQL connection the owner types: separate fields, or one link. */
export interface PostgresConnection {
  host: string;
  port: string;
  name: string;
  user: string;
  password: string;
  tls: string;
  /** A complete postgres:// link, used instead of the fields when `useLink` is set. */
  url: string;
  useLink: boolean;
}

export function blankPostgresConnection(): PostgresConnection {
  return {
    host: "",
    port: "5432",
    name: "ether",
    user: "ether",
    password: "",
    tls: "verify-full",
    url: "",
    useLink: false,
  };
}

function parsedLink(value: PostgresConnection): URL | null {
  const raw = value.url.trim();
  return URL.canParse(raw) ? new URL(raw) : null;
}

/** Whether every required field is filled in well enough to test. */
export function postgresConnectionValid(value: PostgresConnection): boolean {
  if (value.useLink) {
    const url = parsedLink(value);
    return !!url?.hostname && (url.protocol === "postgres:" || url.protocol === "postgresql:");
  }
  const port = Number(value.port);
  return Boolean(
    value.host.trim() &&
    Number.isInteger(port) &&
    port >= 1 &&
    port <= 65535 &&
    value.name.trim() &&
    value.user.trim(),
  );
}

/** The connection URL the server checks and switches to. */
export function postgresConnectionUrl(value: PostgresConnection): string {
  if (value.useLink) return value.url.trim();
  const host = value.host.trim();
  const bracketed = host.includes(":") && !host.startsWith("[") ? `[${host}]` : host;
  return `postgresql://${encodeURIComponent(value.user.trim())}:${encodeURIComponent(value.password)}@${bracketed}:${value.port.trim()}/${encodeURIComponent(value.name.trim())}?sslmode=${value.tls}`;
}

/** "database · host:port" for a review line; never includes the password. */
export function postgresConnectionLabel(value: PostgresConnection): string {
  if (value.useLink) {
    const url = parsedLink(value);
    return `${url?.pathname.slice(1) ?? ""} · ${url?.host ?? ""}`;
  }
  return `${value.name.trim()} · ${value.host.trim()}:${value.port.trim()}`;
}

/**
 * The PostgreSQL connection fields shared by cluster creation, the database
 * move and the setup wizard. `allowLink` adds a switch to paste one link.
 */
export function PostgresConnectionForm({
  value,
  onChange,
  idPrefix,
  allowLink = false,
  disabled = false,
}: {
  value: PostgresConnection;
  onChange: (next: PostgresConnection) => void;
  idPrefix: string;
  allowLink?: boolean;
  disabled?: boolean;
}) {
  const update = (patch: Partial<PostgresConnection>) => onChange({ ...value, ...patch });
  const id = (field: string) => `${idPrefix}-${field}`;
  return (
    <div className="space-y-4">
      {allowLink ? (
        <Segmented
          ariaLabel={t("Connection")}
          value={value.useLink ? "link" : "details"}
          onChange={(next) => update({ useLink: next === "link" })}
          options={[
            { value: "details", label: t("Connection details") },
            { value: "link", label: t("Link") },
          ]}
        />
      ) : null}
      {allowLink && value.useLink ? (
        <Field label={t("Database connection link")} htmlFor={id("url")}>
          <SecretInput
            id={id("url")}
            value={value.url}
            disabled={disabled}
            onChange={(url) => update({ url })}
          />
        </Field>
      ) : (
        <>
          <div className="grid grid-cols-[1fr_6rem] gap-3">
            <Field label={t("Database host")} htmlFor={id("host")}>
              <Input
                id={id("host")}
                value={value.host}
                placeholder="db.lan"
                autoComplete="off"
                spellCheck={false}
                disabled={disabled}
                onChange={(e) => update({ host: e.target.value.trim() })}
              />
            </Field>
            <Field label={t("Port")} htmlFor={id("port")}>
              <Input
                id={id("port")}
                inputMode="numeric"
                value={value.port}
                disabled={disabled}
                onChange={(e) => update({ port: e.target.value })}
              />
            </Field>
          </div>
          <Field label={t("Database name")} htmlFor={id("name")}>
            <Input
              id={id("name")}
              value={value.name}
              autoComplete="off"
              spellCheck={false}
              disabled={disabled}
              onChange={(e) => update({ name: e.target.value })}
            />
          </Field>
          <Field label={t("Database user")} htmlFor={id("user")}>
            <Input
              id={id("user")}
              value={value.user}
              autoComplete="off"
              spellCheck={false}
              disabled={disabled}
              onChange={(e) => update({ user: e.target.value })}
            />
          </Field>
          <Field label={t("Database password")} htmlFor={id("password")}>
            <SecretInput
              id={id("password")}
              value={value.password}
              disabled={disabled}
              onChange={(password) => update({ password })}
            />
          </Field>
          <Field label={t("Database encryption")} htmlFor={id("tls")}>
            <Select
              sheetTitle={t("Database encryption")}
              aria-label={t("Database encryption")}
              id={id("tls")}
              value={value.tls}
              disabled={disabled}
              onChange={(e) => update({ tls: e.target.value })}
            >
              <option value="verify-full">{t("Verify TLS certificate and hostname")}</option>
              <option value="require">{t("TLS without certificate verification")}</option>
              <option value="disable">{t("No TLS (credentials are sent unencrypted)")}</option>
            </Select>
            {value.tls !== "verify-full" ? (
              <p className="mt-2 text-sm text-warning" role="alert">
                {value.tls === "disable"
                  ? t("Database traffic and credentials will be sent without encryption.")
                  : t(
                      "TLS encrypts traffic, but this mode does not verify the database server’s identity.",
                    )}
              </p>
            ) : null}
          </Field>
        </>
      )}
    </div>
  );
}
