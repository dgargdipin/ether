import { useState } from "react";
import { useApp } from "../../app-context";
import { ConfigSection } from "../../components/ConfigSection";
import { Drawer } from "../../components/Drawer";
import { HealthPill, useServerVerdict } from "../../components/HealthPill";
import { SaveBarHost } from "../../components/SaveBar";
import { StatusDot } from "../../components/status";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { SPIKE } from "../settings/schema";
import { ServerProtection } from "../settings/ServerProtection";

/**
 * The always-on watchers in one line above the problem list: overall server
 * health (its detail drawer), the crash watcher and the uptime heartbeat.
 */
export function ServerChecksStatus({
  onOpen,
  revision,
}: {
  onOpen: () => void;
  /** Bumps after the checks drawer saves, so the line re-reads. */
  revision: number;
}) {
  const { health } = useApp();
  const verdict = useServerVerdict();
  const watchers = useAsync(
    async (signal) => {
      const [notices, heartbeat] = await Promise.all([
        apiFetch<{ crashWatcher?: boolean }>("/notifications/", { signal }).catch(() => null),
        apiFetch<{ enabled: boolean }>("/notifications/heartbeat", { signal }).catch(() => null),
      ]);
      return { crash: notices?.crashWatcher, heartbeat: heartbeat?.enabled };
    },
    [revision],
  );
  const w = watchers.data;
  const chip = (on: boolean | undefined, onLabel: string, offLabel: string) => (
    <button
      type="button"
      onClick={onOpen}
      aria-haspopup="dialog"
      className="inline-flex items-center gap-1.5 rounded-full px-1.5 py-0.5 text-sm text-fg-muted transition-colors hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
    >
      <StatusDot level={on === undefined ? "unknown" : on ? "ok" : "off"} className="size-2" />
      {on ? onLabel : offLabel}
    </button>
  );
  return (
    <div
      role="status"
      aria-label={t("Server checks")}
      className="flex flex-wrap items-center gap-x-3 gap-y-1.5"
    >
      <HealthPill
        items={health}
        verdict={{ ...verdict, label: t("Services: {status}", { status: verdict.label }) }}
        label={() => t("Server health: {status}", { status: verdict.label })}
      />
      {w ? (
        <>
          {chip(w.crash, t("Crash watcher on"), t("Crash watcher unavailable"))}
          {chip(w.heartbeat, t("Uptime heartbeat on"), t("Uptime heartbeat off"))}
        </>
      ) : null}
    </div>
  );
}

/** Crash watcher, uptime heartbeat and local test files: what was Maintenance › Health. */
export function ServerChecksDrawer({ open, onClose }: { open: boolean; onClose: () => void }) {
  const [footer, setFooter] = useState<HTMLDivElement | null>(null);
  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={t("Server checks")}
      size="lg"
      footer={<div className="w-full" ref={setFooter} />}
    >
      <SaveBarHost drawerFooter={{ target: footer, onClose }}>
        <div className="space-y-4">
          <ServerProtection />
          <ConfigSection
            configKey="spike"
            endpoint="spike"
            groups={SPIKE}
            label={t("Server checks")}
          />
        </div>
      </SaveBarHost>
    </Drawer>
  );
}
