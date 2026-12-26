import { Button, Input, cn } from "@braedonsaunders/appkit-ui";
import { Eye, Pencil } from "lucide-react";
import { useState, type ReactNode } from "react";
import { DragHandle, type DragHandleProps } from "../../components/Sortable";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { usenetProblem } from "../../lib/health";
import type { DebridKind, DebridKindInfo } from "../../lib/types";
import { addableKinds, debridBlurb, useDebridKinds } from "./debrid-kinds";
import { StremioMark, debridMark } from "./marks";

export { PluginSourceCards } from "./PluginSources";

/**
 * Fallback letters when no vendored mark exists.
 * Marks are stored locally (see assets/brands/PROVENANCE.md).
 */
export function sourceMonogram(name: string): string {
  const letters = name
    .trim()
    .split(/[\s-]+/)
    .slice(0, 2)
    .map((part) => part[0] ?? "")
    .join("")
    .toUpperCase();
  return letters || "?";
}

function SourceMark({
  name,
  logo,
  compact,
}: {
  name: string;
  logo?: ReactNode;
  compact?: boolean;
}) {
  return (
    <span
      aria-hidden
      className={
        compact
          ? "flex size-9 shrink-0 items-center justify-center overflow-hidden rounded-lg bg-bg-subtle text-sm font-semibold text-fg-muted sm:size-11"
          : "flex size-11 shrink-0 items-center justify-center overflow-hidden rounded-lg bg-bg-subtle text-sm font-semibold text-fg-muted"
      }
    >
      {logo ?? sourceMonogram(name)}
    </span>
  );
}

/** Plain-language reason a debrid account will not be used, or null when it is fine. */
export function debridFix(enabled: boolean, state: string | undefined): string | null {
  if (!enabled) return t("This account is off, so Ether skips it. Turn it on to use it.");
  switch (state) {
    case "auth_failed":
      return t("The API key was rejected. Open this account and paste a new key from the service.");
    case "backoff":
      return t(
        "The service asked Ether to wait. Other accounts are tried first, and this one retries on its own.",
      );
    default:
      return null;
  }
}

/** Plain-language reason a Usenet provider will not be used, or null when it is fine. */
export function usenetFix(enabled: boolean, state: unknown, lastError?: unknown): string | null {
  if (!enabled) return t("This provider is off, so Ether skips it. Turn it on to use it.");
  return usenetProblem(state, lastError);
}

/** One configured source: order, health and the next thing to do, edited from the card. */
export function SourceCard({
  name,
  position,
  description,
  meta,
  notice,
  problem,
  editLabel,
  fileLocked = false,
  onEdit,
  order,
  handle,
  logo,
  grouped = false,
  actions,
}: {
  name: string;
  /** 1-based place in the try order. */
  position?: number;
  grouped?: boolean;
  actions?: ReactNode;
  description?: ReactNode;
  meta?: ReactNode;
  notice?: string | null;
  problem?: string | null;
  editLabel: string;
  fileLocked?: boolean;
  onEdit: () => void;
  order?: ReactNode;
  handle?: DragHandleProps;
  /** Vendored brand mark. Omitted brands keep the monogram. */
  logo?: ReactNode;
}) {
  const hasDetails = Boolean(description || notice || problem);
  return (
    <article
      className={cn(
        "grid grid-cols-[auto_minmax(0,1fr)] items-start gap-x-2.5 gap-y-2 p-3.5 sm:grid-cols-[auto_minmax(0,1fr)_auto] sm:gap-x-3 sm:gap-y-1 sm:p-4",
        !grouped && "rounded-xl border border-border bg-surface",
      )}
    >
      <div className="col-start-1 row-start-1 flex shrink-0 items-center gap-2 sm:row-span-2">
        {handle ? (
          <DragHandle handle={handle} label={t("Drag to reorder {name}", { name })} />
        ) : null}
        <SourceMark name={name} logo={logo} compact />
      </div>
      <div className="col-start-2 row-start-1 flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 self-center">
        {position !== undefined ? (
          <span className="text-xs font-medium tabular-nums text-fg-subtle">{position}</span>
        ) : null}
        <h3 className="font-semibold text-fg">{name}</h3>
        {meta}
      </div>
      {hasDetails ? (
        <div className="col-span-full row-start-2 min-w-0 sm:col-span-1 sm:col-start-2">
          {description ? <div className="text-sm text-fg-muted">{description}</div> : null}
          {notice ? (
            <p
              className={description ? "mt-2 text-sm text-fg-muted" : "text-sm text-fg-muted"}
              role="status"
            >
              {notice}
            </p>
          ) : null}
          {problem ? (
            <p
              className={description || notice ? "mt-2 text-sm text-danger" : "text-sm text-danger"}
              role="status"
            >
              {problem}
            </p>
          ) : null}
        </div>
      ) : null}
      <div className="col-span-full flex flex-wrap items-center justify-end gap-1 border-t border-border/60 pt-2 sm:col-span-1 sm:col-start-3 sm:row-span-2 sm:row-start-1 sm:flex-nowrap sm:self-start sm:border-t-0 sm:pt-0">
        {order}
        <Button variant="outline" size="sm" onClick={onEdit} aria-label={editLabel}>
          {fileLocked ? <Eye size={13} /> : <Pencil size={13} />}
          <span>{fileLocked ? t("View") : t("Edit")}</span>
        </Button>
        {actions}
      </div>
    </article>
  );
}

