import type { StudioRect, StudioSnapGuides } from "./types";

export type SnapOptions = {
  width: number;
  height: number;
  threshold: number;
  safeInset?: number;
  others?: StudioRect[];
  enabled?: boolean;
};

/**
 * Snap a single anchor point `(x, y)` against explicit candidate X and Y guide positions.
 * Picks the nearest candidate strictly within `threshold` on each axis independently.
 */
export function computePointSnap(
  x: number,
  y: number,
  xs: number[],
  ys: number[],
  threshold: number,
): { x: number; y: number; guides: StudioSnapGuides } {
  const guides: StudioSnapGuides = {};
  let snappedX = x;
  let bestDx = threshold;
  for (const candidate of xs) {
    const dist = Math.abs(candidate - x);
    if (dist < bestDx) {
      bestDx = dist;
      snappedX = candidate;
      guides.x = candidate;
    }
  }

  let snappedY = y;
  let bestDy = threshold;
  for (const candidate of ys) {
    const dist = Math.abs(candidate - y);
    if (dist < bestDy) {
      bestDy = dist;
      snappedY = candidate;
      guides.y = candidate;
    }
  }

  return { x: snappedX, y: snappedY, guides };
}

/**
 * Snap a moving rectangle's edges and center against canvas edges, canvas center,
 * optional safe-area insets, and sibling rectangles. Returns the snapped top-left
 * `(x, y)` and the exact guide coordinates to render.
 */
export function computeSnap(
  rect: StudioRect,
  opts: SnapOptions,
): { x: number; y: number; guides: StudioSnapGuides } {
  if (opts.enabled === false || opts.threshold <= 0) {
    return { x: rect.x, y: rect.y, guides: {} };
  }

  const targetXs: number[] = [0, opts.width / 2, opts.width];
  const targetYs: number[] = [0, opts.height / 2, opts.height];

  if (opts.safeInset !== undefined && opts.safeInset > 0) {
    targetXs.push(opts.width * opts.safeInset, opts.width * (1 - opts.safeInset));
    targetYs.push(opts.height * opts.safeInset, opts.height * (1 - opts.safeInset));
  }

  if (opts.others) {
    for (const other of opts.others) {
      targetXs.push(other.x, other.x + other.w / 2, other.x + other.w);
      targetYs.push(other.y, other.y + other.h / 2, other.y + other.h);
    }
  }

  const guides: StudioSnapGuides = {};

  const xOffsets = [0, rect.w / 2, rect.w];
  let snappedX = rect.x;
  let bestDx = opts.threshold;
  for (const offset of xOffsets) {
    const edge = rect.x + offset;
    for (const target of targetXs) {
      const dist = Math.abs(target - edge);
      if (dist < bestDx) {
        bestDx = dist;
        snappedX = target - offset;
        guides.x = target;
      }
    }
  }

  const yOffsets = [0, rect.h / 2, rect.h];
  let snappedY = rect.y;
  let bestDy = opts.threshold;
  for (const offset of yOffsets) {
    const edge = rect.y + offset;
    for (const target of targetYs) {
      const dist = Math.abs(target - edge);
      if (dist < bestDy) {
        bestDy = dist;
        snappedY = target - offset;
        guides.y = target;
      }
    }
  }

  return { x: snappedX, y: snappedY, guides };
}
