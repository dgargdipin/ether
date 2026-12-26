import { Type, Square, Image, Folder, Grid2X2, Sparkles, Film } from "lucide-react";
import { StudioLayers, type StudioLayerNode } from "../../../components/studio";
import { t } from "../../../i18n";
import type { Scene, Layer } from "./scene-renderer";
import {
  findLayer,
  updateLayer,
  moveLayer,
  duplicateLayers,
  removeLayers,
} from "./editor/scene-edit";

export function LayersPanel(p: {
  document: Scene;
  selected: string[];
  onSelect(ids: string[]): void;
  onChange(doc: Scene): void;
}) {
  const names: Record<string, string> = {
    text: t("Text"),
    path: t("Shape"),
    rect: t("Rectangle"),
    ellipse: t("Ellipse"),
    group: t("Group"),
    image: t("Image"),
    art: t("Image"),
    logo: t("Logo"),
    grid: t("Perspective grid"),
    particles: t("Particles"),
    noise: t("Noise"),
    gradient: t("Gradient"),
    video: t("Video"),
  };
  const icons: Record<string, typeof Type> = {
    text: Type,
    path: Square,
    rect: Square,
    ellipse: Square,
    group: Folder,
    image: Image,
    art: Image,
    logo: Image,
    grid: Grid2X2,
    particles: Sparkles,
    noise: Sparkles,
    gradient: Square,
    video: Film,
  };

  const toNodes = (layers: Layer[]): StudioLayerNode[] =>
    layers.map((l) => ({
      id: l.id,
      label: l.name || names[l.type] || t("Layer"),
      kind: l.type,
      icon: icons[l.type] ?? Square,
      hidden: Boolean(l.hidden),
      locked: Boolean(l.locked),
      canRename: true,
      canDuplicate: true,
      canDelete: true,
      children: l.type === "group" ? toNodes(l.layers ?? []) : undefined,
    }));

  return (
    <StudioLayers
      title={t("Layers")}
      ariaLabel={t("Scene layers")}
      nodes={toNodes(p.document.layers)}
      selected={p.selected}
      onSelect={p.onSelect}
      onToggleHidden={(id) => {
        const layer = findLayer(p.document, id);
        if (layer) p.onChange(updateLayer(p.document, id, { hidden: !layer.hidden }));
      }}
      onToggleLocked={(id) => {
        const layer = findLayer(p.document, id);
        if (layer) p.onChange(updateLayer(p.document, id, { locked: !layer.locked }));
      }}
      onRename={(id, name) => p.onChange(updateLayer(p.document, id, { name }))}
      onDuplicate={(id) => p.onChange(duplicateLayers(p.document, [id]))}
      onDelete={(id) => p.onChange(removeLayers(p.document, [id]))}
      onReorder={(dragId, _targetId, opts) => {
        p.onChange(moveLayer(p.document, dragId, opts.parentId, opts.index));
      }}
    />
  );
}
