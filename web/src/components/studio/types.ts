import type { ComponentType, ReactNode } from "react";

export type StudioRect = {
  x: number;
  y: number;
  w: number;
  h: number;
};

export type StudioSelectionBox = {
  x: number;
  y: number;
  w: number;
  h: number;
  rotate?: number;
};

export type StudioSnapGuides = {
  x?: number;
  y?: number;
  xLabel?: string;
  yLabel?: string;
  xKind?: "canvas" | "safe" | "sibling";
  yKind?: "canvas" | "safe" | "sibling";
};

export type ResizeSide = "nw" | "n" | "ne" | "e" | "se" | "s" | "sw" | "w";

export type StudioLayerNode = {
  id: string;
  label: string;
  kind: string;
  icon?: ComponentType<{ size?: number; className?: string }>;
  thumbnail?: ReactNode;
  hidden?: boolean;
  locked?: boolean;
  canDelete?: boolean;
  canDuplicate?: boolean;
  canRename?: boolean;
  subtitle?: string;
  /** A state pill such as "Auto-skipped"; the layer stays editable. */
  status?: { label: string; hint?: string };
  children?: StudioLayerNode[];
};
