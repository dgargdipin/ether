import { cn } from "@braedonsaunders/appkit-ui";
import { Film, RotateCcw } from "lucide-react";
import {
  createContext,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Artwork } from "../../../components/Artwork";
import { t } from "../../../i18n";
import { API_BASE, ApiError, apiFetch, consoleImage } from "../../../lib/api";
import type { MediuxSetCard } from "../../../lib/mediux";

const MAX_ACTIVE_THUMBNAILS = 4;
// The small rendition should never delay the full image for a slow drive or CDN.
const PLACEHOLDER_BUDGET_MS = 350;
type Task = () => Promise<void>;

function createThumbnailQueue() {
  let active = 0;
  const waiting = new Set<Task>();
  function run() {
    while (active < MAX_ACTIVE_THUMBNAILS && waiting.size > 0) {
      const task = waiting.values().next().value!;
      waiting.delete(task);
      active++;
      void task().finally(() => {
        active--;
        run();
      });
    }
  }
  return (task: Task) => {
    waiting.add(task);
    run();
    return () => waiting.delete(task);
  };
}

const ThumbnailQueue = createContext<ReturnType<typeof createThumbnailQueue> | null>(null);

export function MediuxThumbnailScope({ children }: { children: ReactNode }) {
  const queue = useMemo(createThumbnailQueue, []);
  return <ThumbnailQueue.Provider value={queue}>{children}</ThumbnailQueue.Provider>;
}

type ThumbnailProps = {
  src: string;
  identity: string;
  alt: string;
  className: string;
  compact?: boolean;
  onMissing?: () => void;
  placeholderSrc?: string;
  describeSrc?: string;
  onDescribe?: (representative: MediuxThumbnailDescriptor) => void;
  requireCreator?: boolean;
};

/** Asset identity outlives the short-lived preview URL that authorizes a fetch. */
export function MediuxThumbnail({ src, alt, className, ...props }: ThumbnailProps) {
  if (src.startsWith("data:"))
    return <Artwork src={src} alt={alt} className={className} imgClassName="object-contain" />;
  return <FetchedThumbnail src={src} alt={alt} className={className} {...props} />;
}

async function imageBlob(src: string, signal: AbortSignal) {
  const blob = await (await consoleImage(src, signal)).blob();
  if (!blob.type.startsWith("image/")) throw new Error("Invalid thumbnail content type");
  return blob;
}

type ThumbImage = { identity: string; url: string };
export type MediuxThumbnailDescriptor = {
  imageUrl: string;
  placeholderUrl?: string;
  creatorUsername?: string;
  artworkId?: string;
  counts?: MediuxSetCard["counts"];
};

