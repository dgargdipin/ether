import { Input, Switch, Textarea, toast } from "@braedonsaunders/appkit-ui";
import { useRef, useState } from "react";
import { SaveBar } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { useAsync } from "../../lib/hooks";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import type { EtherConfig } from "../../lib/types";
import { toastError } from "./form";

type HealthSettings = NonNullable<EtherConfig["usenet"]["releaseHealth"]>;
type HealthSwitches = Required<Pick<HealthSettings, "lookup" | "report" | "playEvents">>;
type Draft = HealthSwitches & {
  listText: string;
  hubUrl: string;
};

export function ReleaseHealthSection({ part }: { part: "hub" | "blocklist" }) {
  const config = useAsync(() => api.getSection<EtherConfig["usenet"]>("usenet"), []);
  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (!config.data) return <LoadingRows rows={3} />;
  const { environment, value } = config.data;
  return (
    <ReleaseHealthSettings
      part={part}
      saved={value?.releaseHealth}
      operatorLists={environment?.operatorReleaseBlocklistUrls}
      operatorHub={environment?.operatorReleaseHealthHubUrl}
      operatorDefaults={environment?.operatorReleaseHealthDefaults}
      listsLocked={environment?.releaseBlocklistUrls}
      hubLocked={environment?.releaseHealthHubUrl}
      onSaved={config.reload}
    />
  );
}

