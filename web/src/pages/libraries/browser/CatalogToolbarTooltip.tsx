import { Button, Tooltip } from "@braedonsaunders/appkit-ui";
import type { ComponentProps, ReactNode } from "react";
import type { CatalogToolbarCollapsible } from "./useCatalogToolbarFit";

export function CatalogToolbarTooltip({
  label,
  className = "",
  children,
}: {
  label: string;
  className?: string;
  children: ReactNode;
}) {
  return (
    <Tooltip content={label} className={`top-full bottom-auto mt-2 mb-0 ${className}`}>
      {children}
    </Tooltip>
  );
}

export function CatalogToolbarAction({
  collapse,
  label,
  icon,
  children,
  className = "",
  ...buttonProps
}: ComponentProps<typeof Button> & {
  collapse: CatalogToolbarCollapsible;
  label: string;
  icon: ReactNode;
}) {
  return (
    <CatalogToolbarTooltip label={label} className="catalog-compact-tooltip">
      <Button
        size="sm"
        {...buttonProps}
        aria-label={label}
        data-catalog-collapse={collapse}
        className={`catalog-adaptive-action ${className}`}
      >
        <span className="catalog-action-label" aria-hidden>
          <span>{children}</span>
        </span>
        <span className="catalog-action-icon" aria-hidden>
          <span>{icon}</span>
        </span>
      </Button>
    </CatalogToolbarTooltip>
  );
}
