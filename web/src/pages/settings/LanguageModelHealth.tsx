import { t } from "../../i18n";
import { formatDateTime } from "../../lib/format";
import type { EtherConfig, LLMHealth } from "../../lib/types";

export function languageModelStatus(
  config: EtherConfig["llm"] | undefined,
  health: LLMHealth | undefined,
  unavailable: boolean,
) {
  if (!config?.enabled) return { label: t("Off"), variant: "secondary" } as const;
  if (!config.builtIn && !config.model?.trim())
    return { label: t("Needs a model"), variant: "warning" } as const;
  if (!health || !health.configured) {
    return {
      label: unavailable ? t("Status unavailable") : t("No calls yet"),
      variant: "secondary",
    } as const;
  }
  if (health.consecutiveFailures >= 3)
    return { label: t("Calls failing"), variant: "destructive" } as const;
  if (health.consecutiveFailures > 0)
    return { label: t("Last call failed"), variant: "warning" } as const;
  if (health.lastSuccessAt) return { label: t("Working"), variant: "success" } as const;
  return { label: t("No calls yet"), variant: "secondary" } as const;
}

function errorLabel(reason: string | undefined) {
  switch (reason) {
    case "access_denied":
      return t("The provider denied access.");
    case "rate_limited":
      return t("The provider received too many requests.");
    case "not_found":
      return t("The provider could not find the model or address.");
    case "timeout":
      return t("The model took too long to answer.");
    case "truncated":
      return t("The model's reply was cut short.");
    case "tools_unsupported":
      return t("This model can't use tools.");
    case "unavailable":
      return t("The provider is unavailable.");
    default:
      return reason ? t("The model could not answer.") : t("None");
  }
}

export function LanguageModelHealth({ health }: { health: LLMHealth }) {
  const successAt = health.lastSuccessAt;
  return (
    <section className="space-y-3 rounded-xl border border-border bg-surface px-5 py-4">
      <h3 className="text-sm font-semibold text-fg">{t("Model health")}</h3>
      <dl className="grid gap-x-6 gap-y-3 text-sm sm:grid-cols-[1fr_2fr_1fr]">
        <div>
          <dt className="text-fg-muted">{t("Last success")}</dt>
          <dd className="mt-1 text-fg">
            {successAt ? <time dateTime={successAt}>{formatDateTime(successAt)}</time> : t("Never")}
          </dd>
        </div>
        <div>
          <dt className="text-fg-muted">{t("Last error")}</dt>
          <dd className="mt-1 text-fg">{errorLabel(health.lastError)}</dd>
        </div>
        <div>
          <dt className="text-fg-muted">{t("Failed calls in a row")}</dt>
          <dd className="mt-1 text-fg tabular-nums">{health.consecutiveFailures}</dd>
        </div>
      </dl>
    </section>
  );
}
