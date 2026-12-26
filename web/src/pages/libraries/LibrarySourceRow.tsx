import { Input } from "@braedonsaunders/appkit-ui";
import { Check, ChevronRight } from "lucide-react";
import { useId, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { t } from "../../i18n";
import { textOf } from "../../lib/extend";
import { iptvSourceCounts, iptvStatusLabel, sourceOwner } from "./CatalogueSources";
import type { CatalogueSource } from "./api";

export function LibrarySourceRow({
  icon,
  title,
  description,
  actions,
  hint,
  muted,
  ...control
}: {
  icon: ReactNode;
  title: ReactNode;
  description: ReactNode;
  actions?: ReactNode;
  hint?: string;
  muted?: boolean;
} & (
  | { to: string; onClick: () => void }
  | { onClick: () => void; disabled?: boolean; current?: boolean }
)) {
  const descriptionId = useId();
  const disabled = "disabled" in control && control.disabled;
  const current = "current" in control && control.current;
  // Stretch the primary control across the row while keeping secondary controls independent.
  const props = {
    className: `block max-w-full break-words text-left font-medium focus-visible:outline-none after:absolute after:inset-0 after:z-10 after:rounded-xl focus-visible:after:ring-2 focus-visible:after:ring-ring/50 ${
      disabled ? "" : "cursor-pointer"
    }`,
    "aria-describedby": description ? descriptionId : undefined,
    onClick: control.onClick,
  };
  const label = <span className={muted ? "opacity-50" : undefined}>{title}</span>;

  return (
    <div
      className={`relative isolate flex w-full items-center gap-3 rounded-xl border p-4 text-left ${
        disabled ? "" : "hover:bg-surface-hover"
      } ${current ? "border-primary bg-surface-hover" : "border-border"} ${disabled && muted === undefined ? "opacity-50" : ""}`}
      title={hint}
    >
      <span
        className={`grid size-5 shrink-0 place-items-center ${muted ? "opacity-50" : ""}`}
        aria-hidden
      >
        {icon}
      </span>
      <div className="min-w-0 flex-1">
        {"to" in control ? (
          <Link {...props} to={control.to}>
            {label}
          </Link>
        ) : (
          <button
            {...props}
            type="button"
            disabled={disabled}
            aria-current={current ? "true" : undefined}
          >
            {label}
          </button>
        )}
        {description ? (
          <span id={descriptionId} className="block break-words text-sm text-fg-muted">
            {description}
          </span>
        ) : null}
      </div>
      {actions ? (
        <div className="relative z-20 shrink-0">{actions}</div>
      ) : current ? (
        <Check size={16} className="shrink-0 text-primary" aria-hidden />
      ) : (
        <ChevronRight size={16} className="shrink-0 text-fg-muted" aria-hidden />
      )}
    </div>
  );
}

export function pickerDescription(source: CatalogueSource, mediaType?: string) {
  switch (source.id) {
    case "tmdb-movies":
      return t("Every movie on TMDB");
    case "tmdb-tv":
      return t("Every show on TMDB");
    case "manual":
      return t("Titles you add yourself");
    case "stevenlu":
      return t("A public list of movies people are talking about");
  }
  if (source.group === "builtin" && source.enabled === false) return t("Manage in Integrations");
  if (source.group === "collection") return t("Choose a collection");
  if (source.group === "arr") return source.mediaTypes[0] === "show" ? t("TV shows") : t("Movies");
  if (source.group === "iptv") {
    return iptvSourceCounts(source, mediaType)
      ? iptvStatusLabel(source, mediaType)
      : t("Movies and TV shows");
  }
  return textOf(source.descriptor?.hint) || sourceOwner(source);
}

export function LibrarySourcePicker({
  heading,
  search,
  onSearch,
  children,
}: {
  heading?: string;
  search: string;
  onSearch: (value: string) => void;
  children: ReactNode;
}) {
  return (
    <div className="space-y-4">
      {heading ? <p className="font-medium">{heading}</p> : null}
      <Input
        aria-label={t("Search sources")}
        placeholder={t("Search sources")}
        value={search}
        onChange={(event) => onSearch(event.target.value)}
      />
      {children}
    </div>
  );
}
