import { Button, cn } from "@braedonsaunders/appkit-ui";
import { X } from "lucide-react";
import type { ReactNode } from "react";
import { t } from "../../i18n";

export function StudioClose({
  label = t("Close"),
  disabled,
  onClick,
}: {
  label?: string;
  disabled?: boolean;
  onClick: () => void;
}) {
  return (
    <Button
      size="sm"
      variant="ghost"
      className="size-8 shrink-0 p-0"
      aria-label={label}
      title={label}
      disabled={disabled}
      onClick={onClick}
    >
      <X size={16} aria-hidden />
    </Button>
  );
}

export function StudioNotice({
  children,
  className,
  status,
  onDismiss,
}: {
  children: ReactNode;
  className?: string;
  status?: boolean;
  onDismiss: () => void;
}) {
  return (
    <div className={cn("flex items-start justify-between gap-2", className)}>
      <div
        role={status ? "status" : "alert"}
        className={cn("min-w-0 break-words py-1 text-sm", status ? "text-fg-muted" : "text-danger")}
      >
        {children}
      </div>
      <StudioClose label={t("Dismiss")} onClick={onDismiss} />
    </div>
  );
}
