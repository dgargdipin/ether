import type { Layer, SceneBindings, Value } from "../scene-renderer";
import { isAnimated, replaceKeyframes, valueAt } from "./keyframes";
export const presets = [
  "fade-in",
  "pop",
  "slide-left",
  "slide-right",
  "slide-up",
  "slide-down",
  "typewriter",
  "wipe-in",
  "glitch",
  "float",
  "pulse",
  "flicker",
  "glint",
  "wiggle",
  "drift",
  "fade-out",
  "drop",
  "wipe-out",
] as const;
export type AnimationPreset = (typeof presets)[number];
function animatedProperty(preset: AnimationPreset): "x" | "y" | "opacity" | "scale" | undefined {
  if (preset === "fade-in" || preset === "fade-out") return "opacity";
  if (preset === "pop" || preset === "pulse") return "scale";
  if (preset === "slide-left" || preset === "slide-right") return "x";
  if (preset === "slide-up" || preset === "slide-down" || preset === "drop" || preset === "float")
    return "y";
}

export function bindsAnimationProperty(layer: Layer, preset: AnimationPreset): boolean {
  const prop = animatedProperty(preset);
  const value = prop && layer[prop];
  const bound = (value: unknown) => typeof value === "string" && /\{[^{}]+\}/.test(value);
  return isAnimated(value) ? value.keys.some((key) => bound(key[1])) : bound(value);
}

export function applyAnimation(
  layer: Layer,
  preset: AnimationPreset,
  duration: number,
  bindings?: SceneBindings,
): Layer {
  const start = layer.start || 0;
  const end = layer.end || duration;
  const span = Math.min(0.8, (end - start) / 3);
  if (span <= 0) return layer;
  const prop = animatedProperty(preset);
  if (prop) {
    if (!bindings && bindsAnimationProperty(layer, preset)) return layer;
    const value = layer[prop];
    const exit = preset === "fade-out" || preset === "drop";
    const repeating = preset === "pulse" || preset === "float";
    const from = exit ? end - span : start;
    const to = exit || repeating ? end : start + span;
    const fallback = prop === "scale" || prop === "opacity" ? 1 : 0;
    const sampleTime = exit ? from : to;
    const sampled = valueAt(value, sampleTime, bindings);
    const base = sampled === undefined ? fallback : Number(sampled);
    if (sampled === "" || !Number.isFinite(base)) return layer;
    const original = isAnimated(value) ? value.keys : [];
    if (repeating) {
      return replaceKeyframes(
        layer,
        prop,
        Array.from({ length: 9 }, (_, i) => [
          start + ((end - start) * i) / 8,
          base + (i % 2 ? (preset === "pulse" ? 0.08 : -18) : 0),
          "inOut",
        ]),
      );
    }
    let first = 0;
    let last = base;
    if (exit) {
      first = base;
      last = preset === "drop" ? base + 1080 : 0;
    } else if (preset.startsWith("slide-")) {
      first = base + (/left|up/.test(preset) ? -160 : 160);
    }
    const keys: [number, Value, string?][] = original.filter(
      (key) => key[0] < from || (!exit && key[0] > to),
    );
    keys.push([from, first], [to, last, "out"]);
    return replaceKeyframes(layer, prop, keys);
  }
  const out = { ...layer };
  if (preset.startsWith("wipe-"))
    out.reveal = {
      wipe: preset === "wipe-out" ? "rtl" : "ltr",
      from: preset === "wipe-out" ? end - span : start,
      to: preset === "wipe-out" ? end : start + span,
      ease: "out",
      ...(preset === "wipe-out" ? { out: true } : {}),
    };
  else {
    const kind = preset === "glitch" ? "chroma" : preset;
    out.behave = [
      ...(layer.behave ?? []),
      {
        [kind]: {
          start,
          amplitude: kind === "drift" ? 12 : kind === "wiggle" ? 4 : 1,
          speed: 1,
          step: 0.04,
          seed: 17,
        },
      },
    ];
  }
  return out;
}
