import type { LoadPolicy, RetryConfig } from "hls.js";
import { Button, Input, Label } from "@braedonsaunders/appkit-ui";
import { Drawer } from "../../components/Drawer";
import { cn } from "@braedonsaunders/appkit-ui";
import { Loader2, Maximize2, RotateCcw, Volume2, VolumeX, X } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { t } from "../../i18n";
import { API_BASE, ApiError, errorMessage, sessionXhrSetup } from "../../lib/api";
import { formatBitrate } from "../../lib/format";
import { ChannelLogo } from "./ChannelLogo";
import { tv, type Channel, type PreviewSession } from "./model";

type Phase = "tuning" | "playing" | "error";
type HlsLike = {
  loadSource: (u: string) => void;
  attachMedia: (v: HTMLMediaElement) => void;
  destroy: () => void;
  on: (e: string, fn: (...args: unknown[]) => void) => void;
  levels?: { height?: number; bitrate?: number }[];
  currentLevel?: number;
};

/**
 * A floating mini player for testing a channel from its page: it tunes the
 * saved channel exactly like a Plex client would (same source selection and
 * failover), plays it with hls.js, and stops the session when closed.
 */
export function LivePreview({
  channel,
  viewer,
  onClose,
}: {
  channel: Channel;
  viewer?: string;
  onClose: () => void;
}) {
  const video = useRef<HTMLVideoElement>(null);
  const stopped = useRef<Promise<unknown>>(Promise.resolve());
  const [phase, setPhase] = useState<Phase>("tuning");
  const [error, setError] = useState("");
  const [session, setSession] = useState<PreviewSession | null>(null);
  const [muted, setMuted] = useState(false);
  const [quality, setQuality] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [pinDialog, setPINDialog] = useState<"create" | "enter">();
  const [pin, setPIN] = useState("");
  const [pinError, setPINError] = useState("");
  const nextPIN = useRef<{ pin: string; createPin: boolean } | undefined>(undefined);

  useEffect(() => {
    let hls: HlsLike | null = null;
    const previousStop = stopped.current;
    let tune: Promise<PreviewSession> | undefined;
    let live = true;
    setPhase("tuning");
    setError("");
    setQuality("");
    setSession(null);
    const el = video.current;
    const resetMedia = () => {
      if (!el) return;
      el.pause();
      el.removeAttribute("src");
      el.load();
    };
    resetMedia();
    const fail = (message: string) => {
      if (!live) return;
      setError(message);
      setPhase("error");
    };
    (async () => {
      try {
        await previousStop;
        if (!live) return;
        const hevc =
          typeof MediaSource !== "undefined" &&
          MediaSource.isTypeSupported('video/mp4; codecs="hvc1.1.6.L153.B0"');
        const hevc10 = hevc && MediaSource.isTypeSupported('video/mp4; codecs="hvc1.2.4.L153.B0"');
        const request = nextPIN.current;
        nextPIN.current = undefined;
        tune = tv.play(channel.id, viewer, hevc, hevc10, request);
        const s = await tune;
        if (!live) return;
        setSession(s);
        const { default: Hls } = await import("hls.js");
        const el = video.current;
        if (!live || !el) return;
        if (!Hls.isSupported()) {
          fail(t("This browser can't play HLS through Media Source Extensions."));
          return;
        }
        const deadline = performance.now() + 30_000;
        let manifestLoaded = false;
        const retry: RetryConfig = {
          maxNumRetry: 8,
          retryDelayMs: 1000,
          maxRetryDelayMs: 4000,
          shouldRetry: (_config, count, timeout, response) =>
            count < (manifestLoaded ? 3 : 8) &&
            (manifestLoaded || performance.now() < deadline) &&
            (timeout || response?.code === 502 || response?.code === 503),
        };
        const loadPolicy: LoadPolicy = {
          default: {
            maxTimeToFirstByteMs: 10_000,
            maxLoadTimeMs: 10_000,
            timeoutRetry: retry,
            errorRetry: retry,
          },
        };
        const h = new Hls({
          manifestLoadPolicy: loadPolicy,
          playlistLoadPolicy: loadPolicy,
          // Three target durations behind the edge (12s for shared output).
          liveSyncDurationCount: 3,
          // Wait for the 1+1+2 s opening segments before starting, so a cold
          // channel does not begin on a lone 1 s segment and stall.
          initialLiveManifestSize: 3,
          maxBufferLength: 24,
          maxMaxBufferLength: 24,
          backBufferLength: 8,
          // Never hands the session to a channel's own (cross-origin) media host.
          xhrSetup: sessionXhrSetup,
        }) as unknown as HlsLike;
        hls = h;
        h.on(Hls.Events.MANIFEST_PARSED, () => {
          manifestLoaded = true;
        });
        h.on(Hls.Events.ERROR, (...args: unknown[]) => {
          const data = args[1] as {
            fatal?: boolean;
            details?: string;
            response?: { code?: number };
          };
          if (data?.fatal)
            fail(
              (data.response?.code ?? 0) >= 400
                ? t("The stream returned HTTP {code}.", { code: data.response!.code! })
                : data.details
                  ? t("Playback stopped ({details}).", { details: data.details })
                  : t("Playback stopped (stream error)."),
            );
        });
        h.on(Hls.Events.LEVEL_SWITCHED, () => {
          const l = h.levels?.[h.currentLevel ?? 0];
          if (l)
            setQuality(
              [l.height ? `${l.height}p` : "", l.bitrate ? formatBitrate(l.bitrate) : ""]
                .filter(Boolean)
                .join(" · "),
            );
        });
        h.attachMedia(el);
        h.loadSource(`${API_BASE}/livetv/${s.playlist}`);
        el.play()?.catch(() => {
          // Autoplay with sound was refused; start muted instead.
          el.muted = true;
          setMuted(true);
          void el.play()?.catch(() => undefined);
        });
      } catch (e) {
        if (!live) return;
        if (e instanceof ApiError) {
          switch (e.code) {
            case "profile_pin_setup":
              if (viewer) {
                fail(t("This viewer needs to create a profile PIN."));
              } else {
                setPINDialog("create");
              }
              return;
            case "profile_pin_required":
            case "profile_pin_incorrect":
            case "profile_pin_rate_limit":
              setPINError(
                e.code === "profile_pin_incorrect"
                  ? t("That PIN is incorrect.")
                  : e.code === "profile_pin_rate_limit"
                    ? t("Too many attempts. Try again shortly.")
                    : "",
              );
              setPINDialog("enter");
              return;
          }
        }
        fail(errorMessage(e));
      }
    })();
    return () => {
      live = false;
      hls?.destroy();
      resetMedia();
      stopped.current = (async () => {
        await previousStop;
        const s = await tune;
        if (s) await tv.stopPreview(s.id);
      })().catch(() => undefined);
    };
  }, [channel.id, viewer, attempt]);

  // Stop the stream when the tab is closed, not only when React unmounts.
  useEffect(() => {
    const stop = () => {
      if (session) void tv.stopPreview(session.id).catch(() => undefined);
    };
    window.addEventListener("pagehide", stop);
    return () => window.removeEventListener("pagehide", stop);
  }, [session]);

  const toggleMute = useCallback(() => {
    const el = video.current;
    if (!el) return;
    el.muted = !el.muted;
    setMuted(el.muted);
  }, []);

  if (pinDialog) {
    const create = pinDialog === "create";
    const submit = () => {
      if (!/^\d{4,12}$/.test(pin)) return;
      nextPIN.current = { pin, createPin: create };
      setPIN("");
      setPINError("");
      setPINDialog(undefined);
      setAttempt((n) => n + 1);
    };
    return (
      <Drawer
        open
        title={create ? t("Create a profile PIN") : t("Enter your profile PIN")}
        description={channel.name}
        onClose={onClose}
        footer={
          <div className="flex justify-end gap-2">
            <Button variant="outline" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button disabled={!/^\d{4,12}$/.test(pin)} onClick={submit}>
              {create ? t("Create PIN and watch") : t("Unlock and watch")}
            </Button>
          </div>
        }
      >
        <form
          className="space-y-2"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          <Label htmlFor="live-profile-pin">{t("PIN")}</Label>
          <Input
            id="live-profile-pin"
            type="password"
            inputMode="numeric"
            placeholder={t("4 to 12 digits")}
            value={pin}
            onChange={(e) => setPIN(e.target.value)}
            maxLength={12}
            autoFocus
          />
          {pinError && (
            <p role="alert" className="text-danger">
              {pinError}
            </p>
          )}
        </form>
      </Drawer>
    );
  }

  return (
    <div
      role="dialog"
      aria-label={t("Watching {channel}", { channel: channel.name })}
      className="fixed bottom-5 right-5 z-50 w-[min(24rem,calc(100vw-2.5rem))] overflow-hidden rounded-2xl border border-white/10 bg-black shadow-2xl ring-1 ring-black/40"
    >
      <div className="group relative aspect-video bg-black">
        <video
          ref={video}
          className="size-full bg-black object-contain"
          playsInline
          muted={muted}
          onPlaying={() => setPhase("playing")}
          aria-label={t("{channel} live", { channel: channel.name })}
        />
        {phase !== "playing" ? (
          <div className="absolute inset-0 grid place-items-center bg-gradient-to-br from-zinc-900 via-black to-zinc-900">
            <div className="flex flex-col items-center gap-3 px-6 text-center">
              <ChannelLogo
                name={channel.name}
                logo={channel.logo}
                seed={channel.id}
                channelId={channel.id}
                size={44}
              />
              {phase === "tuning" ? (
                <p className="flex items-center gap-2 text-sm text-white/80">
                  <Loader2 size={14} className="animate-spin" />{" "}
                  {t("Tuning {channel}…", { channel: channel.name })}
                </p>
              ) : (
                <>
                  <p className="text-sm text-white/90">
                    {error || t("Couldn't play this channel.")}
                  </p>
                  <button
                    type="button"
                    onClick={() => setAttempt((a) => a + 1)}
                    className="inline-flex items-center gap-1.5 rounded-full bg-white/10 px-3 py-1 text-xs font-medium text-white hover:bg-white/20"
                  >
                    <RotateCcw size={12} /> {t("Try again")}
                  </button>
                </>
              )}
            </div>
          </div>
        ) : null}

        {/* top bar */}
        <div className="pointer-events-none absolute inset-x-0 top-0 flex items-center gap-2 bg-gradient-to-b from-black/80 to-transparent px-3 pb-6 pt-2.5">
          <span className="inline-flex items-center gap-1 rounded bg-danger px-1.5 py-0.5 text-[10px] font-bold uppercase tracking-wider text-white">
            <span className="size-1.5 animate-pulse rounded-full bg-white" /> {t("Live")}
          </span>
          <span className="min-w-0 truncate text-xs font-medium text-white">
            {channel.number} · {channel.name}
          </span>
          <div className="pointer-events-auto ml-auto flex items-center gap-1">
            <IconButton label={muted ? t("Unmute") : t("Mute")} onClick={toggleMute}>
              {muted ? <VolumeX size={14} /> : <Volume2 size={14} />}
            </IconButton>
            <IconButton
              label={t("Full screen")}
              onClick={() => void video.current?.requestFullscreen?.().catch(() => undefined)}
            >
              <Maximize2 size={14} />
            </IconButton>
            <IconButton label={t("Stop watching")} onClick={onClose}>
              <X size={15} />
            </IconButton>
          </div>
        </div>

        {/* bottom bar */}
        <div
          className={cn(
            "pointer-events-none absolute inset-x-0 bottom-0 flex items-end gap-2 bg-gradient-to-t from-black/85 to-transparent px-3 pb-2.5 pt-8 text-[11px] text-white/80 transition-opacity",
            phase === "playing" && "opacity-0 group-hover:opacity-100",
          )}
        >
          <span className="min-w-0 flex-1 truncate">
            {session?.programme?.item.title ? (
              <span className="font-medium text-white">{session.programme.item.title}</span>
            ) : null}
          </span>
          {session?.activeSourceName ? (
            <span className="shrink-0 rounded-full bg-white/15 px-2 py-0.5">
              {t("via {source}", { source: session.activeSourceName })}
            </span>
          ) : null}
          {quality ? <span className="shrink-0 tabular-nums">{quality}</span> : null}
        </div>
      </div>
    </div>
  );
}

function IconButton({
  label,
  onClick,
  children,
}: {
  label: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      aria-label={label}
      title={label}
      onClick={onClick}
      className="grid size-7 place-items-center rounded-full text-white/85 transition-colors hover:bg-white/15 hover:text-white focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-white/60"
    >
      {children}
    </button>
  );
}
