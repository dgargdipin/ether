import { useLayoutEffect, useState, type CSSProperties, type RefObject } from "react";

/** Place a floating list on the side with more room when it cannot fit below. */
export function useAnchoredPanel(
  anchor: RefObject<HTMLElement | null>,
  open: boolean,
  preferredWidth: number,
  preferredHeight: number,
  align: "start" | "end" = "start",
): CSSProperties | undefined {
  const [style, setStyle] = useState<CSSProperties>();
  useLayoutEffect(() => {
    if (!open) return;
    const update = () => {
      const rect = anchor.current?.getBoundingClientRect();
      if (!rect) return;
      const edge = 8;
      const gap = 4;
      const width = Math.min(Math.max(rect.width, preferredWidth), window.innerWidth - 2 * edge);
      const below = window.innerHeight - rect.bottom - gap - edge;
      const above = rect.top - gap - edge;
      const flip = below < preferredHeight && above > below;
      const left = align === "end" ? rect.right - width : rect.left;
      setStyle({
        position: "fixed",
        left: Math.max(edge, Math.min(left, window.innerWidth - width - edge)),
        width,
        ...(flip ? { bottom: window.innerHeight - rect.top + gap } : { top: rect.bottom + gap }),
        maxHeight: Math.max(0, Math.min(preferredHeight, flip ? above : below)),
      });
    };
    update();
    window.addEventListener("scroll", update, true);
    window.addEventListener("resize", update);
    return () => {
      window.removeEventListener("scroll", update, true);
      window.removeEventListener("resize", update);
    };
  }, [anchor, open, preferredWidth, preferredHeight, align]);
  return open ? style : undefined;
}
