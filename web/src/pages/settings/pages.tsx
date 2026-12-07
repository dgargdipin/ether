import { SubtabNav } from "../../components/layout";
import { Button, SettingsSection, buttonVariants, toast } from "@braedonsaunders/appkit-ui";
import { useCallback, useState } from "react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { ConfigSection } from "../../components/ConfigSection";
import { DomainPage, useRouteTab } from "../../components/layout";
import { RestartButton } from "../../components/RestartDrawer";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { ServerAddressPanel, type HubFrontendInfo } from "../apps/ConnectionHub";
import type { UpdateStatus } from "../../lib/types";
import Logs from "../Logs";
import { MaintenanceSchedule } from "./MaintenanceSchedule";
import { BackupsAndImport } from "./Backups";
import { ClusterOverview, useClustered } from "./Cluster";
import { ConsolePortSection } from "./ConsolePortDrawer";
import { OutboundInternet } from "./OutboundInternet";
import { ServerProtection } from "./ServerProtection";
import { ConnectedServices, integrationTabs } from "./ConnectedServices";
import * as S from "./schema";
import { buildCannotCheckUpdates, UpdatesStatus } from "./sections";

function ServerStatus() {
  const { boot } = useApp();
  const name = boot.serverName || "Ether";
  return (
    <p className="text-sm text-fg-muted">
      {boot.setupComplete
        ? t("{name} is ready for viewers.", { name })
        : t("{name} still needs setup.", { name })}
    </p>
  );
}

/** Names, how Ether reaches the internet, and setup. */
export function GeneralPage() {
  const { reloadBoot } = useApp();
  const clustered = useClustered();
  return (
    <DomainPage title={t("General")} base="/server">
      <ConfigSection
        configKey="server"
        endpoint="server"
        groups={(clustered ? S.clusterServerGroups() : S.SERVER)
          .filter((group) => group.id !== "connect")
          .map((group) =>
            group.id === "node"
              ? { ...group, more: group.more?.filter((field) => field.key === "clusterWeight") }
              : group,
          )}
        label={t("General")}
        before={() => <ServerStatus />}
        afterGroup={(group) => (group.id === "identity" ? <GeneralServerAddress /> : null)}
        onSaved={() => void reloadBoot()}
      />
      <ConsolePortSection />
      <OutboundInternet />
      <RunSetupWizard />
    </DomainPage>
  );
}

/** Server address (main port, local/remote/Tailscale, remote console). */
function GeneralServerAddress() {
  const { boot } = useApp();
  const state = useAsync((signal) => apiFetch<HubFrontendInfo[]>("/frontends", { signal }), []);
  return (
    <ServerAddressPanel frontends={state.data ?? []} proxyAuthEnabled={boot.proxyAuthEnabled} />
  );
}

function RunSetupWizard() {
  const navigate = useNavigate();
  const { boot, reloadBoot } = useApp();
  const [busy, setBusy] = useState(false);
  const reopen = async () => {
    setBusy(true);
    try {
      // Completed setup stays complete. Reopen does not wipe configuration;
      // clearing setupComplete would reopen tokenless LAN access.
      await api.setupReopen();
      await reloadBoot();
      navigate("/setup");
    } catch (e) {
      toast.error(t("Couldn't reopen setup"), { description: (e as Error).message });
    } finally {
      setBusy(false);
    }
  };
  return (
    <SettingsSection>
      <SettingsRow
        title={t("Setup")}
        description={
          boot.setupComplete
            ? t("Walk through setup again without erasing this server's settings.")
            : t("Finish choosing apps and configuring your server.")
        }
        control={
          boot.setupComplete ? (
            <Button variant="default" disabled={busy} onClick={() => void reopen()}>
              {t("Run setup wizard")}
            </Button>
          ) : (
            <Link to="/setup" className={buttonVariants({ variant: "default" })}>
              {t("Run setup wizard")}
            </Link>
          )
        }
      />
    </SettingsSection>
  );
}

export function ServicesPage() {
  const [tabs, setTabs] = useState(() => integrationTabs({}));
  const tab = useRouteTab(tabs);
  return (
    <DomainPage title={t("Integrations")} base="/services" tabs={tabs} active={tab}>
      <ConnectedServices tab={tab} onEnabled={setTabs} />
    </DomainPage>
  );
}

const BACKUP_TABS = localized(
  () =>
    [
      { key: "backups", label: t("Backups") },
      { key: "import", label: t("Import & export") },
    ] as const,
);

const MAINTENANCE_TABS = localized(
  () =>
    [
      { key: "schedule", label: t("Schedule") },
      { key: "backups", label: t("Backups & import") },
      { key: "updates", label: t("Updates") },
      { key: "health", label: t("Health") },
      { key: "logs", label: t("Logs") },
    ] as const,
);

function UpdatesTab() {
  const [status, setStatus] = useState<UpdateStatus | null>(null);
  const [params, setParams] = useSearchParams();
  const openAvailableNotes = params.get("notes") === "available";
  const closeAvailableNotes = useCallback(() => {
    setParams(
      (prev) => {
        if (!prev.has("notes")) return prev;
        const next = new URLSearchParams(prev);
        next.delete("notes");
        return next;
      },
      { replace: true },
    );
  }, [setParams]);
  const cannotCheck = buildCannotCheckUpdates(status);
  const groups = cannotCheck
    ? S.UPDATES.map((group) => ({
        ...group,
        fields: group.fields.map((field) =>
          field.key === "enabled" && field.kind === "bool"
            ? {
                ...field,
                disabled: true,
                disabledValue: false,
                help: t("Unavailable in this build."),
              }
            : field,
        ),
      }))
    : S.UPDATES;
  return (
    <ConfigSection
      configKey="updates"
      endpoint="updates"
      groups={groups}
      label={t("Updates")}
      before={() => (
        <UpdatesStatus
          onStatus={setStatus}
          openAvailableNotes={openAvailableNotes}
          onCloseAvailableNotes={closeAvailableNotes}
        />
      )}
    />
  );
}

export function MaintenancePage() {
  const { boot } = useApp();
  const tabs = MAINTENANCE_TABS.filter(
    (item) => item.key !== "updates" || boot.capabilities?.updates !== false,
  );
  const tab = useRouteTab(tabs);
  return (
    <DomainPage
      title={t("Maintenance")}
      actions={<RestartButton />}
      base="/maintenance"
      tabs={tabs}
      active={tab}
    >
      {tab === "schedule" ? <MaintenanceSchedule /> : null}
      {tab === "backups" ? <BackupsSettings /> : null}
      {tab === "updates" ? <UpdatesTab /> : null}
      {tab === "health" ? (
        <>
          <ServerProtection />
          <ConfigSection configKey="spike" endpoint="spike" groups={S.SPIKE} label={t("Health")} />
        </>
      ) : null}
      {tab === "logs" ? (
        <>
          <ConfigSection
            configKey="server"
            endpoint="server"
            groups={S.LOG_LEVEL}
            label={t("Logs")}
          />
          <Logs />
        </>
      ) : null}
    </DomainPage>
  );
}

function BackupsSettings() {
  const { backupTab } = useParams();
  const navigate = useNavigate();
  const tab = backupTab === "import" ? "import" : "backups";
  return (
    <>
      <SubtabNav
        ariaLabel={t("Backups & import sections")}
        tabs={[...BACKUP_TABS]}
        active={tab}
        onSelect={(key) => navigate(`/maintenance/backups/${key}`)}
      />
      <BackupsAndImport tab={tab} />
    </>
  );
}

export function ClusterPage() {
  return <ClusterOverview />;
}
