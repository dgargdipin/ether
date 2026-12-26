import { Button, Checkbox, Input, Label, Spinner, confirmDialog } from "@braedonsaunders/appkit-ui";
import { Plus } from "lucide-react";
import { Link } from "react-router-dom";
import { useId, useState, type FormEvent } from "react";
import { ConsoleAvatar } from "../../components/ConsoleImage";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { DomainPage } from "../../components/layout";
import type { PageTab } from "../../components/PageHeader";
import { PagedTable } from "../../components/PagedTable";
import { loadViewers, viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { ApiError, apiFetch, errorMessage } from "../../lib/api";
import type { Viewer } from "../../lib/contract";
import { formatDateTime, formatNumber, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";

import { KidBadge } from "./lifecycle";

export interface ViewerGroup {
  id: string;
  name: string;
  viewerIds: number[];
  revision: number;
  updatedAt?: number;
  parentOf?: number[];
}

const path = "/viewer-groups";
const newGroup: ViewerGroup = { id: "", name: "", viewerIds: [], revision: 0 };

export async function loadViewerGroups(signal: AbortSignal): Promise<ViewerGroup[]> {
  const { groups } = await apiFetch<{ groups: ViewerGroup[] }>(path, { signal });
  return groups;
}

export function ViewerGroups({
  tabs,
  tabHref,
}: {
  tabs: readonly PageTab[];
  tabHref: (key: string) => string;
}) {
  const state = useAsync(async (signal) => {
    const [groups, viewers] = await Promise.all([loadViewerGroups(signal), loadViewers(true)]);
    const eligible = viewers.filter((viewer) => viewer.lifecycle?.source !== "dlnaGuest");
    return { groups, viewers: eligible };
  }, []);
  const [editing, setEditing] = useState<ViewerGroup>();
  const data = state.data;
  const byId = new Map(data?.viewers.map((viewer) => [viewer.id, viewer]));

  function updateGroup(id: string, saved?: ViewerGroup) {
    state.setData((current) => ({
      viewers: current?.viewers ?? [],
      groups: [
        ...(current?.groups ?? []).filter((group) => group.id !== id),
        ...(saved
          ? [{ ...saved, parentOf: current?.groups.find((group) => group.id === id)?.parentOf }]
          : []),
      ],
    }));
    setEditing(undefined);
  }

  return (
    <DomainPage
      title={t("Viewers")}
      base="/viewers"
      tabs={tabs}
      tabHref={tabHref}
      active="groups"
      actions={
        <Button size="sm" disabled={!data || !!state.error} onClick={() => setEditing(newGroup)}>
          <Plus size={14} /> {t("New group")}
        </Button>
      }
    >
      {state.error ? (
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
      ) : !data ? (
        <Spinner label={t("Loading")} />
      ) : (
        <PagedTable<ViewerGroup>
          rows={data.groups}
          rowKey={(group) => group.id}
          onRowClick={setEditing}
          pageSize={15}
          defaultSort={{ key: "name", dir: "asc" }}
          empty={<p className="text-sm text-fg-muted">{t("No groups yet")}</p>}
          labels={pagedTableLabels()}
          columns={[
            {
              key: "name",
              header: t("Name"),
              mobileRole: "primary",
              sortValue: (group) => group.name.toLocaleLowerCase(),
              cell: (group) => (
                <button
                  type="button"
                  className="text-start font-medium text-fg hover:underline"
                  onClick={(event) => {
                    event.stopPropagation();
                    setEditing(group);
                  }}
                >
                  {group.name}
                </button>
              ),
            },
            {
              key: "members",
              header: t("Members"),
              mobileRole: "meta",
              sortValue: (group) => group.viewerIds.length,
              cell: (group) => {
                const members = group.viewerIds
                  .map((id) => byId.get(id))
                  .filter((viewer) => viewer !== undefined);
                return (
                  <span className="flex items-center gap-2">
                    {members.length > 0 && (
                      <span className="flex gap-1" title={members.map(viewerName).join(", ")}>
                        {members.slice(0, 4).map((viewer) => (
                          <span key={viewer.id} className="flex items-center gap-1">
                            <ConsoleAvatar src={viewer.thumb} name={viewerName(viewer)} size={26} />
                            {viewer.kidProfile && <KidBadge />}
                          </span>
                        ))}
                      </span>
                    )}
                    <span className="tabular-nums text-fg-muted">
                      {formatNumber(group.viewerIds.length)}
                    </span>
                  </span>
                );
              },
            },
            {
              key: "updated",
              header: t("Last changed"),
              mobileRole: "meta",
              sortValue: (group) => group.updatedAt ?? null,
              cell: (group) => {
                const changed = group.updatedAt ? new Date(group.updatedAt) : null;
                return (
                  <span className="text-fg-muted" title={formatDateTime(changed)}>
                    {changed ? relativeTime(changed) : "—"}
                  </span>
                );
              },
            },
          ]}
        />
      )}
      {editing && data && (
        <GroupDrawer
          group={editing}
          viewers={data.viewers}
          onClose={() => setEditing(undefined)}
          onSaved={(saved) => updateGroup(saved.id, saved)}
          onDeleted={() => updateGroup(editing.id)}
          onConflict={state.reload}
        />
      )}
    </DomainPage>
  );
}

function GroupDrawer({
  group,
  viewers,
  onClose,
  onSaved,
  onDeleted,
  onConflict,
}: {
  group: ViewerGroup;
  viewers: Viewer[];
  onClose: () => void;
  onSaved: (group: ViewerGroup) => void;
  onDeleted: () => void;
  onConflict: () => Promise<void>;
}) {
  const formId = useId();
  const [name, setName] = useState(group.name);
  const [viewerIds, setViewerIds] = useState(group.viewerIds);
  const [query, setQuery] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const term = query.trim().toLocaleLowerCase();
  const matches = viewers.filter((viewer) =>
    `${viewerName(viewer)} ${viewer.username}`.toLocaleLowerCase().includes(term),
  );

  async function persist(remove = false) {
    setBusy(true);
    setError("");
    try {
      const groupPath = group.id ? `${path}/${group.id}` : path;
      if (remove) {
        await apiFetch(groupPath, {
          method: "DELETE",
          headers: { "If-Match": `"${group.revision}"` },
        });
        onDeleted();
      } else {
        const saved = await apiFetch<ViewerGroup>(groupPath, {
          method: group.id ? "PUT" : "POST",
          body: JSON.stringify({
            name,
            viewerIds,
            ...(group.id ? { revision: group.revision } : {}),
          }),
        });
        onSaved(saved);
      }
    } catch (err) {
      setError(profileError(err));
      if (err instanceof ApiError && err.code === "revision_conflict") void onConflict();
    } finally {
      setBusy(false);
    }
  }

  function save(event: FormEvent) {
    event.preventDefault();
    if (!busy && name.trim()) void persist();
  }

  async function remove() {
    if (
      await confirmDialog({
        title: t("Delete group"),
        message: t("Delete {name}?", { name: group.name }),
        confirmLabel: t("Delete group"),
        tone: "danger",
      })
    ) {
      await persist(true);
    }
  }

  const title = group.id ? group.name : t("New group");
  const kids = (group.parentOf ?? [])
    .map((id) => viewers.find((viewer) => viewer.id === id))
    .filter((viewer) => viewer !== undefined);
  return (
    <Drawer
      open
      onClose={() => {
        if (!busy) onClose();
      }}
      title={title}
      documentTitle={title}
      footer={
        <>
          {group.id && (
            <Button
              type="button"
              variant="destructive"
              disabled={busy}
              onClick={() => void remove()}
            >
              {t("Delete group")}
            </Button>
          )}
          <Button className="ml-auto" form={formId} type="submit" disabled={busy || !name.trim()}>
            {t("Save")}
          </Button>
        </>
      }
    >
      <form id={formId} className="space-y-5" onSubmit={save}>
        <div className="space-y-1.5">
          <Label htmlFor={`${formId}-name`}>{t("Name")}</Label>
          <Input
            id={`${formId}-name`}
            value={name}
            maxLength={100}
            required
            disabled={busy}
            onChange={(event) => setName(event.target.value)}
          />
        </div>
        {kids.length > 0 && (
          <section className="space-y-2">
            <h2 className="text-sm font-semibold">{t("Parent of")}</h2>
            <ul className="divide-y divide-border">
              {kids.map((kid) => (
                <li key={kid.id} className="flex items-center gap-2 py-2">
                  <Link to={`/viewers/${kid.id}`} className="text-sm text-primary hover:underline">
                    {viewerName(kid)}
                  </Link>
                  <KidBadge />
                </li>
              ))}
            </ul>
          </section>
        )}
        <fieldset className="space-y-2" disabled={busy}>
          <legend className="mb-2 text-sm font-medium">{t("Viewers")}</legend>
          <Input
            type="search"
            aria-label={t("Search viewers")}
            placeholder={t("Search viewers")}
            value={query}
            onChange={(event) => setQuery(event.target.value)}
          />
          <div className="divide-y divide-border">
            {matches.length === 0 && (
              <p className="p-3 text-sm text-fg-muted">{t("No viewers found")}</p>
            )}
            {matches.map((viewer) => {
              const checked = viewerIds.includes(viewer.id);
              return (
                <label
                  key={viewer.id}
                  className="flex cursor-pointer items-center gap-3 px-3 py-2.5"
                >
                  <Checkbox
                    checked={checked}
                    onChange={() =>
                      setViewerIds((ids) =>
                        checked ? ids.filter((id) => id !== viewer.id) : [...ids, viewer.id],
                      )
                    }
                  />
                  <span aria-hidden="true">
                    <ConsoleAvatar src={viewer.thumb} name={viewerName(viewer)} size={28} />
                  </span>
                  <span className="min-w-0 break-words text-sm">{viewerName(viewer)}</span>
                  {viewer.kidProfile && <KidBadge />}
                </label>
              );
            })}
          </div>
        </fieldset>
        {error && (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        )}
      </form>
    </Drawer>
  );
}

export function profileError(error: unknown) {
  switch (error instanceof ApiError && error.code) {
    case "pin_required_for_group":
      return t("Set a PIN before adding this profile.");
    case "revision_conflict":
      return t("This group changed. Open it again.");
    case "invalid_request":
      return t("Check the information and try again.");
    case "not_found":
      return t("This is no longer available.");
    case "forbidden":
      return t("You do not have access to this setting.");
    case "resource_capacity":
      return t("The server is busy. Try again shortly.");
    default:
      return errorMessage(error);
  }
}
