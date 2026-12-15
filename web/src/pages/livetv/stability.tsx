import { cn } from "@braedonsaunders/appkit-ui";
import { Scale, ShieldCheck, Zap } from "lucide-react";
import { t } from "../../i18n";
import type { Stability } from "./model";

/** The stability presets, in the order owners choose between them. */
export const STABILITY: {
  value: Stability;
  title: () => string;
  body: () => string;
  icon: typeof Zap;
}[] = [
  {
    value: "fastest",
    title: () => t("Fastest"),
    body: () =>
      t("Closest to live. When the provider hiccups you may see a brief reconnecting screen."),
    icon: Zap,
  },
  {
    value: "balanced",
    title: () => t("Balanced"),
    body: () =>
      t(
        "Keeps a few seconds of the channel in hand whenever the provider allows, so most hiccups pass unnoticed.",
      ),
    icon: Scale,
  },
  {
    value: "rocksolid",
    title: () => t("Rock solid"),
    body: () =>
      t(
        "Keeps the most in hand and smooths every channel it can, so even longer outages ride through. Uses more of this server's processing power.",
      ),
    icon: ShieldCheck,
  },
];

export function stabilityTitle(value: Stability): string {
  return (STABILITY.find((s) => s.value === value) ?? STABILITY[1]!).title();
}

/** The server-wide stability choice; each channel can override it. */
export function StabilityPanel({
  value,
  onChange,
  disabled,
}: {
  value: Stability;
  onChange: (value: Stability) => void;
  disabled: boolean;
}) {
  return (
    <section className="space-y-3 rounded-xl border border-border bg-surface p-4">
      <h2 className="text-sm font-semibold">{t("Stream stability")}</h2>
      <p className="text-sm text-fg-muted">
        {t(
          "How much of each channel Ether keeps in hand, so provider hiccups don't reach the TV. Channels can choose their own.",
        )}{" "}
        {t("Applies the next time a channel starts.")}
      </p>
      <div role="radiogroup" aria-label={t("Stream stability")} className="grid gap-2">
        {STABILITY.map((item) => {
          const selected = value === item.value;
          const Icon = item.icon;
          return (
            <button
              key={item.value}
              type="button"
              role="radio"
              aria-checked={selected}
              disabled={disabled}
              onClick={() => onChange(item.value)}
              className={cn(
                "flex flex-col items-start gap-1.5 rounded-xl border p-3 text-left transition-colors",
                "focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/50",
                selected
                  ? "border-primary bg-primary/5"
                  : "border-border bg-surface hover:border-border-strong",
              )}
            >
              <span className="flex items-center gap-2">
                <Icon
                  size={16}
                  aria-hidden="true"
                  className={selected ? "text-primary" : "text-fg-muted"}
                />
                <span className="text-sm font-medium text-fg">{item.title()}</span>
                {item.value === "balanced" ? (
                  <span className="text-xs text-fg-muted">{t("Recommended")}</span>
                ) : null}
              </span>
              <span className="text-xs text-fg-muted">{item.body()}</span>
            </button>
          );
        })}
      </div>
    </section>
  );
}
