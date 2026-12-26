import type { TitleCard } from "../../../lib/contract";
import type {
  AgeStylePreviews,
  ArtworkExplanation,
  BuiltinLayerId,
  CanvasElementKind,
  CanvasLayer,
  CanvasShapeKind,
  Overlays,
  QualityStyle,
  RatingLayout,
  RibbonShape,
  StudioPreset,
  StyleRule,
} from "../model";

export type LiveLayerTransform = {
  id: string;
  x: number;
  y: number;
  width?: number;
  height?: number;
  scale?: number;
};

export type PluginBadgeSetItem = {
  pluginId: string;
  setKey: string;
  entryKey: string;
  layerKey: string;
  fullLabel: string;
  hint?: string;
  enabled: boolean;
};

export type AddElementOptions = {
  shape?: CanvasShapeKind;
  text?: string;
  ribbonShape?: RibbonShape;
  qualityStyle?: QualityStyle;
  ratingLayout?: RatingLayout;
};

export type PosterEditorCanvasProps = {
  title: TitleCard;
  settings: Overlays;
  effectiveSettings: Overlays;
  selectedId: string | null;
  onSelect: (id: string | null) => void;
  onChange: (next: Overlays) => void;
  onBeginGesture?: () => void;
  onEndGesture?: () => void;
  onLiveTransformChange?: (transform: LiveLayerTransform | null) => void;
  user: number | null;
  lang: string;
  nonce: number;
  scopeLibrary?: string;
  scopeClient?: string;
  zoom: number;
  onZoomChange?: (zoom: number) => void;
  safeGuides?: boolean;
  disabled?: boolean;
  onLayersMeasured?: (layers: CanvasLayer[], previews?: AgeStylePreviews) => void;
};

export type ElementPaletteProps = {
  settings: Overlays;
  disabled?: boolean;
  onAddElement: (kind: BuiltinLayerId | CanvasElementKind, opts?: AddElementOptions) => void;
  onSelectElement: (id: string) => void;
};

export type PosterInspectorProps = {
  settings: Overlays;
  customPresets: readonly StudioPreset[];
  selectedId: string | null;
  measuredLayers?: CanvasLayer[];
  ageStylePreviews?: AgeStylePreviews;
  liveTransform?: LiveLayerTransform | null;
  explanation?: ArtworkExplanation | null;
  explanationLoading?: boolean;
  pluginBadgeSets: PluginBadgeSetItem[];
  disabled?: boolean;
  onChange: (next: Overlays) => void;
  onSelect: (id: string | null) => void;
  onDuplicate?: (id: string) => void;
  onRemove?: (id: string) => void;
  onToggleBadgeSet: (pluginId: string, setKey: string, enabled: boolean) => void;
  onAddRule: () => void;
  onEditRule: (rule: StyleRule) => void;
  onProvidersSaved: () => void;
};
