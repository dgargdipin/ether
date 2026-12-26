import { Button, Input, Spinner, Switch, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { ListInput } from "../../components/fields";
import { useUnsavedGuard } from "../../components/SaveBar";
import { t, tn } from "../../i18n";
import { api } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { StabilityPanel } from "./stability";
import type { Stability } from "./model";
import { Field } from "./DVRRuleDrawer";
import type { EtherConfig } from "../../lib/types";

const DEFAULT_MINUTES = 60;
const MAX_MINUTES = 240;
type LiveTVConfig = NonNullable<EtherConfig["liveTV"]>;

type DVRConfig = Required<NonNullable<LiveTVConfig["dvr"]>>;

function dvrConfig(value?: LiveTVConfig["dvr"]): DVRConfig {
  return {
    path: value?.path ?? "",
    prePadSeconds: value?.prePadSeconds || 60,
    postPadSeconds: value?.postPadSeconds || 120,
    maxGb: value?.maxGb ?? 0,
    minFreeGb: Math.max(0, value?.minFreeGb || 10),
  };
}

/** The host and port of an address, also when somebody pastes a whole link. */
const logoHost = (value: string) => value.replace(/^https?:\/\//i, "").replace(/\/.*$/, "");

export function LiveTVSettings({
  onClose,
  onSaved,
}: {
  onClose: () => void;
  onSaved?: () => void;
}) {
  const offerLabelId = useId();
  const sliderId = useId();
  const helperId = useId();
  const config = useAsync(() => api.getSection<LiveTVConfig>("livetv"), []);
  const saved = config.data?.value?.timeshiftMinutes ?? DEFAULT_MINUTES;
  const savedOffer = config.data?.value?.offerToApps ?? true;
  const savedStability = config.data?.value?.stability || "balanced";
  const [draftStability, setDraftStability] = useState<Stability | null>(null);
  const stability = draftStability ?? savedStability;
  const [draftOffer, setDraftOffer] = useState<boolean | null>(null);
  const offerToApps = draftOffer ?? savedOffer;
  const [draft, setDraft] = useState<number | null>(null);
  const minutes = draft ?? saved;
  const savedDVR = dvrConfig(config.data?.value?.dvr);
  const [draftDVR, setDraftDVR] = useState<Partial<DVRConfig>>({});
  const dvr = { ...savedDVR, ...draftDVR };
  const dvrDirty = JSON.stringify(dvr) !== JSON.stringify(savedDVR);
  const savedLogoHosts = config.data?.value?.logoHosts ?? [];
  const [draftLogoHosts, setDraftLogoHosts] = useState<string[] | null>(null);
  const logoHosts = draftLogoHosts ?? savedLogoHosts;
  const logoHostsDirty = logoHosts.join() !== savedLogoHosts.join();
  const dirty =
    minutes !== saved ||
    offerToApps !== savedOffer ||
    stability !== savedStability ||
    logoHostsDirty ||
    dvrDirty;
  const form = useId();
  function updateDVR(partial: Partial<DVRConfig>) {
    setDraftDVR((prev) => ({ ...prev, ...partial }));
  }
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  useUnsavedGuard(dirty);

  async function close() {
    if (saving) return;
    if (
      dirty &&
      !(await confirmDialog({
        title: t("Discard unsaved changes?"),
        message: t("You have unsaved changes"),
        confirmLabel: t("Discard"),
        tone: "danger",
      }))
    )
      return;
    onClose();
  }

  async function save() {
    setSaving(true);
    setError(null);
    try {
      const patch: LiveTVConfig = {};
      if (minutes !== saved) patch.timeshiftMinutes = minutes;
      if (offerToApps !== savedOffer) patch.offerToApps = offerToApps;
      if (stability !== savedStability) patch.stability = stability;
      if (logoHostsDirty) patch.logoHosts = logoHosts.map(logoHost).filter(Boolean);
      if (dvrDirty) {
        patch.dvr = {
          ...dvr,
          path: dvr.path.trim(),
          minFreeGb: dvr.minFreeGb === 0 ? -1 : dvr.minFreeGb,
        };
      }
      const response = await api.putSection("livetv", patch);
      config.setData({ ...response, value: response.value as LiveTVConfig });
      setDraft(null);
      setDraftOffer(null);
      setDraftStability(null);
      setDraftLogoHosts(null);
      setDraftDVR({});
      if (dvrDirty) onSaved?.();
      toast.success(t("Settings saved"));
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Drawer
      open
      onClose={() => void close()}
      title={t("Live TV settings")}
      documentTitle={t("Live TV settings")}
      size="md"
      footer={
        config.data ? (
          <Button
            className="ml-auto"
            size="sm"
            disabled={!dirty || saving}
            form={form}
            type="submit"
          >
            {saving ? t("Saving…") : t("Save changes")}
          </Button>
        ) : undefined
      }
    >
      {config.error ? (
        <ErrorPanel error={config.error} onRetry={() => void config.reload()} />
      ) : !config.data ? (
        <Spinner size={20} label={t("Loading settings")} />
      ) : (
        <form
          id={form}
          onSubmit={(e) => {
            e.preventDefault();
            if (dirty && !saving) void save();
          }}
          className="space-y-4"
        >
          <div className="flex items-center justify-between gap-3 rounded-xl border border-border bg-surface px-4 py-4 text-sm font-medium text-fg">
            <span id={offerLabelId}>{t("Offer Live TV to apps")}</span>
            <Switch
              aria-labelledby={offerLabelId}
              checked={offerToApps}
              disabled={saving}
              onChange={(e) => setDraftOffer(e.currentTarget.checked)}
            />
          </div>
          <div className="space-y-3 rounded-xl border border-border bg-surface px-4 py-4">
            <label htmlFor={sliderId} className="block text-sm font-medium text-fg">
              {tn(
                minutes,
                "Rewind live TV up to {count} minute",
                "Rewind live TV up to {count} minutes",
              )}
            </label>
            <input
              id={sliderId}
              type="range"
              min={0}
              max={MAX_MINUTES}
              value={minutes}
              disabled={saving}
              aria-describedby={helperId}
              className="block h-6 w-full accent-primary"
              onChange={(e) => setDraft(e.currentTarget.valueAsNumber)}
            />
            <p id={helperId} className="text-sm text-fg-muted">
              {t(
                "Uses about 3 GB of disk space per viewer-hour at 6–8 Mbps. Set to 0 for live playback only.",
              )}
            </p>
          </div>
          <StabilityPanel value={stability} onChange={setDraftStability} disabled={saving} />
          <div className="space-y-1.5 rounded-xl border border-border bg-surface px-4 py-4">
            <Field label={t("Local addresses for channel logos")}>
              <ListInput
                value={logoHosts}
                placeholder="192.168.1.70:3000"
                onChange={(hosts) => setDraftLogoHosts(hosts.map(String))}
              />
            </Field>
            <p className="text-sm text-fg-muted">
              {t(
                "If your channel logos are on another device in your network, enter its address and port. Separate several with commas.",
              )}
            </p>
          </div>
          <section className="space-y-3 rounded-xl border border-border bg-surface p-4">
            <h2 className="text-sm font-semibold">{t("Recordings")}</h2>
            <Field label={t("Recordings folder")}>
              <Input
                value={dvr.path}
                placeholder={t("Default folder")}
                disabled={saving}
                onChange={(e) => updateDVR({ path: e.currentTarget.value })}
              />
            </Field>
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label={t("Start recording early (minutes)")}>
                <Input
                  required
                  type="number"
                  min={1 / 60}
                  max={180}
                  step="any"
                  value={Number.isFinite(dvr.prePadSeconds) ? dvr.prePadSeconds / 60 : ""}
                  disabled={saving}
                  onChange={(e) =>
                    updateDVR({ prePadSeconds: Math.round(e.currentTarget.valueAsNumber * 60) })
                  }
                />
              </Field>
              <Field label={t("Keep recording after (minutes)")}>
                <Input
                  required
                  type="number"
                  min={1 / 60}
                  max={180}
                  step="any"
                  value={Number.isFinite(dvr.postPadSeconds) ? dvr.postPadSeconds / 60 : ""}
                  disabled={saving}
                  onChange={(e) =>
                    updateDVR({ postPadSeconds: Math.round(e.currentTarget.valueAsNumber * 60) })
                  }
                />
              </Field>
            </div>
            <Field label={t("Maximum space for recordings (GB)")}>
              <Input
                required
                type="number"
                min={0}
                max={8589934591}
                value={Number.isFinite(dvr.maxGb) ? dvr.maxGb : ""}
                disabled={saving}
                onChange={(e) => updateDVR({ maxGb: e.currentTarget.valueAsNumber })}
              />
              <span className="text-xs font-normal text-fg-muted">{t("Use 0 for no limit.")}</span>
            </Field>
            <Field label={t("Always keep this much free (GB)")}>
              <Input
                required
                type="number"
                min={0}
                max={8589934591}
                value={Number.isFinite(dvr.minFreeGb) ? dvr.minFreeGb : ""}
                disabled={saving}
                onChange={(e) => updateDVR({ minFreeGb: e.currentTarget.valueAsNumber })}
              />
              <span className="text-xs font-normal text-fg-muted">
                {t("Use 0 to set no space aside.")}
              </span>
            </Field>
          </section>
          {error ? <MutationError error={error} /> : null}
        </form>
      )}
    </Drawer>
  );
}
