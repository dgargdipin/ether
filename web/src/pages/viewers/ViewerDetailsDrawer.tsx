import { Button, SearchSelect, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState, type FormEvent } from "react";
import { Link } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { Field } from "../../components/fields";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { builtinSkinLabel, type VelaSkin } from "../apps/VelaSkins";
import { canonicalRating } from "../../lib/contentRatings";
import { apiFetch } from "../../lib/api";
import { ProfileEditor } from "./ProfileEditor";
import { KidProfileSwitch, useViewerKid, ViewerKidControls } from "./ViewerKidControls";
import { useAsync } from "../../lib/hooks";
import { loadViewerGroups, profileError } from "./ViewerGroups";
import {
  ProfilePINFields,
  confirmPINRemoval,
  saveProfilePIN,
  validProfilePIN,
} from "./ViewerProfilePIN";
import { normalizePolicy, type SafetyPolicy } from "./shared";

type ViewerDraft = {
  policy?: Partial<SafetyPolicy>;
  rating?: string;
  pin?: string | null;
  defaultVelaSkinId?: string;
};

export function ViewerDetailsDrawer({
  id,
  name,
  pinRequired,
  isOwner,
  photo,
  rating,
  defaultVelaSkinId,
  onChanged,
  onPINChange,
  onClose,
}: {
  id: number;
  name: string;
  pinRequired?: boolean;
  isOwner: boolean;
  photo?: string;
  rating: string;
  defaultVelaSkinId?: string;
  onChanged: () => void | Promise<void>;
  onPINChange: (required: boolean) => void;
  onClose: () => void;
}) {
  const groups = useAsync(loadViewerGroups, []);
  const memberships = groups.data?.filter((group) => group.viewerIds.includes(id));

  const kid = useViewerKid(id, !isOwner);
  const [action, setAction] = useState<"edit" | "history" | "kid">();
  const [clearing, setClearing] = useState(false);
  const [saving, setSaving] = useState(false);
  const [draft, setDraft] = useState<ViewerDraft>({});
  const formId = useId();
  const skinFieldId = useId();
  const hasSkinSetting = defaultVelaSkinId !== undefined;
  const skins = useAsync(
    (signal) =>
      hasSkinSetting
        ? apiFetch<{ skins: VelaSkin[] }>("/vela/skins", { signal })
        : Promise.resolve(null),
    [hasSkinSetting],
  );
  const skinDraft = draft.defaultVelaSkinId ?? defaultVelaSkinId ?? "";
  const skinOptions = (skins.data?.skins ?? []).map((skin) => ({
    value: skin.id === "cinematic-doc" && skinDraft === "cinematic" ? "cinematic" : skin.id,
    label: builtinSkinLabel(skin),
    disabled: false,
  }));
  if (skinDraft && !skinOptions.some((option) => option.value === skinDraft)) {
    skinOptions.push({ value: skinDraft, label: t("Unavailable"), disabled: true });
  }
  const isKid = kid.data?.kids.state === "kids";
  const policy = useAsync(
    (signal) =>
      isKid ? apiFetch<SafetyPolicy>(`/safety/policies/${id}`, { signal }) : Promise.resolve(null),
    [id, isKid],
  );
  const policyDraft = policy.data
    ? normalizePolicy({ ...policy.data, ...draft.policy })
    : undefined;
  const savedRating = canonicalRating(rating);
  const ratingDraft = draft.rating ?? savedRating;
  const validPIN = !draft.pin || validProfilePIN(draft.pin);
  const pinChanged =
    pinRequired !== undefined && (draft.pin === null ? pinRequired : Boolean(draft.pin));
  const limitsChanged = isKid && Boolean(draft.policy || ratingDraft !== savedRating);
  const skinChanged = hasSkinSetting && skinDraft !== defaultVelaSkinId;
  const canSave = validPIN && (pinChanged || limitsChanged || skinChanged) && !saving;

  async function save(event: FormEvent) {
    event.preventDefault();
    if (!canSave) return;
    setSaving(true);
    const saved: ViewerDraft = {};
    let changed = false;
    try {
      if (limitsChanged && draft.policy && policyDraft) {
        const result = await apiFetch<SafetyPolicy>(`/safety/policies/${id}`, {
          method: "PUT",
          body: JSON.stringify(policyDraft),
        });
        policy.setData(result);
        saved.policy = undefined;
        changed = true;
      }
      if (limitsChanged && ratingDraft !== savedRating) {
        await apiFetch(`/users/${id}`, {
          method: "PATCH",
          body: JSON.stringify({ maxContentRating: ratingDraft }),
        });
        saved.rating = undefined;
        changed = true;
      }
      if (pinChanged && draft.pin !== undefined) {
        const result = await saveProfilePIN(id, draft.pin);
        onPINChange(result.pinRequired);
        saved.pin = undefined;
        changed = true;
      }
      if (skinChanged) {
        await apiFetch(`/viewers/${id}/default-vela-skin`, {
          method: "PUT",
          body: JSON.stringify({ defaultVelaSkinId: skinDraft }),
        });
        saved.defaultVelaSkinId = undefined;
        changed = true;
      }
      toast.success(t("Saved"));
    } catch (err) {
      toast.error(profileError(err));
    } finally {
      if (changed) {
        await onChanged();
        if (isKid) void kid.reload();
        setDraft((current) => ({ ...current, ...saved }));
      }
      setSaving(false);
    }
  }

  if (action === "edit") {
    return (
      <ProfileEditor
        name={name}
        photo={photo}
        path={`/users/${id}/profile`}
        onClose={() => setAction(undefined)}
        onSaved={onChanged}
      />
    );
  }
  if (action === "history") {
    return (
      <Drawer
        open
        title={t("Clear watch history")}
        onClose={() => setAction(undefined)}
        footer={
          <div className="flex w-full items-center justify-between gap-2">
            <Button variant="outline" disabled={clearing} onClick={() => setAction(undefined)}>
              {t("Cancel")}
            </Button>
            <Button
              variant="destructive"
              disabled={clearing}
              onClick={async () => {
                setClearing(true);
                try {
                  await apiFetch(`/users/${id}/history`, { method: "DELETE" });
                  toast.success(t("Watch history cleared"));
                  onChanged();
                  setAction(undefined);
                } catch {
                  toast.error(t("Could not clear watch history."));
                } finally {
                  setClearing(false);
                }
              }}
            >
              {t("Clear watch history")}
            </Button>
          </div>
        }
      >
        <p>{t("Clear what {name} has watched and where they left off?", { name })}</p>
      </Drawer>
    );
  }
  if (action === "kid") {
    return (
      <KidProfileSwitch
        id={id}
        onClose={() => setAction(undefined)}
        onChanged={(next) => {
          kid.setData(next);
          if (next.kids.state === "kids") void policy.reload();
          setDraft((current) => ({
            pin: current.pin,
            defaultVelaSkinId: current.defaultVelaSkinId,
          }));
          void onChanged();
          setAction(undefined);
        }}
      />
    );
  }
  return (
    <Drawer
      open
      onClose={() => {
        if (!saving) onClose();
      }}
      title={name}
      documentTitle={t("Details")}
      headerActions={
        <ActionMenu
          disabled={saving}
          items={[
            { key: "edit", label: t("Edit profile"), onSelect: () => setAction("edit") },
            ...(isKid
              ? [
                  {
                    key: "kid",
                    label: t("Kid profile settings"),
                    onSelect: () => setAction("kid"),
                  },
                ]
              : []),
            {
              key: "history",
              label: t("Clear watch history"),
              danger: true,
              onSelect: () => setAction("history"),
            },
          ]}
        />
      }
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          <Button type="button" variant="outline" disabled={saving} onClick={onClose}>
            {t("Close")}
          </Button>
          <Button form={formId} type="submit" disabled={!canSave}>
            {saving ? t("Saving…") : t("Save")}
          </Button>
        </div>
      }
    >
      <div className="space-y-5">
        {isKid &&
          (policy.error ? (
            <ErrorPanel error={policy.error} onRetry={() => void policy.reload()} />
          ) : policyDraft && kid.data ? (
            <ViewerKidControls
              id={id}
              rating={ratingDraft}
              policy={policyDraft}
              disabled={saving}
              details={kid.data}
              groups={groups.data ?? []}
              onChanged={kid.setData}
              onPolicyChange={(patch) =>
                setDraft((d) => ({ ...d, policy: { ...d.policy, ...patch } }))
              }
              onRatingChange={(rating) => setDraft((d) => ({ ...d, rating }))}
            />
          ) : (
            <Spinner label={t("Loading")} />
          ))}
        <form id={formId} className="space-y-5" onSubmit={(event) => void save(event)}>
          {hasSkinSetting && (
            <Field
              htmlFor={skinFieldId}
              label={t("Default Vela skin")}
              hint={t(
                "The look this viewer starts with in Vela. They can choose a different skin on each device.",
              )}
            >
              <SearchSelect
                id={skinFieldId}
                ariaLabel={t("Default Vela skin")}
                value={skinDraft}
                clearable
                emptyLabel={t("Server default")}
                options={skinOptions}
                disabled={saving || skins.loading}
                onChange={(defaultVelaSkinId) => setDraft((d) => ({ ...d, defaultVelaSkinId }))}
                {...searchSelectLabels()}
              />
              {skins.error ? (
                <ErrorPanel error={skins.error} onRetry={() => void skins.reload()} />
              ) : null}
            </Field>
          )}
          {pinRequired !== undefined && (
            <ProfilePINFields
              pin={draft.pin === undefined ? "" : draft.pin}
              pinRequired={pinRequired}
              disabled={saving}
              onChange={(pin) => setDraft((d) => ({ ...d, pin }))}
              onRemove={async () => {
                if (await confirmPINRemoval()) setDraft((d) => ({ ...d, pin: null }));
              }}
            />
          )}
        </form>
        <section className="space-y-3">
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <h2 className="font-semibold">{t("Groups")}</h2>
            <Link to="/viewers/groups" className="text-sm text-primary hover:underline">
              {t("Manage groups")}
            </Link>
          </div>
          {groups.error ? (
            <ErrorPanel error={groups.error} onRetry={() => void groups.reload()} />
          ) : !memberships ? (
            <Spinner label={t("Loading")} />
          ) : memberships.length ? (
            <ul className="space-y-1 text-sm">
              {memberships.map((group) => (
                <li key={group.id}>{group.name}</li>
              ))}
            </ul>
          ) : (
            <p className="text-sm text-fg-muted">{t("None")}</p>
          )}
        </section>
      </div>
    </Drawer>
  );
}
