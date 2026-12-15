import { Button, Label, Select, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState, type ReactNode } from "react";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { RATING_LEVELS } from "../../lib/contentRatings";
import { useAsync } from "../../lib/hooks";
import {
  BedtimeRows,
  ContentGuideRows,
  KIDS_AGES,
  LimitMessageRows,
  ParentsRow,
  WatchTimeRows,
  WeekendRow,
  type ViewerSafety,
} from "./KidsAccount";
import type { ViewerGroup } from "./ViewerGroups";
import type { SafetyPolicy } from "./shared";

export function useViewerKid(id: number, enabled: boolean) {
  return useAsync(
    (signal) =>
      enabled ? apiFetch<ViewerSafety>(`/safety/viewers/${id}`, { signal }) : Promise.resolve(null),
    [id, enabled],
  );
}

export function ViewerKidControls({
  id,
  rating,
  policy,
  details,
  groups,
  disabled,
  onChanged,
  onPolicyChange,
  onRatingChange,
}: {
  id: number;
  rating: string;
  policy: SafetyPolicy;
  details: ViewerSafety;
  groups: ViewerGroup[];
  disabled: boolean;
  onChanged: (result: ViewerSafety) => void;
  onPolicyChange: (patch: Partial<SafetyPolicy>) => void;
  onRatingChange: (rating: string) => void;
}) {
  return (
    <fieldset disabled={disabled} className="space-y-5">
      <KidSection title={t("Watch time")}>
        <WatchTimeRows
          viewerId={id}
          policy={policy}
          watch={details.watch}
          onChange={onPolicyChange}
          onWatch={(watch) => onChanged({ ...details, watch })}
        />
        <WeekendRow policy={policy} onChange={onPolicyChange} />
        <BedtimeRows policy={policy} onChange={onPolicyChange} />
      </KidSection>
      <KidSection title={t("Rating limit")}>
        <SettingsRow
          title={t("Content rating limit")}
          control={
            <Select
              aria-label={t("Content rating limit")}
              value={rating}
              onChange={(event) => onRatingChange(event.target.value)}
            >
              <option value="">{t("No limit")}</option>
              {rating && !RATING_LEVELS.some((level) => level.value === rating) && (
                <option value={rating}>{rating}</option>
              )}
              {RATING_LEVELS.map((level) => (
                <option value={level.value} key={level.value}>
                  {level.name} ({level.labels})
                </option>
              ))}
            </Select>
          }
        />
        <ContentGuideRows
          enabled={!!policy.contentGuideEnabled}
          limits={policy.contentGuideMax ?? {}}
          unknown={policy.contentGuideUnknown ?? "block"}
          available={!!details.contentGuideAvailable}
          onChange={onPolicyChange}
        />
      </KidSection>
      <KidSection title={t("Parents")}>
        <ParentsRow
          viewerId={id}
          parents={details.parents ?? []}
          choices={details.parentChoices ?? []}
          groups={groups}
          groupIds={details.parentGroupIds ?? []}
          onChanged={onChanged}
        />
      </KidSection>
      <KidSection title={t("Messages")}>
        <LimitMessageRows policy={policy} onChange={onPolicyChange} />
      </KidSection>
    </fieldset>
  );
}

function KidSection({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section>
      <h2 className="border-b border-border pb-2 font-semibold text-fg">{title}</h2>
      <div className="divide-y divide-border [&>div]:px-0">{children}</div>
    </section>
  );
}

export function KidProfileSwitch({
  id,
  onChanged,
  onClose,
}: {
  id: number;
  onClose: () => void;
  onChanged: (result: ViewerSafety) => void;
}) {
  const kid = useViewerKid(id, true);
  const ageId = useId();
  const [ageDraft, setAge] = useState<string>();
  const [busy, setBusy] = useState(false);
  const savedAge = kid.data?.kids.age || "family";
  const age = ageDraft ?? savedAge;
  const enabled = kid.data?.kids.state === "kids";
  const save = async (enabled: boolean, undo = false) => {
    setBusy(true);
    try {
      const result = await apiFetch<ViewerSafety>(`/safety/viewers/${id}/kids`, {
        method: "POST",
        body: JSON.stringify({
          enabled,
          undo,
          age,
          timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        }),
      });
      onChanged(result);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Drawer
      open
      title={t("Kid profile")}
      onClose={() => {
        if (!busy) onClose();
      }}
      headerActions={
        enabled && (
          <ActionMenu
            disabled={busy}
            items={[
              { key: "off", label: t("Turn off kid profile"), onSelect: () => void save(false) },
              {
                key: "clear",
                label: t("Turn off and clear default limits"),
                onSelect: () => void save(false, true),
              },
            ]}
          />
        )
      }
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          <Button variant="outline" disabled={busy} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button
            disabled={!kid.data || busy || (enabled && age === savedAge)}
            onClick={() => void save(true)}
          >
            {enabled ? t("Save") : t("Mark as kid profile")}
          </Button>
        </div>
      }
    >
      {kid.error ? (
        <ErrorPanel error={kid.error} onRetry={() => void kid.reload()} />
      ) : kid.data ? (
        <div className="space-y-2">
          <Label htmlFor={ageId}>{t("Age group")}</Label>
          <Select
            id={ageId}
            value={age}
            disabled={busy}
            onChange={(event) => setAge(event.target.value)}
          >
            {KIDS_AGES.map((group) => (
              <option key={group.value} value={group.value}>
                {group.label}
              </option>
            ))}
          </Select>
        </div>
      ) : (
        <Spinner label={t("Loading")} />
      )}
    </Drawer>
  );
}
