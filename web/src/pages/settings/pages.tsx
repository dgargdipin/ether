import { Button, Input, SettingsSection, buttonVariants, toast } from "@braedonsaunders/appkit-ui";
import { Search } from "lucide-react";
import { useCallback, useState } from "react";
import { Link, Navigate, useNavigate, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { ConfigSection } from "../../components/ConfigSection";
import { DomainPage, useRouteTab } from "../../components/layout";
import { RestartButton } from "../../components/RestartDrawer";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { ServerAddressPanel, type HubFrontendInfo } from "../apps/ConnectionHub";
import { DatabaseSettings } from "./Database";
import { MaintenanceSchedule } from "./MaintenanceSchedule";
import { Backups } from "./Backups";
import { ClusterOverview, useClustered } from "./Cluster";
import { ConsolePortSection } from "./ConsolePortDrawer";
import { OwnerContactSection } from "./OwnerContactDrawer";
import { OutboundInternet } from "./OutboundInternet";
import { ConnectedServices, integrationTabs } from "./ConnectedServices";
import * as S from "./schema";
import type { FieldGroup } from "./SchemaForm";
import { buildCannotCheckUpdates, UpdatesStatusView, useUpdateStatus } from "./sections";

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
          .map((group) => (group.id === "node" ? { ...group, more: undefined } : group))}
        label={t("General")}
        afterGroup={(group) => (group.id === "identity" ? <GeneralServerAddress /> : null)}
        onSaved={() => void reloadBoot()}
      />
      <OwnerContactSection />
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

const STREAMING_INTEGRATIONS = localized(() => [{ key: "skipdb", label: t("SkipDB") }]);

const SKIP_DB: FieldGroup[] = localized(() => [
  {
    title: t("SkipDB"),
    fields: [
      { key: "skipDb", label: t("Look up SkipDB"), kind: "bool" },
      { key: "skipDbApiKey", label: t("Optional SkipDB key"), kind: "secret" },
    ],
  },
]);

export function ServicesPage() {
  const [enabledTabs, setTabs] = useState(() => integrationTabs({}));
  const tabs = [...enabledTabs, ...STREAMING_INTEGRATIONS];
  const [params] = useSearchParams();
  const [query, setQuery] = useState(() => params.get("search") ?? "");
  const tab = useRouteTab(tabs);
  return (
    <DomainPage
      title={t("Integrations")}
      base="/services"
      tabs={tabs}
      active={tab}
      actions={
        tab === "overview" ? (
          <div className="relative w-28 sm:w-60">
            <Search
              size={13}
              className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
              aria-hidden
            />
            <Input
              type="search"
              value={query}
              onChange={(event) => setQuery(event.currentTarget.value)}
              placeholder={t("Search integrations")}
              aria-label={t("Search integrations")}
              className="h-8 pl-7 text-sm"
            />
          </div>
        ) : undefined
      }
    >
      {tab === "skipdb" ? (
        <ConfigSection configKey="markers" groups={SKIP_DB} label={t("SkipDB")} />
      ) : null}
      <ConnectedServices tab={tab} onEnabled={setTabs} query={query} />
    </DomainPage>
  );
}

const MAINTENANCE_TABS = localized(
  () =>
    [
      { key: "schedule", label: t("Schedule") },
      { key: "backups", label: t("Backups") },
      { key: "database", label: t("Database") },
      { key: "updates", label: t("Updates") },
    ] as const,
);

function UpdatesTab() {
  const clustered = useClustered();
  const [savedRevision, setSavedRevision] = useState(0);
  const status = useUpdateStatus(savedRevision);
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
  // Until the status answers, nobody knows whether this build can check for
  // updates, so the switch waits rather than showing a saved "on" it may not
  // honour. A failed status leaves it as saved; the card above shows the error.
  const pending = status.data === undefined && !status.error;
  const cannotCheck = buildCannotCheckUpdates(status.data);
  const groups =
    pending || cannotCheck
      ? S.UPDATES.map((group) => ({
          ...group,
          fields: group.fields.map((field) =>
            field.key === "enabled" && field.kind === "bool"
              ? cannotCheck
                ? {
                    ...field,
                    disabled: true,
                    disabledValue: false,
                    help: t("Unavailable in this build."),
                  }
                : { ...field, disabled: true }
              : field,
          ),
        }))
      : S.UPDATES;
  return (
    <>
      <ConfigSection
        configKey="updates"
        endpoint="updates"
        groups={groups}
        label={t("Updates")}
        onSaved={() => setSavedRevision((revision) => revision + 1)}
        fieldHelp={(field, _response, draft) =>
          field.key === "autoUpdate" && draft.channel === "beta"
            ? t("Beta updates can install at any time, once nobody is watching.")
            : "help" in field
              ? field.help
              : undefined
        }
        before={() => (
          <UpdatesStatusView
            status={status}
            openAvailableNotes={openAvailableNotes}
            onCloseAvailableNotes={closeAvailableNotes}
          />
        )}
      />
      {clustered ? (
        <>
          <ConfigSection
            configKey="updates"
            endpoint="updates"
            groups={S.CLUSTER_UPDATES}
            label={t("Rolling updates")}
          />
          <ConfigSection
            configKey="database"
            endpoint="database"
            groups={S.CLUSTER_DATABASE_UPDATES}
            label={t("Database migrations")}
          />
        </>
      ) : null}
    </>
  );
}

export function MaintenancePage() {
  const { boot } = useApp();
  const admins = boot.admins;
  const tabs = MAINTENANCE_TABS.filter(
    (item) => item.key !== "updates" || boot.capabilities?.updates !== false,
  );
  const tab = useRouteTab(tabs);
  if (
    admins &&
    !admins.role.fullAccess &&
    !admins.role.permissions.some(
      (permission) => permission === "server.view" || permission === "server.manage",
    )
  ) {
    return (
      <Navigate
        to={admins.role.permissions.includes("logs.view") ? "/problems/audit-log" : "/"}
        replace
      />
    );
  }
  return (
    <DomainPage
      title={t("Maintenance")}
      actions={admins ? undefined : <RestartButton />}
      base="/maintenance"
      tabs={tabs}
      active={tab}
    >
      {tab === "schedule" ? <MaintenanceSchedule /> : null}
      {tab === "backups" ? <Backups /> : null}
      {tab === "database" ? <DatabaseSettings /> : null}
      {tab === "updates" ? <UpdatesTab /> : null}
    </DomainPage>
  );
}

export function ClusterPage() {
  return <ClusterOverview />;
}
