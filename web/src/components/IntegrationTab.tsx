import { Badge, Switch } from "@braedonsaunders/appkit-ui";
import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { IntegrationMark } from "./integration-brands";
import { t } from "../i18n";

/** Shared account workspace; feature choices remain at the linked destination. */
export function IntegrationTab({
  id,
  name,
  description,
  logo,
  enabled,
  ready = true,
  statusLabel,
  statusVariant,
  onToggle,
  toggleHelp,
  attribution,
  disabled,
  test,
  href,
  usage,
  current,
  children,
}: {
  id: string;
  name: string;
  description?: string;
  logo?: ReactNode;
  enabled: boolean;
  ready?: boolean;
  statusLabel?: string;
  statusVariant?: "secondary" | "success" | "warning" | "destructive";
  onToggle?: (on: boolean) => void;
  disabled?: boolean;
  toggleHelp?: string;
  /** The credit the provider's terms require. */
  attribution?: ReactNode;
  test?: ReactNode;
  href?: string;
  usage?: string;
  current?: boolean;
  children: ReactNode;
}) {
  return (
    <div className="space-y-5">
      <header className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-3 rounded-xl border border-border bg-surface p-5 sm:gap-4">
        <div className="flex size-14 shrink-0 items-center justify-center rounded-xl bg-bg-subtle">
          {logo ?? <IntegrationMark id={id} />}
        </div>
        <div className="min-w-0 flex-1 space-y-1.5">
          <h2 className="text-lg font-semibold text-fg">{name}</h2>
          {description?.trim() ? (
            <p className="text-sm wrap-anywhere text-fg-muted">{description}</p>
          ) : null}
          <Badge
            variant={statusVariant ?? (!enabled ? "secondary" : ready ? "success" : "warning")}
          >
            {!enabled ? t("Off") : (statusLabel ?? (ready ? t("Connected") : t("Needs a key")))}
          </Badge>
          {toggleHelp ? <p className="text-xs text-fg-muted">{toggleHelp}</p> : null}
          {attribution}
        </div>
        <div className="contents sm:flex sm:items-center sm:gap-3">
          {test ? <div className="col-span-full row-start-2 justify-self-end">{test}</div> : null}
          {onToggle && (
            <Switch
              className="col-start-3 row-start-1"
              aria-label={t("{app} account enabled", { app: name })}
              checked={enabled}
              disabled={disabled}
              onChange={(e) => onToggle(e.currentTarget.checked)}
            />
          )}
        </div>
      </header>
      <div className="space-y-4">{children}</div>
      {href && usage ? (
        <div className="flex flex-wrap items-center gap-2 text-sm text-fg-muted">
          <Link to={href} className="text-primary hover:underline">
            {usage}
          </Link>
          {current !== undefined && (
            <Badge variant={current ? "success" : "secondary"}>
              {current ? t("Current source") : t("Not selected")}
            </Badge>
          )}
        </div>
      ) : null}
    </div>
  );
}
