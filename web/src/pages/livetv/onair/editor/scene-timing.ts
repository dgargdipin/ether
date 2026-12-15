import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { t } from "../../../../i18n";
import type { Layer } from "../scene-renderer";
import type { Role, Style, StyleScene } from "../studio-model";
import {
  soundOffset,
  validLayerTiming,
  validRoleDuration,
  validSceneOffset,
} from "./studio-validation";

export function resizeScene(scene: StyleScene, role: Role, duration: number) {
  let trimsContent = false;
  const trimLayers = (layers: Layer[]): Layer[] =>
    layers.flatMap((layer) => {
      const start = layer.start ?? 0;
      const end = layer.end ?? 0;
      if (!validLayerTiming(start, end, duration)) {
        trimsContent = true;
        if (start >= duration) return [];
        return [{ ...layer, end: duration, layers: layer.layers && trimLayers(layer.layers) }];
      }
      return [layer.layers ? { ...layer, layers: trimLayers(layer.layers) } : layer];
    });
  const sounds = scene.sounds.filter((sound) => validSceneOffset(sound.at, duration));
  const layers = trimLayers(scene.document.layers);
  return {
    trimsContent: trimsContent || sounds.length !== scene.sounds.length,
    scene: {
      ...scene,
      role,
      sounds,
      document: {
        ...scene.document,
        moment: role,
        duration,
        poster: soundOffset(scene.document.poster, duration),
        layers,
      },
    },
  };
}

export const roleDuration = (style: Style, role: Role) => style.roles[role]?.duration ?? 8;

export function changeSceneTiming(
  style: Style,
  role: Role,
  duration: number,
  onChange: (next: Style) => void,
  onlyScene?: StyleScene,
) {
  if (!validRoleDuration(duration)) return;
  let trimsContent = false;
  const scenes = style.scenes.map((scene) => {
    if (onlyScene ? scene.id !== onlyScene.id : scene.role !== role) return scene;
    const result = resizeScene(scene, role, duration);
    trimsContent ||= result.trimsContent;
    return result.scene;
  });
  const next = { ...style, scenes, roles: { ...style.roles, [role]: { duration } } };
  if (!trimsContent) {
    onChange(next);
    return;
  }
  confirmSceneTrim().then((confirmed) => {
    if (confirmed) onChange(next);
  });
}

export function confirmSceneTrim() {
  return confirmDialog({
    title: t("Trim scenes to fit?"),
    message: t(
      "Layers that run past the end will be shortened. Layers and sounds that start at or after the cut will be removed.",
    ),
    confirmLabel: t("Trim"),
  });
}
