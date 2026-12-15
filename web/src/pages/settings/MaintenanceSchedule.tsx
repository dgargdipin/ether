import { Button, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { ConfigSection } from "../../components/ConfigSection";
import { SettingsRow } from "../../components/SettingsRow";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import { formatDateTime } from "../../lib/format";
import { MAINTENANCE_WINDOW } from "./schema";

export function MaintenanceSchedule() {
  const status = useAsync(api.maintenanceStatus, []);
  return (
    <>
      <ConfigSection
        configKey="updates"
        endpoint="updates"
        groups={MAINTENANCE_WINDOW}
        label={t("Maintenance window")}
        onSaved={() => void status.reload()}
      />
      <MaintenanceTasks status={status} />
    </>
  );
}

export function DatabaseMaintenanceTask() {
  const status = useAsync(api.maintenanceStatus, []);
  return <MaintenanceTasks status={status} databaseOnly />;
}

function MaintenanceTasks({
  status,
  databaseOnly = false,
}: {
  status: ReturnType<typeof useAsync<Awaited<ReturnType<typeof api.maintenanceStatus>>>>;
  databaseOnly?: boolean;
}) {
  const [busy, setBusy] = useState(false);
  useInterval(() => void status.reload(), 5000);

  async function run(id: string) {
    setBusy(true);
    try {
      const result = await api.runMaintenance(id, false);
      if (result.confirmationRequired) {
        if (!window.confirm(t("Someone is streaming. Run this task anyway?"))) return;
        await api.runMaintenance(id, true);
      }
      toast.success(t("Maintenance task queued"));
      await status.reload();
    } catch (error) {
      toast.error((error as Error).message);
    } finally {
      setBusy(false);
    }
  }

  const names: Record<string, string> = {
    retention: t("Remove expired data"),
    database: t("Check and optimize database"),
    "media-cache": t("Clean up cached media"),
    collections: t("Refresh collections"),
    catalogue: t("Refresh catalogue metadata"),
    backup: t("Back up server"),
    vault: t("Compact credential storage"),
    ratings: t("Fill in missing ratings"),
    recommendations: t("Train recommendations"),
    "plugin-updates": t("Plugin updates"),
  };
  const tasks = status.data?.tasks.filter((task) => (task.id === "database") === databaseOnly);
  if (databaseOnly && !tasks?.length) return null;
  return (
    <SettingsSection title={t("Maintenance tasks")}>
      {status.error ? <ErrorPanel error={status.error} onRetry={status.reload} /> : null}
      {status.data?.canRun === false ? (
        <p className="px-4 py-3 text-sm text-fg-muted">
          {t("Open Maintenance on the cluster leader to run a task now.")}
        </p>
      ) : null}
      {tasks?.map((task) => (
        <SettingsRow
          key={task.id}
          className="py-2"
          title={names[task.id] ?? task.id}
          description={
            <>
              <span className="block">
                {t("Last run: {time}", {
                  time: task.lastRun ? formatDateTime(task.lastRun) : t("Never"),
                })}
              </span>
              <span className="block">
                {task.running
                  ? t("Running…")
                  : task.nextRun
                    ? t("Next run: {time}", { time: formatDateTime(task.nextRun) })
                    : t("Schedule off")}
              </span>
              {task.failure ? <span className="block text-danger">{task.failure}</span> : null}
            </>
          }
          control={
            <Button
              size="sm"
              variant="outline"
              disabled={
                busy || !status.data?.canRun || status.data.tasks.some((row) => row.running)
              }
              onClick={() => void run(task.id)}
            >
              {t("Run now")}
            </Button>
          }
        />
      ))}
    </SettingsSection>
  );
}
