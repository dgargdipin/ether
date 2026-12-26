import { cn } from "@braedonsaunders/appkit-ui";
import { useEffect, useRef, useState } from "react";
import art from "../lib/brand-art.json";
import {
  ContinuumAssembly,
  SPLASH_GLOW_END_MS,
  type ContinuumAssemblyHandle,
} from "./ContinuumAssembly";

type Motion = "static" | "loop";
const SPLASH_FADE_MS = 300;
const MAX_SPLASH_DWELL_MS = 2000;

function MarkArt() {
  return (
    <g transform="translate(16 16)" fill="none" strokeLinecap="round" strokeLinejoin="round">
      {art.mark.map((p) => (
        <path
          key={p.d}
          d={p.d}
          pathLength={1}
          strokeWidth={p.width}
          className={cn(
            "ether-trace",
            p.color === "accent" ? "ether-accent" : "ether-ink",
            p.pulse && "ether-signal",
          )}
        />
      ))}
    </g>
  );
}

/** Continuum: one geometry source for the app, README SVGs and platform icons. */
export function EtherMark({
  size = 28,
  className,
  motion = "static",
}: {
  size?: number;
  className?: string;
  motion?: Motion;
}) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="16 16 96 96"
      aria-hidden
      className={cn("ether-logo shrink-0", className)}
      data-motion={motion}
    >
      <MarkArt />
    </svg>
  );
}

export function EtherLogo({
  className,
  motion = "static",
  label = "Ether",
}: {
  className?: string;
  motion?: Motion;
  label?: string;
}) {
  return (
    <svg
      viewBox="0 0 510 128"
      role="img"
      aria-label={label}
      className={cn("ether-logo block h-auto w-32", className)}
      data-motion={motion}
    >
      <MarkArt />
      <g
        transform="translate(142 23) scale(1.32)"
        fill="none"
        strokeWidth={7}
        strokeLinecap="round"
        strokeLinejoin="round"
      >
        {art.word.map((p) => (
          <path
            key={p.x}
            transform={`translate(${p.x} 0)`}
            d={p.d}
            pathLength={1}
            className="ether-trace ether-ink"
          />
        ))}
      </g>
    </svg>
  );
}

export function Brand() {
  return (
    <span className="flex min-w-0 flex-col gap-1">
      <EtherLogo className="w-[116px]" />
    </span>
  );
}

/** Root-only reveal: wait for bootstrap and the entrance, then retire until reload. */
export function BrandSplash({ ready }: { ready: boolean }) {
  const [phase, setPhase] = useState<"visible" | "fading" | "gone">("visible");
  const shownAt = useRef(performance.now());
  const glowEndsAt = useRef(shownAt.current + SPLASH_GLOW_END_MS);
  const assemblyRef = useRef<ContinuumAssemblyHandle>(null);

  const gone = phase === "gone";
  useEffect(() => {
    if (gone) return;
    const assembly = assemblyRef.current;
    if (!assembly) return;
    if (typeof Element.prototype.animate !== "function") {
      assembly.settle();
      return;
    }

    // Allow for React's first effect to start after the overlay is mounted,
    // while still honoring the previous splash's deadline.
    glowEndsAt.current = Math.min(
      performance.now() + SPLASH_GLOW_END_MS,
      shownAt.current + MAX_SPLASH_DWELL_MS,
    );
    const animations = assembly.play();
    return () => {
      for (const animation of animations) animation.cancel();
    };
  }, [gone]);

  useEffect(() => {
    if (!ready) return;
    let finish: ReturnType<typeof setTimeout> | undefined;
    const start = setTimeout(
      () => {
        setPhase("fading");
        finish = setTimeout(() => setPhase("gone"), SPLASH_FADE_MS);
      },
      Math.max(0, glowEndsAt.current - performance.now()),
    );
    return () => {
      clearTimeout(start);
      clearTimeout(finish);
    };
  }, [ready]);

  if (gone) return null;
  return (
    <div
      className={cn("ether-splash", phase === "fading" && "ether-splash-fading")}
      style={{ transitionDuration: `${SPLASH_FADE_MS}ms` }}
      aria-hidden
      data-brand-splash
    >
      <div className="ether-ready-atmosphere pointer-events-none absolute inset-0" />
      <ContinuumAssembly ref={assemblyRef} splash />
    </div>
  );
}
