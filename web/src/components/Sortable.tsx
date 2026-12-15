import {
  DndContext,
  KeyboardSensor,
  PointerSensor,
  closestCenter,
  useDndContext,
  useSensor,
  useSensors,
  type CollisionDetection,
  type DragEndEvent,
} from "@dnd-kit/core";
import {
  SortableContext,
  arrayMove,
  rectSortingStrategy,
  sortableKeyboardCoordinates,
  useSortable,
  verticalListSortingStrategy,
} from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { cn } from "@braedonsaunders/appkit-ui";
import { GripVertical } from "lucide-react";
import type { CSSProperties, HTMLAttributes, ReactElement, ReactNode } from "react";

export type DropPosition = "before" | "onto" | "after";

const rowDrop: CollisionDetection = (args) => {
  const point = args.pointerCoordinates;
  if (!point) return closestCenter(args);
  const candidates = args.droppableContainers.flatMap(({ id }) => {
    const rect = args.droppableRects.get(id);
    if (!rect || point.x < rect.left || point.x > rect.right) return [];
    const edge = Math.min(16, rect.height / 4);
    const offset = point.y - rect.top;
    const distance = Math.max(0, -offset, offset - rect.height);
    if (distance > 28) return [];
    const position: DropPosition =
      offset < edge ? "before" : offset > rect.height - edge ? "after" : "onto";
    return [{ id, data: { position, distance } }];
  });
  return candidates.sort((a, b) => a.data.distance - b.data.distance);
};

export interface DragHandleProps {
  attributes: HTMLAttributes<HTMLElement>;
  listeners: Record<string, unknown> | undefined;
  isDragging: boolean;
}

/**
 * Drag-to-reorder list or grid (pointer, touch and keyboard: focus a handle,
 * press Space, move with the arrow keys, Space again to drop).
 */
export function SortableList<T>({
  items,
  getId,
  onReorder,
  onDropAt,
  canDropAt,
  renderRows,
  canDrag,
  renderItem,
  className,
  strategy = "vertical",
}: {
  items: T[];
  getId: (item: T) => string;
  canDrag?: (item: T) => boolean;
  onReorder: (next: T[], moved: { from: number; to: number }) => void;
  onDropAt?: (item: T, target: T, position: DropPosition) => void;
  canDropAt?: (item: T, target: T) => boolean;
  renderRows?: (rows: ReactElement[]) => ReactNode;
  renderItem: (item: T, handle: DragHandleProps, index: number) => ReactNode;
  className?: string;
  strategy?: "vertical" | "grid";
}) {
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 4 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates }),
  );
  const ids = items.map(getId);
  const onDragEnd = (e: DragEndEvent) => {
    if (!e.over || e.active.id === e.over.id) return;
    const from = ids.indexOf(String(e.active.id));
    const to = ids.indexOf(String(e.over.id));
    if (from < 0 || to < 0) return;
    const position = e.collisions?.[0]?.data?.position as DropPosition | undefined;
    if (onDropAt && position) {
      if (!canDropAt || canDropAt(items[from]!, items[to]!)) {
        onDropAt(items[from]!, items[to]!, position);
      }
      return;
    }
    onReorder(arrayMove(items, from, to), { from, to });
  };
  const detect: CollisionDetection = (args) => {
    if (!onDropAt) return closestCenter(args);
    const at = ids.indexOf(String(args.active.id));
    return rowDrop({
      ...args,
      droppableContainers: args.droppableContainers.filter(({ id }) => {
        const target = ids.indexOf(String(id));
        return target >= 0 && (!canDropAt || canDropAt(items[at]!, items[target]!));
      }),
    });
  };
  const rows = items.map((item, i) => (
    <SortableItem
      key={ids[i]}
      id={ids[i] as string}
      dragDisabled={canDrag ? !canDrag(item) : false}
      showDropPosition={Boolean(onDropAt)}
    >
      {(handle) => renderItem(item, handle, i)}
    </SortableItem>
  ));
  return (
    <DndContext sensors={sensors} collisionDetection={detect} onDragEnd={onDragEnd}>
      <SortableContext
        items={ids}
        strategy={strategy === "grid" ? rectSortingStrategy : verticalListSortingStrategy}
      >
        <div className={className}>{renderRows ? renderRows(rows) : rows}</div>
      </SortableContext>
    </DndContext>
  );
}

function SortableItem({
  id,
  dragDisabled,
  showDropPosition,
  children,
}: {
  id: string;
  dragDisabled: boolean;
  showDropPosition: boolean;
  children: (h: DragHandleProps) => ReactNode;
}) {
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } = useSortable({
    id,
    disabled: { draggable: dragDisabled },
  });
  const { active, collisions } = useDndContext();
  const hit = collisions?.[0];
  const position =
    showDropPosition && active?.id !== id && hit?.id === id ? hit.data?.position : undefined;
  const style: CSSProperties = {
    transform: CSS.Translate.toString(!showDropPosition || isDragging ? transform : null),
    transition,
    zIndex: isDragging ? 20 : undefined,
    position: "relative",
  };
  return (
    <div ref={setNodeRef} style={style} className={cn("h-full", isDragging && "opacity-80")}>
      {position ? (
        <div
          aria-hidden
          className={cn(
            "pointer-events-none absolute inset-x-0 z-10",
            position === "onto" &&
              "inset-y-0 rounded-lg ring-2 ring-inset ring-primary bg-primary/10",
            position === "before" && "top-0 h-0.5 bg-primary",
            position === "after" && "bottom-0 h-0.5 bg-primary",
          )}
        />
      ) : null}
      {children({
        attributes: attributes as unknown as HTMLAttributes<HTMLElement>,
        listeners,
        isDragging,
      })}
    </div>
  );
}

export function DragHandle({
  handle,
  label,
  className,
}: {
  handle: DragHandleProps;
  label: string;
  className?: string;
}) {
  return (
    <button
      type="button"
      {...handle.attributes}
      {...(handle.listeners as HTMLAttributes<HTMLButtonElement>)}
      aria-label={label}
      className={cn(
        "grid size-8 shrink-0 select-none cursor-grab touch-none place-items-center rounded-md text-fg-subtle hover:bg-surface-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 active:cursor-grabbing",
        className,
      )}
    >
      <GripVertical size={16} />
    </button>
  );
}

export { arrayMove };
