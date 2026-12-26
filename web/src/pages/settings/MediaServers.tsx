import {
  Badge,
  Button,
  Input,
  SettingsSection,
  Spinner,
  Switch,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useState, type ReactNode } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { Field, SecretInput } from "../../components/fields";
import { TitleSearch } from "../../components/pickers";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { formatDateTime } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";

export const serverTypes = { jellyfin: "Jellyfin", emby: "Emby", silo: "Silo" } as const;
export type ServerType = keyof typeof serverTypes;

interface MediaServer {
  id: number;
  protocol: ServerType;
  name: string;
  url: string;
  checkedAt: number;
  problem: string;
  stepAside: boolean;
}

interface ServerDraft {
  id?: number;
  name: string;
  url: string;
  token: string;
  username: string;
}

interface Explanation {
  cause: string;
  held: number;
  aired: number;
  unreachableSince?: number;
  serverName?: string;
}

function explanationText(answer: Explanation, app: string) {
  switch (answer.cause) {
    case "held":
      return t("Hidden from {app} apps. Viewers can finish what they are watching now.", { app });
    case "server_offline":
      return t(
        "Ether has been unable to reach {server} since {time}. Ether’s copy is available again.",
        {
          server: answer.serverName || t("your server"),
          time: formatDateTime(new Date((answer.unreachableSince ?? 0) * 1000)),
        },
      );
    case "missing_episodes":
      return t("Still showing. This server has {held} of {aired} aired episodes.", {
        held: answer.held,
        aired: answer.aired,
      });
    case "step_aside_off":
      return t("Step aside is off for this server.");
    case "scan_failed":
      return t("The last check failed. Ether will try again.");
    case "not_scanned":
      return t("Ether hasn't checked this server yet.");
    case "no_episode_list":
      return t("Ether hasn't loaded this show's episode list yet.");
    default:
      return t("Still showing: no step-aside server holds this title yet.");
  }
}

const endpoint = "/media-servers";

