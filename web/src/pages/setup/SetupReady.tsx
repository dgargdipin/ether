import { Button } from "@braedonsaunders/appkit-ui";
import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  ContinuumAssembly,
  prefersReducedMotion,
  type ContinuumAssemblyHandle,
} from "../../components/ContinuumAssembly";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import type { EtherConfig } from "../../lib/types";
import { connectDevicePath } from "./connect-path";

export { connectDevicePath };

function enabledFrontendIds(cfg: EtherConfig | null): string[] {
  if (!cfg) return [];
  if (cfg.frontends) {
    return Object.entries(cfg.frontends)
      .filter(([, entry]) => Boolean(entry?.enabled))
      .map(([id]) => id);
  }
  return cfg.setupComplete || cfg.plex?.claimed ? ["plex"] : [];
}

interface SetupReadyProps {
  initialConfig?: EtherConfig | null;
  metadataAvailable?: boolean;
}

function SetupReadyInner({ initialConfig = null, metadataAvailable }: SetupReadyProps) {
  const nav = useNavigate();
  const reducedMotion = useMemo(() => prefersReducedMotion(), []);
  const [cfg, setCfg] = useState<EtherConfig | null>(initialConfig);
  const [settled, setSettled] = useState<boolean>(reducedMotion);

  useEffect(() => {
    if (initialConfig) {
      setCfg(initialConfig);
      return;
    }
    void api
      .getConfig()
      .then(setCfg)
      .catch(() => {});
  }, [initialConfig]);

  const assemblyRef = useRef<ContinuumAssemblyHandle>(null);
  const titleRef = useRef<HTMLHeadingElement | null>(null);
  const subtitleRef = useRef<HTMLParagraphElement | null>(null);
  const ctaRef = useRef<HTMLDivElement | null>(null);
  const pillsRef = useRef<HTMLDivElement | null>(null);
  const skipBtnRef = useRef<HTMLButtonElement | null>(null);
  const animationsRef = useRef<Animation[]>([]);
  const timersRef = useRef<number[]>([]);

  const clearScheduled = useCallback(() => {
    for (const id of timersRef.current) {
      window.clearTimeout(id);
    }
    timersRef.current = [];
  }, []);

  const applySettledStyles = useCallback((cancelRunning: boolean) => {
    if (cancelRunning) {
      for (const anim of animationsRef.current) {
        try {
          anim.cancel();
        } catch {
          // Ignore cancellation errors on detached nodes.
        }
      }
      animationsRef.current = [];
    }

    assemblyRef.current?.settle();
    for (const node of [titleRef.current, subtitleRef.current, ctaRef.current, pillsRef.current]) {
      if (node) {
        node.style.opacity = "1";
        node.style.transform = "translate3d(0, 0, 0)";
      }
    }
  }, []);

  const skipToSettled = useCallback(() => {
    clearScheduled();
    applySettledStyles(true);
    setSettled(true);
  }, [applySettledStyles, clearScheduled]);

  useEffect(() => {
    if (reducedMotion) {
      applySettledStyles(true);
      setSettled(true);
      return;
    }

    const canAnimate =
      typeof Element !== "undefined" && typeof Element.prototype.animate === "function";

    if (!canAnimate) {
      applySettledStyles(true);
      const fallbackTimer = window.setTimeout(() => setSettled(true), 60);
      timersRef.current.push(fallbackTimer);
      return clearScheduled;
    }

    const createdAnimations = assemblyRef.current?.play() ?? [];

    // Drive the welcome copy and actions on the same continuous WAAPI timeline
    // so no React state re-render or CSS class flip happens during the glow peak.
    const revealItems: { el: HTMLElement | null; delay: number }[] = [
      { el: titleRef.current, delay: 1920 },
      { el: subtitleRef.current, delay: 1990 },
      { el: ctaRef.current, delay: 2070 },
      { el: pillsRef.current, delay: 2150 },
    ];
    for (const item of revealItems) {
      if (!item.el) continue;
      item.el.style.opacity = "1";
      item.el.style.transform = "translate3d(0, 0, 0)";
      createdAnimations.push(
        item.el.animate(
          [
            { opacity: 0, transform: "translate3d(0, 10px, 0)", offset: 0 },
            { opacity: 1, transform: "translate3d(0, 0, 0)", offset: 1 },
          ],
          {
            delay: item.delay,
            duration: 620,
            easing: "cubic-bezier(0.16, 1, 0.3, 1)",
            fill: "both",
          },
        ),
      );
    }

    if (skipBtnRef.current) {
      createdAnimations.push(
        skipBtnRef.current.animate(
          [
            { opacity: 1, offset: 0 },
            { opacity: 1, offset: 0.78 },
            { opacity: 0, offset: 1 },
          ],
          {
            delay: 0,
            duration: 2100,
            easing: "ease-out",
            fill: "both",
          },
        ),
      );
    }

    animationsRef.current = createdAnimations;

    // Mark the scene settled once the unified WAAPI timeline has finished,
    // without cancelling or snapping any animations.
    const settleTimer = window.setTimeout(() => {
      setSettled(true);
    }, 2780);
    timersRef.current.push(settleTimer);

    return () => {
      clearScheduled();
      for (const anim of createdAnimations) {
        try {
          anim.cancel();
        } catch {
          // Ignore cleanup errors.
        }
      }
    };
  }, [applySettledStyles, clearScheduled, reducedMotion]);

  // Keep settled stroke colors in sync if the user toggles the theme while on the ready screen.
  useEffect(() => {
    if (!settled || typeof MutationObserver === "undefined" || typeof document === "undefined") {
      return;
    }
    const observer = new MutationObserver(() => {
      applySettledStyles(false);
    });
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["class"],
    });
    return () => observer.disconnect();
  }, [applySettledStyles, settled]);

  useEffect(() => {
    if (settled) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        skipToSettled();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [settled, skipToSettled]);

  const leaveTo = useCallback(
    (destination: string) => {
      clearScheduled();
      nav(destination);
    },
    [clearScheduled, nav],
  );

  // Build contextual next-step pills underneath "Get started".
  const enabledFrontends = enabledFrontendIds(cfg);
  const plexEnabled = enabledFrontends.includes("plex");
  const plexClaimed = Boolean(cfg?.plex?.claimed || cfg?.plex?.token);
  const debridOn = (cfg?.debrid?.providers ?? []).some(
    (p) => p.enabled && p.apiKey.trim().length > 0,
  );
  const usenetOn = (cfg?.usenet?.providers ?? []).some(
    (p) => p.enabled && p.host.trim().length > 0,
  );
  const anyApp = enabledFrontends.length > 0;
  const hasMetadata =
    metadataAvailable ??
    Boolean(
      (!cfg?.catalog?.tmdbDisabled && cfg?.catalog?.tmdbKey?.trim()) ||
      cfg?.catalog?.tvdbKey?.trim() ||
      (!cfg?.catalog?.tvdbDisabled && cfg?.catalog?.tvdbBuiltIn),
    );

  const pills: { label: string; to: string }[] = [
    { label: t("Add local files"), to: "/libraries?new=folder" },
  ];
  if (!hasMetadata) {
    pills.push({ label: t("Add a metadata source"), to: "/services/overview" });
  }
  if (!debridOn && !usenetOn) {
    pills.push({ label: t("Add a streaming source"), to: "/sources" });
  }
  if (plexEnabled && !plexClaimed) {
    pills.push({ label: t("Connect Plex"), to: "/apps/plex/account" });
  }
  if (anyApp) {
    pills.push({ label: t("Connect a device"), to: connectDevicePath(cfg?.frontends) });
  }
  pills.push({ label: t("Add viewers"), to: "/viewers" });
  const defaultProfile = cfg?.quality?.default?.trim() || "4K";
  pills.push({
    label: t("Playback quality: {profile} at home · change", { profile: defaultProfile }),
    to: "/releases/rules",
  });

  return (
    <section
      aria-label={t("Ether is ready")}
      data-ready-state={settled ? "settled" : "animating"}
      onClick={!settled ? skipToSettled : undefined}
      className={`ether-ready-stage relative isolate -mx-4 -my-5 flex min-h-[calc(100dvh-3.5rem)] w-[calc(100%+2rem)] flex-1 flex-col items-center justify-center overflow-hidden px-6 py-12 select-none sm:-mx-6 sm:-my-6 sm:w-[calc(100%+3rem)] lg:-mx-10 lg:w-[calc(100%+5rem)] ${
        !settled ? "cursor-pointer" : ""
      }`}
    >
      {/* Subtle atmospheric radial glow across the canvas */}
      <div
        aria-hidden="true"
        className="ether-ready-atmosphere pointer-events-none absolute inset-0"
      />

      <div className="relative z-10 flex w-full max-w-lg flex-col items-center text-center">
        <ContinuumAssembly ref={assemblyRef} />

        {/* Welcome typography, explanatory sentence, primary action, and secondary pills.
            Driven on the same single WAAPI timeline so no React re-render interrupts the glow. */}
        <div className="mt-8 flex flex-col items-center">
          <h1
            ref={titleRef}
            className="ether-ready-title text-2xl font-semibold tracking-tight text-fg sm:text-3xl"
          >
            {t("Ether is ready")}
          </h1>

          <p
            ref={subtitleRef}
            className="ether-ready-subtitle mt-2.5 max-w-md text-sm leading-relaxed text-fg-muted"
          >
            {t("Your settings are saved and Ether is running. Pick a next step below.")}
          </p>

          <div ref={ctaRef} className="ether-ready-cta mt-6">
            <Button
              size="lg"
              className="min-w-48 px-8"
              onClick={(e) => {
                e.stopPropagation();
                leaveTo("/");
              }}
            >
              {t("Get started")}
            </Button>
          </div>

          {pills.length > 0 && (
            <div
              ref={pillsRef}
              className="ether-ready-pills mt-5 flex flex-wrap items-center justify-center gap-2"
            >
              {pills.map((pill) => (
                <button
                  key={`${pill.to}-${pill.label}`}
                  type="button"
                  onClick={(e) => {
                    e.stopPropagation();
                    leaveTo(pill.to);
                  }}
                  className="rounded-full border border-border/80 bg-surface/60 px-3.5 py-1.5 text-xs font-medium text-fg-muted backdrop-blur-xs transition hover:border-border hover:bg-raised/70 hover:text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-accent max-md:min-h-10"
                >
                  {pill.label}
                </button>
              ))}
            </div>
          )}
        </div>
      </div>

      {/* Subtle Skip affordance anchored near the bottom edge while the ribbon convergence plays */}
      {!settled && (
        <button
          ref={skipBtnRef}
          type="button"
          onClick={(e) => {
            e.stopPropagation();
            skipToSettled();
          }}
          className="absolute bottom-7 left-1/2 z-20 -translate-x-1/2 rounded-full px-3 py-1 text-xs font-medium text-fg-subtle transition hover:text-fg-muted focus:outline-none focus-visible:ring-2 focus-visible:ring-accent max-md:min-h-10"
        >
          {t("Skip")}
        </button>
      )}
    </section>
  );
}

export const SetupReady = memo(SetupReadyInner);
