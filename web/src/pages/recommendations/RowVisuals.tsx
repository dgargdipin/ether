// How a previewed row draws in the console: the same shapes apps draw
// (standard shelf, hero, wide, tiles, track list, round and square cards),
// plus the chips every row header and source entry carries.
import { Badge, cn } from "@braedonsaunders/appkit-ui";
import { Pin, Puzzle, Sparkles } from "lucide-react";
import { Artwork } from "../../components/Artwork";
import { PosterCard, PosterGrid, titleSubtitle } from "../../components/Poster";
import { t, tn } from "../../i18n";
import type { TitleCard } from "../../lib/contract";
import type { PlacementMode, PreviewRow, RowCard, RowStyle } from "../../lib/pages";

export function previewCountReason(row: PreviewRow): string | undefined {
  if (row.emptyReason === "personal") return t("Each viewer’s own — fills in per person");
  if (row.emptyReason === "home-overlap" && row.emptyCount != null) {
    return t("Home already shows every title in this row ({count}).", { count: row.emptyCount });
  }
  if (row.emptyReason === "minimum-size" && row.emptyCount != null && row.minimumCount != null) {
    return tn(
      row.emptyCount,
      "This row has {count} title and needs {minimum}. Give it a fixed spot to show it anyway.",
      "This row has {count} titles and needs {minimum}. Give it a fixed spot to show it anyway.",
      {
        count: row.emptyCount,
        minimum: row.minimumCount,
      },
    );
  }
}

export function placementLabel(mode: PlacementMode, position?: number): string {
  return mode === "pinned"
    ? t("Always #{position}", { position: position ?? 1 })
    : t("Ether picks");
}

export function episodeCaption(item: TitleCard): string | undefined {
  if (item.type !== "episode" || item.season == null || item.episode == null) return item.showTitle;
  const episode = t("S{season} E{episode}", { season: item.season, episode: item.episode });
  return [item.showTitle, episode].filter(Boolean).join(" · ");
}

function previewSubtitle(item: TitleCard) {
  return item.type === "episode" ? episodeCaption(item) : titleSubtitle(item);
}

export function PlacementChip({ mode, position }: { mode: PlacementMode; position?: number }) {
  if (mode === "hide") return null;
  return mode === "pinned" ? (
    <Badge variant="success" className="gap-1">
      <Pin size={11} />
      {placementLabel(mode, position)}
    </Badge>
  ) : (
    <Badge variant="secondary" className="gap-1">
      <Sparkles size={11} />
      {placementLabel(mode)}
    </Badge>
  );
}

export function KindChip({ collection }: { collection: boolean }) {
  return (
    <Badge variant="outline" className="font-normal">
      {collection ? t("Collection") : t("Built in")}
    </Badge>
  );
}

export function VelaOnlyChip() {
  return (
    <Badge variant="outline" className="gap-1 font-normal">
      <Puzzle size={11} /> {t("Only in Vela")}
    </Badge>
  );
}

/** A title's age rating on its card, "Unrated" when it has none. */
export function RatingBadge({ rating }: { rating?: string }) {
  return (
    <span
      className={cn(
        "rounded px-1 py-0.5 text-[10px] font-semibold",
        rating ? "bg-overlay/80 text-on-scrim" : "bg-warning/90 text-on-scrim",
      )}
    >
      {rating || t("Unrated")}
    </span>
  );
}

function SquareCard({
  item,
  round,
  showRating,
}: {
  item: TitleCard;
  round?: boolean;
  showRating?: boolean;
}) {
  return (
    <div className="w-28 shrink-0 sm:w-32">
      <div
        className={cn(
          "relative overflow-hidden shadow-sm ring-1 ring-border-subtle",
          item.networkTile
            ? "aspect-video rounded-md"
            : round
              ? "aspect-square rounded-full"
              : "aspect-square rounded-md",
        )}
      >
        <Artwork
          src={item.poster}
          alt={item.title}
          title={item.title}
          className="size-full"
          imgClassName={item.networkTile ? "object-contain p-[12%]" : undefined}
        />
        {showRating ? (
          <span
            className={cn(
              "absolute",
              round ? "inset-x-0 bottom-2 text-center" : "left-1.5 top-1.5",
            )}
          >
            <RatingBadge rating={item.contentRating} />
          </span>
        ) : null}
      </div>
      <p className={cn("mt-1.5 truncate text-xs font-medium text-fg", round && "text-center")}>
        {item.title}
      </p>
    </div>
  );
}

