import {
  Badge,
  Button,
  Drawer,
  EmptyState,
  Input,
  Select,
  Switch,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Pencil, Plus, ShieldCheck, Trash2, UserMinus } from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SubtabNav, useRouteTab } from "../../components/layout";
import { localized, t, tn } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import {
  groupLabel,
  permissionLabel,
  type AdminsGroup,
  type AdminsRole,
  type AdminsState,
} from "../../lib/admins";

type Draft = {
  id?: number;
  name: string;
  color: string;
  fullAccess: boolean;
  permissions: string[];
};

const tabs = localized(() => [
  { key: "members" as const, label: t("Members") },
  { key: "roles" as const, label: t("Roles") },
]);

const emptyDraft = (): Draft => ({ name: "", color: "", fullAccess: false, permissions: [] });

/**
 * Admins: roles with grouped permissions, and the people who hold them. Admins
 * sign in to the console with their own Ether username and password and see
 * only what their role allows.
 */
export default function Admins() {
  const tab = useRouteTab(tabs);
  const navigate = useNavigate();
  const [state, setState] = useState<AdminsState | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [saving, setSaving] = useState(false);
  const [adding, setAdding] = useState<{ userId: number; roleId: number } | null>(null);

  const load = useCallback(async () => {
    try {
      setState(await api.admins());
      setError(null);
    } catch (e) {
      setError(e);
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load]);

  const owner = state?.self.owner ?? false;
  const mine = state?.self.role;
  // What this manager may hand out: the owner anything, a full-access anything
  // but full-access, others only what they hold.
  const canGrant = useCallback(
    (role: Pick<AdminsRole, "fullAccess" | "permissions">) => {
      if (owner) return true;
      if (role.fullAccess) return false;
      if (mine?.fullAccess) return true;
      return role.permissions.every((p) => mine?.permissions.includes(p));
    },
    [owner, mine],
  );

  const roleById = useMemo(
    () => new Map((state?.roles ?? []).map((r) => [r.id, r])),
    [state?.roles],
  );
  const memberIds = new Set((state?.members ?? []).map((m) => m.userId));
  const candidates = (state?.viewers ?? []).filter(
    (v) => !memberIds.has(v.id) && v.id !== state?.self.userId,
  );

  const grantableRoles = state?.roles.filter(canGrant) ?? [];

  const save = async () => {
    if (!draft) return;
    setSaving(true);
    try {
      await api.saveAdminsRole({
        id: draft.id,
        name: draft.name,
        color: draft.color,
        fullAccess: draft.fullAccess,
        permissions: draft.permissions,
      });
      toast.success(t("Role saved"));
      setDraft(null);
      await load();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  const remove = async (role: AdminsRole) => {
    const ok = await confirmDialog({
      title: t("Delete {name}?", { name: role.name }),
      message: tn(
        role.members,
        "{count} member loses console access.",
        "{count} members lose console access.",
      ),
      confirmLabel: t("Delete"),
      tone: "danger",
    });
    if (!ok) return;
    try {
      await api.deleteAdminsRole(role.id);
      await load();
    } catch (e) {
      toast.error(errorMessage(e));
    }
  };

  const assign = async (userId: number, roleId: number) => {
    try {
      await api.setAdminsMember(userId, roleId);
      await load();
      return true;
    } catch (e) {
      toast.error(errorMessage(e));
      return false;
    }
  };

  const saveMember = async () => {
    if (!adding || !adding.userId || !adding.roleId) return;
    setSaving(true);
    if (await assign(adding.userId, adding.roleId)) setAdding(null);
    setSaving(false);
  };

  const unassign = async (userId: number) => {
    try {
      await api.removeAdminsMember(userId);
      await load();
    } catch (e) {
      toast.error(errorMessage(e));
    }
  };

  if (error) return <ErrorPanel error={error} onRetry={() => void load()} />;
  if (!state) return <LoadingRows rows={4} />;

  return (
    <div className="space-y-4">
      <SubtabNav
        ariaLabel={t("{page} sections", { page: t("Administrators") })}
        active={tab}
        onSelect={(next) => {
          setDraft(null);
          setAdding(null);
          navigate(next === "roles" ? "/viewers/admins/roles" : "/viewers/admins");
        }}
        tabs={tabs}
        actions={
          tab === "roles" ? (
            <Button size="sm" onClick={() => setDraft(emptyDraft())}>
              <Plus size={14} /> {t("New role")}
            </Button>
          ) : (
            <Button
              size="sm"
              disabled={!candidates.length || !grantableRoles.length}
              onClick={() => setAdding({ userId: 0, roleId: 0 })}
            >
              <Plus size={14} /> {t("Add administrator")}
            </Button>
          )
        }
      />
      {tab === "roles" ? (
        <section className="space-y-3" aria-label={t("Roles")}>
          {state.roles.length === 0 ? (
            <EmptyState icon={<ShieldCheck />} title={t("No roles yet")} />
          ) : (
            <ul className="divide-y divide-border-subtle rounded-xl border border-border bg-surface">
              {state.roles.map((role) => (
                <li key={role.id} className="flex flex-wrap items-center gap-3 px-4 py-3">
                  <span
                    className="size-3 shrink-0 rounded-full border border-border"
                    style={role.color ? { background: role.color } : undefined}
                    aria-hidden
                  />
                  <span className="min-w-0 flex-1">
                    <span className="font-medium text-fg">{role.name}</span>{" "}
                    {role.fullAccess ? <Badge variant="warning">{t("Full access")}</Badge> : null}
                    <span className="block text-xs text-fg-muted">
                      {!role.fullAccess && (
                        <>
                          {tn(role.permissions.length, "{count} permission", "{count} permissions")}
                          {" · "}
                        </>
                      )}
                      {tn(role.members, "{count} member", "{count} members")}
                    </span>
                  </span>
                  {canGrant(role) && mine?.id !== role.id ? (
                    <span className="flex gap-1">
                      <Button
                        variant="ghost"
                        size="sm"
                        aria-label={t("Edit {name}", { name: role.name })}
                        onClick={() =>
                          setDraft({
                            id: role.id,
                            name: role.name,
                            color: role.color ?? "",
                            fullAccess: !!role.fullAccess,
                            permissions: role.permissions,
                          })
                        }
                      >
                        <Pencil size={14} />
                      </Button>
                      <Button
                        variant="ghost"
                        size="sm"
                        aria-label={t("Delete {name}", { name: role.name })}
                        onClick={() => void remove(role)}
                      >
                        <Trash2 size={14} />
                      </Button>
                    </span>
                  ) : null}
                </li>
              ))}
            </ul>
          )}
          <Drawer
            open={draft !== null}
            onClose={() => setDraft(null)}
            title={draft?.id ? t("Edit role") : t("New role")}
            size="lg"
            footer={
              <div className="flex justify-end gap-2">
                <Button variant="outline" disabled={saving} onClick={() => setDraft(null)}>
                  {t("Cancel")}
                </Button>
                <Button disabled={saving || !draft?.name.trim()} onClick={() => void save()}>
                  {t("Save")}
                </Button>
              </div>
            }
          >
            {draft ? (
              <RoleEditor
                draft={draft}
                onChange={setDraft}
                catalog={state.catalog}
                owner={owner}
                canHold={(p) => canGrant({ fullAccess: false, permissions: [p] })}
              />
            ) : null}
          </Drawer>
        </section>
      ) : (
        <section className="space-y-3" aria-label={t("Members")}>
          {state.members.length === 0 ? (
            <p className="text-sm text-fg-muted">{t("Nobody but you runs this server yet.")}</p>
          ) : (
            <ul className="divide-y divide-border-subtle rounded-xl border border-border bg-surface">
              {state.members.map((m) => {
                const role = roleById.get(m.roleId);
                const editable = role ? canGrant(role) && m.userId !== state.self.userId : false;
                return (
                  <li key={m.userId} className="flex flex-wrap items-center gap-3 px-4 py-3">
                    <span className="min-w-0 flex-1 font-medium text-fg">
                      {m.name || `#${m.userId}`}
                    </span>
                    <Select
                      className="sm:w-48"
                      aria-label={t("Role of {name}", { name: m.name })}
                      value={m.roleId}
                      disabled={!editable}
                      onChange={(e) => void assign(m.userId, Number(e.currentTarget.value))}
                    >
                      {state.roles
                        .filter((r) => r.id === m.roleId || canGrant(r))
                        .map((r) => (
                          <option key={r.id} value={r.id}>
                            {r.name}
                          </option>
                        ))}
                    </Select>
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={!editable}
                      aria-label={t("Remove {name} from administrators", { name: m.name })}
                      onClick={() => void unassign(m.userId)}
                    >
                      <UserMinus size={14} />
                    </Button>
                  </li>
                );
              })}
            </ul>
          )}
          <Drawer
            open={adding !== null}
            onClose={() => {
              if (!saving) setAdding(null);
            }}
            title={t("Add administrator")}
            size="lg"
            footer={
              <div className="flex justify-end gap-2">
                <Button variant="outline" disabled={saving} onClick={() => setAdding(null)}>
                  {t("Cancel")}
                </Button>
                <Button
                  disabled={saving || !adding?.userId || !adding.roleId}
                  onClick={() => void saveMember()}
                >
                  {t("Save")}
                </Button>
              </div>
            }
          >
            {adding ? (
              <div className="space-y-4">
                <div className="space-y-1 text-sm">
                  <div className="text-fg-muted">{t("Viewer")}</div>
                  <Select
                    aria-label={t("Viewer")}
                    disabled={saving}
                    value={adding.userId}
                    onChange={(e) =>
                      setAdding({ ...adding, userId: Number(e.currentTarget.value) })
                    }
                  >
                    <option value={0}>{t("Choose a viewer…")}</option>
                    {candidates.map((viewer) => (
                      <option key={viewer.id} value={viewer.id}>
                        {viewer.name}
                      </option>
                    ))}
                  </Select>
                </div>
                <div className="space-y-1 text-sm">
                  <div className="text-fg-muted">{t("Role")}</div>
                  <Select
                    aria-label={t("Role")}
                    disabled={saving}
                    value={adding.roleId}
                    onChange={(e) =>
                      setAdding({ ...adding, roleId: Number(e.currentTarget.value) })
                    }
                  >
                    <option value={0}>{t("Choose a role…")}</option>
                    {grantableRoles.map((role) => (
                      <option key={role.id} value={role.id}>
                        {role.name}
                      </option>
                    ))}
                  </Select>
                </div>
              </div>
            ) : null}
          </Drawer>
        </section>
      )}
    </div>
  );
}

export function RoleEditor({
  draft,
  onChange,
  catalog,
  owner,
  canHold,
}: {
  draft: Draft;
  onChange: (d: Draft) => void;
  catalog: AdminsGroup[];
  owner: boolean;
  canHold: (permission: string) => boolean;
}) {
  const held = new Set(draft.permissions);
  for (const {
    permissions: [view, change],
  } of catalog) {
    if (view && change && held.has(change)) held.add(view);
  }
  const setMany = (perms: string[], on: boolean) => {
    const next = new Set(held);
    for (const p of perms) {
      if (!canHold(p)) continue;
      if (on) next.add(p);
      else next.delete(p);
    }
    onChange({ ...draft, permissions: [...next].sort() });
  };
  return (
    <div className="space-y-5">
      <div className="grid gap-3 sm:grid-cols-[1fr_auto]">
        <label className="space-y-1 text-sm">
          <span className="text-fg-muted">{t("Name")}</span>
          <Input
            value={draft.name}
            maxLength={40}
            onChange={(e) => onChange({ ...draft, name: e.currentTarget.value })}
          />
        </label>
        <label className="space-y-1 text-sm">
          <span className="text-fg-muted">{t("Colour")}</span>
          <input
            type="color"
            className="block h-9 w-16 cursor-pointer rounded-md border border-border bg-surface"
            value={draft.color || "#888888"}
            onChange={(e) => onChange({ ...draft, color: e.currentTarget.value })}
          />
        </label>
      </div>
      {owner ? (
        <label className="flex items-start gap-3 rounded-lg border border-border p-3 text-sm">
          <Switch
            checked={draft.fullAccess}
            onChange={(e) => onChange({ ...draft, fullAccess: e.currentTarget.checked })}
          />
          <span>
            <span className="font-medium text-fg">{t("Full access")}</span>
          </span>
        </label>
      ) : null}
      {draft.fullAccess ? null : (
        <div className="grid gap-3 sm:grid-cols-2">
          {catalog.map((group) => {
            const [view, change] = group.permissions;
            const setOne = (permission: string, checked: boolean) => {
              const changesPair = view && change && permission === (checked ? change : view);
              setMany(changesPair ? [view, change] : [permission], checked);
            };
            const on = group.permissions.filter((p) => held.has(p)).length;
            const all = on === group.permissions.length;
            return (
              <fieldset key={group.key} className="rounded-lg border border-border p-3">
                <legend className="px-1">
                  <label className="flex items-center gap-2 text-sm font-medium text-fg">
                    <input
                      type="checkbox"
                      checked={all}
                      aria-label={t("All of {group}", { group: groupLabel(group.key) })}
                      ref={(el) => {
                        if (el) el.indeterminate = on > 0 && !all;
                      }}
                      onChange={() => setMany(group.permissions, !all)}
                    />
                    {groupLabel(group.key)}
                  </label>
                </legend>
                <div className="flex flex-wrap gap-x-5 gap-y-2 pl-6 text-sm">
                  {group.permissions.map((p) => (
                    <label key={p} className="flex items-center gap-2 text-fg-muted">
                      <input
                        type="checkbox"
                        checked={held.has(p)}
                        disabled={!canHold(p)}
                        onChange={(e) => setOne(p, e.currentTarget.checked)}
                      />
                      {permissionLabel(p)}
                    </label>
                  ))}
                </div>
              </fieldset>
            );
          })}
        </div>
      )}
    </div>
  );
}
