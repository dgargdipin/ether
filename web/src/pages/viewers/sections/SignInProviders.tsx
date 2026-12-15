import { Button, Input, Select, SettingsSection } from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp, Plus, Trash2, X } from "lucide-react";
import { useState } from "react";
import { ActionMenu } from "../../../components/ActionMenu";
import { ErrorPanel } from "../../../components/feedback";
import { t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import { useAsync } from "../../../lib/hooks";

type Group = { group: string; viewerId: number; roleId?: number };
type Provider = { pluginId: string; createViewers: boolean; groups: Group[] };
type Choice<T> = { id: T; name: string };

interface AccessSettings {
  plugins: Choice<string>[];
  viewers: Choice<number>[];
  roles: Choice<number>[];
  providers: Provider[] | null;
  locked: boolean;
}

const endpoint = "/viewers/sign-in-providers";

export function useSignInProviders(enabled: boolean) {
  return useAsync(
    (signal) => (enabled ? apiFetch<AccessSettings>(endpoint, { signal }) : Promise.resolve(null)),
    [enabled],
  );
}

export function SignInProviders({ settings }: { settings: ReturnType<typeof useSignInProviders> }) {
  const [selection, setSelection] = useState("");
  const [draft, setDraft] = useState<Provider[]>();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  if (settings.error)
    return <ErrorPanel error={settings.error} onRetry={() => void settings.reload()} />;
  if (!settings.data) return null;

  const { plugins, viewers, roles, locked } = settings.data;
  const providers = draft ?? settings.data.providers ?? [];
  const choices = [
    ...plugins,
    ...providers
      .filter((provider) => !plugins.some((plugin) => plugin.id === provider.pluginId))
      .map((provider) => ({ id: provider.pluginId, name: provider.pluginId })),
  ];
  const pluginId = choices.some(({ id }) => id === selection) ? selection : choices[0]?.id;
  const provider = providers.find((item) => item.pluginId === pluginId);

  const update = (next: Provider | undefined) => {
    const updated = providers.filter((item) => item.pluginId !== pluginId);
    setDraft(next ? [...updated, next] : updated);
  };
  const groups = provider?.groups ?? [];
  const setGroups = (next: Group[]) => provider && update({ ...provider, groups: next });
  const changeGroup = (index: number, patch: Partial<Group>) =>
    setGroups(groups.map((group, i) => (i === index ? { ...group, ...patch } : group)));
  const moveGroup = (index: number, to: number) => {
    const reordered = [...groups];
    [reordered[index], reordered[to]] = [reordered[to]!, reordered[index]!];
    setGroups(reordered);
  };
  const save = async () => {
    setSaving(true);
    setError(undefined);
    try {
      await apiFetch(endpoint, { method: "PUT", body: JSON.stringify(providers) });
      await settings.reload();
      setDraft(undefined);
    } catch (err) {
      setError(err);
    } finally {
      setSaving(false);
    }
  };

  return (
    <SettingsSection title={t("Sign-in providers")}>
      {locked && (
        <p className="px-5 pt-4 text-sm text-fg-muted">
          {t("The server configuration controls these settings.")}
        </p>
      )}
      <fieldset disabled={locked || saving} className="provider-access">
        <div className="flex flex-wrap items-end gap-2">
          <label>
            {t("Sign-in provider")}
            <Select
              sheetTitle={t("Sign-in provider")}
              aria-label={t("Sign-in provider")}
              disabled={locked || saving}
              value={pluginId}
              onChange={(event) => setSelection(event.target.value)}
            >
              {choices.map(({ id, name }) => (
                <option key={id} value={id}>
                  {name}
                </option>
              ))}
            </Select>
          </label>
          {provider && !locked ? (
            <Button
              type="button"
              className="h-10"
              variant="outline"
              size="icon"
              disabled={saving}
              aria-label={t("Remove")}
              title={t("Remove")}
              onClick={() => update(undefined)}
            >
              <X size={16} />
            </Button>
          ) : !provider && pluginId && !locked ? (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => update({ pluginId, createViewers: false, groups: [] })}
            >
              {t("Allow sign-in")}
            </Button>
          ) : null}
        </div>
        {provider && (
          <>
            <label className="provider-access-check">
              <input
                type="checkbox"
                checked={provider.createViewers}
                onChange={(event) => update({ ...provider, createViewers: event.target.checked })}
              />
              {t("Create viewers on first sign-in")}
            </label>
            <ol className="provider-access-list">
              {groups.map((group, index) => (
                <li key={index}>
                  <label>
                    {t("Group name or ID")}
                    <Input
                      value={group.group}
                      onChange={(event) => changeGroup(index, { group: event.target.value })}
                    />
                  </label>
                  <label>
                    {t("Copy access from")}
                    <Select
                      sheetTitle={t("Copy access from")}
                      aria-label={t("Copy access from")}
                      disabled={locked || saving}
                      value={group.viewerId}
                      onChange={(event) =>
                        changeGroup(index, { viewerId: Number(event.target.value) })
                      }
                    >
                      <option value={0}>{t("Choose a viewer")}</option>
                      {viewers.map(({ id, name }) => (
                        <option key={id} value={id}>
                          {name}
                        </option>
                      ))}
                    </Select>
                  </label>
                  <label>
                    {t("Console role")}
                    <Select
                      sheetTitle={t("Console role")}
                      aria-label={t("Console role")}
                      disabled={locked || saving}
                      value={group.roleId ?? 0}
                      onChange={(event) =>
                        changeGroup(index, { roleId: Number(event.target.value) })
                      }
                    >
                      <option value={0}>{t("No console access")}</option>
                      {roles.map(({ id, name }) => (
                        <option key={id} value={id}>
                          {name}
                        </option>
                      ))}
                    </Select>
                  </label>
                  <ActionMenu
                    variant="outline"
                    className="size-10 shrink-0"
                    scrollable
                    items={[
                      {
                        key: "up",
                        label: t("Move up"),
                        icon: ArrowUp,
                        disabled: locked || saving || index === 0,
                        onSelect: () => moveGroup(index, index - 1),
                      },
                      {
                        key: "down",
                        label: t("Move down"),
                        icon: ArrowDown,
                        disabled: locked || saving || index === groups.length - 1,
                        onSelect: () => moveGroup(index, index + 1),
                      },
                      {
                        key: "remove",
                        label: t("Remove group"),
                        icon: Trash2,
                        danger: true,
                        disabled: locked || saving,
                        onSelect: () => setGroups(groups.filter((_, i) => i !== index)),
                      },
                    ]}
                  />
                </li>
              ))}
            </ol>
            <Button
              size="sm"
              variant="outline"
              onClick={() => setGroups([...groups, { group: "", viewerId: 0 }])}
            >
              <Plus size={16} /> {t("Add group")}
            </Button>
          </>
        )}
        <div>
          <Button disabled={!draft || saving} onClick={() => void save()}>
            {t("Save")}
          </Button>
        </div>
      </fieldset>
      {error != null && (
        <div className="px-5 pb-4">
          <ErrorPanel error={error} />
        </div>
      )}
    </SettingsSection>
  );
}