function WideCard({
  item,
  hero,
  showRating,
}: {
  item: TitleCard;
  hero?: boolean;
  showRating?: boolean;
}) {
  return (
    <div
      className={cn(
        "shrink-0",
        hero
          ? "w-[min(20rem,calc(100vw-3rem))] sm:w-[26rem]"
          : "w-[min(14rem,calc(100vw-4rem))] sm:w-64",
      )}
    >
      <div className="relative aspect-video overflow-hidden rounded-lg shadow-sm ring-1 ring-border-subtle">
        <Artwork
          src={item.networkTile ? item.poster : item.backdrop}
          fallbackSrc={item.networkTile ? undefined : item.poster}
          imgClassName={item.networkTile ? "object-contain p-[12%]" : undefined}
          alt={item.title}
          title={item.title}
          className="size-full"
        />
        {showRating ? (
          <span className="absolute left-1.5 top-1.5">
            <RatingBadge rating={item.contentRating} />
          </span>
        ) : null}
        {hero ? (
          <div className="absolute inset-x-0 bottom-0 bg-gradient-to-t from-overlay/80 to-transparent px-3 pb-2 pt-8">
            <p className="truncate text-sm font-semibold text-on-scrim">{item.title}</p>
          </div>
        ) : null}
      </div>
      {hero ? null : <p className="mt-1.5 truncate text-xs font-medium text-fg">{item.title}</p>}
    </div>
  );
}

function RatedPoster({
  item,
  showRating,
  rank,
}: {
  item: TitleCard;
  showRating: boolean;
  rank?: number;
}) {
  return (
    <div className={cn("relative shrink-0", item.networkTile ? "w-36 sm:w-44" : "w-28 sm:w-32")}>
      {rank ? (
        <span className="absolute -left-1 -top-1 z-10 grid size-6 place-items-center rounded-full bg-primary text-xs font-bold text-primary-fg shadow">
          {rank}
        </span>
      ) : null}
      <PosterCard
        item={item}
        subtitle={previewSubtitle(item)}
        badge={showRating ? <RatingBadge rating={item.contentRating} /> : undefined}
      />
    </div>
  );
}

