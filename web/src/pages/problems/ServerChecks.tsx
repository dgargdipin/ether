import { useState } from "react";
import { ConfigSection } from "../../components/ConfigSection";
import { Drawer } from "../../components/Drawer";
import { SaveBarHost } from "../../components/SaveBar";
import { t } from "../../i18n";
import { SPIKE } from "../settings/schema";
import { ServerProtection } from "../settings/ServerProtection";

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