function ReleaseHealthSettings({
  part,
  saved,
  operatorLists,
  operatorHub,
  operatorDefaults,
  listsLocked,
  hubLocked,
  onSaved,
}: {
  part: "hub" | "blocklist";
  saved?: HealthSettings;
  operatorLists?: string[] | null;
  operatorHub?: string;
  operatorDefaults?: HealthSwitches | null;
  listsLocked?: boolean;
  hubLocked?: boolean;
  onSaved: () => Promise<void>;
}) {
  const [draft, setDraft] = useState<Partial<Draft>>({});
  const [saving, setSaving] = useState(false);
  const form = useRef<HTMLFormElement>(null);
  const current: Draft = {
    listText: saved?.blocklistUrls?.join("\n") ?? "",
    hubUrl: saved?.hubUrl ?? "",
    lookup: saved?.lookup ?? operatorDefaults?.lookup ?? false,
    report: saved?.report ?? operatorDefaults?.report ?? false,
    playEvents: saved?.playEvents ?? operatorDefaults?.playEvents ?? false,
    ...draft,
  };
  const dirty = Object.keys(draft).length > 0;
  const set = (patch: Partial<Draft>) => setDraft((previous) => ({ ...previous, ...patch }));
  const environment = t("Managed by an environment variable");

  async function save() {
    if (!dirty || saving || !form.current?.reportValidity()) return;
    setSaving(true);
    try {
      await api.putSection("usenet", {
        releaseHealth: {
          blocklistUrls:
            listsLocked || draft.listText === undefined
              ? undefined
              : current.listText
                  .split("\n")
                  .map((line) => line.trim())
                  .filter(Boolean),
          hubUrl: hubLocked ? undefined : draft.hubUrl?.trim(),
          lookup: draft.lookup,
          report: draft.report,
          playEvents: draft.playEvents,
        },
      });
      await onSaved();
      setDraft({});
      toast.success(t("Changes saved"));
    } catch (error) {
      toastError(t("Could not save release health settings"), error);
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="rounded-xl border border-border bg-surface px-1 sm:px-4">
      <form
        ref={form}
        onSubmit={(event) => {
          event.preventDefault();
          void save();
        }}
        className="space-y-1"
      >
        <fieldset disabled={saving}>
          {part === "blocklist" ? (
            <>
              {operatorLists && operatorLists.length > 0 && (
                <SettingsRow
                  className="max-sm:gap-2 max-sm:py-2"
                  title={t("Operator blocklist URLs")}
                  description={environment}
                  control={
                    <Textarea
                      aria-label={t("Operator blocklist URLs")}
                      className="w-full sm:w-72"
                      rows={2}
                      readOnly
                      value={operatorLists.join("\n")}
                    />
                  }
                />
              )}
              <SettingsRow
                className="max-sm:gap-2 max-sm:py-2"
                setting="release-blocklist-urls"
                title={t("Release blocklist URLs")}
                description={t(
                  "Add one trusted URL per line. Ether refreshes the lists in the background.",
                )}
                control={
                  <Textarea
                    aria-label={t("Release blocklist URLs")}
                    className="w-full sm:w-72"
                    rows={2}
                    spellCheck={false}
                    readOnly={listsLocked}
                    value={
                      listsLocked ? (saved?.blocklistUrls?.join("\n") ?? "") : current.listText
                    }
                    placeholder={
                      listsLocked ? t("Managed by operator policy") : "https://example.net/list"
                    }
                    onChange={(event) => set({ listText: event.currentTarget.value })}
                  />
                }
              />
            </>
          ) : (
            <>
              <SettingsRow
                className="max-sm:gap-2 max-sm:py-2"
                setting="release-health"
                title={t("Release health hub URL")}
                description={t(
                  "With either hub switch on, the hub can see release digests and your enabled provider hostnames. Reports also include the outcome and time. Ether sends no titles, credentials, indexer URLs or message IDs to the hub.",
                )}
                control={
                  <Input
                    aria-label={t("Release health hub URL")}
                    className="w-full sm:w-72"
                    type="url"
                    spellCheck={false}
                    readOnly={hubLocked}
                    value={hubLocked ? (operatorHub ?? "") : current.hubUrl}
                    placeholder={hubLocked ? environment : "https://example.net"}
                    onChange={(event) => set({ hubUrl: event.currentTarget.value })}
                  />
                }
              />
              <HealthSwitch
                setting="release-health-lookup"
                label={t("Look up releases before playback")}
                value={current.lookup}
                operatorDefault={operatorDefaults?.lookup}
                followsDefault={saved?.lookup == null && draft.lookup === undefined}
                onChange={(lookup) => set({ lookup })}
              />
              <HealthSwitch
                setting="release-health-report"
                label={t("Report confirmed outcomes to the hub")}
                value={current.report}
                operatorDefault={operatorDefaults?.report}
                followsDefault={saved?.report == null && draft.report === undefined}
                onChange={(report) => set({ report })}
              />
              <HealthSwitch
                setting="release-health-play-events"
                label={t("Publish release play outcomes to Flows")}
                help={t(
                  "These events include Usenet message IDs. A Flow can store or forward them.",
                )}
                value={current.playEvents}
                operatorDefault={operatorDefaults?.playEvents}
                followsDefault={saved?.playEvents == null && draft.playEvents === undefined}
                onChange={(playEvents) => set({ playEvents })}
              />
            </>
          )}
        </fieldset>
      </form>
      <SaveBar dirty={dirty} saving={saving} onSave={save} onDiscard={() => setDraft({})} />
    </div>
  );
}

function HealthSwitch({
  setting,
  label,
  value,
  onChange,
  help,
  operatorDefault,
  followsDefault,
}: {
  setting: string;
  label: string;
  value: boolean;
  onChange: (value: boolean) => void;
  help?: string;
  operatorDefault?: boolean;
  followsDefault: boolean;
}) {
  const valueLabel = operatorDefault ? t("On") : t("Off");
  const defaultHelp =
    operatorDefault === undefined
      ? undefined
      : followsDefault
        ? t("Using your host’s default ({value})", { value: valueLabel })
        : t("Your host’s default is {value}", { value: valueLabel });
  return (
    <SettingsRow
      setting={setting}
      className="max-sm:gap-2 max-sm:py-2"
      title={label}
      description={[help, defaultHelp].filter(Boolean).join(" ")}
      control={
        <Switch
          aria-label={label}
          checked={value}
          onChange={(event) => onChange(event.currentTarget.checked)}
        />
      }
    />
  );
}