/** The titles of one previewed row, drawn in the row's look. */
export function RowBody({
  row,
  showRating,
  style,
  card,
  numbered,
  pluginName,
}: {
  row: Pick<PreviewRow, "items" | "present" | "ghost"> & { kind?: string };
  showRating: boolean;
  style?: RowStyle;
  card?: RowCard;
  numbered?: boolean;
  pluginName?: string;
}) {
  const items = row.items ?? [];
  const layout = style || row.present.layout || "standard";
  const shape = card || row.present.card || "";
  const ranked = numbered ?? row.present.numbered ?? false;
  if (row.present.surface) {
    return (
      <div className="flex items-center gap-3 rounded-xl border border-dashed border-border bg-bg-subtle/60 px-4 py-5 text-sm text-fg-muted">
        <Puzzle size={18} />
        <span>
          {t("Drawn by {plugin} in Vela", {
            plugin: pluginName || row.present.surface.pluginName || row.present.surface.plugin,
          })}
        </span>
      </div>
    );
  }
  if (items.length === 0) {
    return (
      <p className="rounded-xl border border-dashed border-border px-4 py-4 text-sm text-fg-muted">
        {row.ghost
          ? t("Not showing at this moment.")
          : t("Nothing to show for this viewer right now.")}
      </p>
    );
  }
  if (layout === "tracks") {
    return (
      <div className="overflow-hidden rounded-xl border border-border">
        {items.slice(0, 5).map((it, i) => (
          <div
            key={it.key}
            className="flex items-center gap-3 border-b border-border-subtle px-3 py-2 text-sm last:border-0"
          >
            <span className="w-4 text-right tabular-nums text-fg-subtle">{i + 1}</span>
            <Artwork
              src={it.poster}
              alt=""
              title={it.title}
              className={cn("shrink-0 rounded", it.networkTile ? "aspect-video w-14" : "size-8")}
              imgClassName={it.networkTile ? "object-contain p-[12%]" : undefined}
            />
            <span className="min-w-0 flex-1 truncate font-medium text-fg">{it.title}</span>
            {showRating ? <RatingBadge rating={it.contentRating} /> : null}
            {it.year ? <span className="tabular-nums text-fg-muted">{it.year}</span> : null}
          </div>
        ))}
      </div>
    );
  }
  if (layout === "tiles") {
    return (
      <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
        {items.slice(0, 6).map((it) => (
          <div
            key={it.key}
            className="flex items-center gap-2 overflow-hidden rounded-md bg-surface ring-1 ring-border-subtle"
          >
            <Artwork
              src={it.poster}
              alt=""
              title={it.title}
              className={cn("shrink-0", it.networkTile ? "aspect-video w-[4.75rem]" : "size-11")}
              imgClassName={it.networkTile ? "object-contain p-[12%]" : undefined}
            />
            <span className="min-w-0 flex-1 truncate text-xs font-semibold text-fg">
              {it.title}
            </span>
            {showRating ? (
              <span className="mr-1.5 shrink-0">
                <RatingBadge rating={it.contentRating} />
              </span>
            ) : null}
          </div>
        ))}
      </div>
    );
  }
  return (
    <ul className="shelf flex gap-3 overflow-x-auto pb-1" aria-label={t("Titles")}>
      {items.map((it, i) => (
        <li key={it.key}>
          {layout === "hero" ? (
            <WideCard item={it} hero showRating={showRating} />
          ) : layout === "wide" || shape === "landscape" ? (
            <WideCard item={it} showRating={showRating} />
          ) : shape === "square" || shape === "round" ? (
            <SquareCard item={it} round={shape === "round"} showRating={showRating} />
          ) : (
            <RatedPoster
              item={it}
              showRating={showRating}
              rank={ranked && i < 10 ? i + 1 : undefined}
            />
          )}
        </li>
      ))}
    </ul>
  );
}

function RankBadge({ rank }: { rank: number }) {
  return (
    <span className="grid size-6 place-items-center rounded-full bg-primary text-xs font-bold text-primary-fg shadow">
      {rank}
    </span>
  );
}

/**
 * Every title of one previewed row as a grid, in the row's card shape: the
 * row drawer's Content tab. Shelves scroll sideways on the page; here the
 * whole row is visible at once.
 */