export function MediaServers({
  protocol,
  toolbar,
}: {
  protocol: ServerType;
  toolbar: (addServer: ReactNode) => ReactNode;
}) {
  const servers = useAsync((signal) => apiFetch<MediaServer[]>(endpoint, { signal }), []);
  const [draft, setDraft] = useState<ServerDraft | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<Error | null>(null);
  const [explaining, setExplaining] = useState<MediaServer | null>(null);
  const [title, setTitle] = useState<{ key: string | number; title: string } | null>(null);
  const app = serverTypes[protocol];

  const answer = useAsync(
    (signal) =>
      explaining && title
        ? apiFetch<Explanation>(`${endpoint}/${explaining.id}/explain?key=${title.key}`, { signal })
        : Promise.resolve(null),
    [explaining?.id, title?.key],
  );

  useInterval(() => void servers.reload(), !busy && servers.data?.length ? 15000 : null);

  const open = (server?: MediaServer) => {
    setError(null);
    setDraft({
      id: server?.id,
      name: server?.name ?? "",
      url: server?.url ?? "",
      token: "",
      username: "",
    });
  };

  const save = async () => {
    if (!draft) return;
    setBusy(true);
    setError(null);
    try {
      const saved = await apiFetch<MediaServer>(draft.id ? `${endpoint}/${draft.id}` : endpoint, {
        method: draft.id ? "PUT" : "POST",
        body: JSON.stringify({
          protocol,
          name: draft.name,
          url: draft.url,
          token: draft.token,
          username: draft.username,
        }),
      });
      servers.setData([...(servers.data ?? []).filter((s) => s.id !== saved.id), saved]);
      setDraft(null);
      toast.success(t("Server saved"));
    } catch (e) {
      let message = t(
        "Ether can't reach this server. Check that it's running and the address is right.",
      );
      if (e instanceof ApiError) {
        switch (e.code) {
          case "token":
            message = t("The server refused this key.");
            break;
          case "invalid":
            message = t(
              "Check the address and key. You can only add an address once for each server type.",
            );
            break;
          case "rejected":
            message = e.message
              ? t("The server answered but refused the request. {detail}", { detail: e.message })
              : t("The server answered but refused the request.");
            break;
        }
      }
      setError(new Error(message));
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (!draft?.id || !window.confirm(t("Remove this server?"))) return;
    setBusy(true);
    setError(null);
    try {
      await apiFetch(`${endpoint}/${draft.id}`, { method: "DELETE" });
      servers.setData((servers.data ?? []).filter((s) => s.id !== draft.id));
      setDraft(null);
    } catch {
      setError(new Error(t("The server could not be removed.")));
    } finally {
      setBusy(false);
    }
  };

  const update = async (server: MediaServer, stepAside?: boolean) => {
    setBusy(true);
    try {
      const next = await apiFetch<MediaServer>(
        `${endpoint}/${server.id}/${stepAside === undefined ? "sync" : "step-aside"}`,
        stepAside === undefined
          ? { method: "POST" }
          : { method: "PUT", body: JSON.stringify({ stepAside }) },
      );
      servers.setData((servers.data ?? []).map((s) => (s.id === next.id ? next : s)));
      if (stepAside === undefined) toast.success(t("Check requested"));
    } catch {
      toast.error(t("Couldn't save the change"));
    } finally {
      setBusy(false);
    }
  };

  const header = toolbar(
    <Button size="sm" disabled={busy || !servers.data} onClick={() => open()}>
      {t("Add server")}
    </Button>,
  );
  const list = servers.data?.filter((s) => s.protocol === protocol);

  return (
    <div className="space-y-5">
      {header}
      {servers.error && !list ? (
        <ErrorPanel
          error={new Error(t("Media servers could not be loaded"))}
          onRetry={() => void servers.reload()}
        />
      ) : !list ? (
        <Spinner size={18} label={t("Loading media servers")} />
      ) : list.length === 0 ? (
        <p className="text-sm text-fg-muted">{t("No {app} servers yet.", { app })}</p>
      ) : null}
      {list?.map((s) => (
        <SettingsSection key={s.id}>
          <h2 className="flex flex-wrap items-center gap-2 px-5 py-4 text-sm font-semibold">
            {s.name}
            <Badge variant={s.problem ? "warning" : "success"}>
              {s.problem ? t("Needs attention") : t("Connected")}
            </Badge>
            <span className="min-w-0 break-all font-normal text-fg-muted">{s.url}</span>
            <span className="ms-auto flex gap-2">
              <Button size="sm" variant="outline" disabled={busy} onClick={() => void update(s)}>
                {t("Sync now")}
              </Button>
              <Button size="sm" variant="outline" disabled={busy} onClick={() => open(s)}>
                {t("Edit")}
              </Button>
            </span>
          </h2>
          <SettingsRow
            setting="media-server-step-aside"
            title={t("Step aside for titles on this server")}
            description={
              <span className="space-y-0.5">
                <span className="block">
                  {t(
                    "Hide movies this server already has from {app} apps. A show stays in Ether until this server has every aired episode.",
                    { app },
                  )}
                </span>
                {s.problem || s.stepAside ? (
                  <span className="block">
                    {s.problem
                      ? t("The last check failed. Ether will try again.")
                      : s.checkedAt
                        ? t("Last checked {when}", {
                            when: formatDateTime(new Date(s.checkedAt * 1000)),
                          })
                        : t("Ether hasn't checked this server yet.")}
                  </span>
                ) : null}
              </span>
            }
            control={
              <span className="flex flex-wrap items-center justify-end gap-2">
                {s.stepAside ? (
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => {
                      setTitle(null);
                      setExplaining(s);
                    }}
                  >
                    {t("Why is a title still showing?")}
                  </Button>
                ) : null}
                <Switch
                  aria-label={t("Step aside for titles on this server")}
                  disabled={busy}
                  checked={s.stepAside}
                  onChange={(e) => void update(s, e.currentTarget.checked)}
                />
              </span>
            }
          />
        </SettingsSection>
      ))}
      <Drawer
        open={!!draft}
        onClose={() => {
          if (!busy) setDraft(null);
        }}
        title={draft?.id ? t("Edit server") : t("Add server")}
        footer={
          <div className="flex w-full justify-between gap-2">
            {draft?.id ? (
              <Button variant="ghost" size="sm" disabled={busy} onClick={() => void remove()}>
                {t("Remove server")}
              </Button>
            ) : (
              <span />
            )}
            <span className="flex gap-2">
              <Button variant="ghost" size="sm" disabled={busy} onClick={() => setDraft(null)}>
                {t("Cancel")}
              </Button>
              <Button
                size="sm"
                disabled={busy || !draft?.url.trim() || (!draft.id && !draft.token.trim())}
                onClick={() => void save()}
              >
                {busy ? t("Checking the server…") : t("Save")}
              </Button>
            </span>
          </div>
        }
      >
        {draft ? (
          <div className="space-y-4">
            {error ? <MutationError error={error} /> : null}
            <Field label={t("Name")} htmlFor="media-server-name">
              <Input
                id="media-server-name"
                value={draft.name}
                placeholder={t("Living room server")}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
            </Field>
            <Field
              label={t("Address")}
              htmlFor="media-server-url"
              hint={t("The address you'd use on your network, with its port.")}
            >
              <Input
                id="media-server-url"
                value={draft.url}
                onChange={(e) => setDraft({ ...draft, url: e.target.value })}
              />
            </Field>
            {protocol === "silo" ? (
              <Field label={t("Username")} htmlFor="media-server-username">
                <Input
                  id="media-server-username"
                  autoComplete="off"
                  value={draft.username}
                  onChange={(e) => setDraft({ ...draft, username: e.target.value })}
                />
              </Field>
            ) : null}
            <Field
              label={
                protocol === "silo"
                  ? draft.username.trim()
                    ? t("Password")
                    : t("Access token")
                  : t("API key")
              }
              htmlFor="media-server-token"
              hint={draft.id ? t("Leave blank to keep the saved sign-in.") : undefined}
            >
              <SecretInput
                id="media-server-token"
                value={draft.token}
                onChange={(token) => setDraft({ ...draft, token })}
              />
            </Field>
          </div>
        ) : null}
      </Drawer>
      <Drawer
        open={!!explaining}
        onClose={() => setExplaining(null)}
        title={t("Why is a title still showing?")}
      >
        {explaining ? (
          <div className="space-y-4 text-sm">
            <TitleSearch
              action="select"
              includeUnbrowsable
              label={t("Search a movie or show")}
              placeholder={t("Search a movie or show…")}
              onPick={(item) => setTitle({ key: item.key, title: item.title })}
            />
            {title ? (
              <div className="space-y-2 rounded-md border border-border px-3 py-2.5">
                <div className="font-medium">{title.title}</div>
                {answer.loading ? (
                  <Spinner size={14} label={t("Checking the title")} />
                ) : answer.error ? (
                  <p>{t("Still showing: Ether has no explanation yet.")}</p>
                ) : answer.data ? (
                  <p className="text-fg-muted">{explanationText(answer.data, app)}</p>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </div>
  );
}
