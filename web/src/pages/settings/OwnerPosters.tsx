import { Badge, Button, SettingsSection } from "@braedonsaunders/appkit-ui";
import { Image, Clock, Folder, Trash2 } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { IntegrationTab } from "../../components/IntegrationTab";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { Drawer } from "../../components/Drawer";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { Kpi } from "../../components/Kpi";
import { MutationError } from "../../components/feedback";
import { t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { PosterFolder } from "../metadata/PosterFolder";
import { normalizePosters, posterPayload } from "./PosterAccounts";

type Status = {
  uploaded: number;
  lastUpload: string | null;
  limited: boolean;
  found: number;
  folderLimited: boolean;
};
export function OwnerPosters({
  locked,
  tab,
  onEnabled,
  children,
}: {
  locked: boolean;
  tab: string;
  onEnabled: (on: boolean) => void;
  children: (card: ReactNode) => ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const config = useAsync(async () => normalizePosters((await api.getConfig()).posters), []);
  const status = useAsync(
    async () => (tab === "posterflow" ? apiFetch<Status>("/posters/status") : undefined),
    [tab],
  );
  const enabled = !!config.data && config.data.ownerEnabled !== false;
  useEffect(() => onEnabled(enabled), [enabled, onEnabled]);
  async function toggle(on: boolean) {
    setBusy(true);
    setError(null);
    try {
      const latest = normalizePosters((await api.getConfig()).posters);
      const result = await apiFetch<{ value: typeof latest }>("/config/posters", {
        method: "PUT",
        body: JSON.stringify(posterPayload({ ...latest, ownerEnabled: on })),
      });
      config.setData(normalizePosters(result.value));
      setSaved(true);
      return true;
    } catch (e) {
      setError(e);
      return false;
    } finally {
      setBusy(false);
    }
  }
  async function clear() {
    setBusy(true);
    setError(null);
    try {
      let more: boolean;
      do {
        ({ more } = await apiFetch<{ more: boolean }>("/posters/clear", { method: "POST" }));
      } while (more);
      setConfirm(false);
      setSaved(true);
      await status.reload();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }
  const close = () => {
    if (!busy) {
      setOpen(false);
      setConfirm(false);
    }
  };
  const instructions = (
    <SettingsSection title={t("How it works")}>
      <ol className="list-decimal space-y-3 text-pretty py-4 pl-9 pr-5 text-sm leading-relaxed text-fg-muted">
        <li>{t("Add Ether as a Plex or Jellyfin server in PosterFlow, then use Asset Upload.")}</li>
        <li>
          {t("Name folder posters {id}.jpg or Title (Year)/poster.jpg.", { id: "{tmdb_id}" })}
        </li>
        <li>{t("Use {app} posters in Metadata › Artwork.", { app: "PosterFlow" })}</li>
      </ol>
    </SettingsSection>
  );
  return (
    <>
      {children(
        <IntegrationAppCard
          identity={{ id: "posterflow", name: "PosterFlow" }}
          description={t("Upload posters from PosterFlow, or use a poster folder")}
          status={
            <Badge variant={enabled ? "success" : "secondary"}>
              {enabled ? t("On") : t("Off")}
            </Badge>
          }
          enabled={enabled}
          busy={busy || !config.data}
          disabled={locked}
          configureDisabled={locked}
          onToggle={(on) => {
            if (on && !config.data?.assetFolder) setOpen(true);
            else void toggle(on);
          }}
          onConfigure={() => {
            if (config.data?.assetFolder) void toggle(true);
            else setOpen(true);
          }}
          configureHref={enabled ? "/services/posterflow" : undefined}
          configureLabel={t(enabled ? "Manage {app}" : "Set up {app}", { app: "PosterFlow" })}
        />,
      )}
      {tab === "overview" && !open && (error || config.error) ? (
        <MutationError error={error || config.error} />
      ) : null}
      <Drawer
        open={open}
        onClose={close}
        title={t("Set up {app}", { app: "PosterFlow" })}
        footer={
          <IntegrationSetupFooter
            disabled={locked || busy}
            onCancel={close}
            onSave={async () => {
              if (await toggle(true)) setOpen(false);
            }}
          />
        }
      >
        {error ? <MutationError error={error} /> : null}
        {instructions}
      </Drawer>
      {tab === "posterflow" ? (
        <IntegrationTab
          id="posterflow"
          name="PosterFlow"
          enabled={enabled}
          onToggle={(next) => void toggle(next)}
          disabled={locked || busy}
          href="/metadata/artwork"
          usage={t("Use {app} posters in Metadata › Artwork.", { app: "PosterFlow" })}
        >
          {error || config.error || status.error ? (
            <MutationError error={error || config.error || status.error} />
          ) : null}
          {instructions}
          <section className="space-y-3" aria-label={t("Status")}>
            <h3 className="text-sm font-semibold text-fg">{t("Status")}</h3>
            <div className="grid gap-3 sm:grid-cols-2">
              <Kpi
                label={t("Uploaded posters")}
                value={
                  status.data ? `${status.data.uploaded}${status.data.limited ? "+" : ""}` : "—"
                }
                icon={<Image size={18} />}
              />
              <Kpi
                label={t("Posters in folder")}
                value={
                  status.data ? `${status.data.found}${status.data.folderLimited ? "+" : ""}` : "—"
                }
                icon={<Folder size={18} />}
              />
              <Kpi
                className="sm:col-span-2"
                label={t("Last upload")}
                value={
                  status.data?.lastUpload
                    ? new Date(status.data.lastUpload).toLocaleDateString()
                    : t("Never")
                }
                detail={
                  status.data?.lastUpload
                    ? new Date(status.data.lastUpload).toLocaleTimeString()
                    : undefined
                }
                icon={<Clock size={18} />}
              />
            </div>
          </section>
          <SettingsSection title={t("Poster folder")}>
            <div className="p-5">
              {config.data && (
                <PosterFolder
                  disabled={locked || busy}
                  value={config.data.assetFolder ?? ""}
                  save={async (assetFolder) => {
                    const latest = normalizePosters((await api.getConfig()).posters);
                    const result = await apiFetch<{ value: typeof latest }>("/config/posters", {
                      method: "PUT",
                      body: JSON.stringify(posterPayload({ ...latest, assetFolder })),
                    });
                    config.setData(normalizePosters(result.value));
                    setSaved(true);
                    await status.reload();
                  }}
                />
              )}
            </div>
          </SettingsSection>
          {confirm ? (
            <p className="text-sm text-fg-muted">
              {t("Clear uploaded artwork? Folder files stay in place.")}
            </p>
          ) : null}
          <div className="flex flex-wrap gap-2">
            {confirm ? (
              <Button variant="ghost" disabled={busy} onClick={() => setConfirm(false)}>
                {t("Cancel")}
              </Button>
            ) : null}
            <Button
              variant="outline"
              className="text-danger"
              disabled={locked || busy || !status.data}
              onClick={() => {
                if (confirm) void clear();
                else setConfirm(true);
              }}
            >
              <Trash2 size={14} /> {t("Clear uploaded artwork")}
            </Button>
          </div>
          {saved ? (
            <p className="text-sm text-fg-muted" role="status">
              {t(
                "Apps reload posters the next time they open a library; some may need to be restarted.",
              )}
            </p>
          ) : null}
        </IntegrationTab>
      ) : null}
    </>
  );
}
