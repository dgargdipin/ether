import { Button, Input } from "@braedonsaunders/appkit-ui";
import { Search, X } from "lucide-react";
import type { ReactNode } from "react";
import { t } from "../../../i18n";

export function CatalogSearch({
  label,
  placeholder = label,
  value,
  onChange,
  onClear,
  onSubmit,
  action,
}: {
  label: string;
  placeholder?: string;
  value: string;
  onChange: (value: string) => void;
  onClear?: () => void;
  onSubmit?: () => void;
  action?: ReactNode;
}) {
  return (
    <form
      className="catalog-unified-search"
      onSubmit={(event) => {
        event.preventDefault();
        onSubmit?.();
      }}
    >
      <Search size={16} aria-hidden />
      <Input
        aria-label={label}
        maxLength={1000}
        placeholder={placeholder}
        value={value}
        onChange={(event) => onChange(event.target.value)}
      />
      {value ? (
        <Button
          type="button"
          size="icon"
          variant="ghost"
          aria-label={t("Clear search")}
          onClick={onClear ?? (() => onChange(""))}
        >
          <X size={14} />
        </Button>
      ) : null}
      {action}
    </form>
  );
}
