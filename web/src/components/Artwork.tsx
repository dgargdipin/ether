import { cn } from "@braedonsaunders/appkit-ui";
import { BookOpen, Film, Headphones, Music, Podcast } from "lucide-react";
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { t } from "../i18n";
import { consoleImage, consoleImageNeedsFetch } from "../lib/api";
import { initials } from "../lib/format";

/**
 * Artwork that loads lazily and works for remote owners too: images under
 * /ether/api need the owner token, which an <img> can't send, so when a
 * token is in use those are fetched with the header and shown from a blob.
 * Other providers go through the guarded Ether image cache.
 */
export function Artwork({
  src: preferredSrc,
  fallbackSrc,
  alt,
  title,
  className,
  imgClassName,
  eager,
  icon,
  mediaClass,
  onImageResponse,
  onCreatorCredit,
}: {
  src?: string | null;
  fallbackSrc?: string | null;
  alt: string;
  /** Text for the placeholder when there's no image (falls back to alt). */
  title?: string;
  className?: string;
  imgClassName?: string;
  eager?: boolean;
  icon?: React.ReactNode;
  mediaClass?: string;
  /**
   * Runs once when an authenticated image is fetched, before its blob is
   * shown. Only images that go through fetch() carry response headers; a plain
   * <img> never reports one. Keep it stable across renders.
   */
  onImageResponse?: (response: Response) => void;
  /** Places the verified creator credit with the surrounding artwork caption. */
  onCreatorCredit?: (credit: string | undefined) => void;
}) {
  const PlaceholderIcon =
    mediaClass === "book"
      ? BookOpen
      : mediaClass === "audiobook"
        ? Headphones
        : mediaClass === "music"
          ? Music
          : mediaClass === "podcast"
            ? Podcast
            : Film;
  const [failedPreferred, setFailedPreferred] = useState<string | null>(null);
  const src =
    !preferredSrc || (failedPreferred === preferredSrc && fallbackSrc) ? fallbackSrc : preferredSrc;
  // A manual artwork URL can be an upload or a MediUX application. Inspect the
  // image response so the credit and fit apply only to the bytes actually shown.
  const manualArtwork = Boolean(
    src &&
    /^\/ether\/api\/catalog\/title\/[^/]+\/manual-artwork\/(poster|backdrop|still|logo)(?:\?|$)/.test(
      src,
    ),
  );
  const needsFetch =
    manualArtwork ||
    consoleImageNeedsFetch(src) ||
    Boolean(src?.startsWith("/ether/api/") && onImageResponse);
  const [fetched, setFetched] = useState<{
    src: string;
    url: string;
    mediux: boolean;
    creator?: string;
  } | null>(null);
  // Load/fail state is keyed by URL so a new src never inherits the old state,
  // and an image that finished loading before React attached its handler
  // (cached or data: URLs) is still revealed.
  const [loadedSrc, setLoadedSrc] = useState<string | null>(null);
  const [failedSrc, setFailedSrc] = useState<string | null>(null);
  const holder = useRef<HTMLDivElement>(null);
  const fail = useCallback(() => {
    if (src && src === preferredSrc && fallbackSrc && fallbackSrc !== src) setFailedPreferred(src);
    else setFailedSrc(src ?? null);
  }, [src, preferredSrc, fallbackSrc]);

  useEffect(() => {
    if (!needsFetch || !src) return;
    let url: string | null = null;
    const ctl = new AbortController();
    const load = () => {
      consoleImage(src, ctl.signal)
        .then(async (response) => {
          if (ctl.signal.aborted) return;
          onImageResponse?.(response);
          const creator = manualArtwork
            ? response.headers.get("X-Ether-Mediux-Creator")?.trim()
            : undefined;
          const mediux =
            manualArtwork &&
            (Boolean(creator) || response.headers.get("X-Ether-Mediux-Artwork") === "1");
          const blob = await response.blob();
          if (ctl.signal.aborted) return;
          url = URL.createObjectURL(blob);
          setFetched({ src, url, mediux, creator });
        })
        .catch(() => {
          if (!ctl.signal.aborted) fail();
        });
    };
    const el = holder.current;
    let io: IntersectionObserver | null = null;
    if (eager || !el || typeof IntersectionObserver === "undefined") load();
    else {
      io = new IntersectionObserver(
        (entries) => {
          if (entries.some((e) => e.isIntersecting)) {
            io?.disconnect();
            load();
          }
        },
        { rootMargin: "300px" },
      );
      io.observe(el);
    }
    return () => {
      ctl.abort();
      io?.disconnect();
      if (url) URL.revokeObjectURL(url);
      setFetched(null);
    };
  }, [needsFetch, src, eager, onImageResponse, fail, manualArtwork]);

  const current = fetched?.src === src ? fetched : null;
  const shown = needsFetch ? current?.url : src;
  const failed = Boolean(src) && failedSrc === src;
  const credit =
    shown && !failed && current?.creator
      ? t("by {creator}", { creator: current.creator })
      : undefined;
  useLayoutEffect(() => {
    onCreatorCredit?.(credit);
  }, [onCreatorCredit, credit]);
  const inlineCredit = onCreatorCredit ? undefined : credit;
  // An empty label would still take a flex gap and push the icon off centre.
  const label = title ?? (alt ? initials(alt) : "");
  const imgRef = useCallback(
    (img: HTMLImageElement | null) => {
      if (img && shown && img.complete && img.naturalWidth > 0) setLoadedSrc(shown);
    },
    [shown],
  );

  return (
    <div
      ref={holder}
      className={cn(
        "relative overflow-hidden bg-bg-subtle",
        inlineCredit && "flex flex-col",
        className,
      )}
    >
      {shown && !failed ? (
        <img
          ref={imgRef}
          src={shown}
          alt={alt}
          loading={eager ? "eager" : "lazy"}
          decoding="async"
          draggable={false}
          data-loaded={loadedSrc === shown ? "true" : "false"}
          onLoad={() => setLoadedSrc(shown)}
          onError={fail}
          className={cn(
            "img-fade size-full object-cover",
            imgClassName,
            current?.mediux && "object-contain",
            inlineCredit && "min-h-0 flex-1",
          )}
        />
      ) : null}
      {inlineCredit ? (
        <span
          className="relative z-[1] shrink-0 truncate bg-bg-subtle px-1 py-0.5 text-center text-[10px] leading-tight text-fg-muted"
          title={inlineCredit}
        >
          {inlineCredit}
        </span>
      ) : null}
      {!shown || failed ? (
        <div
          className="absolute inset-0 grid place-items-center p-2 text-center"
          aria-hidden={Boolean(alt) || undefined}
        >
          <div className="flex flex-col items-center gap-1.5 text-fg-subtle">
            {icon ?? <PlaceholderIcon size={18} />}
            {label ? (
              <span className="line-clamp-3 text-xs font-medium text-fg-muted">{label}</span>
            ) : null}
          </div>
        </div>
      ) : null}
    </div>
  );
}
