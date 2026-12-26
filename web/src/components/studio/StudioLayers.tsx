import { useEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { Button, Input, Popover } from "@braedonsaunders/appkit-ui";
import {
  ChevronDown,
  ChevronRight,
  Copy,
  Eye,
  EyeOff,
  GripVertical,
  Lock,
  MoreHorizontal,
  Pencil,
  Square,
  Trash2,
  Unlock,
} from "lucide-react";
import { t } from "../../i18n";
import type { StudioLayerNode } from "./types";

export type StudioLayersProps = {
  /** Optional section heading. Defaults to localized "Layers"; pass "" to omit heading. */
  title?: string;
  /** Accessible label for the tree container. */
  ariaLabel?: string;
  /** Layer tree nodes. By default (`reverseOrder = true`) pass in bottom-to-top paint order. */
  nodes: StudioLayerNode[];
  selected: string[];
  onSelect(ids: string[]): void;
  onToggleHidden?(id: string): void;
  onToggleLocked?(id: string): void;
  onRename?(id: string, name: string): void;
  onDuplicate?(id: string): void;
  onDelete?(id: string): void;
  onReorder?(
    dragId: string,
    targetId: string,
    opts: { parentId?: string; index: number; intoGroup?: boolean },
  ): void;
  /**
   * When true (default), renders arrays in reverse so the last (topmost painted) layer
   * appears at the top of the list. Set to false to render in array order directly.
   */
  reverseOrder?: boolean;
  emptyState?: ReactNode;
  headerAction?: ReactNode;
};

function findAncestorIds(
  nodes: StudioLayerNode[],
  targetId: string,
  trail: string[] = [],
): string[] | null {
  for (const node of nodes) {
    if (node.id === targetId) return trail;
    if (node.children) {
      const found = findAncestorIds(node.children, targetId, [...trail, node.id]);
      if (found) return found;
    }
  }
  return null;
}

function treeHasGroups(nodes: StudioLayerNode[]): boolean {
  return nodes.some((node) => node.children !== undefined);
}

function flattenVisible(
  nodes: StudioLayerNode[],
  expanded: string[],
  reverseOrder: boolean,
): StudioLayerNode[] {
  const ordered = reverseOrder ? [...nodes].reverse() : nodes;
  const result: StudioLayerNode[] = [];
  for (const node of ordered) {
    result.push(node);
    if (node.children && expanded.includes(node.id)) {
      result.push(...flattenVisible(node.children, expanded, reverseOrder));
    }
  }
  return result;
}

/**
 * Shared layer stack/tree panel for studio editors.
 * Supports drag-and-drop reorder, collapsible groups, visibility/lock toggles,
 * visual thumbnails/icons, inline double-click rename, contextual actions menu,
 * and keyboard tree navigation.
 */
export function StudioLayers({
  title,
  ariaLabel,
  nodes,
  selected,
  onSelect,
  onToggleHidden,
  onToggleLocked,
  onRename,
  onDuplicate,
  onDelete,
  onReorder,
  reverseOrder = true,
  emptyState,
  headerAction,
}: StudioLayersProps) {
  const [expanded, setExpanded] = useState<string[]>(() =>
    nodes.filter((n) => n.children !== undefined).map((n) => n.id),
  );
  const [rename, setRename] = useState<{ id: string; value: string } | null>(null);
  const [menu, setMenu] = useState("");
  const [dragId, setDragId] = useState<string | null>(null);
  const [dropTargetId, setDropTargetId] = useState<string | null>(null);
  const rowRefs = useRef(new Map<string, HTMLDivElement>());
  const hasGroups = useMemo(() => treeHasGroups(nodes), [nodes]);

  useEffect(() => {
    const parents = selected.flatMap((id) => findAncestorIds(nodes, id) ?? []);
    if (parents.length) {
      setExpanded((current) => {
        const merged = [...new Set([...current, ...parents])];
        return merged.length === current.length ? current : merged;
      });
    }
    const frame = requestAnimationFrame(() => {
      rowRefs.current
        .get(selected[0] ?? "")
        ?.scrollIntoView({ block: "nearest", inline: "nearest" });
    });
    return () => cancelAnimationFrame(frame);
  }, [selected, nodes]);

  const handleTreeKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if ((e.target as HTMLElement).closest("input, textarea")) return;
    if (
      e.key !== "ArrowDown" &&
      e.key !== "ArrowUp" &&
      e.key !== "ArrowLeft" &&
      e.key !== "ArrowRight"
    ) {
      return;
    }

    const visible = flattenVisible(nodes, expanded, reverseOrder);
    if (!visible.length) return;
    const currentIndex = visible.findIndex((n) => n.id === selected[0]);

    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      const nextIndex =
        currentIndex < 0
          ? 0
          : Math.max(
              0,
              Math.min(visible.length - 1, currentIndex + (e.key === "ArrowDown" ? 1 : -1)),
            );
      const next = visible[nextIndex];
      if (next) onSelect([next.id]);
      return;
    }

    const current = currentIndex >= 0 ? visible[currentIndex] : undefined;
    if (!current || current.children === undefined) return;
    if (e.key === "ArrowRight" && !expanded.includes(current.id)) {
      e.preventDefault();
      setExpanded((c) => [...c, current.id]);
    } else if (e.key === "ArrowLeft" && expanded.includes(current.id)) {
      e.preventDefault();
      setExpanded((c) => c.filter((id) => id !== current.id));
    }
  };

  const renderRows = (list: StudioLayerNode[], parentId?: string, depth = 0): ReactNode => {
    const ordered = reverseOrder ? [...list].reverse() : list;
    return ordered.map((node) => {
      const isSelected = selected.includes(node.id);
      const isGroup = node.children !== undefined;
      const isExpanded = expanded.includes(node.id);
      const allowRename = Boolean(onRename) && node.canRename !== false;
      const allowDuplicate = Boolean(onDuplicate) && node.canDuplicate !== false;
      const allowDelete = Boolean(onDelete) && node.canDelete !== false;
      const hasActions = allowRename || allowDuplicate || allowDelete;
      const Icon = node.icon ?? Square;
      const originalIndex = list.indexOf(node);
      const isDropTarget = dropTargetId === node.id && dragId !== node.id;

      return (
        <div
          key={node.id}
          role="treeitem"
          aria-level={depth + 1}
          aria-selected={isSelected}
          aria-expanded={isGroup ? isExpanded : undefined}
        >
          <div
            ref={(el) => {
              if (el) rowRefs.current.set(node.id, el);
              else rowRefs.current.delete(node.id);
            }}
            draggable={Boolean(onReorder)}
            onDragStart={(e) => {
              if (!onReorder) return;
              e.dataTransfer.setData("text/plain", node.id);
              e.dataTransfer.effectAllowed = "move";
              setDragId(node.id);
            }}
            onDragOver={(e) => {
              if (!onReorder) return;
              e.preventDefault();
              e.dataTransfer.dropEffect = "move";
              if (dropTargetId !== node.id) setDropTargetId(node.id);
            }}
            onDragLeave={() => {
              if (dropTargetId === node.id) setDropTargetId(null);
            }}
            onDragEnd={() => {
              setDragId(null);
              setDropTargetId(null);
            }}
            onDrop={(e) => {
              if (!onReorder) return;
              e.preventDefault();
              const dragged = e.dataTransfer.getData("text/plain") || dragId;
              setDragId(null);
              setDropTargetId(null);
              if (!dragged || dragged === node.id) return;
              const intoGroup = e.shiftKey && isGroup;
              onReorder(dragged, node.id, {
                parentId: intoGroup ? node.id : parentId,
                index: intoGroup ? (node.children?.length ?? 0) : originalIndex,
                intoGroup,
              });
            }}
            onContextMenu={(e) => {
              if (!hasActions) return;
              e.preventDefault();
              setMenu(node.id);
            }}
            className={`group relative flex min-h-10 items-center gap-1 rounded-lg border px-1.5 py-1.5 text-fg-muted transition-colors ${
              isDropTarget
                ? "border-primary bg-primary/10"
                : isSelected
                  ? "border-primary/45 bg-primary-subtle/75 text-fg shadow-xs"
                  : "border-transparent bg-surface/50 hover:border-border/70 hover:bg-surface-hover/80"
            } ${dragId === node.id ? "opacity-50" : ""}`}
            style={{
              marginLeft: depth * 12,
              borderLeftWidth: depth ? 2 : undefined,
            }}
          >
            {onReorder && (
              <span
                className="flex shrink-0 cursor-grab items-center text-fg-muted/55 transition-colors hover:text-fg active:cursor-grabbing"
                title={t("Drag to reorder")}
                aria-hidden="true"
              >
                <GripVertical size={12} />
              </span>
            )}
            {isGroup ? (
              <button
                type="button"
                className="shrink-0 rounded p-0.5 hover:bg-surface-hover"
                aria-label={isExpanded ? t("Collapse group") : t("Expand group")}
                onClick={() =>
                  setExpanded((c) =>
                    c.includes(node.id) ? c.filter((id) => id !== node.id) : [...c, node.id],
                  )
                }
              >
                {isExpanded ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
              </button>
            ) : hasGroups ? (
              <span className="w-3 shrink-0" />
            ) : null}

            <div
              className={`flex h-6 w-6 shrink-0 items-center justify-center overflow-hidden rounded-md border ${
                isSelected
                  ? "border-primary/40 bg-primary/10 text-primary"
                  : "border-border/80 bg-bg-subtle text-fg-muted"
              } ${node.hidden ? "opacity-45" : ""}`}
              aria-hidden="true"
            >
              {node.thumbnail ?? <Icon size={13} />}
            </div>

            {rename?.id === node.id && allowRename ? (
              <Input
                autoFocus
                aria-label={t("Layer name")}
                value={rename.value}
                onChange={(e) => {
                  const next = e.target.value;
                  setRename({ id: node.id, value: next });
                  onRename?.(node.id, next);
                }}
                onBlur={() => setRename(null)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" || e.key === "Escape") setRename(null);
                }}
              />
            ) : (
              <button
                type="button"
                className="flex min-w-0 flex-1 flex-col items-start justify-center px-0.5 text-left focus-visible:outline-none"
                onDoubleClick={() => {
                  if (allowRename) setRename({ id: node.id, value: node.label });
                }}
                onClick={(e) =>
                  onSelect(e.shiftKey ? [...new Set([...selected, node.id])] : [node.id])
                }
              >
                <span
                  title={node.label}
                  className={`line-clamp-2 w-full break-words text-xs font-medium leading-tight ${
                    node.hidden
                      ? "text-fg-muted line-through"
                      : node.status
                        ? "text-fg-muted"
                        : "text-fg"
                  }`}
                >
                  {node.label}
                </span>
                {node.status ? (
                  <span className="mt-0.5 flex w-full min-w-0 flex-wrap items-center gap-1">
                    <span className="max-w-full break-words rounded border border-border bg-bg-subtle px-1 py-px text-[10px] font-medium leading-tight text-fg-muted">
                      {node.status.label}
                    </span>
                    {node.subtitle ? (
                      <span
                        title={node.subtitle}
                        className="min-w-0 truncate text-[10px] leading-tight text-fg-muted"
                      >
                        {node.subtitle}
                      </span>
                    ) : null}
                    {node.status.hint ? (
                      <span className="w-full break-words text-[10px] leading-tight text-fg-muted">
                        {node.status.hint}
                      </span>
                    ) : null}
                  </span>
                ) : node.subtitle ? (
                  <span
                    title={node.subtitle}
                    className="w-full truncate text-[10px] leading-tight text-fg-muted"
                  >
                    {node.subtitle}
                  </span>
                ) : null}
              </button>
            )}

            <div className="flex shrink-0 items-center gap-0">
              {onToggleHidden && (
                <button
                  type="button"
                  className={`flex h-5 w-5 items-center justify-center rounded transition-colors hover:bg-surface-hover ${
                    node.hidden ? "bg-primary/10 text-primary" : "text-fg-muted/70 hover:text-fg"
                  }`}
                  title={node.hidden ? t("Show layer") : t("Hide layer")}
                  aria-label={node.hidden ? t("Show layer") : t("Hide layer")}
                  aria-pressed={Boolean(node.hidden)}
                  onClick={() => onToggleHidden(node.id)}
                >
                  {node.hidden ? <EyeOff size={12} /> : <Eye size={12} />}
                </button>
              )}
              {onToggleLocked && (
                <button
                  type="button"
                  className={`flex h-5 w-5 items-center justify-center rounded transition-colors hover:bg-surface-hover ${
                    node.locked ? "bg-primary/10 text-primary" : "text-fg-muted/60 hover:text-fg"
                  }`}
                  title={node.locked ? t("Unlock layer") : t("Lock layer")}
                  aria-label={node.locked ? t("Unlock layer") : t("Lock layer")}
                  aria-pressed={Boolean(node.locked)}
                  onClick={() => onToggleLocked(node.id)}
                >
                  {node.locked ? <Lock size={12} /> : <Unlock size={12} />}
                </button>
              )}
              {hasActions && (
                <Popover
                  open={menu === node.id}
                  onOpenChange={(open) => setMenu(open ? node.id : "")}
                  className="w-44 p-1"
                  trigger={
                    <button
                      type="button"
                      className="flex h-5 w-5 items-center justify-center rounded text-fg-muted/60 transition-colors hover:bg-surface-hover hover:text-fg"
                      aria-label={t("Layer actions")}
                      onClick={() => setMenu(menu === node.id ? "" : node.id)}
                    >
                      <MoreHorizontal size={12} />
                    </button>
                  }
                >
                  {allowRename && (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="w-full justify-start gap-2"
                      onClick={() => {
                        setRename({ id: node.id, value: node.label });
                        setMenu("");
                      }}
                    >
                      <Pencil size={13} />
                      {t("Rename")}
                    </Button>
                  )}
                  {allowDuplicate && (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="w-full justify-start gap-2"
                      onClick={() => {
                        onDuplicate?.(node.id);
                        setMenu("");
                      }}
                    >
                      <Copy size={13} />
                      {t("Duplicate")}
                    </Button>
                  )}
                  {allowDelete && (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="w-full justify-start gap-2 text-danger"
                      onClick={() => {
                        onDelete?.(node.id);
                        setMenu("");
                      }}
                    >
                      <Trash2 size={13} />
                      {t("Delete")}
                    </Button>
                  )}
                </Popover>
              )}
            </div>
          </div>
          {node.children && isExpanded && (
            <div role="group" className="mt-1 space-y-1">
              {renderRows(node.children, node.id, depth + 1)}
            </div>
          )}
        </div>
      );
    });
  };

  const heading = title === undefined ? t("Layers") : title;

  return (
    <section aria-label={heading || ariaLabel || t("Layers")} className="space-y-2.5">
      {(heading || headerAction) && (
        <div className="flex items-center justify-between gap-2">
          {heading && (
            <h3 className="text-[11px] font-semibold uppercase tracking-wider text-fg-muted">
              {heading}
            </h3>
          )}
          {headerAction}
        </div>
      )}
      {nodes.length === 0 && emptyState ? (
        emptyState
      ) : (
        <div
          role="tree"
          aria-label={ariaLabel ?? (heading || t("Layers"))}
          onKeyDown={handleTreeKeyDown}
          className="space-y-1"
        >
          {renderRows(nodes)}
        </div>
      )}
    </section>
  );
}