export function RowGrid({
  row,
  style,
  card,
  numbered,
  pluginName,
  showRating = false,
}: {
  row: Pick<PreviewRow, "items" | "present" | "ghost"> & { kind?: string };
  /** Every card shows its age rating ("Unrated" when it has none). */
  showRating?: boolean;
  style?: RowStyle;
  card?: RowCard;
  numbered?: boolean;
  pluginName?: string;
}) {
  const items = row.items ?? [];
  const layout = style || row.present.layout || "standard";
  const shape = card || row.present.card || "";
  const ranked = numbered ?? row.present.numbered ?? false;
  if (row.present.surface || items.length === 0) {
    return <RowBody row={row} showRating={false} pluginName={pluginName} />;
  }
  if (layout === "tracks" || layout === "tiles") {
    return (
      <div className="overflow-hidden rounded-xl border border-border">
        {items.map((it, i) => (
          <div
            key={`${it.key}-${i}`}
            className="flex items-center gap-3 border-b border-border-subtle px-3 py-2 text-sm last:border-0"
          >
            <span className="w-5 text-right tabular-nums text-fg-subtle">{i + 1}</span>
            <Artwork
              src={it.poster}
              alt=""
              title={it.title}
              className={cn("shrink-0 rounded", it.networkTile ? "aspect-video w-16" : "size-9")}
              imgClassName={it.networkTile ? "object-contain p-[12%]" : undefined}
            />
            <span className="min-w-0 flex-1 truncate font-medium text-fg">{it.title}</span>
            {showRating ? <RatingBadge rating={it.contentRating} /> : null}
            {it.year ? <span className="tabular-nums text-fg-muted">{it.year}</span> : null}
          </div>
        ))}
      </div>
    );
  }
  if (
    layout === "hero" ||
    layout === "wide" ||
    shape === "landscape" ||
    (!shape && (row.kind === "continue" || row.kind === "up-next"))
  ) {
    return (
      <ul className="grid grid-cols-2 gap-x-2 gap-y-4 sm:grid-cols-[repeat(auto-fill,minmax(11rem,1fr))] sm:gap-x-3">
        {items.map((it, i) => (
          <li key={`${it.key}-${i}`} className="min-w-0">
            <div className="relative aspect-video overflow-hidden rounded-lg shadow-sm ring-1 ring-border-subtle">
              <Artwork
                src={it.networkTile ? it.poster : it.backdrop}
                fallbackSrc={it.networkTile ? undefined : it.poster}
                imgClassName={it.networkTile ? "object-contain p-[12%]" : undefined}
                alt={it.title}
                title={it.title}
                className="size-full"
              />
              {ranked && i < 10 ? (
                <span className="absolute left-1.5 top-1.5">
                  <RankBadge rank={i + 1} />
                </span>
              ) : null}
              {showRating ? (
                <span className="absolute right-1.5 top-1.5">
                  <RatingBadge rating={it.contentRating} />
                </span>
              ) : null}
            </div>
            <p className="mt-1.5 truncate text-xs font-medium text-fg">{it.title}</p>
            {episodeCaption(it) ? (
              <p className="truncate text-xs text-fg-muted">{episodeCaption(it)}</p>
            ) : null}
          </li>
        ))}
      </ul>
    );
  }
  if (shape === "square" || shape === "round") {
    return (
      <ul className="grid grid-cols-3 gap-x-2 gap-y-4 sm:grid-cols-[repeat(auto-fill,minmax(7rem,1fr))] sm:gap-x-3">
        {items.map((it, i) => (
          <li key={`${it.key}-${i}`} className="min-w-0">
            <div
              className={cn(
                "overflow-hidden shadow-sm ring-1 ring-border-subtle",
                it.networkTile
                  ? "aspect-video rounded-md"
                  : shape === "round"
                    ? "aspect-square rounded-full"
                    : "aspect-square rounded-md",
              )}
            >
              <Artwork
                src={it.poster}
                alt={it.title}
                title={it.title}
                className="size-full"
                imgClassName={it.networkTile ? "object-contain p-[12%]" : undefined}
              />
            </div>
            {showRating ? (
              <p className={cn("mt-1", shape === "round" && "text-center")}>
                <RatingBadge rating={it.contentRating} />
              </p>
            ) : null}
            <p
              className={cn(
                "mt-1.5 truncate text-xs font-medium text-fg",
                shape === "round" && "text-center",
              )}
            >
              {it.title}
            </p>
          </li>
        ))}
      </ul>
    );
  }
  return (
    <PosterGrid
      className={cn(
        "gap-x-2 sm:gap-x-3",
        items.every((item) => item.networkTile)
          ? "grid-cols-2 sm:grid-cols-[repeat(auto-fill,minmax(11rem,1fr))]"
          : "grid-cols-3 sm:grid-cols-[repeat(auto-fill,minmax(7rem,1fr))]",
      )}
      items={items}
      subtitle={previewSubtitle}
      badge={
        ranked || showRating
          ? (it, i) => (
              <span className="flex items-center gap-1">
                {ranked && i < 10 ? <RankBadge rank={i + 1} /> : null}
                {showRating ? <RatingBadge rating={it.contentRating} /> : null}
              </span>
            )
          : undefined
      }
    />
  );
}

export function previewHiddenReason(row: PreviewRow): string | undefined {
  switch (row.hiddenCode) {
    case "only_fixed":
      return t("This page only shows rows you chose");
    case "not_enough_acclaimed":
      return t("There are no unwatched titles with high enough ratings for this row.");
    case "watched":
      return t("Already watched");
    case "restricted":
      return t("Hidden by this viewer’s limits");
    case "no_in_progress":
      return t("No next episodes are ready");
    case "duplicate":
      if (
        row.kind === "up-next" &&
        row.skippedTitles?.some((item) => item.reason === "earlier_row")
      ) {
        return t("These shows already appear in Continue Watching");
      }
  }
  return row.hiddenReason ? t(row.hiddenReason) : undefined;
}
