import { describe, expect, it } from "vitest";
import corpus from "../../../../../../internal/onair/testdata/studio-validation.json";
import type { SceneSound } from "../studio-model";
import {
  invalidSoundField,
  validKeyframes,
  validLayerTiming,
  validRoleDuration,
  validSceneOffset,
} from "./studio-validation";

describe("Studio validation corpus shared with Go", () => {
  const duration = 8;
  it.each(corpus.roleDurations)("role duration $seconds", ({ seconds, valid }) => {
    expect(validRoleDuration(seconds)).toBe(valid);
  });
  it.each(corpus.posters)("poster $seconds", ({ seconds, valid }) => {
    expect(validSceneOffset(seconds, duration)).toBe(valid);
  });
  it.each(corpus.layers)("layer start $start, end $end", ({ start, end, valid }) => {
    expect(validLayerTiming(start, end, duration)).toBe(valid);
  });
  it.each(corpus.curves)("curve $keys", ({ keys, valid }) => {
    expect(validKeyframes({ keys }, duration)).toBe(valid);
  });
  it.each(corpus.sounds)("sound $patch", ({ patch, valid }) => {
    const sound = {
      id: "sound",
      assetDigest: "tone",
      at: 0,
      start: 0,
      volume: 1,
      fadeIn: 0,
      fadeOut: 0,
      ...patch,
    };
    // A null end on the wire decodes as an omitted end in Go.
    const input: SceneSound = { ...sound, end: sound.end ?? undefined };
    expect(invalidSoundField(input, duration) === undefined).toBe(valid);
  });
});