function FetchedThumbnail({
  src,
  identity,
  alt,
  className,
  compact,
  onMissing,
  placeholderSrc,
  describeSrc,
  onDescribe,
  requireCreator,
}: ThumbnailProps) {
  const queue = useContext(ThumbnailQueue);
  const holder = useRef<HTMLDivElement>(null);
  const cachedRepresentative = useRef<{ src: string; value: MediuxThumbnailDescriptor } | null>(
    null,
  );
  const request = useRef({
    src,
    placeholderSrc,
    describeSrc,
    onMissing,
    onDescribe,
    requireCreator,
  });
  request.current = { src, placeholderSrc, describeSrc, onMissing, onDescribe, requireCreator };
  const [visible, setVisible] = useState(false);
  const [attempt, retry] = useState(0);
  const [loaded, setLoaded] = useState<ThumbImage>();
  const [placeholder, setPlaceholder] = useState<ThumbImage>();
  const [failure, setFailure] = useState<{ identity: string; attempt: number }>();
  const failed = failure?.identity === identity && failure.attempt === attempt;
  const image = loaded?.identity === identity ? loaded : undefined;
  const interim = placeholder?.identity === identity ? placeholder : undefined;

  useEffect(() => {
    if (typeof IntersectionObserver === "undefined") {
      setVisible(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) =>
      setVisible(Boolean(entry?.isIntersecting)),
    );
    if (holder.current) observer.observe(holder.current);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (!visible || !queue || failed || image) return;
    const ctl = new AbortController();
    const dequeue = queue(async () => {
      const { src, placeholderSrc, describeSrc, requireCreator } = request.current;
      try {
        let representative: MediuxThumbnailDescriptor | undefined;
        if (describeSrc) {
          representative =
            cachedRepresentative.current?.src === describeSrc
              ? cachedRepresentative.current.value
              : await apiFetch<MediuxThumbnailDescriptor>(
                  describeSrc.startsWith(API_BASE + "/")
                    ? describeSrc.slice(API_BASE.length)
                    : describeSrc,
                  { signal: ctl.signal },
                );
          if (ctl.signal.aborted) return;
          cachedRepresentative.current = { src: describeSrc, value: representative };
        }
        if (requireCreator && !representative?.creatorUsername) {
          request.current.onMissing?.();
          return;
        }
        if (representative) request.current.onDescribe?.(representative);
        const preview = representative?.placeholderUrl ?? placeholderSrc;
        if (preview) {
          try {
            const signal = AbortSignal.any([
              ctl.signal,
              AbortSignal.timeout(PLACEHOLDER_BUDGET_MS),
            ]);
            const blob = await imageBlob(preview, signal);
            if (!signal.aborted) setPlaceholder({ identity, url: URL.createObjectURL(blob) });
          } catch {
            // The final rendition is still usable when the placeholder is unavailable.
          }
        }
        if (ctl.signal.aborted) return;
        const blob = await imageBlob(representative?.imageUrl ?? src, ctl.signal);
        if (!ctl.signal.aborted) setLoaded({ identity, url: URL.createObjectURL(blob) });
      } catch (error) {
        if (ctl.signal.aborted) return;
        if (error instanceof ApiError && error.status === 404 && request.current.onMissing) {
          request.current.onMissing();
        } else {
          setFailure({ identity, attempt });
        }
      }
    });
    return () => {
      ctl.abort();
      dequeue();
    };
  }, [visible, queue, identity, failed, image, attempt]);

  useEffect(() => {
    return () => {
      if (loaded) URL.revokeObjectURL(loaded.url);
    };
  }, [loaded]);

  useEffect(() => {
    return () => {
      if (placeholder) URL.revokeObjectURL(placeholder.url);
    };
  }, [placeholder]);

  return (
    <div ref={holder} className={cn("relative overflow-hidden bg-bg-subtle", className)}>
      {interim ? (
        <img
          src={interim.url}
          alt=""
          aria-hidden="true"
          draggable={false}
          className="absolute inset-0 size-full object-contain"
          onError={() => setPlaceholder(undefined)}
        />
      ) : !image ? (
        <div className="absolute inset-0 grid place-items-center" aria-hidden="true">
          <Film size={18} className="text-fg-subtle" />
        </div>
      ) : null}
      {image ? (
        <img
          src={image.url}
          alt={alt}
          className="relative size-full object-contain"
          draggable={false}
          onLoad={() => setPlaceholder(undefined)}
          onError={() => {
            setLoaded(undefined);
            setFailure({ identity, attempt });
          }}
        />
      ) : null}
      {failed ? (
        <button
          type="button"
          className={cn(
            "absolute z-10 rounded border border-border bg-surface text-xs text-fg focus-visible:ring-2 focus-visible:ring-ring",
            compact ? "inset-0 grid place-items-center" : "bottom-1 left-1 px-1.5 py-0.5",
          )}
          onClick={() => retry((n) => n + 1)}
        >
          {compact ? <RotateCcw size={12} aria-hidden="true" /> : null}
          <span className={compact ? "sr-only" : undefined}>{t("Retry")}</span>
          <span className="sr-only"> {alt}</span>
        </button>
      ) : null}
    </div>
  );
}