export type GalleryChoice =
  | { type: "iptv"; kind: "xtream" | "playlist" | "guide" | "addon" }
  | { type: "debrid"; kind: DebridKind }
  | { type: "usenet" }
  | { type: "site" }
  | { type: "newznab" }
  | { type: "stremio" }
  | { type: "prowlarr" };

function GalleryButton({
  name,
  description,
  onClick,
  logo,
}: {
  name: string;
  description: string;
  onClick: () => void;
  logo?: ReactNode;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="flex h-full flex-col rounded-xl border border-border bg-surface p-4 text-left transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 sm:p-5"
    >
      <span className="flex items-start gap-3">
        <SourceMark name={name} logo={logo} />
        <span className="font-semibold text-fg">{name}</span>
      </span>
      <span className="mt-3 text-sm text-fg-muted">{description}</span>
    </button>
  );
}

function GalleryGroup({
  title,
  hint,
  children,
}: {
  title: string;
  hint?: string;
  children: ReactNode;
}) {
  return (
    <section aria-label={title} className="space-y-3">
      <div>
        <h3 className="text-sm font-semibold text-fg">{title}</h3>
        {hint ? <p className="text-sm text-fg-muted">{hint}</p> : null}
      </div>
      <div className="grid gap-3 sm:grid-cols-2">{children}</div>
    </section>
  );
}

interface GalleryItem {
  name: string;
  description: string;
  logo?: ReactNode;
  choice: GalleryChoice;
}

interface GallerySection {
  title: string;
  hint?: string;
  items: GalleryItem[];
}

function gallerySections(debridKinds: DebridKindInfo[]): GallerySection[] {
  return [
    {
      title: t("Debrid services"),
      hint: t(
        "These stream torrent releases. You also need a torrent indexer, site or Stremio addon.",
      ),
      items: addableKinds(debridKinds).map((info) => ({
        name: info.label,
        description: debridBlurb(info),
        logo: debridMark(info.kind) ?? undefined,
        choice: { type: "debrid", kind: info.kind },
      })),
    },
    {
      title: t("Usenet"),
      hint: t(
        "An NNTP account. Block accounts can be marked as backfill, used only when an article is missing elsewhere.",
      ),
      items: [
        {
          name: t("Usenet provider"),
          description: t(
            "Host, username and password from your Usenet plan. Ether tries providers in order.",
          ),
          choice: { type: "usenet" },
        },
      ],
    },
    {
      title: t("IPTV"),
      items: [
        {
          name: t("Xtream Codes login"),
          description: `${t("Live TV")} · ${t("Movies & shows index")}`,
          choice: { type: "iptv", kind: "xtream" },
        },
        {
          name: t("M3U playlist"),
          description: t("An M3U playlist, optionally with a guide."),
          choice: { type: "iptv", kind: "playlist" },
        },
        {
          name: t("Plugin source"),
          description: t("Live TV"),
          choice: { type: "iptv", kind: "addon" },
        },
        {
          name: t("Guide source"),
          description: t("XMLTV listings for any channel."),
          choice: { type: "iptv", kind: "guide" },
        },
      ],
    },
    {
      title: t("Where to search"),
      hint: t(
        "Ether searches these when someone presses Play. Limits from the service are followed automatically.",
      ),
      items: [
        {
          name: t("Tracker site"),
          description: t(
            "A site Ether already knows how to sign in to. Its settings come from the site's definition.",
          ),
          choice: { type: "site" },
        },
        {
          name: t("Newznab or Torznab"),
          description: t(
            "A search address and API key. Torznab results need a debrid account to play.",
          ),
          choice: { type: "newznab" },
        },
        {
          name: t("Stremio addon"),
          description: t(
            "An addon install link that returns torrents. Ether streams them through your debrid accounts.",
          ),
          logo: <StremioMark />,
          choice: { type: "stremio" },
        },
        {
          name: t("Prowlarr"),
          description: t("Copy the indexers a Prowlarr instance already manages."),
          choice: { type: "prowlarr" },
        },
      ],
    },
  ];
}

/** Pick what to add. Choosing one opens that record's drawer. */
export function AddSourceGallery({
  open,
  onClose,
  onPick,
}: {
  open: boolean;
  onClose: () => void;
  onPick: (choice: GalleryChoice) => void;
}) {
  const [query, setQuery] = useState("");
  const debridKinds = useDebridKinds();
  const q = query.trim().toLowerCase();
  const sections = gallerySections(debridKinds)
    .map((section) => ({
      ...section,
      items: q
        ? section.items.filter((item) =>
            `${item.name} ${item.description} ${section.title}`.toLowerCase().includes(q),
          )
        : section.items,
    }))
    .filter((section) => section.items.length > 0);
  return (
    <Drawer
      open={open}
      onClose={() => {
        setQuery("");
        onClose();
      }}
      title={t("Add a source")}

      size="lg"
    >
      <div className="space-y-6">
        <Input
          type="search"
          aria-label={t("Search sources")}
          placeholder={t("Search sources")}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          autoFocus
        />
        {sections.length === 0 ? (
          <p className="text-sm text-fg-muted">{t("No source matches your search.")}</p>
        ) : (
          sections.map((section) => (
            <GalleryGroup key={section.title} title={section.title} hint={section.hint}>
              {section.items.map((item) => (
                <GalleryButton
                  key={item.name}
                  name={item.name}
                  description={item.description}
                  logo={item.logo}
                  onClick={() => {
                    setQuery("");
                    onPick(item.choice);
                  }}
                />
              ))}
            </GalleryGroup>
          ))
        )}
      </div>
    </Drawer>
  );
}
