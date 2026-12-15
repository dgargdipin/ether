import { useEffect, useId, useState } from "react";
import { Button, Input, Popover } from "@braedonsaunders/appkit-ui";
import {
  Volume2,
  VolumeX,
  Headphones,
  MoreHorizontal,
  Trash2,
  Diamond,
  Music2,
} from "lucide-react";
import { ToolButton } from "./InsertBar";
import { t } from "../../../../i18n";
import { studio, type SceneSound } from "../studio-model";
import { invalidSoundField, soundOffset } from "./studio-validation";
const fields = ["at", "start", "end", "fadeIn", "fadeOut", "volume"] as const;
type SoundField = (typeof fields)[number];
export function SoundLane({
  sound,
  duration,
  onChange,
  onRemove,
  muted,
  onMute,
  onSolo,
  solo,
}: {
  sound: SceneSound;
  duration: number;
  onChange(s: SceneSound): void;
  onRemove(): void;
  muted: boolean;
  onMute(): void;
  onSolo(): void;
  solo: boolean;
}) {
  const [open, setOpen] = useState(false),
    [name, setName] = useState("");
  const [peaks, setPeaks] = useState<number[]>([]),
    [length, setLength] = useState(duration);
  const [invalid, setInvalid] = useState<{ field: SoundField; text?: string }>();
  const errorId = useId();
  useEffect(() => {
    void studio
      .asset(sound.assetDigest)
      .then((asset) => setName(asset.name))
      .catch(() => setName(""));
    void studio
      .waveform(sound.assetDigest)
      .then((w) => {
        setPeaks(w.peaks);
        setLength(w.durationMs / 1000);
      })
      .catch(() => setPeaks([]));
  }, [sound.assetDigest]);
  const edit = (field: SoundField, value: number, text?: string) => {
    const candidate = { ...sound, [field]: value };
    const issue = invalidSoundField(candidate, duration);
    if (!issue) {
      setInvalid(undefined);
      onChange(candidate);
    } else if (text !== undefined) {
      if (Number.isFinite(value) && (issue === "at" || issue === "volume")) {
        const valid =
          issue === "at" ? soundOffset(value, duration) : Math.max(0, Math.min(1, value));
        onChange({ ...candidate, [issue]: valid });
        setInvalid({ field });
      } else {
        setInvalid({ field, text });
      }
    }
  };
  const drag = (
    e: React.PointerEvent<HTMLElement>,
    initial: number,
    field: "at" | "start" | "end" | "fadeIn" | "fadeOut",
  ) => {
    e.stopPropagation();
    const node = e.currentTarget,
      x = e.clientX,
      width = node.closest("[data-track]")!.getBoundingClientRect().width;
    node.setPointerCapture(e.pointerId);
    const move = (event: PointerEvent) => {
      const value =
        initial + ((event.clientX - x) / width) * duration * (field === "fadeOut" ? -1 : 1);
      edit(
        field,
        Math.max(
          0,
          field === "start"
            ? Math.min(value, (sound.end ?? length) - 0.01)
            : field === "end"
              ? Math.min(length, Math.max(value, sound.start + 0.01))
              : field === "at"
                ? soundOffset(value, duration)
                : Math.min(value, (sound.end ?? length) - sound.start),
        ),
      );
    };
    const end = () => {
      node.removeEventListener("pointermove", move);
      node.removeEventListener("lostpointercapture", end);
    };
    node.addEventListener("pointermove", move as EventListener);
    node.addEventListener("lostpointercapture", end, { once: true });
  };
  return (
    <section className="flex items-center gap-2 border-b border-border py-1 text-xs">
      <div className="flex w-40 shrink-0 items-center gap-1">
        <Music2 size={12} className="shrink-0 text-fg-muted" />
        <span className="min-w-0 flex-1 truncate text-[10px]">{name || t("Sound track")}</span>
        <ToolButton label={t("Mute sound")} active={muted} onClick={onMute}>
          {muted ? <VolumeX size={12} /> : <Volume2 size={12} />}
        </ToolButton>
        <ToolButton label={t("Solo sound")} active={solo} onClick={onSolo}>
          <Headphones size={12} />
        </ToolButton>
      </div>
      <div
        data-track
        className={`relative h-8 min-w-24 flex-1 overflow-hidden rounded bg-current/5 ${muted ? "opacity-40" : ""}`}
      >
        <div
          className="absolute h-full bg-purple-500/20"
          style={{
            left: `${(sound.at / duration) * 100}%`,
            width: `${(((sound.end ?? length) - sound.start) / duration) * 100}%`,
          }}
          onPointerDown={(e) => drag(e, sound.at, "at")}
        >
          <svg
            viewBox="0 0 1000 40"
            className="h-8 w-full text-primary"
            aria-label={t("Sound waveform")}
          >
            {peaks
              .slice(
                Math.floor((sound.start / length) * peaks.length),
                Math.ceil(((sound.end ?? length) / length) * peaks.length),
              )
              .map((p, i, arr) => (
                <path
                  key={i}
                  stroke="currentColor"
                  d={`M${(i * 1000) / arr.length} ${20 - p * 20}v${p * 40}`}
                />
              ))}
          </svg>
          <button
            className="absolute left-0 top-0 h-full"
            aria-label={t("Trim sound start")}
            onPointerDown={(e) => drag(e, sound.start, "start")}
          >
            <span className="block h-full w-1 rounded bg-primary/60" />
          </button>
          <button
            className="absolute right-0 top-0 h-full"
            aria-label={t("Trim sound end")}
            onPointerDown={(e) => drag(e, sound.end ?? length, "end")}
          >
            <span className="block h-full w-1 rounded bg-primary/60" />
          </button>
          <button
            className="absolute top-0"
            style={{ left: `${(sound.fadeIn / ((sound.end ?? length) - sound.start)) * 100}%` }}
            aria-label={t("Fade in")}
            onPointerDown={(e) => drag(e, sound.fadeIn, "fadeIn")}
          >
            <Diamond size={10} fill="currentColor" />
          </button>
          <button
            className="absolute bottom-0"
            style={{ right: `${(sound.fadeOut / ((sound.end ?? length) - sound.start)) * 100}%` }}
            aria-label={t("Fade out")}
            onPointerDown={(e) => drag(e, sound.fadeOut, "fadeOut")}
          >
            <Diamond size={10} fill="currentColor" />
          </button>
        </div>
      </div>
      <Popover
        open={open}
        onOpenChange={setOpen}
        className="w-64 p-3"
        trigger={
          <button
            className="rounded p-1 text-fg-muted hover:bg-surface-hover"
            aria-label={t("Sound settings")}
            onClick={() => setOpen(!open)}
          >
            <MoreHorizontal size={14} />
          </button>
        }
      >
        <h4 className="mb-3 text-xs font-semibold">{name || t("Sound track")}</h4>
        <div className="grid grid-cols-2 gap-2">
          {fields.map((prop) => (
            <label key={prop} className="text-xs">
              {
                {
                  at: t("Scene offset"),
                  start: t("Trim start"),
                  end: t("Trim end"),
                  fadeIn: t("Fade in"),
                  fadeOut: t("Fade out"),
                  volume: t("Volume"),
                }[prop]
              }
              <Input
                className="h-8 text-xs"
                type="number"
                step="any"
                min={0}
                max={
                  prop === "volume"
                    ? 1
                    : prop === "at"
                      ? duration - (Number.EPSILON * duration) / 2
                      : undefined
                }
                value={
                  (invalid?.field === prop ? invalid.text : undefined) ?? sound[prop] ?? length
                }
                aria-invalid={invalid?.field === prop || undefined}
                aria-describedby={invalid?.field === prop ? errorId : undefined}
                onChange={(e) => edit(prop, e.target.valueAsNumber, e.target.value)}
              />
            </label>
          ))}
        </div>
        {invalid && (
          <p id={errorId} role="status" className="mt-2 text-xs text-danger">
            {invalid.field === "volume"
              ? t("Volume must be between 0 and 1.")
              : invalid.field === "at"
                ? t("Sound must start before the scene ends.")
                : invalid.field === "end" || invalid.field === "start"
                  ? t("Trim end must be after trim start. Both must be zero or more.")
                  : t("Enter a number that is zero or more.")}
          </p>
        )}
        <Button
          size="sm"
          variant="ghost"
          className="mt-3 w-full justify-start gap-2 text-danger"
          onClick={onRemove}
        >
          <Trash2 size={13} />
          {t("Remove sound")}
        </Button>
      </Popover>
    </section>
  );
}
