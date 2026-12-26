import { Artwork } from "../../components/Artwork";
import { t } from "../../i18n";
import type { TitleCard } from "../../lib/contract";
import { inferOverlaysEnabled, previewURL, type Overlays } from "./model";

export type PreviewMode = "single" | "compare" | "shelf" | "landscape";

export function PosterCanvas({
  title,
  neighbours,
  mode,
  settings,
  user,
  lang,
  nonce,
  scopeLibrary = "",
  scopeClient = "",
  onSelectTitle,
  aspect = "portrait",
}: {
  title: TitleCard;
  neighbours: TitleCard[];
  mode: PreviewMode;
  settings: Overlays;
  user: number | null;
  lang: string;
  nonce: number;
  scopeLibrary?: string;
  scopeClient?: string;
  onSelectTitle?: (card: TitleCard) => void;
  /** Landscape previews backdrops and episode title cards in every mode. */
  aspect?: "portrait" | "landscape";
}) {
  const active = inferOverlaysEnabled(settings);
  const scopeOpts = {
    library: scopeLibrary || undefined,
    client: scopeClient || undefined,
  };

  const poster = (
    item: TitleCard,
    label: string,
    opts: { original?: boolean; landscape?: boolean; clickable?: boolean; selected?: boolean } = {},
  ) => {
    if (aspect === "landscape") opts = { ...opts, landscape: true };
    const src = previewURL(
      opts.original ? { ...settings, enabled: false } : settings,
      item.key,
      user,
      lang,
      nonce,
      { ...scopeOpts, aspect: opts.landscape ? "landscape" : "portrait" },
    );
    const imgClass = opts.landscape
      ? "metadata-landscape-image rounded-lg bg-black shadow-2xl ring-1 ring-white/10"
      : `metadata-poster-image rounded-lg bg-black shadow-2xl ${
          opts.selected
            ? "ring-2 ring-primary ring-offset-2 ring-offset-bg"
            : "ring-1 ring-white/10"
        }`;
    const body = (
      <>
        <Artwork
          src={src}
          alt={t("{title} {label}", { title: item.title, label })}
          title={t("Artwork unavailable. Try another title.")}
          eager
          className={imgClass}
          imgClassName="object-contain"
        />
        <figcaption title={label}>{label}</figcaption>
      </>
    );
    if (opts.clickable && onSelectTitle && item.key !== title.key) {
      return (
        <figure
          className="metadata-poster metadata-poster-clickable"
          key={`${item.key}-${label}`}
          onClick={() => onSelectTitle(item)}
        >
          {body}
        </figure>
      );
    }
    return (
      <figure
        className={`metadata-poster ${opts.landscape ? "metadata-poster-landscape" : ""}`}
        key={`${item.key}-${label}`}
      >
        {body}
      </figure>
    );
  };

  const shelfItems = [title, ...neighbours.filter((n) => n.key !== title.key).slice(0, 5)];
  const shelfCols = shelfItems.length <= 3 ? shelfItems.length : 3;
  const gridStyle =
    mode === "compare"
      ? { gridTemplateColumns: "repeat(2, minmax(0, 1fr))" }
      : mode === "shelf"
        ? {
            gridTemplateColumns: `repeat(${shelfCols}, minmax(0, 1fr))`,
            gridTemplateRows:
              shelfItems.length > 3 ? "repeat(2, minmax(0, 1fr))" : "minmax(0, 1fr)",
          }
        : { gridTemplateColumns: "minmax(0, 1fr)" };

  return (
    <div className={`metadata-stage metadata-stage-${mode}`}>
      <div
        className={`metadata-poster-grid ${mode === "shelf" ? "is-shelf" : ""} ${mode === "landscape" ? "is-landscape" : ""}`}
        style={gridStyle}
      >
        {mode === "compare" ? (
          <>
            {poster(title, t("Original"), { original: true })}
            {poster(title, active ? t("Your design") : t("No overlays"))}
          </>
        ) : mode === "shelf" ? (
          shelfItems.map((item) =>
            poster(item, item.title, { clickable: true, selected: item.key === title.key }),
          )
        ) : mode === "landscape" ? (
          poster(
            title,
            title.type === "episode"
              ? t("Episode title card")
              : active
                ? t("16:9 landscape card")
                : t("Original backdrop"),
            {
              landscape: true,
            },
          )
        ) : (
          poster(title, active ? t("Your design") : t("Original artwork"))
        )}
      </div>
    </div>
  );
}
