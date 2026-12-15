import { useLayoutEffect, useRef } from "react";
import { apiBlob } from "../../../../lib/api";
import type { SceneSound, StyleScene } from "../studio-model";

type AssetLoad = {
  buffer: Promise<AudioBuffer>;
  retryAt?: number;
};
type Track = {
  sound: SceneSound;
  stop?: () => void;
  retry?: ReturnType<typeof setTimeout>;
};
type Preview = {
  context: AudioContext;
  ready: Promise<void>;
  assets: Map<string, AssetLoad>;
  tracks: Map<string, Track>;
};

const retryDelay = 1000;

function loadAsset(preview: Preview, digest: string): AssetLoad {
  const cached = preview.assets.get(digest);
  if (cached && (cached.retryAt === undefined || performance.now() < cached.retryAt)) {
    return cached;
  }
  const load: AssetLoad = {
    buffer: apiBlob(`/ether/api/onair/assets/${digest}`)
      .then((blob) => blob.arrayBuffer())
      .then((bytes) => preview.context.decodeAudioData(bytes))
      .catch((error) => {
        load.retryAt = performance.now() + retryDelay;
        throw error;
      }),
  };
  preview.assets.set(digest, load);
  return load;
}

function removeTrack(preview: Preview, id: string, track: Track) {
  preview.tracks.delete(id);
  clearTimeout(track.retry);
  track.stop?.();
}

function clearTracks(preview: Preview) {
  for (const [id, track] of preview.tracks) removeTrack(preview, id, track);
}

function scheduleTrack(
  context: AudioContext,
  sound: SceneSound,
  buffer: AudioBuffer,
  time: number,
  rate: number,
  mixLength: number,
) {
  const length = Math.min(mixLength, buffer.duration - sound.start);
  const local = Math.max(0, time - sound.at);
  if (local >= length) return;

  const source = context.createBufferSource();
  const gain = context.createGain();
  source.buffer = buffer;
  source.playbackRate.value = rate;
  const when = context.currentTime + Math.max(0, sound.at - time) / rate;
  // Match MixFilter: fade out over the scene-bounded trim window. If the
  // asset ends before that window, the source still stops at the asset's end.
  const fadeOutAt = Math.max(0, mixLength - sound.fadeOut);
  const fadeOutEnd = fadeOutAt + sound.fadeOut;
  const envelope = (at: number) => {
    const fadeIn = sound.fadeIn > 0 ? Math.min(1, at / sound.fadeIn) : 1;
    const fadeOut =
      sound.fadeOut > 0 ? Math.max(0, 1 - Math.max(0, at - fadeOutAt) / sound.fadeOut) : 1;
    return sound.volume * fadeIn * fadeOut;
  };
  gain.gain.setValueAtTime(envelope(local), when);
  const points = new Set([sound.fadeIn, fadeOutAt, fadeOutEnd, length]);

  // Each fade alone is linear. Sample the product where both fades are moving.
  const overlapStart = Math.max(local, fadeOutAt);
  const overlapEnd = Math.min(length, sound.fadeIn, fadeOutEnd);
  if (overlapEnd > overlapStart) {
    const segments = 16;
    for (let i = 1; i < segments; i++) {
      points.add(overlapStart + ((overlapEnd - overlapStart) * i) / segments);
    }
  }
  for (const point of [...points].sort((a, b) => a - b)) {
    if (point > local && point <= length) {
      gain.gain.linearRampToValueAtTime(envelope(point), when + (point - local) / rate);
    }
  }

  source.connect(gain);
  gain.connect(context.destination);
  let ended = false;
  const disconnect = () => {
    ended = true;
    source.disconnect();
    gain.disconnect();
  };
  source.onended = disconnect;
  try {
    source.start(when, sound.start + local, length - local);
  } catch (error) {
    disconnect();
    throw error;
  }
  return () => {
    if (ended) return;
    source.onended = null;
    source.stop();
    disconnect();
  };
}

export function usePreviewAudio(
  scene: StyleScene | undefined,
  {
    time,
    playing,
    rate,
    revision,
  }: { time: number; playing: boolean; rate: number; revision: number },
  muted: boolean,
): void {
  const state = useRef<Preview | null>(null);
  const playhead = useRef(time);
  const sceneId = scene?.id;
  const sounds = scene?.sounds;
  const duration = scene?.document.duration ?? 0;

  useLayoutEffect(() => {
    playhead.current = time;
  }, [time]);

  useLayoutEffect(
    () => () => {
      const preview = state.current;
      if (!preview) return;
      clearTracks(preview);
      void preview.context.close();
      state.current = null;
    },
    [],
  );

  // A seek, loop, rate change or different scene invalidates scheduled sources.
  // Changes to the list of sounds are reconciled separately.
  useLayoutEffect(
    () => () => {
      if (state.current) clearTracks(state.current);
    },
    [sceneId, duration, playing, muted, rate, revision],
  );

  useLayoutEffect(() => {
    if (!playing || muted || !sounds?.length) {
      if (state.current) clearTracks(state.current);
      return;
    }

    if (!state.current) {
      const context = new AudioContext();
      state.current = { context, ready: Promise.resolve(), assets: new Map(), tracks: new Map() };
    }
    const preview = state.current;
    if (!preview.tracks.size) preview.ready = preview.context.resume().catch(() => {});

    const active = new Map(sounds.map((sound) => [sound.id, sound]));
    for (const [id, track] of preview.tracks) {
      if (active.get(id) !== track.sound) removeTrack(preview, id, track);
    }

    for (const sound of active.values()) {
      if (preview.tracks.has(sound.id)) continue;
      const track: Track = { sound };
      preview.tracks.set(sound.id, track);
      const isCurrent = () => preview.tracks.get(sound.id) === track;
      const mixLength = Math.min(duration - sound.at, (sound.end ?? Infinity) - sound.start);
      const start = async () => {
        if (mixLength <= 0 || !isCurrent() || playhead.current >= sound.at + mixLength) return;
        const load = loadAsset(preview, sound.assetDigest);
        try {
          const buffer = await load.buffer;
          await preview.ready;
          if (!isCurrent()) return;
          track.stop = scheduleTrack(
            preview.context,
            sound,
            buffer,
            playhead.current,
            rate,
            mixLength,
          );
        } catch {
          if (isCurrent() && load.retryAt !== undefined) {
            const delay = Math.max(0, load.retryAt - performance.now());
            track.retry = setTimeout(() => void start(), delay);
          }
        }
      };
      void start();
    }
  }, [sceneId, sounds, duration, playing, muted, rate, revision]);
}
