import { AgentPanel, type AgentPanelProps } from "@braedonsaunders/appkit-ai/react";
import { t } from "../../i18n";
import { useLocale } from "../../i18n/react";

export default function EtherAgentPanel({ labels, ...props }: AgentPanelProps) {
  useLocale();
  return (
    <AgentPanel
      {...props}
      labels={{
        ...labels,
        workLimitNotice: t(
          "I paused here because this turn reached its work limit. Say continue and I'll pick up where I left off.",
        ),
      }}
    />
  );
}
