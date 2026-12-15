import type { SceneSound } from "../studio-model";

// These document rules mirror internal/onair/scene and studio_validation.go.
// Both validators run the same studio-validation.json corpus.
export const validRoleDuration = (seconds: number) =>
  seconds >= 4 && seconds <= 30 && seconds % 4 === 0;
export const validSceneOffset = (seconds: number, duration: number) =>
  seconds >= 0 && seconds < duration;
export const validLayerTiming = (start: number, end: number, duration: number) =>
  start >= 0 && end >= 0 && start <= duration && end <= duration && (end === 0 || end > start);

export const keyframeEasings = [
  "linear",
  "in",
  "out",
  "inOut",
  "back",
  "elastic",
  "spring",
] as const;
export function validKeyframes(value: unknown, duration: number): boolean {
  if (!value || typeof value !== "object" || !("keys" in value) || Object.keys(value).length !== 1)
    return false;
  const keys = value.keys;
  if (!Array.isArray(keys) || !keys.length || keys.length > 256) return false;
  let previous = 0;
  for (const key of keys) {
    if (!Array.isArray(key) || key.length < 2 || key.length > 3) return false;
    const [time, value, ease] = key;
    if (!(typeof time === "number" && time >= previous && time <= Math.max(30, duration)))
      return false;
    if (value !== null && typeof value !== "string" && !Number.isFinite(value)) return false;
    if (key.length === 3 && !keyframeEasings.some((candidate) => candidate === ease)) return false;
    previous = time;
  }
  return true;
}

export function invalidSoundField(
  sound: SceneSound,
  duration: number,
): keyof SceneSound | undefined {
  if (!sound.id) return "id";
  if (!sound.assetDigest) return "assetDigest";
  if (!validSceneOffset(sound.at, duration)) return "at";
  if (!(Number.isFinite(sound.start) && sound.start >= 0)) return "start";
  if (sound.end != null && !(Number.isFinite(sound.end) && sound.end > sound.start)) return "end";
  if (!(sound.volume >= 0 && sound.volume <= 1)) return "volume";
  if (!(Number.isFinite(sound.fadeIn) && sound.fadeIn >= 0)) return "fadeIn";
  if (!(Number.isFinite(sound.fadeOut) && sound.fadeOut >= 0)) return "fadeOut";
}

export function soundOffset(time: number, duration: number): number {
  // Leave a millisecond of room when inserting at the very end of the scene.
  return validSceneOffset(time, duration) ? time : time < 0 ? 0 : Math.max(0, duration - 0.001);
}
