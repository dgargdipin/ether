import { Server } from "lucide-react";
import { useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";

export function HeaderServerName({ name }: { name: string }) {
  const anchor = useRef<HTMLSpanElement>(null);
  const tooltip = useRef<HTMLSpanElement>(null);
  const [hovered, setHovered] = useState(false);
  const [focused, setFocused] = useState(false);
  const open = hovered || focused;

  useLayoutEffect(() => {
    const trigger = anchor.current;
    const label = tooltip.current;
    if (!open || !trigger || !label) return;
    const place = () => {
      const rect = trigger.getBoundingClientRect();
      const left = rect.left + (rect.width - label.offsetWidth) / 2;
      const lastLeft = document.documentElement.clientWidth - label.offsetWidth - 8;
      label.style.left = `${Math.max(8, Math.min(left, lastLeft))}px`;
      label.style.top = `${rect.bottom + 8}px`;
    };
    place();
    window.addEventListener("resize", place);
    const observer = new ResizeObserver(place);
    observer.observe(trigger);
    observer.observe(label);
    return () => {
      window.removeEventListener("resize", place);
      observer.disconnect();
    };
  }, [open]);

  return (
    <div className="ether-header-server min-w-14 max-w-56">
      <span
        ref={anchor}
        tabIndex={0}
        className="flex h-9 min-w-0 items-center gap-1.5 rounded-md px-2.5 text-sm text-fg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
        onMouseEnter={() => setHovered(true)}
        onMouseLeave={() => setHovered(false)}
        onFocus={() => setFocused(true)}
        onBlur={() => setFocused(false)}
        onKeyDown={(event) => {
          if (event.key !== "Escape") return;
          setHovered(false);
          setFocused(false);
        }}
      >
        <Server size={15} className="shrink-0" aria-hidden />
        <span className="min-w-0 truncate" dir="auto">
          {name}
        </span>
      </span>
      {open &&
        createPortal(
          <span
            ref={tooltip}
            role="tooltip"
            dir="auto"
            className="pointer-events-none fixed z-[60] w-max max-w-[calc(100vw_-_16px)] truncate rounded-md bg-fg px-2 py-1 text-xs font-medium text-bg shadow-md"
          >
            {name}
          </span>,
          document.body,
        )}
    </div>
  );
}
