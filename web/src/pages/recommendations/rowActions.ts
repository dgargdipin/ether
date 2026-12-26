import { fillLibrary, type PageLibrary, type PageRow, type RowPage } from "../../lib/pages";

function splitRowName(
  rawName: string | undefined,
  sourceTitle: string,
  libraryName: string,
): string {
  const trimmed = rawName?.trim() ?? "";
  const lib = libraryName.trim();
  const fallback = [sourceTitle.trim(), lib].filter(Boolean).join(" ");
  if (!trimmed) return fallback;
  if (trimmed.includes("{library}")) {
    return fillLibrary(trimmed, lib) || fallback;
  }
  return [trimmed, lib].filter(Boolean).join(" ");
}

/**
 * Splits a "one row per library" (`scope.perLibrary`) row into independent
 * single-library rows in the exact order of `libraries`.
 *
 * - Keeps sequential pinned positions (`pos, pos + 1, ...`) and shifts later
 *   pinned rows by `+(libraries.length - 1)` so positions never collide.
 * - Expands `{library}` in `row.name`, disambiguates static custom names, and
 *   fills unnamed rows with `${sourceTitle} ${lib.name}`.
 * - Clones per-viewer overrides in `page.variants` onto every split row ID
 *   (and shifts later pinned overrides in the same variant if needed).
 */
export function splitPerLibraryRow(
  page: RowPage,
  rowId: string,
  libraries: readonly PageLibrary[],
  generateId: () => string,
  sourceTitle: string,
): { page: RowPage; newIds: string[] } {
  const index = page.rows.findIndex((r) => r.id === rowId);
  if (index < 0 || libraries.length <= 1) return { page, newIds: [] };
  const row = page.rows[index]!;
  if (!row.scope.perLibrary) return { page, newIds: [] };

  const newIds = libraries.map(() => generateId());
  const pinnedPos =
    row.placement.mode === "pinned" && row.placement.position != null
      ? row.placement.position
      : null;
  const shift = libraries.length - 1;

  const copies: PageRow[] = libraries.map((lib, i) => {
    const cloned = structuredClone(row);
    cloned.id = newIds[i]!;
    cloned.scope = {
      ...cloned.scope,
      perLibrary: false,
      libraries: [lib.id],
    };
    cloned.name = splitRowName(row.name, sourceTitle, lib.name);
    if (pinnedPos != null) {
      cloned.placement = {
        ...cloned.placement,
        position: pinnedPos + i,
      };
    }
    return cloned;
  });

  const rows: PageRow[] = [];
  for (let i = 0; i < page.rows.length; i++) {
    if (i === index) {
      rows.push(...copies);
      continue;
    }
    const existing = page.rows[i]!;
    if (
      pinnedPos != null &&
      existing.placement.mode === "pinned" &&
      existing.placement.position != null &&
      existing.placement.position > pinnedPos
    ) {
      rows.push({
        ...existing,
        placement: {
          ...existing.placement,
          position: existing.placement.position + shift,
        },
      });
    } else {
      rows.push(existing);
    }
  }

  const variants = page.variants?.map((variant) => {
    const match = variant.rows.find((o) => o.row === rowId);
    if (!match) return variant;
    const vPos =
      match.placement?.mode === "pinned" && match.placement.position != null
        ? match.placement.position
        : null;
    const nextOverrides = variant.rows.flatMap((override) => {
      if (override.row === rowId) {
        return newIds.map((newId, i) => {
          const cloned = structuredClone(override);
          cloned.row = newId;
          if (vPos != null && cloned.placement) {
            cloned.placement = { ...cloned.placement, position: vPos + i };
          }
          return cloned;
        });
      }
      if (
        vPos != null &&
        override.placement?.mode === "pinned" &&
        override.placement.position != null &&
        override.placement.position > vPos
      ) {
        return [
          {
            ...override,
            placement: {
              ...override.placement,
              position: override.placement.position + shift,
            },
          },
        ];
      }
      return [override];
    });
    return { ...variant, rows: nextOverrides };
  });

  return {
    page: {
      ...page,
      rows,
      ...(variants ? { variants } : {}),
    },
    newIds,
  };
}

/**
 * Counts how many visible rows in the page list correspond to the selected
 * stored row IDs. A single `perLibrary` row can expand into multiple visible
 * rows sharing the same `rowId`.
 */
export function countSelectedVisibleRows(
  visibleRowIds: readonly (string | undefined)[],
  selectedIds: ReadonlySet<string>,
): number {
  let count = 0;
  for (const id of visibleRowIds) {
    if (id && selectedIds.has(id)) count++;
  }
  return count;
}
