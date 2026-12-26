import { Button, Input, Select, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { t } from "../i18n";
import type { PluginDetail } from "../pages/plugins/types";
import { api, apiFetch, ApiError } from "../lib/api";
import { useAsync } from "../lib/hooks";
import type { EtherConfig, ProxyRule, ProxyRuleEdit } from "../lib/types";
import { Field } from "./fields";
import { SettingsRow } from "./SettingsRow";

const rulePath = (host: string) => `outbound.rules.${host}`;

export function proxyAddress(proxy: string) {
  if (proxy === "direct" || !proxy) return t("Direct");
  return proxy.replace(/(:\/\/)[^/]*@/, "$1");
}

const ruleErrorField = (error: unknown) =>
  error instanceof ApiError ? error.fields?.[0]?.field : undefined;

function ruleError(error: unknown) {
  const field = ruleErrorField(error);
  if (field === "host") {
    return error instanceof ApiError &&
      error.fields?.[0]?.message === "a rule already exists for this host"
      ? t("A rule already exists for this host.")
      : t("Enter a hostname or a domain starting with a dot.");
  }
  if (field === "proxy")
    return t("Enter a proxy URL with a host and port, such as http://broker:8888.");
  if (field?.startsWith("outbound.rules.")) return t("This proxy rule is locked.");
  return t("Could not save the proxy rule.");
}

function normalizeHost(value: string) {
  const host = value.trim();
  if (!host.includes("://") && !host.startsWith("//")) return host;
  try {
    return new URL(host, "https://localhost").hostname.replace(/^\[|\]$/g, "") || host;
  } catch {
    return host;
  }
}

function savedProxyAddress(proxy: string) {
  if (proxy === "direct") return t("Direct");
  if (proxy === "xxxxx") return "••••";
  return proxy.replace(/(:\/\/[^/@:]*:)[^/@]*@/, "$1••••@");
}

function ProxyRuleForm({
  rule,
  fixedHost,
  startWithProxy,
  className = "px-3 py-3",
  onSave,
  onCancel,
}: {
  rule: ProxyRule;
  fixedHost?: boolean;
  startWithProxy?: boolean;
  className?: string;
  onSave: (edit: ProxyRuleEdit) => Promise<void>;
  onCancel: () => void;
}) {
  const id = useId();
  const [host, setHost] = useState(rule.host);
  const [mode, setMode] = useState(
    startWithProxy || (rule.proxy && rule.proxy !== "direct") ? "proxy" : "direct",
  );
  const masked = /:\/\/(?:[^/@:]*:%00|xxxxx:xxxxx)@/.test(rule.proxy);
  const [proxy, setProxy] = useState(rule.proxy === "direct" || masked ? "" : rule.proxy);
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const invalid = ruleErrorField(error);

  return (
    <form
      className={`space-y-3 ${className}`}
      onSubmit={async (event) => {
        event.preventDefault();
        if (saving) return;
        const normalizedHost = normalizeHost(host);
        setHost(normalizedHost);
        setError(null);
        setSaving(true);
        try {
          await onSave({
            host: normalizedHost,
            proxy: mode === "direct" ? "direct" : proxy || (masked ? rule.proxy : ""),
            previousHost: rule.host,
          });
        } catch (e) {
          setError(e);
        } finally {
          setSaving(false);
        }
      }}
    >
      <div className="grid gap-3 sm:grid-cols-2">
        <Field
          label={t("Host")}
          htmlFor={`${id}-host`}
          error={invalid === "host" ? ruleError(error) : undefined}
        >
          <Input
            id={`${id}-host`}
            value={host}
            placeholder="torrentio.strem.fun or .strem.fun"
            spellCheck={false}
            autoCapitalize="none"
            readOnly={fixedHost}
            disabled={saving}
            aria-invalid={invalid === "host"}
            onChange={(event) => setHost(event.target.value)}
            onPaste={(event) => {
              const pasted = event.clipboardData.getData("text");
              const normalized = normalizeHost(pasted);
              if (normalized !== pasted.trim()) {
                event.preventDefault();
                setHost(normalized);
              }
            }}
          />
        </Field>
        <Field label={t("Connection")} htmlFor={`${id}-mode`}>
          <Select
            id={`${id}-mode`}
            aria-label={t("Connection")}
            value={mode}
            disabled={saving}
            onChange={(event) => {
              setMode(event.target.value);
              setError(null);
            }}
          >
            <option value="direct">{t("Direct")}</option>
            <option value="proxy">{t("Through a proxy")}</option>
          </Select>
        </Field>
      </div>
      {mode === "proxy" && (
        <Field
          label={t("Proxy URL")}
          htmlFor={`${id}-proxy`}
          error={invalid === "proxy" ? ruleError(error) : undefined}
        >
          <Input
            id={`${id}-proxy`}
            value={proxy}
            placeholder={masked ? savedProxyAddress(rule.proxy) : "http://broker:8888"}
            autoComplete="off"
            spellCheck={false}
            autoCapitalize="none"
            disabled={saving}
            aria-invalid={invalid === "proxy"}
            onChange={(event) => setProxy(event.target.value)}
          />
        </Field>
      )}
      {error != null && invalid !== "host" && invalid !== "proxy" && (
        <p role="alert" className="text-xs text-danger">
          {ruleError(error)}
        </p>
      )}
      <div className="flex flex-wrap items-center justify-end gap-2">
        <Button size="sm" type="button" variant="ghost" disabled={saving} onClick={onCancel}>
          {t("Cancel")}
        </Button>
        <Button size="sm" type="submit" disabled={saving}>
          {t("Save rule")}
        </Button>
      </div>
    </form>
  );
}

export function ProxyRules({
  rules,
  locked,
  environment,
  onSaved,
}: {
  rules: ProxyRule[];
  locked: string[];
  environment: Record<string, string>;
  onSaved: (config: EtherConfig) => void;
}) {
  const [editing, setEditing] = useState<ProxyRule | null>(null);
  const [error, setError] = useState("");
  const [removing, setRemoving] = useState(false);
  const save = async (edit: ProxyRuleEdit) => {
    onSaved(await api.saveProxyRule(edit));
    setEditing(null);
    toast.success(t("Saved"));
  };
  const remove = async (host: string) => {
    setRemoving(true);
    setError("");
    try {
      await save({ host, remove: true });
    } catch (e) {
      setError(ruleError(e));
    } finally {
      setRemoving(false);
    }
  };
  const open = (rule: ProxyRule) => {
    setError("");
    setEditing(rule);
  };
  const editor = editing && (
    <ProxyRuleForm rule={editing} onSave={save} onCancel={() => setEditing(null)} />
  );
  return (
    <div className="space-y-3 border-t border-border p-4" data-setting="proxy-rules">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-sm font-medium">{t("Proxy rules")}</h3>
          <p className="text-xs text-fg-muted">
            {t(
              "Choose a connection for a host. Start a domain with a dot to include its subdomains.",
            )}
          </p>
        </div>
        <Button
          size="sm"
          variant="outline"
          disabled={removing || !!editing}
          onClick={() => open({ host: "", proxy: "" })}
        >
          {t("Add rule")}
        </Button>
      </div>
      {(rules.length > 0 || editing) && (
        <ul className="divide-y divide-border rounded-lg border border-border">
          {rules.map((rule) => {
            if (editing?.host === rule.host) return <li key={rule.host}>{editor}</li>;
            const path = rulePath(rule.host);
            const isLocked = locked.includes(path);
            return (
              <li
                key={rule.host}
                className="flex flex-wrap items-center justify-between gap-2 px-3 py-2"
              >
                <div className="min-w-0 break-all">
                  <div className="text-sm font-medium">{rule.host}</div>
                  <div className="text-xs text-fg-muted">{savedProxyAddress(rule.proxy)}</div>
                </div>
                {isLocked ? (
                  <span className="text-xs text-fg-muted">
                    {environment[path]
                      ? t("Set by the environment")
                      : t("Fixed by operator policy")}
                  </span>
                ) : (
                  <div className="flex gap-2">
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={removing || !!editing}
                      onClick={() => open(rule)}
                    >
                      {t("Edit")}
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={removing || !!editing}
                      onClick={() => void remove(rule.host)}
                    >
                      {t("Remove")}
                    </Button>
                  </div>
                )}
              </li>
            );
          })}
          {editing?.host === "" && <li>{editor}</li>}
        </ul>
      )}
      {error && (
        <p role="alert" className="text-sm text-danger">
          {error}
        </p>
      )}
    </div>
  );
}

const routeLabel = (route: string) => {
  switch (route) {
    case "indexers":
      return t("Indexers");
    case "remoteStremio":
    case "stremio":
      return t("Stremio");
    case "debrid":
      return t("Debrid");
    case "usenet":
      return t("Usenet");
    case "liveTV":
      return t("Live TV");
    case "metadata":
      return t("Metadata");
    default:
      return t("Plugins");
  }
};

/** Receive source URLs locally and send only the hostname, scheme and port. */
function sourceTarget(address?: string) {
  let target: URL;
  try {
    if (!address) return null;
    const raw = address
      .trim()
      .replace(/ \(saved\)$/, "")
      .replace(/^stremio:\/\//i, "https://");
    const authority = /^[\da-f:.]*:[\da-f:.]*:[\da-f:.]*$/i.test(raw) ? `[${raw}]` : raw;
    target = new URL(raw.includes("://") ? raw : `https://${authority}`);
  } catch {
    return null;
  }
  if (!["http:", "https:", "nntp:", "nntps:"].includes(target.protocol)) return null;
  if (!target.hostname) return null;
  const host = target.hostname.replace(/^\[|\]$/g, "").replace(/\.$/, "");
  const scheme = target.protocol.slice(0, -1);
  return { host, scheme, port: target.port };
}

export const sourceHost = (address?: string) => sourceTarget(address)?.host;

export function SourceConnection({
  address,
  route,
  showHost,
  flat,
}: {
  address?: string;
  route: string;
  showHost?: boolean;
  flat?: boolean;
}) {
  const target = sourceTarget(address);
  return (
    target && (
      <Connection
        key={`${route}/${target.scheme}/${target.host}/${target.port}`}
        {...target}
        route={route}
        showHost={showHost}
        flat={flat}
      />
    )
  );
}

export function PluginConnections({
  pluginId,
  detail,
  flat,
}: {
  pluginId: string;
  detail?: PluginDetail;
  flat?: boolean;
}) {
  const info = useAsync(
    (signal) =>
      detail
        ? Promise.resolve(detail)
        : apiFetch<PluginDetail>(`/plugins/${encodeURIComponent(pluginId)}`, { signal }),
    [pluginId, detail],
  );
  const plugin = detail ?? info.data;
  if (!plugin) return null;
  const endpoint = plugin.connectionEndpoint || (plugin.stremioOnly ? plugin.host : "");
  const hosts = new Set([
    ...(plugin.privacy?.declaredHosts ?? []).filter(
      (host) => host.trim().toLowerCase() !== "operator",
    ),
    ...Object.keys(plugin.privacy?.observedHosts ?? {}),
  ]);
  const otherHosts = [...hosts].filter(
    (host) => !host.includes("*") && sourceHost(host) !== sourceHost(endpoint),
  );
  const showHost = otherHosts.length + Number(Boolean(endpoint)) > 1;
  return (
    <>
      {endpoint && (
        <SourceConnection
          address={endpoint}
          route={plugin.stremioOnly ? "remoteStremio" : "remotePlugin"}
          showHost={showHost}
          flat={flat}
        />
      )}
      {otherHosts.map((host) => (
        <SourceConnection
          key={host}
          address={host}
          route="plugins"
          showHost={showHost || plugin.permissions?.needsOperatorHosts}
          flat={flat}
        />
      ))}
    </>
  );
}

function Connection({
  showHost,
  flat,
  ...target
}: {
  host: string;
  route: string;
  scheme: string;
  port: string;
  showHost?: boolean;
  flat?: boolean;
}) {
  const info = useAsync(async (signal) => {
    const [connection, config] = await Promise.all([
      api.outboundConnection(target, signal),
      api.getSection<EtherConfig["outbound"]>("outbound"),
    ]);
    return { connection, outbound: config.value };
  }, []);
  const [custom, setCustom] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const save = async (edit: ProxyRuleEdit) => {
    await api.saveProxyRule(edit);
    await info.reload();
    setCustom(false);
    toast.success(t("Saved"));
  };
  const change = async (edit: Omit<ProxyRuleEdit, "host">) => {
    setSaving(true);
    setError("");
    try {
      await save({ host: target.host, previousHost: target.host, ...edit });
    } catch (e) {
      setError(ruleError(e));
    } finally {
      setSaving(false);
    }
  };

  const sectionClass = flat ? "overflow-visible rounded-none border-0 bg-transparent" : undefined;
  const rowClass = flat ? "px-0 py-2" : undefined;
  if (info.error || !info.data)
    return (
      <SettingsSection className={sectionClass}>
        <SettingsRow
          className={rowClass}
          title={t("Connection")}
          description={info.error ? t("Could not load the connection.") : t("Loading…")}
        />
      </SettingsSection>
    );
  const { connection, outbound } = info.data;
  const title = showHost ? t("Connection to {host}", { host: target.host }) : t("Connection");
  const reason = connection.rule
    ? t("Rule {host}", { host: connection.rule })
    : t("Route: {route}", { route: routeLabel(target.route) });
  const status = connection.unavailable
    ? t("Proxy unavailable")
    : connection.proxy && connection.proxy !== "direct"
      ? t("Through {proxy}", { proxy: proxyAddress(connection.proxy) })
      : t("Direct");
  const options = [
    { value: "default", label: t("Default") },
    { value: "direct", label: t("Direct") },
    ...(outbound?.url
      ? [
          {
            value: "route",
            label: t("Route proxy · {proxy}", { proxy: proxyAddress(outbound.url) }),
          },
        ]
      : []),
    ...(outbound?.rules ?? []).flatMap((rule) =>
      rule.proxy !== "direct" && rule.host !== target.host
        ? [{ value: `rule:${rule.host}`, label: `${proxyAddress(rule.proxy)} · ${rule.host}` }]
        : [],
    ),
    { value: "new", label: t("New proxy URL…") },
  ];
  return (
    <SettingsSection className={sectionClass}>
      <SettingsRow
        className={rowClass}
        title={title}
        description={
          <span className="block break-words max-sm:text-xs">
            {status} · {reason}
          </span>
        }
        control={
          connection.locked ? (
            <span className="text-xs text-fg-muted">
              {connection.locked === "policy"
                ? t("Fixed by operator policy")
                : t("Set by the environment")}
            </span>
          ) : (
            <Select
              aria-label={title}
              value={custom ? "new" : ""}
              placeholder={t("Change connection")}
              searchable={false}
              className="sm:w-48"
              disabled={saving || custom}
              onChange={(event) => {
                const value = event.target.value;
                if (value === "new") {
                  setError("");
                  setCustom(true);
                } else if (value === "default") void change({ remove: true });
                else if (value === "direct") void change({ proxy: "direct" });
                else if (value === "route") void change({ fromRoute: true });
                else if (value.startsWith("rule:")) void change({ fromRule: value.slice(5) });
              }}
            >
              <option value="" disabled>
                {t("Change connection")}
              </option>
              {options.map((option) => (
                <option key={option.value} value={option.value}>
                  {option.label}
                </option>
              ))}
            </Select>
          )
        }
      />
      {custom && (
        <ProxyRuleForm
          rule={{ host: target.host, proxy: "" }}
          fixedHost
          startWithProxy
          className={flat ? "py-3" : undefined}
          onSave={save}
          onCancel={() => setCustom(false)}
        />
      )}
      {error && (
        <p role="alert" className={`py-2 text-xs text-danger ${flat ? "" : "px-5"}`}>
          {error}
        </p>
      )}
    </SettingsSection>
  );
}
