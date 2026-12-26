import { ConfigSection } from "../../components/ConfigSection";
import { SaveBar, SaveBarHost } from "../../components/SaveBar";
import { HOME_BROWSING } from "../settings/schema";
// Recommendations: the designer for every page of rows (design §2.6). A slim
// toolbar picks the page, who it's edited for and how it's previewed; the
// page settings live in a drawer. The page itself takes the full width: it
// is the only list of rows, and it is the live preview.
// One drawer adds and edits rows. Every edit goes into one page draft, kept
// in local storage until Save or Discard.
import {
  Badge,
  Button,
  Checkbox,
  type ContextMenuEntry,
  type ContextMenuItem,
  EmptyState,
  Input,
  Popover,
  Select,
  Spinner,
  Switch,
  cn,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  AlertTriangle,
  Check,
  CheckSquare,
  ChevronDown,
  ChevronRight,
  Eye,
  EyeOff,
  X,
  Library,
  List,
  Plus,
  Repeat,
  RotateCcw,
  SlidersHorizontal,
  Sparkles,
  Trash2,
} from "lucide-react";
import {
  useCallback,
  useEffect,
  useMemo,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Link, useSearchParams } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { BulkBar } from "../../components/BulkBar";
import { Artwork } from "../../components/Artwork";
import {
  equalValue,
  hasPageChanges,
  pageSettingKeys,
  rebasePage,
  rowEdits,
  saveScope,
  variantEdits,
} from "./draftChanges";
import { countSelectedVisibleRows, splitPerLibraryRow } from "./rowActions";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { useViewers, viewerName } from "../../components/pickers";
import {
  DragHandle,
  SortableList,
  arrayMove,
  type DragHandleProps,
} from "../../components/Sortable";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { Workspace } from "../../components/workspace";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { ApiError, api, errorMessage, isAbort } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import type { Viewer } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import {
  PAGE_HOME,
  FEATURED_BANNER,
  MAX_ROWS_PER_LIBRARY_ROW,
  fillLibrary,
  rowScopeLibraries,
  SEASONAL,
  defaultSeasonal,
  audienceNeedsViewer,
  variantFor,
  clearOverride,
  effectiveRow,
  experienceLabel,
  formatPreviewAt,
  hasOverride,
  insertRow,
  clearSubmittedDrafts,
  normalizePins,
  pinRowsInListOrder,
  newRowId,
  loadDraft,
  hasCollectionCardSelection,
  peekDraft,
  removeRow,
  replaceRow,
  rowForSource,
  setOverride,
  storeDraft,
  toLocalInput,
  withMode,
  type PageDoc,
  type PageLibrary,
  type PageRow,
  type PageSource,
  type PageSummary,
  type PagePreview,
  type PreviewRow,
  type RowPage,
  type RowPlacement,
} from "../../lib/pages";
import {
  isLiveRowKind,
  collectionIdsFromAddParam,
  pageFitsCollection,
  recommendationContext,
  rememberRecommendationContext,
} from "../../lib/recommendations";
import { RowDrawer, type DrawerState } from "./RowDrawer";
import { KindChip, PlacementChip, RatingBadge, VelaOnlyChip, episodeCaption } from "./RowVisuals";
import { checkLivePreview } from "./previewRatings";
import { ChildSetup } from "./ChildSetup";
import { TuningPanel } from "./TuningPanel";

// ---------------------------------------------------------------- small parts

function Section({ title, hint, children }: { title: string; hint?: string; children: ReactNode }) {
  return (
    <section className="space-y-2" aria-label={title}>
      <div>
        <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">{title}</h3>
        {hint ? <p className="mt-0.5 text-sm text-fg-muted">{hint}</p> : null}
      </div>
      <div className="space-y-3 rounded-xl border border-border bg-surface p-3.5 text-sm">
        {children}
      </div>
    </section>
  );
}

function Line({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <div className="space-y-1 border-t border-border-subtle pt-3 first:border-0 first:pt-0">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <span className="font-medium text-fg">{label}</span>
        {children}
      </div>
      {hint ? <p className="text-xs text-fg-muted">{hint}</p> : null}
    </div>
  );
}

/**
 * The gap between two rows: "+" inserts a new row at exactly this position.
 * It has its own height in the flow, so it never covers a row's posters or
 * text; on wide screens the label shows on hover, on touch screens always.
 */
function InsertGap({
  at,
  onAdd,
  active,
  compact,
  className,
}: {
  at: number;
  onAdd: (at: number) => void;
  active?: boolean;
  compact?: boolean;
  className?: string;
}) {
  const line = cn(
    "h-px flex-1 transition-colors",
    active
      ? "h-0.5 bg-primary"
      : "bg-border-subtle group-hover/gap:bg-primary/50 group-focus-within/gap:bg-primary/50",
  );
  return (
    <div
      className={cn(
        "group/gap flex items-center gap-2 px-2",
        compact ? "h-5 max-md:h-11" : "mt-2 h-7 max-md:h-11",
        compact &&
          !active &&
          "transition-opacity pointer-fine:opacity-0 pointer-fine:hover:opacity-100 pointer-fine:focus-within:opacity-100",
        className,
      )}
    >
      <div className={line} />
      <button
        type="button"
        aria-label={t("Add a row at position {at}", { at })}
        onClick={() => onAdd(at)}
        className={cn(
          "inline-flex shrink-0 items-center gap-1 rounded-full border px-2.5 text-xs font-medium transition-colors",
          compact ? "h-4 max-md:h-10 max-md:px-3" : "h-7 max-md:h-10 max-md:px-3",
          active
            ? "border-primary bg-primary text-primary-fg"
            : "border-dashed border-border bg-bg text-fg-muted hover:border-solid hover:border-primary hover:text-primary focus-visible:border-primary focus-visible:text-primary",
        )}
      >
        <Plus size={12} />
        {active ? (
          t("New row at #{at}", { at })
        ) : (
          <span className="sm:hidden sm:group-hover/gap:inline sm:group-focus-within/gap:inline">
            {t("Add a row here")}
          </span>
        )}
      </button>
      <div className={line} />
    </div>
  );
}

// ---------------------------------------------------------------- one row in the page

const dragRowKey = (row: PreviewRow) => JSON.stringify([row.rowId, row.hubId, row.library]);

interface DisplayRow {
  row: PreviewRow;
  /** 1-based position in the editor list. */
  position?: number;
  index: number;
}

function isViewerOnlyRow(row: PageRow | undefined, viewer: number | null): boolean {
  const audience = row?.placement.audience;
  return (
    viewer != null &&
    audience?.mode === "only" &&
    audience.viewers?.length === 1 &&
    audience.viewers[0] === viewer
  );
}

/** Apply only the fields edited in the drawer to the chosen scope's settings. */
function applyChangedFields<T extends object>(target: T, before: T, after: T): T {
  const result = { ...target };
  for (const key of new Set([...Object.keys(before), ...Object.keys(after)] as (keyof T)[])) {
    if (!equalValue(before[key], after[key])) result[key] = after[key];
  }
  return result;
}

function hasMissingCollection(row?: PageRow, source?: PageSource): boolean {
  if (!row || !source) return false;
  const params = row.source.params;
  const ids =
    row.source.kind === "collection-cards" && !params?.match?.trim()
      ? params?.collections?.split(",")
      : row.source.kind === "collection"
        ? [params?.collection]
        : [];
  return ids?.some((id) => Boolean(id) && !source.refs?.some((ref) => ref.value === id)) ?? false;
}

function PageRowView({
  item,
  compact,
  selecting = false,
  selectionDisabled = false,
  onToggleSelect,
  selection,
  checked,
  title,
  position,
  pageRow,
  unavailable,
  emptyHint,
  missingCollection,
  selected,
  fresh,
  showRating,
  onEdit,
  onHide,
  onRemove,
  removeForEveryone,
  pageName,
  hideLabel,
  splitLabel,
  onSplit,
  previewAsName,
  onReset,
  onPreviewAs,
  onPreviewAt,
  onMove,
  canReorder,
  canMoveUp,
  canMoveDown,
  handle,
  movePositions,
  onMoveTo,
}: {
  item: DisplayRow;
  compact: boolean;
  selecting?: boolean;
  selectionDisabled?: boolean;
  onToggleSelect?: (range: boolean) => void;
  selection?: ReactNode;
  checked: boolean;
  title: string;
  position?: number;
  pageRow?: PageRow;
  unavailable: boolean;
  emptyHint?: string;
  missingCollection: boolean;
  selected: boolean;
  fresh: boolean;
  showRating: boolean;
  hideLabel?: string;
  splitLabel?: string;
  onSplit?: () => void;
  previewAsName?: string;
  onEdit: () => void;
  onHide: () => void;
  onRemove?: () => void;
  removeForEveryone: boolean;
  pageName: string;
  onReset?: () => void;
  onPreviewAs?: () => void;
  onPreviewAt?: () => void;
  onMove: (direction: -1 | 1) => void;
  canReorder: boolean;
  canMoveUp: boolean;
  canMoveDown: boolean;
  handle?: DragHandleProps;
  movePositions: { key: string; title: string }[];
  onMoveTo: (index: number) => void;
}) {
  const { row } = item;
  const [target, setTarget] = useState<number | null>(null);
  const actions = useRef<HTMLDivElement>(null);
  const focusPositionPicker = useCallback((form: HTMLFormElement | null) => {
    form?.querySelector<HTMLButtonElement>('button[aria-haspopup="listbox"]')?.focus();
  }, []);
  const slot = pageRow?.source.kind === "picked-by-ether";
  const emptySlot = slot && !row.items?.length && !row.present.surface;
  const personal = row.personal || row.kind === "continue" || row.kind === "up-next";
  const draggable = canReorder && Boolean(pageRow);
  const currentPosition = item.index;
  const showPositionPicker = canReorder && target !== null && movePositions.length > 2;
  const closePositionPicker = () => {
    setTarget(null);
    actions.current?.querySelector("button")?.focus();
  };
  const items: ContextMenuEntry[] = [{ key: "edit", label: t("Edit"), onSelect: onEdit }];
  if (canMoveUp) {
    items.push({
      key: "up",
      label: t("Move up"),
      disabled: !canReorder,
      onSelect: () => onMove(-1),
    });
  }
  if (canMoveDown) {
    items.push({
      key: "down",
      label: t("Move down"),
      disabled: !canReorder,
      onSelect: () => onMove(1),
    });
  }
  if (movePositions.length > 2) {
    items.push({
      key: "position",
      label: t("Move to position…"),
      disabled: !canReorder,
      onSelect: () => setTarget(currentPosition),
    });
  }
  if (splitLabel && onSplit) {
    items.push({ key: "split", label: splitLabel, onSelect: onSplit });
  }
  if (hideLabel) items.push({ key: "hide", label: hideLabel, onSelect: onHide });
  if (onReset) items.push({ key: "reset", label: t("Reset to Everyone"), onSelect: onReset });
  if (onRemove) {
    items.push({
      key: "remove",
      label: removeForEveryone ? t("Remove from {page}", { page: pageName }) : t("Remove row"),
      danger: true,
      onSelect: onRemove,
    });
  }
  if (compact && onPreviewAs && previewAsName) {
    items.push({
      key: "preview-as",
      label: t("Preview as {viewer}", { viewer: previewAsName }),
      onSelect: onPreviewAs,
    });
  }
  if (compact && onPreviewAt) {
    items.push({
      key: "preview-at",
      label: t("Preview at {when} ›", { when: formatPreviewAt(new Date(row.previewAt!)) }),
      onSelect: onPreviewAt,
    });
  }
  const placeholder = row.emptyReason === "personal";
  const posters = compact || placeholder ? [] : (row.items ?? []).slice(0, 24);
  const landscape =
    row.present.card === "landscape" ||
    (!row.present.card && (row.kind === "continue" || row.kind === "up-next"));
  const wideTiles = landscape || (posters.length > 0 && posters.every((item) => item.networkTile));
  const live = isLiveRowKind(row.kind);
  return (
    <section
      data-card-actions
      id={row.rowId ? `home-row-${row.rowId}` : undefined}
      tabIndex={row.rowId ? -1 : undefined}
      aria-label={position ? t("#{n}: {title}", { n: position, title }) : title}
      onClick={(event) => {
        if (
          (event.target as Element).closest(
            "button, a, input, label, summary, details, [data-ui-overlay]",
          )
        )
          return;
        if (selecting) {
          if (onToggleSelect && !selectionDisabled) onToggleSelect(event.shiftKey);
          return;
        }
        if (pageRow) onEdit();
      }}
      className={cn(
        "relative scroll-mt-3 rounded-xl border border-border bg-surface px-3 sm:px-4",
        !selecting && "focus:ring-2 focus:ring-primary",
        compact ? "py-0.5" : "py-3",
        selecting && onToggleSelect && "cursor-pointer select-none",
        !selecting && selected && "ring-2 ring-primary",
        checked && "border-primary/50 bg-primary-subtle/30",
        !selecting && fresh && "border-dashed border-primary/70",
        !selecting && handle?.isDragging && "shadow-lg ring-2 ring-primary/50",
        unavailable && "bg-surface/40 opacity-70",
        !selecting && slot && "border-primary/60",
      )}
    >
      <div className={cn("flex items-center gap-2", !compact && "flex-wrap")}>
        {draggable && handle ? (
          <DragHandle
            handle={handle}
            label={t("Drag to reorder")}
            className="-ml-1 size-7 max-md:size-10"
          />
        ) : null}
        {selection}
        {!emptySlot || compact ? (
          <button
            type="button"
            disabled={selecting ? !onToggleSelect || selectionDisabled : !pageRow}
            onClick={(event) => {
              if (selecting) onToggleSelect?.(event.shiftKey);
              else onEdit();
            }}
            aria-label={
              selecting ? t("Select {name}", { name: title }) : t("Edit {row}", { row: title })
            }
            title={compact ? title : undefined}
            className={cn(
              "min-w-0 truncate text-left text-sm font-semibold text-fg enabled:hover:underline max-md:min-h-10 max-md:py-2",
              !compact && "sm:text-base",
            )}
          >
            {title}
          </button>
        ) : null}
        {slot && (!compact || !emptySlot) ? (
          <span
            className={cn(
              "rounded-full bg-primary-subtle px-2 py-0.5 text-xs font-medium text-fg",
              compact && "hidden shrink-0 sm:inline",
            )}
          >
            {t("Picked by Ether")}
          </span>
        ) : null}
        {compact ? (
          <div className="hidden shrink-0 items-center gap-1.5 whitespace-nowrap md:flex">
            {!slot ? <KindChip collection={row.kind === "collection"} /> : null}
            {pageRow ? (
              <PlacementChip mode={pageRow.placement.mode} position={pageRow.placement.position} />
            ) : null}
            {row.present.surface ? <VelaOnlyChip /> : null}
            {unavailable || missingCollection ? (
              <Badge
                variant="outline"
                className="max-w-48 font-normal"
                title={
                  missingCollection ? t("Points at a collection that no longer exists") : emptyHint
                }
              >
                <span className="truncate">
                  {missingCollection
                    ? t("Points at a collection that no longer exists")
                    : emptyHint}
                </span>
              </Badge>
            ) : null}
          </div>
        ) : null}
        <div ref={actions} className="ml-auto flex items-center gap-0.5">
          {pageRow && !selecting ? (
            <ActionMenu
              card
              scrollable
              size="sm"
              className="size-8 px-0 max-md:size-10"
              label={t("Actions for {row}", { row: title })}
              items={items}
            />
          ) : null}
        </div>
      </div>
      {showPositionPicker ? (
        <form
          data-ui-overlay
          ref={focusPositionPicker}
          className="mt-2 flex flex-wrap items-center gap-2"
          onSubmit={(event) => {
            event.preventDefault();
            if (target === currentPosition || !movePositions[target]) return;
            closePositionPicker();
            onMoveTo(target);
          }}
          onKeyDown={(event) => {
            if (event.key !== "Escape") return;
            if (event.currentTarget.querySelector('button[aria-expanded="true"]')) return;
            event.stopPropagation();
            closePositionPicker();
          }}
        >
          <Select
            sheetTitle={t("Move to position…")}
            className="w-auto min-w-0 max-w-full"
            aria-label={t("Move to position…")}
            value={target}
            onChange={(event) => setTarget(Number(event.currentTarget.value))}
          >
            {movePositions.map(({ key, title }, index) => (
              <option key={key} value={index}>
                {t("#{n}: {title}", { n: index + 1, title })}
              </option>
            ))}
          </Select>
          <Button size="sm" type="submit" disabled={target === currentPosition}>
            {t("Move")}
          </Button>
          <Button size="sm" type="button" variant="ghost" onClick={closePositionPicker}>
            {t("Cancel")}
          </Button>
        </form>
      ) : null}
      {!compact && missingCollection ? (
        <p className="mt-1 flex items-center gap-1 text-xs text-warning">
          <AlertTriangle size={14} aria-hidden="true" />
          {t("Points at a collection that no longer exists")}
        </p>
      ) : null}
      {!compact &&
      !emptySlot &&
      ((emptyHint && !missingCollection) || (!slot && personal) || row.present.surface) ? (
        <p className="mt-1 text-xs text-fg-muted">
          {emptyHint ??
            (row.present.surface ? t("Only on Vela") : t("Each viewer sees their own titles"))}
        </p>
      ) : null}
      {!compact && (emptySlot || (!unavailable && posters.length > 0)) ? (
        <div
          className={cn(
            "mt-3",
            "grid auto-rows-[0] grid-rows-[auto] gap-x-2.5 overflow-hidden",
            wideTiles
              ? "grid-cols-[repeat(auto-fill,minmax(10rem,1fr))] sm:grid-cols-[repeat(auto-fill,minmax(12rem,1fr))]"
              : "grid-cols-[repeat(auto-fill,minmax(6.25rem,1fr))] sm:grid-cols-[repeat(auto-fill,minmax(7.5rem,1fr))]",
          )}
        >
          {emptySlot ? (
            <div aria-hidden="true" className={landscape ? "aspect-video" : "aspect-[2/3]"} />
          ) : null}
          {posters.map((poster) => {
            const episode = poster.type === "episode";
            const wide = landscape || poster.networkTile;
            return (
              <div key={poster.key} title={poster.title} className={"min-w-0"}>
                <div
                  className={cn(
                    "relative overflow-hidden rounded-md bg-bg-subtle",
                    wide ? "aspect-video" : "aspect-[2/3] w-full",
                  )}
                >
                  <Artwork
                    src={landscape && !poster.networkTile ? poster.backdrop : poster.poster}
                    fallbackSrc={landscape && !poster.networkTile ? poster.poster : undefined}
                    imgClassName={
                      poster.networkTile
                        ? "object-contain p-[12%]"
                        : live
                          ? "object-contain p-2"
                          : undefined
                    }
                    alt={poster.title}
                    title={poster.title}
                    className="size-full"
                  />
                  {showRating ? (
                    <span className="absolute left-0.5 top-0.5">
                      <RatingBadge rating={poster.contentRating} />
                    </span>
                  ) : null}
                </div>
                {landscape || episode ? (
                  <>
                    <p className="mt-1 truncate text-xs text-fg">{poster.title}</p>
                    {episode ? (
                      <p className="truncate text-xs text-fg-muted">{episodeCaption(poster)}</p>
                    ) : null}
                  </>
                ) : null}
              </div>
            );
          })}
        </div>
      ) : null}
      {!compact && !emptySlot && !selecting && ((onPreviewAs && previewAsName) || onPreviewAt) ? (
        <div className="mt-1 flex flex-wrap gap-3 text-xs">
          {onPreviewAs && previewAsName ? (
            <button
              type="button"
              className="text-primary hover:underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
              onClick={onPreviewAs}
            >
              {t("Preview as {viewer}", { viewer: previewAsName })}
            </button>
          ) : null}
          {onPreviewAt ? (
            <button
              type="button"
              className="text-primary hover:underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
              onClick={onPreviewAt}
            >
              {t("Preview at {when} ›", { when: formatPreviewAt(new Date(row.previewAt!)) })}
            </button>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}

function RowAction({
  label,
  onClick,
  close,
  danger,
  disabled,
}: {
  label: string;
  onClick: () => void;
  close: () => void;
  danger?: boolean;
  disabled?: boolean;
}) {
  return (
    <button
      type="button"
      role="menuitem"
      disabled={disabled}
      className={cn(
        "rounded-md px-3 py-2 text-left text-sm enabled:hover:bg-bg-muted disabled:text-fg-subtle focus-visible:ring-2 focus-visible:ring-primary max-md:min-h-10",
        danger && "text-danger",
      )}
      onClick={() => {
        close();
        onClick();
      }}
    >
      {label}
    </button>
  );
}

// ---------------------------------------------------------------- the designer

interface Pending {
  row: PageRow;
  beforeId: string | null;
  at: number;
  duplicate?: PageRow;
}

export default function Recommendations() {
  const [params, setParams] = useSearchParams();
  const [screen, setScreen] = useState("everyone");
  const page =
    params.get("page") ?? (params.has("add") ? null : (recommendationContext()?.page ?? PAGE_HOME));
  return (
    <PageEditor
      key={page ?? "choose-page"}
      pageKey={page}
      params={params}
      setParams={setParams}
      screen={screen}
      setScreen={setScreen}
    />
  );
}

function PageEditor({
  pageKey,
  params,
  setParams,
  screen,
  setScreen,
}: {
  pageKey: string | null;
  params: URLSearchParams;
  setParams: ReturnType<typeof useSearchParams>[1];
  screen: string;
  setScreen: (screen: string) => void;
}) {
  const [compact, setCompact] = useState(() => {
    try {
      return localStorage.getItem("ether.recommendations.compact") === "true";
    } catch {
      return false;
    }
  });
  const toggleCompact = () => {
    setCompact(!compact);
    try {
      localStorage.setItem("ether.recommendations.compact", String(!compact));
    } catch {
      /* Storage can be unavailable. */
    }
  };
  const { locale } = useLocale();
  const workspaceTitle = t("Home Screens");
  const addParam = params.get("add");
  const asParam = params.get("as");
  const explicitEditor = params.get("editing");
  const selectedScreen = asParam ?? explicitEditor ?? screen;
  const shown = selectedScreen === "typical" ? "everyone" : selectedScreen;
  const shownViewerId = Number(shown) || null;
  const [scopes, setScopes] = useState<Record<number, "viewer" | "everyone">>(() => {
    try {
      return JSON.parse(sessionStorage.getItem("ether.recommendations.scopes") ?? "{}");
    } catch {
      return {};
    }
  });
  const editingFor = explicitEditor
    ? Number(explicitEditor)
    : shownViewerId && scopes[shownViewerId] === "viewer"
      ? shownViewerId
      : null;
  const canReorder = editingFor == null;
  const [selecting, setSelecting] = useState(false);
  const [checkedRows, setCheckedRows] = useState<Set<string>>(() => new Set());
  const selectionAnchor = useRef<string | null>(null);
  const clearSelection = useCallback(() => {
    selectionAnchor.current = null;
    setCheckedRows(new Set());
  }, []);
  const exitSelecting = useCallback(() => {
    setSelecting(false);
    clearSelection();
  }, [clearSelection]);
  useEffect(() => exitSelecting(), [pageKey, shownViewerId, editingFor, exitSelecting]);
  const [scopeRequest, setScopeRequest] = useState<{
    run: (viewer: number | null) => void;
    reorder?: boolean;
  } | null>(null);
  const jumpRow = useRef<string | null>(null);
  const [addedRow, setAddedRow] = useState<string | null>(null);
  const [highlightedRow, setHighlightedRow] = useState<string | null>(null);
  const workspaceScroll = useRef<HTMLDivElement>(null);
  const beforeRowEdits = useRef<RowPage | null>(null);
  const [childPickerOpen, setChildPickerOpen] = useState(false);
  const scopeChoiceRef = useRef<HTMLButtonElement>(null);
  const scopeTrigger = useRef<HTMLElement | null>(null);
  const cancelScope = useCallback(() => {
    setScopeRequest(null);
    scopeTrigger.current?.focus({ preventScroll: true });
  }, []);
  useEffect(() => {
    if (!scopeRequest) return;
    scopeChoiceRef.current?.focus({ preventScroll: true });
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      event.preventDefault();
      event.stopPropagation();
      cancelScope();
    };
    window.addEventListener("keydown", onKeyDown, true);
    return () => window.removeEventListener("keydown", onKeyDown, true);
  }, [scopeRequest, cancelScope]);
  const positionParam = Number(params.get("position"));
  const beforeParam = params.get("before");
  const configuringAdd = params.has("configure");
  useEffect(() => {
    if (pageKey) rememberRecommendationContext(pageKey, editingFor);
  }, [pageKey, editingFor]);
  const setQuery = useCallback(
    (patch: Record<string, string | null>) => {
      setParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          for (const [k, v] of Object.entries(patch)) {
            if (v === null) next.delete(k);
            else next.set(k, v);
          }
          return next;
        },
        { replace: true, preventScrollReset: true },
      );
    },
    [setParams],
  );

  const { viewers, error: viewersError } = useViewers();
  const previewAs = shownViewerId;
  const pages = useAsync(async () => {
    const r = await api.pages();
    return (Array.isArray(r) ? r : ((r as { pages?: PageSummary[] }).pages ?? [])) as PageSummary[];
  }, []);
  const addCollections = useAsync(async () => {
    if (pageKey || (!addParam?.startsWith("collection:") && !addParam?.startsWith("collections:")))
      return null;
    const ids = addParam.startsWith("collections:")
      ? collectionIdsFromAddParam(addParam)
      : [addParam.slice("collection:".length)];
    const all = await api.collections();
    return all.filter((c) => c.id && ids.includes(c.id));
  }, [pageKey, addParam]);
  const doc = useAsync<PageDoc | null>(
    (signal) => (pageKey ? api.page(pageKey, signal) : Promise.resolve(null)),
    [pageKey],
  );
  const sources = useAsync(
    (signal) => (pageKey ? api.pageSources(pageKey, signal) : Promise.resolve(null)),
    [pageKey],
  );

  // ---- the draft ------------------------------------------------------------
  const [draft, setDraft] = useState<RowPage | null>(null);
  const [adopted, setAdopted] = useState<PageDoc | null | undefined>(undefined);
  const [originalBase, setOriginalBase] = useState<RowPage | null>(null);
  const [recovery, setRecovery] = useState<{ page: RowPage; base?: RowPage } | null>(null);
  const [conflict, setConflict] = useState(false);
  const [changeDetails, setChangeDetails] = useState(false);
  const [limits, setLimits] = useState<Record<number, string>>({});
  const [previewRefresh, setPreviewRefresh] = useState(0);
  if (doc.data !== adopted) {
    setAdopted(doc.data);
    if (doc.data) {
      const incoming = normalizePins(doc.data.page);
      const current = loadDraft(incoming.key, incoming.revision);
      const kept = current && hasPageChanges(incoming, normalizePins(current)) ? current : null;
      const resumedRecovery = kept != null && kept.revision < incoming.revision;
      const stored = peekDraft(incoming.key, incoming.revision);
      const stale = stored ? normalizePins(stored) : null;
      const base = stale ? readDraftBase(stale) : undefined;
      const diverged =
        stale &&
        hasPageChanges(incoming, stale) &&
        (!base || hasPageChanges(normalizePins(base), stale));
      const rebased = !kept && diverged && base ? rebasePage(base, stale, incoming) : null;
      setRecovery(diverged && !rebased ? { page: stale, base } : null);
      setOriginalBase(resumedRecovery ? (readDraftBase(kept) ?? null) : null);
      setConflict(resumedRecovery);
      setDraft(normalizePins(kept ?? rebased ?? incoming));
    } else {
      setDraft(null);
      setRecovery(null);
      setOriginalBase(null);
      setConflict(false);
    }
  }
  const normalizedSaved = useMemo(
    () => (doc.data ? normalizePins(doc.data.page) : null),
    [doc.data],
  );
  const saved = originalBase?.key === pageKey ? originalBase : normalizedSaved;
  const dirty = Boolean(draft && saved && hasPageChanges(saved, draft));
  useEffect(() => {
    if (!draft || !saved || normalizedSaved?.key !== pageKey) return;
    // Keep recovered edits active at this revision while retaining their original save base.
    storeDraft(dirty ? draft : null, saved.key, normalizedSaved.revision);
    if (!recovery) clearSubmittedDrafts(saved.key, normalizedSaved.revision - 1);
    if (dirty) {
      try {
        localStorage.setItem(draftBaseKey(saved), JSON.stringify(saved));
      } catch {
        /* Storage can be unavailable. */
      }
    }
  }, [draft, saved, dirty, recovery, normalizedSaved, pageKey]);
  // No "Leave site?" prompt: the draft is kept in local storage, which is
  // what "kept if you leave" promises.

  const [saveSummary, setSaveSummary] = useState<{
    message?: string;
    previewViewer?: number;
    shared: { viewer: number; row: string; held?: boolean }[];
  } | null>(null);
  useEffect(() => {
    if (!saveSummary || saveSummary.shared.length || saveSummary.previewViewer) return;
    const timer = window.setTimeout(() => setSaveSummary(null), 5000);
    return () => window.clearTimeout(timer);
  }, [saveSummary]);
  useEffect(() => {
    if (!saveSummary) return;
    const dismiss = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !event.defaultPrevented) setSaveSummary(null);
    };
    window.addEventListener("keydown", dismiss);
    return () => window.removeEventListener("keydown", dismiss);
  }, [saveSummary]);
  const [pending, setPending] = useState<Pending | null>(null);
  const [collectionPlacement, setCollectionPlacement] = useState(false);
  const [drawer, setDrawer] = useState<DrawerState | null>(null);
  const [at, setAt] = useState<Date | null>(null);
  const [dedupeMove, setDedupeMove] = useState<{ context: string; preview: PagePreview } | null>(
    null,
  );
  const [hidePreview, setHidePreview] = useState<{
    context: string;
    before: PagePreview;
    row: string;
  } | null>(null);
  const [childSetup, setChildSetup] = useState(() => params.get("task") === "child");
  const settingsOpen = params.get("settings") === "1";
  const [settingsFooter, setSettingsFooter] = useState<HTMLDivElement | null>(null);
  const setSettingsOpen = (open: boolean) =>
    setParams(
      (current) => {
        const next = new URLSearchParams(current);
        if (open) next.set("settings", "1");
        else next.delete("settings");
        return next;
      },
      { replace: true, preventScrollReset: true },
    );
  const [saving, setSaving] = useState(false);

  // Rows still missing a required choice stay in the drawer until complete.
  const pendingSource = pending
    ? sources.data?.sources.find((s) => s.kind === pending.row.source.kind)
    : undefined;
  const pendingComplete = Boolean(
    pending &&
    !audienceNeedsViewer(pending.row.placement) &&
    hasCollectionCardSelection(pending.row) &&
    (pending.row.source.collectionId ||
      !(pendingSource?.params ?? []).some(
        (p) => p.required && !pending.row.source.params?.[p.key],
      )),
  );
  const pendingShown = pending && pendingComplete && !collectionPlacement ? pending : null;
  const incompleteAudience =
    draft &&
    (draft.rows.some((row) => audienceNeedsViewer(row.placement)) ||
      draft.variants?.some((variant) =>
        variant.rows.some((row) => audienceNeedsViewer(row.placement)),
      ));
  const previewPage = useMemo(() => {
    if (!draft) return null;
    const page = pendingShown ? insertPending(draft, pendingShown) : draft;
    if (!incompleteAudience) return normalizePins(page);
    // Keep showing the last saved audience while an editor is choosing viewers.
    const audience = (placement: RowPlacement, fallback?: RowPlacement) =>
      audienceNeedsViewer(placement)
        ? { ...placement, audience: fallback?.audience ?? { mode: "everyone" as const } }
        : placement;
    return normalizePins({
      ...page,
      rows: page.rows.map((row) => ({
        ...row,
        placement: audience(
          row.placement,
          saved?.rows.find((base) => base.id === row.id)?.placement,
        ),
      })),
      variants: page.variants?.map((variant) => ({
        ...variant,
        rows: variant.rows.map((override) => {
          const base = saved?.rows.find((row) => row.id === override.row);
          return override.placement
            ? {
                ...override,
                placement: audience(
                  override.placement,
                  base && effectiveRow(saved!, base, variant.viewer).placement,
                ),
              }
            : override;
        }),
      })),
    });
  }, [draft, pendingShown, incompleteAudience, saved, editingFor]);

  // ---- the live preview -------------------------------------------------------
  const atIso = at?.toISOString() ?? null;
  const previewScope = useMemo(
    () => ({ pageKey, previewAs, atIso, editingFor }),
    [pageKey, previewAs, atIso, editingFor],
  );
  const [previewResult, setPreviewResult] = useState<{
    scope: typeof previewScope;
    data: PagePreview;
  } | null>(null);
  const [previewFailure, setPreviewFailure] = useState<{
    scope: typeof previewScope;
    sig: string;
    error: unknown;
  } | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const previewSig = previewPage
    ? JSON.stringify({
        p: dirty || pendingShown ? previewPage : null,
        k: previewPage.key,
        r: previewPage.revision,
        refresh: previewRefresh,
      })
    : null;
  const dedupeContext = JSON.stringify([pageKey, previewAs, atIso]);
  // Keep the last result during draft edits, but discard it on every viewer or time switch.
  if (previewResult && previewResult.scope !== previewScope) setPreviewResult(null);
  const response = previewResult?.scope === previewScope ? previewResult.data : null;
  const previewRating =
    previewAs != null
      ? (limits[previewAs] ??
        response?.access?.ageLimit ??
        viewers?.find(({ id }) => id === previewAs)?.ageLimit)
      : undefined;
  const preview = useMemo(() => {
    if (!response || !previewRating || !response.rows) return response;
    const rows = response.rows.map((row) => checkLivePreview(row, previewRating));
    const removed = response.rows.filter((row, index) => !row.ghost && rows[index]?.ghost);
    if (!removed.length && rows.every((row, index) => row === response.rows?.[index]))
      return response;
    const counted = removed.filter((row) => !row.present.surface && row.kind !== FEATURED_BANNER);
    const pinned = counted.filter((row) => row.mode === "pinned").length;
    return {
      ...response,
      rows,
      summary: {
        ...response.summary,
        rows: Math.max(0, response.summary.rows - counted.length),
        pinned: Math.max(0, response.summary.pinned - pinned),
        auto: Math.max(0, response.summary.auto - (counted.length - pinned)),
      },
    };
  }, [response, previewRating, locale]);
  const previewError =
    previewFailure?.scope === previewScope && previewFailure.sig === previewSig
      ? previewFailure.error
      : null;
  const previewContext = useMemo(
    () => ({
      ...(previewAs !== null ? { viewer: previewAs } : {}),
      at: atIso ?? new Date().toISOString(),
      // Use the same instant for the page and the Content tab, including when set to Now.
    }),
    [previewScope, previewSig],
  );
  useEffect(() => {
    if (!previewSig || !previewPage) return;
    const ctl = new AbortController();
    setPreviewing(true);
    const timer = window.setTimeout(() => {
      api
        .previewPage(
          previewPage.key,
          {
            page: dirty || pendingShown ? previewPage : undefined,
            ...previewContext,
          },
          ctl.signal,
        )
        .then((p) => {
          if (ctl.signal.aborted) return;
          setPreviewResult({ scope: previewScope, data: p });
          setPreviewFailure(null);
        })
        .catch((e) => {
          if (!ctl.signal.aborted && !isAbort(e))
            setPreviewFailure({ scope: previewScope, sig: previewSig, error: e });
        })
        .finally(() => {
          if (!ctl.signal.aborted) setPreviewing(false);
        });
    }, 250);
    return () => {
      window.clearTimeout(timer);
      ctl.abort();
    };
    // previewSig captures every input.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [previewSig, previewScope]);

  // ---- derived ----------------------------------------------------------------------
  const viewerById = useMemo(() => new Map((viewers ?? []).map((v) => [v.id, v])), [viewers]);
  const editingViewer = editingFor != null ? (viewerById.get(editingFor) ?? null) : null;
  const summary = pages.data?.find((p) => p.key === pageKey);
  const pageLibrary = doc.data?.library ?? null;
  const libraries = useMemo(
    () => doc.data?.libraries ?? sources.data?.libraries ?? (pageLibrary ? [pageLibrary] : []),
    [doc.data, sources.data, pageLibrary],
  );

  const isLibraryPage = Boolean(pageLibrary) || (pageKey ?? "").startsWith("library:");
  const collectionSpecs = useAsync(
    () => (pageKey ? api.collections() : Promise.resolve([])),
    [pageKey],
  );
  const collectionById = useMemo(
    () => new Map(collectionSpecs.data?.map((spec) => [spec.id, spec])),
    [collectionSpecs.data],
  );
  const pageSources = useMemo(
    () =>
      sources.data?.sources.map((source) => ({
        ...source,
        title: t(source.title),
        description: t(source.description),
        params: source.params?.map((param) => ({
          ...param,
          label: t(param.label),
          choices: param.choices?.map((choice) => ({ ...choice, label: t(choice.label) })),
        })),
      })),
    [sources.data, locale],
  );
  const sourceByKind = useMemo(
    () => new Map((pageSources ?? []).map((source) => [source.kind, source])),
    [pageSources],
  );
  const savedIds = useMemo(() => new Set(saved?.rows.map((r) => r.id) ?? []), [saved]);

  const rowLibraryName = (row?: PageRow, library?: string) =>
    library ||
    pageLibrary?.name ||
    (!row?.scope.perLibrary && row?.scope.libraries?.length === 1
      ? libraries.find((entry) => entry.id === row.scope.libraries?.[0])?.name
      : undefined);

  const nameOf = (row?: PageRow, library?: string) => {
    if (!row) return t("Row");
    const source = sourceByKind.get(row.source.kind);
    if (row.source.kind === "picked-by-ether") return t("Picked by Ether");
    const collection = row.source.collectionId ?? row.source.params?.collection;
    const previewRow = preview?.rows?.find((entry) => entry.rowId === row.id);
    const titleLibrary = rowLibraryName(row, library);
    return (
      fillLibrary(row.name ?? "", titleLibrary) ||
      (collection &&
        (collectionById.get(collection)?.name ??
          source?.collectionNames?.[collection] ??
          source?.refs?.find((ref) => ref.value === collection)?.label)) ||
      (previewRow && fillLibrary(previewRowName(previewRow, source?.title), titleLibrary)) ||
      (row.source.kind === "continue" ? t("Continue Watching") : source?.title) ||
      t("Row")
    );
  };
  const display: DisplayRow[] = useMemo(() => {
    const rows = preview?.rows ?? [];
    return (previewPage?.rows ?? [])
      .filter((row) => row.source.kind !== FEATURED_BANNER)
      .flatMap((stored) => {
        const matches = rows
          .filter((row) => (row.rowId ?? row.present.rowId) === stored.id)
          .map((row) => ({ ...row, rowId: stored.id }));
        const shown = matches.filter((row) => !row.ghost);
        if (shown.length) return shown;
        if (matches[0]) return [matches[0]];
        const source = sourceByKind.get(stored.source.kind);
        const scoped =
          stored.scope.perLibrary && !isLibraryPage
            ? rowScopeLibraries(stored.scope, libraries, source).slice(0, MAX_ROWS_PER_LIBRARY_ROW)
            : [];
        return (scoped.length ? scoped : [undefined]).map((library) => ({
          hubId: library ? `${stored.id}@${library.id}` : stored.id,
          rowId: stored.id,
          library: library?.id,
          mode: stored.placement.mode,
          ghost: true,
          look: stored.look,
          personal: Boolean(source?.personal),
          present: {},
          kind: stored.source.kind,
          title:
            library && !stored.name
              ? `${nameOf(stored)} ${library.name}`
              : nameOf(stored, library?.name),
          items: [],
        }));
      })
      .map((row, index) => ({ row, index, position: index + 1 }));
  }, [
    preview,
    previewPage,
    sourceByKind,
    collectionById,
    editingFor,
    libraries,
    pageLibrary,
    isLibraryPage,
  ]);

  // Links from Collections and library tabs: ?row= opens a row, ?add= a new one.
  const handledLink = useRef<string | null>(null);
  useEffect(() => {
    if (!draft || !sources.data) return;
    const defaultCollectionSlot = !positionParam && /^collections?:/.test(addParam ?? "");
    if (defaultCollectionSlot && !preview && !previewError) return;
    const rowParam = params.get("row");
    const sig = `${draft.key}|${editingFor}|${rowParam}|${addParam}`;
    if (handledLink.current === sig) return;
    handledLink.current = sig;
    const listed = sources.data.sources;
    const linkedRow = (kind: string, ref: string) => {
      const builtIn =
        kind === "collection" && ref
          ? listed.find(
              (source) =>
                source.collectionId === ref ||
                Object.hasOwn(source.collectionNames ?? {}, ref) ||
                Object.values(source.collectionIds ?? {}).includes(ref),
            )
          : undefined;
      const source = builtIn ?? listed.find((source) => source.kind === kind);
      if (!source) return undefined;
      const refParam = source.params?.find((param) => param.type === "ref");
      const shelf = Object.entries(builtIn?.collectionIds ?? {}).find(([, id]) => id === ref)?.[0];
      const sourceParams = shelf
        ? { shelf }
        : !builtIn && ref && refParam
          ? { [refParam.key]: ref }
          : {};
      const row = rowForSource(source, sourceParams, { page: draft, editingFor });
      if (builtIn) row.source = { ...row.source, params: sourceParams, collectionId: ref };
      return row;
    };
    if (rowParam && draft.rows.some((r) => r.id === rowParam)) {
      setDrawer({ kind: "edit", rowId: rowParam });
    } else if (addParam?.startsWith("collections:")) {
      const alreadyOnPage = new Set(
        draft.rows
          .filter((row) => editorAudienceAllows(row, editingFor))
          .map((row) =>
            row.source.kind === "collection"
              ? row.source.params?.collection
              : row.source.collectionId,
          ),
      );
      let next = draft;
      const at = collectionPosition(draft, editingFor, positionParam, display);
      const beforeId = beforeParam === null ? rowIdAtOrAfter(at - 1) : beforeParam || null;
      for (const id of collectionIdsFromAddParam(addParam)) {
        if (alreadyOnPage.has(id)) continue;
        const row = linkedRow("collection", id);
        if (!row) continue;
        row.id = newRowId(next.rows.map((entry) => entry.id));
        row.placement = withMode(row.placement, "auto");
        next = insertPending(next, { row, beforeId, at });
      }
      if (next !== draft) setDraft(next);
      setQuery({ page: draft.key, add: null, position: null, before: null, configure: null });
    } else if (addParam) {
      const separator = listed.some((source) => source.kind === addParam)
        ? -1
        : addParam.indexOf(":");
      const kind = separator < 0 ? addParam : addParam.slice(0, separator);
      const ref = separator < 0 ? "" : addParam.slice(separator + 1);
      const at =
        kind === "collection"
          ? collectionPosition(draft, editingFor, positionParam, display)
          : draft.rows.filter((row) => row.source.kind !== FEATURED_BANNER).length + 1;
      const row = linkedRow(kind, ref);
      const rowSource = row ? listed.find((s) => s.kind === row.source.kind) : undefined;
      const rowComplete = Boolean(
        row &&
        !audienceNeedsViewer(row.placement) &&
        hasCollectionCardSelection(row) &&
        (row.source.collectionId ||
          !(rowSource?.params ?? []).some((p) => p.required && !row.source.params?.[p.key])),
      );
      if (row && rowComplete) {
        const existing =
          kind === "collection" && ref
            ? draft.rows.find(
                (r) =>
                  editorAudienceAllows(effectiveRow(draft, r, editingFor), editingFor) &&
                  effectiveRow(draft, r, editingFor).placement.mode !== "hide" &&
                  ((r.source.kind === "collection" && r.source.params?.collection === ref) ||
                    r.source.collectionId === ref),
              )
            : undefined;
        const existingRow = existing && effectiveRow(draft, existing, editingFor);
        if (existingRow && !positionParam) {
          setPending(null);
          setDrawer({ kind: "edit", rowId: existingRow.id });
        } else {
          const selectedRow = existingRow ?? row;
          const addedRow = { ...selectedRow, placement: withMode(selectedRow.placement, "auto") };
          if (configuringAdd) {
            setPending({
              row: addedRow,
              beforeId: beforeParam === null ? rowIdAtOrAfter(at - 1) : beforeParam || null,
              at,
            });
            setDrawer({ kind: "add", at, picking: false });
          } else if (kind === "collection" && !positionParam && !existingRow) {
            setPending({ row: addedRow, beforeId: rowIdAtOrAfter(at - 1), at });
            setCollectionPlacement(true);
          } else {
            setPending(null);
            setDraft(
              insertPending(draft, {
                row: addedRow,
                beforeId: beforeParam === null ? rowIdAtOrAfter(at - 1) : beforeParam || null,
                at,
              }),
            );
            setDrawer({ kind: "edit", rowId: addedRow.id });
          }
        }
        setQuery({ page: draft.key, add: null, position: null, before: null, configure: null });
      } else {
        if (row)
          setPending({
            row: {
              ...row,
              placement: withMode(row.placement, "auto"),
            },
            beforeId: null,
            at,
          });
        setDrawer({ kind: "add", at, picking: !row });
      }
    }
  }, [
    draft,
    sources.data,
    params,
    addParam,
    editingFor,
    positionParam,
    beforeParam,
    configuringAdd,
    setQuery,
    preview,
    previewError,
    display,
  ]);

  // ---- edits --------------------------------------------------------------------------
  const update = (fn: (p: RowPage) => RowPage, _prefer?: string) =>
    setDraft((d) => (d ? fn(d) : d));
  const updateRow = (row: PageRow) => {
    if (!draft) return;
    const prior = pending?.row.id === row.id ? pending.row : rowOf(row.id);
    if (
      row.pickedHub &&
      prior &&
      (!equalValue(row.source, prior.source) || !equalValue(row.scope, prior.scope))
    ) {
      row = { ...row, pickedHub: undefined };
    }
    if (pending && pending.row.id === row.id) {
      setPending({ ...pending, row });
      return;
    }
    const base = rowOf(row.id);
    if (!base) return;
    const current = effectiveRow(draft, base, editingFor);
    if (equalValue(current, row)) return;
    withScope((scope) => {
      if (scope == null || (isViewerOnlyRow(base, scope) && isViewerOnlyRow(row, scope))) {
        beforeRowEdits.current ??= draft;
        update((page) => replaceRow(page, row));
        return;
      }
      const target = effectiveRow(draft, base, scope);
      const look = applyChangedFields(target.look, current.look, row.look);
      const placement = applyChangedFields(target.placement, current.placement, row.placement);
      if (equalValue(look, target.look) && equalValue(placement, target.placement)) return;
      beforeRowEdits.current ??= draft;
      update((page) =>
        setOverride(page, scope, row.id, {
          ...(!equalValue(look, target.look) ? { look } : {}),
          ...(!equalValue(placement, target.placement) ? { placement } : {}),
        }),
      );
    });
  };
  const rowOf = (id: string | undefined) =>
    id && draft ? draft.rows.find((r) => r.id === id) : undefined;
  const effective = (id: string | undefined) => {
    const r = rowOf(id);
    return r && draft ? effectiveRow(draft, r, editingFor) : undefined;
  };

  /** The page row displayed at or after a position, to insert or move before it. */
  const rowIdAtOrAfter = (index: number, skip?: string): string | null => {
    for (let i = Math.max(0, index); i < display.length; i++) {
      const id = display[i]!.row.rowId;
      if (id && id !== skip && rowOf(id)) return id;
    }
    return null;
  };

  const openAdd = (at: number, beforeIndex?: number) => {
    exitSelecting();
    setPending(null);
    setDrawer({ kind: "add", at, picking: true, beforeIndex });
  };
  const openRow = (d: DisplayRow) => {
    if (selecting) return;
    const id = d.row.rowId;
    if (!id || pending?.row.id === id || !rowOf(id)) return;
    setPending(null);
    setDrawer({ kind: "edit", rowId: id, hubId: d.row.hubId });
  };
  const pickSource = (source: PageSource, params: Record<string, string>) => {
    if (!draft || drawer?.kind !== "add") return;
    const index = drawer.beforeIndex ?? drawer.at - 1;
    const beforeId = index < 0 ? null : rowIdAtOrAfter(index);
    const keep = pending?.row;
    const collectionCards = source.kind === "collection-cards";
    const row = rowForSource(source, params, {
      page: draft,
      editingFor,
      libraries:
        collectionCards || source.kind === "picked-by-ether" ? undefined : keep?.scope.libraries,
      perLibrary:
        collectionCards || source.kind === "picked-by-ether" ? undefined : keep?.scope.perLibrary,
    });
    if (source.kind === SEASONAL) {
      row.source.seasonal = keep?.source.seasonal ?? defaultSeasonal(sources.data?.seasonalOptions);
      row.scope.perLibrary = undefined;
    }
    const existing =
      !keep && source.kind !== "picked-by-ether"
        ? draft.rows.find(
            (candidate) =>
              sourceIdentity(candidate, source) === sourceIdentity(row, source) &&
              editorAudienceAllows(effectiveRow(draft, candidate, editingFor), editingFor),
          )
        : undefined;
    setPending({
      duplicate: existing ? row : undefined,
      row: existing
        ? effectiveRow(draft, existing, editingFor)
        : keep
          ? {
              ...row,
              id: keep.id,
              collectionPage: collectionCards ? keep.collectionPage : undefined,
              look: collectionCards && keep.source.kind !== source.kind ? {} : keep.look,
              placement: keep.placement,
            }
          : row,
      beforeId,
      at: drawer.at,
    });
    setDrawer({ ...drawer, picking: false });
  };
  const changeSource = () => {
    if (!drawer) return;
    if (drawer.kind === "add") return setDrawer({ ...drawer, picking: true });
    // Editing: the same drawer becomes the picker; the row keeps its look and placement.
    const row = rowOf(drawer.rowId);
    if (!row || !draft) return;
    const at = (display.find((d) => d.row.rowId === row.id)?.position ?? draft.rows.length) || 1;
    const beforeId = draft.rows[draft.rows.findIndex((r) => r.id === row.id) + 1]?.id ?? null;
    setPending({ row, beforeId, at });
    setDrawer({ kind: "add", at, picking: true, replacing: true });
  };
  const closeDrawer = () => {
    setScopeRequest(null);
    beforeRowEdits.current = null;
    setPending(null);
    setDrawer(null);
    setCollectionPlacement(false);
    if (params.get("row") || params.get("add")) setQuery({ row: null, add: null });
  };
  const cancelRowDrawer = () => {
    if (beforeRowEdits.current) setDraft(beforeRowEdits.current);
    closeDrawer();
  };
  function insertPending(page: RowPage, entry: Pending) {
    const row = {
      ...entry.row,
      placement: withMode(
        entry.row.placement,
        entry.row.placement.mode === "hide" ? "hide" : "auto",
      ),
    };
    return pinRowsInListOrder(insertRow(page, row, entry.beforeId));
  }
  function allowExplicitPick(page: RowPage, row: PageRow): RowPage {
    const source = sourceByKind.get(row.source.kind);
    const audience = row.placement.audience;
    const viewer =
      audience.mode === "only" && audience.viewers?.length === 1 ? audience.viewers[0] : undefined;
    if (source && !row.pickedHub && row.placement.mode !== "hide") {
      page = {
        ...page,
        excludedPicks: page.excludedPicks?.filter(
          (pick) =>
            pick.viewer !== viewer || sourceIdentity(pick, source) !== sourceIdentity(row, source),
        ),
      };
    }
    return page;
  }
  const addToDraft = (entry: Pending) => {
    if (!draft) return;
    const addFor = (viewer: number | null) => {
      if (viewer == null || viewer === editingFor) return entry;
      const row = {
        ...entry.row,
        id:
          rowOf(entry.row.id) && !isViewerOnlyRow(rowOf(entry.row.id), viewer)
            ? newRowId(draft.rows.map((row) => row.id))
            : entry.row.id,
        placement: {
          ...entry.row.placement,
          audience: { mode: "only" as const, viewers: [viewer] },
        },
      };
      return { ...entry, row };
    };
    const viewerEntry = needsScopeChoice() ? addFor(shownViewerId) : entry;
    if (
      !hasPageChanges(draft, insertPending(draft, entry)) &&
      !hasPageChanges(draft, insertPending(draft, viewerEntry))
    ) {
      closeDrawer();
      return;
    }
    withScope((viewer) => {
      const scoped = viewer == null ? entry : viewerEntry;
      update((p) => allowExplicitPick(insertPending(p, scoped), scoped.row), scoped.row.id);
      setAddedRow(scoped.row.id);
      closeDrawer();
    });
  };
  const commitAdd = () => {
    if (pending && pendingComplete) addToDraft(pending);
  };
  const commitCopy = () => {
    if (pending?.duplicate) addToDraft({ ...pending, row: pending.duplicate });
  };
  const pickSourceForRow = (row: PreviewRow, page: RowPage) => {
    const source = sourceByKind.get(row.kind);
    return source
      ? rowForSource(source, {}, { page, editingFor: null }).source
      : { kind: row.kind };
  };
  const deleteStoredRow = (
    page: RowPage,
    row: PageRow,
    scope: number | null,
    pick?: PreviewRow,
  ) => {
    const next = removeRow(page, row.id);
    const hub = pick?.hubId ?? row.pickedHub;
    if (!hub) return next;
    const viewer = scope ?? undefined;
    const source = pick ? pickSourceForRow(pick, page) : row.source;
    const picks = (next.excludedPicks ?? []).filter(
      (entry) => entry.hub !== hub || entry.viewer !== viewer,
    );
    return { ...next, excludedPicks: [...picks, { hub, source, viewer }] };
  };
  const removeStoredRow = (rowId: string, scope = editingFor, pick?: PreviewRow) => {
    const row = rowOf(rowId);
    if (!row) return;
    if (scope == null || isViewerOnlyRow(row, scope)) {
      update((page) => deleteStoredRow(page, row, scope, pick));
    } else
      update((p) => {
        const base = p.rows.find((candidate) => candidate.id === rowId);
        if (!base) return p;
        const current = effectiveRow(p, base, scope);
        if (current.placement.mode !== "hide")
          return setOverride(p, scope, rowId, {
            placement: withMode(current.placement, "hide"),
          });
        if (base.placement.mode === "hide")
          return setOverride(p, scope, rowId, {
            placement: withMode(current.placement, "auto"),
          });
        return equalValue(current.look, base.look)
          ? clearOverride(p, scope, rowId)
          : setOverride(p, scope, rowId, { placement: undefined });
      });
  };
  const moveListRow = (from: number, to: number) => {
    const dragged = display[from];
    const target = display[to];
    if (!canReorder || !dragged || !target || from === to) return;
    if (target.row.rowId && target.row.rowId === dragged.row.rowId) {
      const base = rowOf(dragged.row.rowId);
      const fromLib = dragged.row.library;
      const toLib = target.row.library;
      if (!base || !fromLib || !toLib || fromLib === toLib) return;
      const supported = sourceByKind.get(base.source.kind)?.libraries;
      const previous = base.scope.libraries?.length
        ? base.scope.libraries
        : (supported ??
          display.filter((d) => d.row.rowId === base.id).flatMap((d) => d.row.library ?? []));
      const fromAt = previous.indexOf(fromLib);
      const toAt = previous.indexOf(toLib);
      if (fromAt < 0 || toAt < 0) return;
      const order = arrayMove(previous, fromAt, toAt);
      if (equalValue(order, previous)) return;
      withReorderScope(() =>
        update((p) => replaceRow(p, { ...base, scope: { ...base.scope, libraries: order } })),
      );
      return;
    }
    if (!dragged.row.rowId) return;
    let at = to;
    if (to > from) {
      while (at < display.length && display[at]?.row.rowId === target.row.rowId) at++;
    } else if (target.row.rowId) {
      while (at > 0 && display[at - 1]?.row.rowId === target.row.rowId) at--;
    }
    reorder(dragged, rowIdAtOrAfter(at, dragged.row.rowId));
  };

  function reorder(item: DisplayRow, beforeId: string | null) {
    const base = rowOf(item.row.rowId);
    if (!draft || !base || base.id === beforeId) return;
    const moved = insertRow(draft, base, beforeId);
    if (moved.rows.every((row, index) => row.id === draft.rows[index]?.id)) return;
    const pick = isResolvedPick(item.row) ? item.row : undefined;
    withReorderScope(() => {
      if (preview) setDedupeMove({ context: dedupeContext, preview });
      update((page) => {
        const current = page.rows.find((row) => row.id === base.id);
        if (!current || (beforeId && !page.rows.some((row) => row.id === beforeId))) return page;
        // A resolved pick owns a generic slot. Moving that slot alone would
        // let the next preview rank a different shelf into the same position.
        const row = pick
          ? {
              ...current,
              source: pickSourceForRow(pick, page),
              pickedHub: pick.hubId,
              name: pick.title,
            }
          : current;
        return pinRowsInListOrder(insertRow(page, row, beforeId));
      });
    });
  }

  const [previewOpen, setPreviewOpen] = useState(false);

  // ---- save / discard / reset ----------------------------------------------------------
  const save = async () => {
    if (!draft || !saved || !dirty || incompleteAudience || childSetup || saving) return;
    setSaving(true);
    try {
      const scope = saveScope(saved, draft);
      let submitted = normalizePins(draft);
      const addedShared = (page: RowPage) =>
        page.rows.some(
          (row) =>
            !saved.rows.some((old) => old.id === row.id) &&
            (row.placement.audience?.mode ?? "everyone") === "everyone",
        );
      const loadImpact = (page: RowPage) =>
        editingFor == null && addedShared(page)
          ? api.pageImpact(page.key, page).catch(() => null)
          : Promise.resolve(null);
      let impact = await loadImpact(submitted);
      let next: PageDoc;
      try {
        next = await api.putPage(submitted, scope);
      } catch (error) {
        if (!(error instanceof ApiError) || ![409, 412].includes(error.status)) throw error;
        const latest = await api.page(draft.key);
        const rebased = rebasePage(saved, draft, latest.page);
        if (!rebased) throw error;
        submitted = normalizePins(rebased);
        impact = await loadImpact(submitted);
        next = await api.putPage(submitted, scope);
      }
      toast.success(t("Saved. {page} updated.", { page: pageName }));
      const inherited = impact?.sharedRowViewers;
      if (live.current.pageKey !== draft.key) return;
      const newest = live.current.draft;
      const queued = newest && newest !== draft ? rebasePage(draft, newest, next.page) : null;
      if (newest && newest !== draft && !queued) {
        setRecovery({ page: newest, base: draft });
        storeDraft(newest, saved.key, saved.revision);
        try {
          localStorage.setItem(draftBaseKey(draft), JSON.stringify(draft));
        } catch {
          /* Keep recovery in memory if storage is unavailable. */
        }
      } else {
        clearSubmittedDrafts(saved.key, next.page.revision);
        setRecovery(null);
      }
      if (queued) storeDraft(queued, next.page.key, next.page.revision);
      setOriginalBase(null);
      doc.setData(next);
      void pages.reload();
      setConflict(false);
      const added = next.page.rows.filter(
        (row) =>
          !saved.rows.some((old) => old.id === row.id) &&
          (row.placement.audience?.mode ?? "everyone") === "everyone",
      );
      const shared =
        editingFor == null
          ? (next.page.variants ?? []).flatMap((variant) =>
              added
                .filter((row) => {
                  const placement = effectiveRow(next.page, row, variant.viewer).placement;
                  return (
                    placement.mode !== "hide" &&
                    (row.source.kind !== "picked-by-ether" ||
                      !(variant.onlyFixed ?? next.page.onlyFixed))
                  );
                })
                .map((row) => ({ viewer: variant.viewer, row: row.id })),
            )
          : [];
      setSaveSummary({
        previewViewer: editingViewer?.id,
        shared: [
          ...(inherited
            ? Object.entries(inherited).flatMap(([row, people]) =>
                people.map((person) => ({ viewer: person.id, row })),
              )
            : shared),
          ...Object.entries(impact?.notAddedRowViewers ?? {}).flatMap(([row, people]) =>
            people.map((person) => ({ viewer: person.id, row, held: true })),
          ),
        ],
      });
    } catch (e) {
      if (e instanceof ApiError && (e.status === 409 || e.status === 412)) {
        setConflict(true);
        toast.error(t("Someone else saved this page"), {
          description: t("Your draft is still here."),
        });
      } else toast.error(t("Couldn't save the page"), { description: errorMessage(e) });
    } finally {
      setSaving(false);
    }
  };
  const hideShared = async (viewer: number, id: string, held?: boolean) => {
    if (!saved || dirty || saving) return;
    setSaving(true);
    try {
      const latest = await api.page(saved.key);
      const inherited = latest.page.rows.find((entry) => entry.id === id);
      const next = inherited
        ? await api.putPage(
            setOverride(latest.page, viewer, id, {
              placement: withMode(
                effectiveRow(latest.page, inherited, viewer).placement,
                held ? "auto" : "hide",
              ),
            }),
            viewer,
          )
        : latest;
      doc.setData(next);
      setSaveSummary(
        (current) =>
          current && {
            ...current,
            shared: current.shared.filter((item) => item.viewer !== viewer || item.row !== id),
          },
      );
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setSaving(false);
    }
  };
  const discard = async () => {
    if (!saved || !draft) return;
    if (
      !(await confirmDialog({
        title: t("Discard page changes?"),
        message: tn(
          changes,
          "You’ll lose {count} unsaved change.",
          "You’ll lose {count} unsaved changes.",
        ),
        confirmLabel: t("Discard"),
        tone: "danger",
      }))
    )
      return;
    if (live.current.draft !== draft) return;
    if (normalizedSaved) storeDraft(null, saved.key, normalizedSaved.revision);
    setOriginalBase(null);
    setConflict(false);
    setDraft(normalizePins(doc.data?.page ?? saved));
    setPending(null);
    setDrawer(null);
  };
  const loadTheirs = async () => {
    if (!draft || !saved || !normalizedSaved) return;
    const accepted = await confirmDialog({
      title: t("Open the latest version?"),
      message: (
        <ul className="list-disc space-y-1 ps-5">
          {changeList.map((change, index) => (
            <li key={index}>{change}</li>
          ))}
        </ul>
      ),
      confirmLabel: t("Keep my draft and open latest"),
    });
    if (!accepted || live.current.draft !== draft) return;
    try {
      const latest = await api.page(draft.key);
      if (live.current.draft !== draft) return;
      if (normalizedSaved.revision !== draft.revision) {
        storeDraft(draft, draft.key, draft.revision);
        storeDraft(null, draft.key, normalizedSaved.revision);
      }
      setOriginalBase(null);
      setConflict(false);
      doc.setData(latest);
      setDraft(latest.page);
    } catch (error) {
      toast.error(errorMessage(error));
    }
  };
  const discardRecovery = () => {
    if (!recovery || normalizedSaved?.key !== pageKey) return;
    clearSubmittedDrafts(normalizedSaved.key, normalizedSaved.revision - 1);
    setRecovery(null);
  };
  const recover = () => {
    if (!recovery || recovery.page.key !== pageKey || dirty || saving) return;
    setOriginalBase(recovery.base ?? null);
    setDraft(recovery.page);
    setConflict(true);
    setRecovery(null);
  };
  const [confirmReset, setConfirmReset] = useState(false);
  /** Puts the page's default rows in the draft: Save keeps them, Discard drops them. */
  // The default rows load from the server. While they do, the buttons that
  // ask for them wait, and the answer is used only if the draft is still the
  // one it was asked for: a page change, an edit or Edit for a viewer drops it.
  const [loadingTemplate, setLoadingTemplate] = useState(false);
  const templateRequest = useRef(0);
  const live = useRef({ draft, pageKey, editingFor });
  useEffect(() => {
    live.current = { draft, pageKey, editingFor };
  });
  /** Drops a pending request for the default rows: its answer won't be used. */
  const dropTemplateRequest = () => {
    templateRequest.current++;
    setLoadingTemplate(false);
  };
  useEffect(dropTemplateRequest, [pageKey]);
  useEffect(() => () => void templateRequest.current++, []);
  const resetPage = async () => {
    if (!draft || !pageKey || editingFor != null || loadingTemplate) return;
    const asked = { draft, pageKey };
    const id = ++templateRequest.current;
    setLoadingTemplate(true);
    let tpl: RowPage;
    try {
      tpl = await api.pageTemplate(pageKey);
    } catch (e) {
      if (id === templateRequest.current) {
        setLoadingTemplate(false);
        toast.error(t("Couldn't load the default rows"), { description: errorMessage(e) });
      }
      return;
    }
    if (id !== templateRequest.current) return;
    setLoadingTemplate(false);
    const now = live.current;
    if (now.pageKey !== asked.pageKey || now.editingFor != null || now.draft !== asked.draft) {
      toast.error(t("The page changed while the default rows loaded: try again"));
      return;
    }
    const next = normalizePins({ ...tpl, key: asked.draft.key, revision: asked.draft.revision });
    if (!hasPageChanges(asked.draft, next)) {
      setConfirmReset(false);
      return;
    }
    withScope((viewer) => {
      setConfirmReset(false);
      if (viewer != null || live.current.draft !== asked.draft) return;
      setDraft(next);
      toast.success(t("Default rows are in the draft: save the page to keep them"));
    });
  };

  // ---- pickers -----------------------------------------------------------------------
  const pageOptions = useMemo(
    () =>
      (pages.data ?? []).map((p) => {
        const current = p.key === pageKey;
        const kept = current ? draft : peekDraft(p.key);
        const edited = current ? dirty : Boolean(kept);
        return {
          value: p.key,
          label: edited ? `${p.name} •` : p.name,
          group: p.key === PAGE_HOME ? t("Everywhere") : experienceLabel(p.experience),
          icon: p.key === PAGE_HOME ? <Sparkles size={14} /> : <Library size={14} />,
          hint: edited ? t("Unsaved changes") : "",
        };
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [pages.data, locale, pageKey, draft, dirty],
  );
  /** A viewer's name, with their age limit when they have one ("Luca · up to PG"). */
  // ---- layout ------------------------------------------------------------------------
  const pageName = summary?.name ?? (pageKey === PAGE_HOME ? t("Home") : t("This page"));

  const changeList: string[] = [];
  if (draft && saved) {
    for (const edit of rowEdits(saved, draft)) {
      const row = nameOf(edit.row ?? edit.old);
      changeList.push(
        !edit.old
          ? t("Added {row}", { row })
          : !edit.row
            ? t("Removed {row}", { row })
            : edit.moved
              ? t("Moved {row}", { row })
              : t("Changed {row}", { row }),
      );
    }
    for (const edit of variantEdits(saved, draft)) {
      const viewer = viewerById.get(edit.viewer);
      const name = viewer ? viewerName(viewer) : String(edit.viewer);
      for (const item of edit.rows) {
        const draftRow = draft.rows.find((row) => row.id === item.id);
        const savedRow = saved.rows.find((row) => row.id === item.id);
        if (item.row?.hub || item.old?.hub) {
          changeList.push(t("Changed row suggestions for {viewer}", { viewer: name }));
          continue;
        }
        const row = nameOf(draftRow ?? savedRow);
        const before = savedRow ? effectiveRow(saved, savedRow, edit.viewer).placement : undefined;
        const after = draftRow ? effectiveRow(draft, draftRow, edit.viewer).placement : undefined;
        if (!savedRow && draftRow) continue;
        changeList.push(
          after?.mode === "hide" && before?.mode !== "hide"
            ? t("Hid {row} for {viewer}", { row, viewer: name })
            : before?.mode === "hide" && after?.mode !== "hide"
              ? t("Showed {row} again for {viewer}", { row, viewer: name })
              : t("Changed {row} for {viewer}", { row, viewer: name }),
        );
      }
      if (edit.onlyFixed)
        changeList.push(t("Changed row suggestions for {viewer}", { viewer: name }));
    }
    for (const key of pageSettingKeys) {
      if (key !== "excludedPicks" && !equalValue(saved[key], draft[key])) {
        changeList.push(
          {
            tuning: t("Changed page tuning"),
            skipHome: t("Changed whether to skip titles already on Home"),
            onlyFixed: t("Changed row suggestions"),
          }[key],
        );
      }
    }
  }
  const changes = changeList.length;
  const affected = useMemo(
    () =>
      draft && saved && dirty && !incompleteAudience
        ? (viewers ?? []).filter(
            (viewer) =>
              !equalValue(pageForViewer(saved, viewer.id), pageForViewer(draft, viewer.id)),
          )
        : [],
    [draft, saved, dirty, incompleteAudience, viewers],
  );
  const visibleRows = display.filter(({ row }) => isOnPreviewPage(row));
  const listRows = display;
  const selectableRows = new Map<string, DisplayRow>();
  for (const item of listRows) {
    const id = item.row.rowId;
    if (id && rowOf(id) && !selectableRows.has(id)) selectableRows.set(id, item);
  }
  const rowIds = [...selectableRows.keys()];
  const selectedIds = rowIds.filter((id) => checkedRows.has(id));
  const selectedIdSet = new Set(selectedIds);
  const selectedVisibleCount = countSelectedVisibleRows(
    listRows.map((item) => item.row.rowId),
    selectedIdSet,
  );
  const allChecked = selectedIds.length > 0 && selectedIds.length === rowIds.length;
  const toggleAllRows = () => {
    if (allChecked) clearSelection();
    else {
      selectionAnchor.current = null;
      setCheckedRows(new Set(rowIds));
    }
  };
  const toggleRow = (id: string, range: boolean, checked: boolean) => {
    const anchor = selectionAnchor.current;
    selectionAnchor.current = id;
    const from = range && anchor ? rowIds.indexOf(anchor) : -1;
    const to = rowIds.indexOf(id);
    const ids = from < 0 ? [id] : rowIds.slice(Math.min(from, to), Math.max(from, to) + 1);
    const next = new Set(selectedIds);
    for (const key of ids) {
      if (checked) next.add(key);
      else next.delete(key);
    }
    setCheckedRows(next);
  };
  const patchSelectedRows = (action: "show" | "hide" | "keep" | "skip") => {
    withScope((scope) => {
      update((page) =>
        selectedIds.reduce((next, id) => {
          const base = next.rows.find((row) => row.id === id);
          if (!base) return next;
          const row = effectiveRow(next, base, scope);
          const own = scope == null || isViewerOnlyRow(base, scope);
          if (action === "keep" || action === "skip") {
            const source = sourceByKind.get(row.source.kind);
            if (
              !source ||
              source.kind === "collection-cards" ||
              Boolean(row.look.skipRepeats) === (action === "skip")
            )
              return next;
            const look = { ...row.look, skipRepeats: action === "skip" || undefined };
            return own
              ? replaceRow(next, { ...row, look })
              : setOverride(next, scope, id, { look });
          }
          if ((row.placement.mode === "hide") === (action === "hide")) return next;
          const placement =
            action === "hide"
              ? withMode(row.placement, "hide")
              : withMode(
                  row.placement,
                  own || base.placement.mode === "hide" ? "auto" : base.placement.mode,
                  base.placement.position,
                );
          return own
            ? replaceRow(next, { ...row, placement })
            : setOverride(next, scope, id, { placement });
        }, page),
      );
      exitSelecting();
    });
  };
  const removableRows = (scope: number | null) =>
    selectedIds.filter((id) => scope == null || isViewerOnlyRow(rowOf(id), scope));
  const deleteSelectedRows = () =>
    withScope(async (scope) => {
      const ids = removableRows(scope);
      if (
        !ids.length ||
        !(await confirmDialog({
          title: t("Remove selected rows?"),
          confirmLabel: t("Remove"),
          tone: "danger",
          message: (
            <ul className="max-h-48 list-disc overflow-y-auto ps-5">
              {ids.map((id) => {
                const item = selectableRows.get(id);
                return item ? <li key={id}>{rowTitle(item.row, rowOf(id))}</li> : null;
              })}
            </ul>
          ),
        }))
      )
        return;
      update((page) =>
        ids.reduce((next, id) => {
          const row = next.rows.find((entry) => entry.id === id);
          if (!row || (scope != null && !isViewerOnlyRow(row, scope))) return next;
          const previewRow = selectableRows.get(id)?.row;
          return deleteStoredRow(
            next,
            row,
            scope,
            previewRow && isResolvedPick(previewRow) ? previewRow : undefined,
          );
        }, page),
      );
      exitSelecting();
    });
  useLayoutEffect(() => {
    if (!addedRow || drawer || collectionPlacement) return;
    const scrollEl = workspaceScroll.current;
    const scroller =
      scrollEl && scrollEl.scrollHeight > scrollEl.clientHeight
        ? scrollEl
        : (scrollEl?.closest<HTMLElement>(".workspace-scroll-root") ?? scrollEl);
    const row = document.getElementById(`home-row-${addedRow}`);
    if (!scroller || !row || !rowOf(addedRow)) return;
    const bounds = row.getBoundingClientRect();
    const viewport = scroller.getBoundingClientRect();
    scroller.scrollTop +=
      bounds.top - viewport.top - Math.max(12, (viewport.height - bounds.height) / 2);
    setHighlightedRow(addedRow);
    setAddedRow(null);
  }, [addedRow, display, drawer, collectionPlacement, draft]);
  useEffect(() => {
    if (!highlightedRow) return;
    const timer = window.setTimeout(() => setHighlightedRow(null), 1600);
    return () => window.clearTimeout(timer);
  }, [highlightedRow]);
  const recommendedAnchor = draft ? preferredProgressRow(draft, editingFor, display) : undefined;
  const recommendedSlot = (recommendedAnchor?.position ?? 0) + 1;
  const openRecommendedAdd = () =>
    openAdd(recommendedSlot, display.find((item) => item.position === recommendedSlot)?.index);
  const rotatingInstances = new Map<string, number>();
  for (const { row } of visibleRows) {
    if (row.rowId && rotatingSources.has(row.kind))
      rotatingInstances.set(row.rowId, (rotatingInstances.get(row.rowId) ?? 0) + 1);
  }
  const relocated = new Map<string, string[]>();
  if (dedupeMove?.context === dedupeContext && preview && preview !== dedupeMove.preview) {
    const previous = previewTitleOwners(dedupeMove.preview);
    const current = previewTitleOwners(preview);
    for (const [id, entry] of current) {
      const prior = previous.get(id);
      if (!prior || prior.hub === entry.hub || (!prior.deduped && !entry.deduped)) continue;
      const message = t(
        "{title} shows in {row}, so it was taken out of {previous} to avoid repeats.",
        {
          title: entry.title,
          row: entry.name,
          previous: prior.name,
        },
      );
      const hub = visibleRows.some(({ row }) => row.hubId === prior.hub) ? prior.hub : entry.hub;
      relocated.set(hub, [...(relocated.get(hub) ?? []), message]);
    }
  }
  const previewPositions = new Map(
    visibleRows.flatMap(({ row, position }) =>
      position == null ? [] : [[row.hubId, position] as const],
    ),
  );
  const shownViewer = shownViewerId == null ? undefined : viewerById.get(shownViewerId);
  const shownName = shownViewer ? viewerName(shownViewer) : undefined;

  function needsScopeChoice() {
    return shownViewerId != null && shownName && !explicitEditor && !scopes[shownViewerId];
  }

  function withScope(run: (viewer: number | null) => void) {
    if (needsScopeChoice()) {
      scopeTrigger.current = document.activeElement as HTMLElement | null;
      setScopeRequest({ run });
    } else {
      run(editingFor);
    }
  }
  function withReorderScope(run: () => void) {
    if (!canReorder) return;
    if (shownViewerId && shownName && !scopes[shownViewerId]) {
      scopeTrigger.current = document.activeElement as HTMLElement | null;
      setScopeRequest({ run, reorder: true });
    } else {
      run();
    }
  }
  function rememberScopes(next: typeof scopes) {
    setScopes(next);
    try {
      sessionStorage.setItem("ether.recommendations.scopes", JSON.stringify(next));
    } catch {
      /* Storage can be unavailable. */
    }
  }

  function chooseScope(scope: "everyone" | "viewer", action = scopeRequest) {
    if (!shownViewerId) return;
    setScopeRequest(null);
    if (action?.reorder) {
      action.run(null);
      return;
    }
    rememberScopes({ ...scopes, [shownViewerId]: scope });
    setScreen(String(shownViewerId));
    setQuery({ editing: null, as: null });
    action?.run(scope === "viewer" ? shownViewerId : null);
  }

  function chooseScreen(value: string) {
    closeDrawer();
    setScopeRequest(null);
    const viewer = Number(value);
    if (scopes[viewer]) {
      const next = { ...scopes };
      delete next[viewer];
      rememberScopes(next);
    }
    setScreen(value);
    setQuery({ editing: null, as: null, row: null, add: null });
  }

  const changeCount = tn(changes, "{count} change", "{count} changes");
  const changeSummary =
    affected.length > 0
      ? `${changeCount} · ${tn(affected.length, "{count} viewer", "{count} viewers")}`
      : changeCount;
  const changeMessage = (
    <div className="flex flex-wrap items-center gap-1 sm:gap-2">
      {dirty ? (
        <Button
          variant="ghost"
          size="sm"
          className="max-sm:h-auto max-sm:min-h-8 max-sm:justify-start max-sm:whitespace-normal max-sm:px-1.5 max-sm:text-start max-sm:text-xs"
          aria-label={changeSummary}
          aria-expanded={changeDetails}
          onClick={() => setChangeDetails(!changeDetails)}
        >
          <span className="sm:hidden">{changeSummary}</span>
          <span className="hidden sm:inline">{changeCount}</span>
        </Button>
      ) : null}
      {dirty && affected.length > 0 ? (
        <span className="hidden text-xs text-fg-muted sm:inline">
          {affected.length === 1
            ? t("Affects 1 viewer")
            : t("Affects {viewers} viewers", { viewers: affected.length })}
        </span>
      ) : null}
      {dirty && incompleteAudience ? (
        <span className="col-span-full order-last text-xs text-fg-muted sm:order-none">
          {t("Choose at least one viewer for this row.")}
        </span>
      ) : null}
    </div>
  );

  const drawerRow: PageRow | null =
    drawer?.kind === "add"
      ? (pending?.row ?? null)
      : drawer?.kind === "edit"
        ? (effective(drawer.rowId) ?? null)
        : null;
  const drawerSource = drawerRow ? sourceByKind.get(drawerRow.source.kind) : undefined;
  const editingRowId = drawer?.kind === "edit" ? drawer.rowId : pending?.row.id;
  const drawerItem =
    (drawer?.kind === "edit" && drawer.hubId
      ? visibleRows.find((item) => item.row.hubId === drawer.hubId)
      : undefined) ?? visibleRows.find((item) => item.row.rowId === editingRowId);

  if (!pageKey) {
    const needsSpecFilter = Boolean(
      addParam?.startsWith("collection:") || addParam?.startsWith("collections:"),
    );
    const waitingForSpecs = needsSpecFilter && addCollections.loading;
    const originViewer = params.get("fromViewer") ?? params.get("editing");
    const selectedViewer = params.get("editing") ?? originViewer ?? "everyone";
    const originName = originViewer ? viewerById.get(Number(originViewer)) : undefined;
    const waitingForViewer = Boolean(originViewer && !viewers && !viewersError);
    const choosePage = (page: string) => {
      setQuery({
        page,
        editing: selectedViewer === "everyone" ? null : selectedViewer,
        fromViewer: null,
        position: page === params.get("fromPage") ? params.get("position") : null,
        fromPage: null,
      });
    };
    const compatiblePages = waitingForSpecs
      ? []
      : (pages.data ?? []).filter(
          (p) =>
            !addCollections.data?.length ||
            addCollections.data.every((c) => pageFitsCollection(p, c)),
        );
    return (
      <Workspace
        title={workspaceTitle}
        subtitle={
          addParam?.startsWith("collections:")
            ? t("Which page should the collections go on?")
            : t("Which page should the row go on?")
        }
      >
        <div className="mx-auto max-w-lg space-y-2 p-6">
          {originViewer && originViewer !== "everyone" && !waitingForViewer ? (
            <label className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-border p-3 text-sm">
              {t("Who sees this row?")}
              <Select
                aria-label={t("Who sees this row?")}
                value={selectedViewer}
                onChange={(e) =>
                  setQuery({ editing: e.currentTarget.value, fromViewer: originViewer })
                }
              >
                <option value={originViewer}>
                  {t("Just for {viewer}", {
                    viewer: originName ? viewerName(originName) : originViewer,
                  })}
                </option>
                <option value="everyone">{t("Everyone")}</option>
              </Select>
            </label>
          ) : null}
          {compatiblePages.map((p) => (
            <button
              key={p.key}
              type="button"
              onClick={() => choosePage(p.key)}
              disabled={selectedViewer !== "everyone" && !originName}
              className="flex w-full items-center justify-between rounded-xl border border-border bg-surface px-4 py-3 text-left hover:border-primary disabled:opacity-50"
            >
              <span className="font-medium text-fg">{p.name}</span>
              <ChevronRight size={16} className="text-fg-subtle" />
            </button>
          ))}
          {viewersError ? <ErrorPanel error={viewersError} /> : null}
          {pages.loading || waitingForSpecs || waitingForViewer ? <Spinner size={18} /> : null}
        </div>
      </Workspace>
    );
  }

  // ---- page settings drawer ---------------------------------------------------------
  const tuningBody = draft ? (
    <div className="space-y-4">
      <TuningPanel
        tuning={editingFor != null ? undefined : draft.tuning}
        inherited={editingFor != null ? draft.tuning : undefined}
        onChange={(tuning) => {
          if (editingFor != null || equalValue(draft.tuning, tuning)) return;
          withScope((viewer) => {
            if (viewer == null) update((p) => ({ ...p, tuning }));
          });
        }}
        pageName={pageName}
        viewerName={editingViewer ? viewerName(editingViewer) : null}
        dials={editingFor == null}
      />
    </div>
  ) : null;
  const settingsBody = draft ? (
    <div className="space-y-5">
      {isLibraryPage ? (
        <Section title={t("This library")}>
          <Line
            label={t("Skip titles Home already shows")}
            hint={t(
              "Titles the viewer's Home leads with stay off this page, so switching tabs always shows something new.",
            )}
          >
            <Switch
              aria-label={t("Skip titles Home already shows")}
              checked={draft.skipHome ?? true}
              disabled={editingFor != null}
              onChange={(e) => {
                const skipHome = e.currentTarget.checked;
                if (skipHome === (draft.skipHome ?? true)) return;
                withScope((viewer) => {
                  if (viewer == null)
                    update((p) => ({ ...p, skipHome: skipHome ? undefined : false }));
                });
              }}
            />
          </Line>
        </Section>
      ) : null}
    </div>
  ) : (
    <div className="grid place-items-center p-6">
      <Spinner size={22} label={t("Loading the page")} />
    </div>
  );
  const resetControls =
    editingFor == null ? (
      <div className="flex flex-wrap items-center gap-2">
        {confirmReset ? (
          <>
            <span className="text-sm text-fg-muted">
              {t("Replace this page with its default rows?")}
            </span>
            <Button
              size="sm"
              variant="destructive"
              disabled={loadingTemplate}
              onClick={() => void resetPage()}
            >
              {t("Reset page")}
            </Button>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                dropTemplateRequest();
                setConfirmReset(false);
              }}
            >
              {t("Cancel")}
            </Button>
          </>
        ) : (
          <Button size="sm" variant="ghost" onClick={() => setConfirmReset(true)}>
            <RotateCcw size={13} /> {t("Reset to default")}
          </Button>
        )}
      </div>
    ) : (
      <span />
    );
  const openSettings = () => {
    exitSelecting();
    setPending(null);
    setDrawer(null);
    setSettingsOpen(true);
  };

  const closeSettings = () => {
    dropTemplateRequest();
    setScopeRequest(null);
    setSettingsOpen(false);
    setConfirmReset(false);
  };

  // ---- the toolbar ---------------------------------------------------------------------
  const scopePrompt =
    scopeRequest && shownName ? (
      <div
        role="group"
        aria-label={
          scopeRequest.reorder ? t("Move rows for everyone") : t("Who should see this change?")
        }
        className="mt-2 flex flex-wrap items-center gap-2 rounded-lg border border-primary/45 bg-primary-subtle px-3 py-2 text-sm"
      >
        <p className="mr-auto font-medium">
          {scopeRequest.reorder
            ? t("Moving this row changes the order for everyone.")
            : t("Change this for everyone, or just for {viewer}?", { viewer: shownName })}
        </p>
        <Button
          ref={scopeRequest.reorder ? scopeChoiceRef : undefined}
          variant="outline"
          size="sm"
          onClick={() => chooseScope("everyone")}
        >
          {t("Everyone")}
        </Button>
        {!scopeRequest.reorder ? (
          <Button ref={scopeChoiceRef} size="sm" onClick={() => chooseScope("viewer")}>
            {t("Just for {viewer}", { viewer: shownName })}
          </Button>
        ) : null}
        <Button variant="ghost" size="sm" onClick={cancelScope}>
          {t("Cancel")}
        </Button>
      </div>
    ) : null;

  const childViewers = (viewers ?? []).filter((viewer) => !viewer.isOwner);
  const toggleSelecting = () => (selecting ? exitSelecting() : setSelecting(true));
  const previewLabel = at ? t("Preview: {when}", { when: formatPreviewAt(at) }) : t("Preview");
  const toolbarOverflow: ContextMenuEntry[] = [
    ...(rowIds.length
      ? [
          {
            key: "select",
            label: selecting ? t("Done") : t("Select"),
            icon: CheckSquare,
            disabled: saving,
            onSelect: toggleSelecting,
          },
        ]
      : []),
    { key: "compact", label: t("Compact"), icon: compact ? Check : List, onSelect: toggleCompact },
    {
      key: "settings",
      label: t("How Ether picks rows"),
      icon: SlidersHorizontal,
      onSelect: openSettings,
    },
  ];
  if (recovery?.page.key === pageKey) {
    toolbarOverflow.push(
      { key: "recover", label: t("Recover draft"), disabled: dirty || saving, onSelect: recover },
      { key: "discard", label: t("Discard draft"), disabled: saving, onSelect: discardRecovery },
    );
  }
  const toolbar = (
    <div className="min-w-0">
      <div className="flex items-center gap-1 sm:flex-wrap">
        <ToolbarPicker
          ariaLabel={t("Page")}
          value={pageKey}
          onChange={(v) => {
            setPending(null);
            setDrawer(null);
            setScopeRequest(null);
            setQuery({ page: v, row: null, add: null });
          }}
          searchable
          className="min-w-0 justify-start px-1.5 text-left font-semibold max-sm:shrink-0 max-sm:whitespace-nowrap sm:max-w-xs"
          chevronClassName="hidden sm:block"
          trigger={
            <span className="inline-flex min-w-0 items-center gap-1.5">
              {pageKey === PAGE_HOME ? (
                <Sparkles size={13} className="hidden shrink-0 text-primary sm:block" />
              ) : (
                <Library size={13} className="hidden shrink-0 text-primary sm:block" />
              )}
              <span className="min-w-0 sm:truncate">{dirty ? `${pageName} •` : pageName}</span>
            </span>
          }
          options={[
            ...(pageOptions.length
              ? pageOptions
              : [{ value: pageKey, label: pageName, group: "", icon: null, hint: "" }]),
          ]}
        />
        <ToolbarPicker
          ariaLabel={t("Whose screen")}
          className="max-w-64 px-1.5 max-sm:h-auto max-sm:min-h-8"
          chevronClassName="hidden sm:block"
          value={shown}
          searchPlaceholder={t("Search viewers by name")}
          searchable
          onChange={chooseScreen}
          trigger={
            <span className="min-w-0 max-sm:break-words sm:truncate">
              {shownName ?? t("Everyone")}
            </span>
          }
          options={[
            {
              value: "everyone",
              label: t("Everyone"),
              hint: t("Typical viewer, no watch history"),
            },
            ...[...(viewers ?? [])]
              .sort((a, b) => viewerSortPriority(b) - viewerSortPriority(a))
              .map((viewer) => ({
                value: String(viewer.id),
                label: viewerName(viewer),
              })),
          ]}
          footer={
            (draft && editingFor != null) || childViewers.length
              ? (close) => (
                  <>
                    {draft && editingFor != null ? (
                      <label className="flex cursor-pointer items-center gap-2 rounded-md px-3 py-2 text-sm hover:bg-bg-muted">
                        <input
                          type="checkbox"
                          checked={!(variantFor(draft, editingFor)?.onlyFixed ?? draft.onlyFixed)}
                          onChange={(event) => {
                            const onlyFixed = !event.currentTarget.checked;
                            update((page) => withOnlyFixed(page, editingFor, onlyFixed));
                          }}
                        />
                        {t("Let Ether add rows")}
                      </label>
                    ) : null}
                    {childViewers.length ? (
                      <RowAction
                        label={t("Set up a kid’s viewing")}
                        close={close}
                        onClick={() => {
                          if (shownViewer && !shownViewer.isOwner) launchChild(shownViewer.id);
                          else setChildPickerOpen(true);
                        }}
                      />
                    ) : null}
                  </>
                )
              : undefined
          }
        />
        <Popover
          open={previewOpen}
          onOpenChange={setPreviewOpen}
          align="start"
          className="w-80 space-y-3 p-3"
          trigger={
            <Button
              variant="outline"
              size="sm"
              className={cn(
                "h-8 shrink-0 gap-1.5 px-1.5",
                at && "max-sm:border-primary max-sm:bg-primary-subtle max-sm:text-primary",
              )}
              aria-label={previewLabel}
              onClick={() => setPreviewOpen(!previewOpen)}
              aria-haspopup="dialog"
              aria-expanded={previewOpen}
            >
              {previewing ? (
                <span className="inline-flex sm:hidden">
                  <Spinner size={13} label={t("Building the page")} />
                </span>
              ) : null}
              <Eye size={13} className="hidden sm:block" />
              {at ? <span className="hidden sm:inline">{previewLabel}</span> : null}
              <span className={at ? "sm:hidden" : undefined}>{t("Preview")}</span>
              <ChevronDown size={13} className="hidden sm:block" />
            </Button>
          }
        >
          <label className="inline-flex shrink-0 items-center gap-1.5 text-sm">
            <span className="sr-only">{t("At")}</span>
            <Input
              aria-label={t("Preview at")}
              type="datetime-local"
              className="h-8 w-44 sm:w-48"
              value={toLocalInput(at ?? new Date())}
              onChange={(e) => {
                const v = e.currentTarget.value;
                setAt(v ? new Date(v) : null);
              }}
            />
            {at ? (
              <Button
                variant="ghost"
                size="sm"
                className="h-7 px-2 text-xs"
                onClick={() => setAt(null)}
              >
                {t("Now")}
              </Button>
            ) : null}
          </label>
        </Popover>
        {rowIds.length ? (
          <Button
            variant="outline"
            size="sm"
            className={cn(
              "hidden h-8 gap-1.5 px-2 sm:inline-flex",
              selecting && "border-primary bg-primary-subtle text-primary",
            )}
            aria-pressed={selecting}
            disabled={saving}
            onClick={toggleSelecting}
          >
            <CheckSquare size={14} /> {t("Select")}
          </Button>
        ) : null}
        <div className="ml-auto flex shrink-0 items-center gap-1 sm:min-w-0 sm:shrink sm:flex-wrap">
          {recovery?.page.key === pageKey ? (
            <div className="hidden sm:inline-flex">
              <Button
                variant="outline"
                size="sm"
                className="h-8 rounded-e-none px-1.5 focus-visible:z-10"
                disabled={dirty || saving}
                onClick={recover}
              >
                {t("Recover draft")}
              </Button>
              <Button
                variant="outline"
                size="sm"
                className="-ms-px h-8 w-8 rounded-s-none p-0 focus-visible:z-10"
                aria-label={t("Discard draft")}
                title={t("Discard draft")}
                disabled={saving}
                onClick={discardRecovery}
              >
                <X size={14} aria-hidden />
              </Button>
            </div>
          ) : null}
          <Button
            variant="outline"
            size="sm"
            className={cn(
              "hidden h-8 gap-1.5 px-1.5 sm:inline-flex",
              compact && "bg-primary-subtle text-primary",
            )}
            aria-pressed={compact}
            onClick={toggleCompact}
          >
            <List size={14} /> {t("Compact")}
          </Button>
          {previewing ? (
            <span className="hidden sm:inline-flex">
              <Spinner size={12} label={t("Building the page")} />
            </span>
          ) : null}
          <Button
            variant="outline"
            size="sm"
            className="hidden h-8 gap-1.5 px-1.5 sm:inline-flex"
            onClick={openSettings}
          >
            <SlidersHorizontal size={14} />
            {t("How Ether picks rows")}
          </Button>
          <Button
            size="sm"
            className="h-8 gap-1.5 px-1.5 max-md:min-w-10"
            aria-label={t("Add a row")}
            title={t("Add a row")}
            disabled={!draft}
            onClick={openRecommendedAdd}
          >
            <Plus size={14} aria-hidden />
            <span className="hidden sm:inline">{t("Add a row")}</span>
          </Button>
          <ActionMenu
            variant="outline"
            className="size-8 sm:hidden"
            items={toolbarOverflow}
            scrollable
          />
        </div>
      </div>
    </div>
  );

  const saveConfirmation =
    saveSummary &&
    (saveSummary.message || saveSummary.previewViewer || saveSummary.shared.length > 0) &&
    !dirty &&
    !childSetup ? (
      <div className="rounded-lg border border-success/40 bg-success-subtle px-3 py-2 text-sm lg:max-h-[40dvh] lg:overflow-y-auto">
        <div className="flex items-center justify-end gap-3">
          {saveSummary.message ? (
            <p role="status" className="mr-auto font-medium">
              {saveSummary.message}
            </p>
          ) : null}
          <Button
            variant="ghost"
            size="sm"
            aria-label={t("Dismiss")}
            onClick={() => setSaveSummary(null)}
          >
            <X size={15} />
          </Button>
        </div>
        {saveSummary.previewViewer && viewerById.has(saveSummary.previewViewer) ? (
          <Link
            className="inline-flex font-medium text-primary underline max-md:min-h-10 max-md:items-center"
            to={`/recommendations?page=${encodeURIComponent(pageKey ?? PAGE_HOME)}&as=${saveSummary.previewViewer}`}
            onClick={() => setSaveSummary(null)}
          >
            {t("See what {viewer} sees", {
              viewer: viewerName(viewerById.get(saveSummary.previewViewer)!),
            })}
          </Link>
        ) : null}
        {saveSummary.shared.map(({ viewer, row, held }) => {
          const person = viewerById.get(viewer);
          const name = person ? viewerName(person) : String(viewer);
          return (
            <div key={`${viewer}:${row}`} className="mt-1 flex flex-wrap items-center gap-2">
              <span>
                {held
                  ? t("{row} is hidden for {viewer}", { row: nameOf(rowOf(row)), viewer: name })
                  : t("{viewer} has their own {page}; {row} shows there too", {
                      viewer: name,
                      page: pageName,
                      row: nameOf(rowOf(row)),
                    })}
              </span>
              <Link
                className="text-primary underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                to={`/recommendations?page=${encodeURIComponent(pageKey ?? PAGE_HOME)}&editing=${viewer}`}
                onClick={() => setSaveSummary(null)}
              >
                {t("Change {viewer}’s {page}", { viewer: name, page: pageName })}
              </Link>
              {held ? (
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={saving}
                  onClick={() => void hideShared(viewer, row, held)}
                >
                  {t("Show for {viewer}", { viewer: name })}
                </Button>
              ) : null}
            </div>
          );
        })}
      </div>
    ) : null;
  const saveBar = (
    <SaveBar
      dirty={dirty}
      hidden={
        selecting ||
        childSetup ||
        Boolean(drawer) ||
        settingsOpen ||
        childPickerOpen ||
        Boolean(collectionPlacement)
      }
      saving={saving}
      disabled={Boolean(incompleteAudience)}
      onSave={save}
      onDiscard={discard}
      message={changeMessage}
      reserveSpace
      details={
        changeDetails && (
          <ul
            tabIndex={0}
            className="mt-2 max-h-[min(10rem,30dvh)] list-disc overflow-y-auto overscroll-contain ps-5 text-xs"
          >
            {changeList.map((change, index) => (
              <li key={index}>{change}</li>
            ))}
          </ul>
        )
      }
    />
  );

  function launchChild(viewer: number) {
    if (pageKey !== PAGE_HOME) {
      setQuery({
        page: PAGE_HOME,
        editing: String(viewer),
        as: null,
        row: null,
        add: null,
        task: "child",
      });
      return;
    }
    setQuery({ editing: String(viewer), as: null, row: null, add: null });
    setChildSetup(true);
  }

  const hiddenIsGone =
    hidePreview?.context === dedupeContext &&
    preview &&
    preview !== hidePreview.before &&
    !visibleRows.some(({ row }) => row.rowId === hidePreview.row);
  const backfilled = hiddenIsGone
    ? visibleRows.find(
        ({ row, position }) =>
          position != null &&
          row.mode === "auto" &&
          !hidePreview.before.rows?.some((old) => isOnPreviewPage(old) && old.hubId === row.hubId),
      )
    : undefined;

  const canHideBackfill = (row: PreviewRow) => {
    if (rowOf(row.rowId)) return true;
    const source = sourceByKind.get(row.kind);
    return Boolean(
      source && (source.params ?? []).every((param) => !param.required || Boolean(param.default)),
    );
  };

  const isResolvedPick = (row: PreviewRow) =>
    rowOf(row.rowId)?.source.kind === "picked-by-ether" && isOnPreviewPage(row);

  const stopPicking = (row: PreviewRow, viewer: number) => {
    update((page) => {
      const variant = variantFor(page, viewer);
      return {
        ...page,
        variants: [
          ...(page.variants ?? []).filter((entry) => entry.viewer !== viewer),
          {
            ...variant,
            viewer,
            rows: [
              ...(variant?.rows ?? []).filter((entry) => entry.hub !== row.hubId),
              { hub: row.hubId, placement: { mode: "hide", audience: { mode: "everyone" } } },
            ],
          },
        ],
      };
    });
  };

  const hideForShownViewer = (row: PreviewRow) => {
    if (!shownViewerId || !draft) return;
    const viewer = shownViewerId;
    const base = rowOf(row.rowId);
    if (isResolvedPick(row)) {
      setHidePreview(null);
      chooseScope("viewer", { run: () => stopPicking(row, viewer) });
      return;
    }
    if (base) {
      if (preview && effectiveRow(draft, base, viewer).placement.mode !== "hide") {
        setHidePreview({ context: dedupeContext, before: preview, row: base.id });
      } else setHidePreview(null);
      chooseScope("viewer", { run: () => removeStoredRow(base.id, viewer) });
      return;
    }
    const source = sourceByKind.get(row.kind);
    if (!source || !canHideBackfill(row)) return;
    const generated = rowForSource(
      source,
      {},
      {
        page: draft,
        editingFor: viewer,
        libraries: row.library ? [row.library] : undefined,
      },
    );
    if (preview) setHidePreview({ context: dedupeContext, before: preview, row: generated.id });
    chooseScope("viewer", {
      run: () =>
        update((page) =>
          insertRow(page, { ...generated, placement: withMode(generated.placement, "hide") }, null),
        ),
    });
  };

  const rowTitle = (row: PreviewRow, stored?: PageRow) => {
    if (stored?.source.kind === "picked-by-ether") {
      return !row.ghost && row.kind !== "picked-by-ether" ? row.title : t("Picked by Ether");
    }
    const split = row.rowId && (rotatingInstances.get(row.rowId) ?? 0) > 1;
    const source = sourceByKind.get(row.kind);
    const library = rowLibraryName(
      stored,
      libraries.find((library) => library.id === row.library)?.name,
    );
    const title = split ? row.title : previewRowName(row, stored?.name ? undefined : source?.title);
    return fillLibrary(title, library) || nameOf(stored, library);
  };
  const pickedHideLabel = (row: PreviewRow, viewer: string) =>
    t("Stop picking {row} for {viewer}", { row: row.title, viewer });

  const drawerBase = rowOf(drawerRow?.id);
  const drawerOwnRow = isViewerOnlyRow(drawerBase, editingFor);
  const drawerPick = drawerItem && isResolvedPick(drawerItem.row) ? drawerItem.row : undefined;
  const removeOpen = () => {
    if (drawer?.kind !== "edit") return;
    const rowId = drawer.rowId;
    withScope((viewer) => {
      if (viewer && drawerPick && !isViewerOnlyRow(drawerBase, viewer))
        stopPicking(drawerPick, viewer);
      else removeStoredRow(rowId, viewer, drawerPick);
      closeDrawer();
    });
  };
  const drawerFanOut =
    drawer?.kind === "edit" && drawerRow?.scope.perLibrary && !editingViewer
      ? rowScopeLibraries(drawerRow.scope, libraries, drawerSource).slice(
          0,
          MAX_ROWS_PER_LIBRARY_ROW,
        )
      : [];
  const sourceTitleForRow = (row: PageRow, source?: PageSource) => {
    const refParam = source?.params?.find((p) => p.type === "ref" && p.required);
    const refLabel =
      refParam && row.source.params?.[refParam.key]
        ? source?.refs?.find((r) => r.value === row.source.params?.[refParam.key])?.label
        : undefined;
    const shelfCollection = source?.collectionIds?.[row.source.params?.shelf ?? ""];
    const builtIn = row.source.collectionId ?? source?.collectionId ?? shelfCollection;
    return (
      (builtIn
        ? (source?.collectionNames?.[builtIn] ??
          (source?.collectionId === builtIn ? source?.collectionName : undefined))
        : undefined) ??
      refLabel ??
      source?.title ??
      row.source.kind
    );
  };
  const drawerSourceTitle = drawerRow ? sourceTitleForRow(drawerRow, drawerSource) : "";
  const splitStoredRow = (
    rowId: string,
    splitLibraries: PageLibrary[],
    title: string,
    closeAfter = false,
  ) => {
    if (splitLibraries.length <= 1) return;
    withReorderScope(() => {
      const current = live.current.draft;
      if (!current) return;
      const taken = new Set(current.rows.map((r) => r.id));
      const generateId = () => {
        const id = newRowId(taken);
        taken.add(id);
        return id;
      };
      const { page, newIds } = splitPerLibraryRow(
        current,
        rowId,
        splitLibraries,
        generateId,
        title,
      );
      if (!newIds.length) return;
      setDraft(page);
      setAddedRow(newIds[0]!);
      toast.success(
        t("Split into {count} independent rows", { count: formatNumber(newIds.length) }),
      );
      if (closeAfter) closeDrawer();
    });
  };
  const splitOpen = () => {
    if (drawer?.kind !== "edit" || !drawerRow || drawerFanOut.length <= 1) return;
    splitStoredRow(drawer.rowId, drawerFanOut, drawerSourceTitle, true);
  };

  const movePositions = listRows.map(({ row }) => ({
    key: row.hubId,
    title: rowTitle(row, rowOf(row.rowId)),
  }));

  const renderRow = (
    item: DisplayRow,
    index: number,
    unavailable = false,
    handle?: DragHandleProps,
  ) => {
    const row = item.row;
    const stored = previewPage?.rows.find((entry) => entry.id === row.rowId);
    const placement =
      stored && previewPage ? effectiveRow(previewPage, stored, shownViewerId) : stored;
    const editPlacement =
      stored && previewPage ? effectiveRow(previewPage, stored, editingFor) : stored;
    const title = rowTitle(row, stored);
    const scopedMode = shownViewerId ? placement?.placement.mode : editPlacement?.placement.mode;
    const ownRow = isViewerOnlyRow(stored, editingFor);
    const removeForEveryone = editingFor == null && stored?.placement.audience.mode !== "only";
    const previewAs = row.previewAs ? viewerById.get(row.previewAs) : undefined;
    const hideLabel =
      !shownName || ownRow
        ? undefined
        : scopedMode === "hide"
          ? t("Show again")
          : isResolvedPick(row)
            ? pickedHideLabel(row, shownName)
            : t("Hide for {viewer}", { viewer: shownName });
    const rowSource = stored ? sourceByKind.get(stored.source.kind) : undefined;
    const rowFanOut =
      stored && stored.scope.perLibrary && !editingViewer
        ? rowScopeLibraries(stored.scope, libraries, rowSource).slice(0, MAX_ROWS_PER_LIBRARY_ROW)
        : [];
    const splitLabel =
      rowFanOut.length > 1
        ? t("Split into {count} rows", { count: formatNumber(rowFanOut.length) })
        : undefined;
    const moveTo = (target: number) => moveListRow(index, target);
    return (
      <div>
        {dirty && backfilled?.row.hubId === row.hubId ? (
          <div
            role="status"
            className="mb-1 flex flex-wrap items-center gap-2 rounded-lg bg-primary-subtle px-3 py-2 text-sm"
          >
            <span>{t("{row} moves up to fill this spot", { row: title })}</span>
            {canHideBackfill(row) ? (
              <Button size="sm" variant="outline" onClick={() => hideForShownViewer(row)}>
                {t("Hide this row too")}
              </Button>
            ) : null}
          </div>
        ) : null}
        <PageRowView
          item={item}
          compact={compact}
          selecting={selecting}
          selectionDisabled={saving}
          onToggleSelect={
            row.rowId && selectableRows.has(row.rowId)
              ? (range) => toggleRow(row.rowId!, range, !selectedIdSet.has(row.rowId!))
              : undefined
          }
          checked={Boolean(row.rowId && selectedIdSet.has(row.rowId))}
          selection={
            selecting && row.rowId && selectableRows.has(row.rowId) ? (
              <Checkbox
                className="shrink-0"
                aria-label={t("Select {name}", { name: title })}
                checked={selectedIdSet.has(row.rowId)}
                disabled={saving}
                onChange={(event) => {
                  const range =
                    "shiftKey" in event.nativeEvent && event.nativeEvent.shiftKey === true;
                  toggleRow(row.rowId!, range, event.currentTarget.checked);
                }}
              />
            ) : undefined
          }
          title={title}
          position={item.position}
          pageRow={
            rowOf(row.rowId) ? (scopedMode === "hide" ? placement : editPlacement) : undefined
          }
          unavailable={unavailable}
          missingCollection={hasMissingCollection(
            stored,
            stored && sourceByKind.get(stored.source.kind),
          )}
          emptyHint={
            unavailable
              ? scopedMode === "hide" && shownName
                ? t("Hidden for {viewer}", { viewer: shownName })
                : row.hiddenReason &&
                    (row.emptyReason !== "no-titles" ||
                      (row.hiddenCode &&
                        row.hiddenCode !== "empty" &&
                        row.hiddenCode !== "no_matching_titles" &&
                        row.hiddenCode !== "collection_empty"))
                  ? t(row.hiddenReason)
                  : shownName
                    ? t("No titles for {viewer} right now", { viewer: shownName })
                    : t("No titles right now")
              : undefined
          }
          showRating={Boolean(shownViewer && preview?.access)}
          selected={Boolean(
            row.rowId && (row.rowId === editingRowId || row.rowId === highlightedRow),
          )}
          fresh={Boolean(row.rowId && !savedIds.has(row.rowId))}
          movePositions={movePositions}
          onMoveTo={moveTo}
          onEdit={() => openRow(item)}
          onHide={() => hideForShownViewer(row)}
          removeForEveryone={removeForEveryone}
          pageName={pageName}
          onRemove={
            editingFor == null || ownRow
              ? () =>
                  row.rowId &&
                  removeStoredRow(row.rowId, editingFor, isResolvedPick(row) ? row : undefined)
              : undefined
          }
          hideLabel={hideLabel}
          splitLabel={splitLabel}
          onSplit={
            stored && rowFanOut.length > 1
              ? () => splitStoredRow(stored.id, rowFanOut, sourceTitleForRow(stored, rowSource))
              : undefined
          }
          previewAsName={previewAs ? viewerName(previewAs) : undefined}
          onReset={
            shownViewerId && row.rowId && draft && hasOverride(draft, shownViewerId, row.rowId)
              ? () => update((p) => clearOverride(p, shownViewerId, row.rowId!))
              : undefined
          }
          onPreviewAs={row.previewAs ? () => chooseScreen(String(row.previewAs)) : undefined}
          onPreviewAt={row.previewAt ? () => setAt(new Date(row.previewAt!)) : undefined}
          canReorder={canReorder && !selecting}
          canMoveUp={index > 0}
          canMoveDown={index < listRows.length - 1}
          onMove={(direction) => moveTo(index + direction)}
          handle={handle}
        />
        {dirty &&
          relocated.get(row.hubId)?.map((message) => (
            <p key={message} className="px-4 py-1 text-xs text-fg-muted">
              {message}
            </p>
          ))}
      </div>
    );
  };

  const pageView = (
    <div className="min-w-0">
      {preview?.personalPicksPendingFor ? (
        <p className="mb-3 text-xs text-fg-muted" role="status">
          {t("Personal picks are still being prepared for {viewer}", {
            viewer: preview.personalPicksPendingFor,
          })}
        </p>
      ) : null}
      {conflict ? (
        <div className="mb-3 flex flex-wrap items-center gap-3 rounded-xl border border-warning/40 bg-warning-subtle px-4 py-3 text-sm">
          <AlertTriangle size={16} className="text-warning" />
          <span className="flex-1">
            {t("Someone else saved this page while you were editing. Your draft is still here.")}
          </span>
          <Button size="sm" variant="outline" onClick={() => void loadTheirs()}>
            {t("Load their version")}
          </Button>
        </div>
      ) : null}
      {previewError ? (
        <ErrorPanel error={previewError} />
      ) : !preview ? (
        <div className="grid place-items-center p-10">
          <Spinner size={22} label={t("Building the page")} />
        </div>
      ) : (
        <div className="space-y-2">
          {listRows.length > 0 ? (
            <>
              <InsertGap
                compact={compact}
                at={1}
                onAdd={(position) => openAdd(position, 0)}
                active={drawer?.kind === "add" && drawer.beforeIndex === 0}
              />
              <SortableList
                items={listRows}
                getId={(item) => dragRowKey(item.row)}
                canDrag={(item) => !selecting && canReorder && Boolean(rowOf(item.row.rowId))}
                onReorder={(_next, { from, to }) => moveListRow(from, to)}
                className={compact ? "space-y-0" : "space-y-2"}
                renderItem={(item, handle, index) => (
                  <>
                    {renderRow(item, index, !isOnPreviewPage(item.row), handle)}
                    {item.row.kind !== FEATURED_BANNER ? (
                      <InsertGap
                        compact={compact}
                        at={item.position! + 1}
                        onAdd={(position) => openAdd(position, item.index + 1)}
                        active={drawer?.kind === "add" && drawer.beforeIndex === item.index + 1}
                        className={handle.isDragging ? "invisible" : undefined}
                      />
                    ) : compact && index < listRows.length - 1 ? (
                      <div aria-hidden className="h-5" />
                    ) : null}
                  </>
                )}
              />
            </>
          ) : (
            <EmptyState icon={<Sparkles />} title={t("No rows to show right now")} />
          )}
        </div>
      )}
    </div>
  );

  const state = viewersError ? (
    <div className="p-6">
      <ErrorPanel error={viewersError} />
    </div>
  ) : doc.error ? (
    <div className="p-6">
      <ErrorPanel error={doc.error} onRetry={() => void doc.reload()} />
    </div>
  ) : null;

  return (
    <>
      <Workspace
        title={workspaceTitle}
        actions={toolbar}
        notices={!settingsOpen && !drawer && !collectionPlacement ? scopePrompt : null}
      >
        {selecting &&
        !childSetup &&
        !drawer &&
        !settingsOpen &&
        !childPickerOpen &&
        !collectionPlacement
          ? (() => {
              const bulkDisabled = saving || selectedIds.length === 0;
              const removableCount = removableRows(editingFor).length;
              const hideLabel =
                editingFor != null && editingViewer
                  ? t("Hide for {viewer}", { viewer: viewerName(editingViewer) })
                  : t("Hide");
              const removeLabel =
                editingFor != null && removableCount < selectedIds.length
                  ? t("Remove {count}", { count: formatNumber(removableCount) })
                  : t("Remove");
              const allowRepeats: ContextMenuItem = {
                key: "keep",
                label: t("Allow repeats"),
                disabled: bulkDisabled,
                onSelect: () => patchSelectedRows("keep"),
              };
              const skipRepeats: ContextMenuItem = {
                key: "skip",
                label: t("Skip them"),
                disabled: bulkDisabled,
                onSelect: () => patchSelectedRows("skip"),
              };
              const bulkCountLabel =
                selectedIds.length === 0
                  ? t("Select rows")
                  : selectedVisibleCount > selectedIds.length
                    ? t("{selected} selected ({rows} rows)", {
                        selected: formatNumber(selectedIds.length),
                        rows: formatNumber(selectedVisibleCount),
                      })
                    : undefined;
              return (
                <BulkBar
                  count={selectedIds.length}
                  countLabel={bulkCountLabel}
                  busy={saving}
                  label={t("Row actions")}
                  className="max-md:flex-nowrap"
                  leading={
                    <label className="hidden cursor-pointer items-center gap-1.5 rounded-md px-2 py-1 text-sm font-medium text-fg hover:bg-bg-subtle md:flex">
                      <Checkbox
                        checked={allChecked}
                        disabled={saving || rowIds.length === 0}
                        ref={(element) => {
                          if (element)
                            element.indeterminate = selectedIds.length > 0 && !allChecked;
                        }}
                        onChange={toggleAllRows}
                      />
                      {t("Select all")}
                    </label>
                  }
                  onClear={exitSelecting}
                >
                  <ActionMenu
                    className="size-8 shrink-0 md:hidden"
                    label={t("Row actions")}
                    disabled={saving}
                    scrollable
                    items={[
                      {
                        key: "all",
                        label: allChecked ? t("Select none") : t("Select all"),
                        icon: CheckSquare,
                        disabled: rowIds.length === 0,
                        onSelect: toggleAllRows,
                      },
                      {
                        key: "show",
                        label: t("Show"),
                        icon: Eye,
                        disabled: bulkDisabled,
                        onSelect: () => patchSelectedRows("show"),
                      },
                      {
                        key: "hide",
                        label: hideLabel,
                        icon: EyeOff,
                        disabled: bulkDisabled,
                        onSelect: () => patchSelectedRows("hide"),
                      },
                      { key: "repeat-divider", separator: true },
                      allowRepeats,
                      { ...skipRepeats, label: t("Skip repeats") },
                      ...(removableCount > 0
                        ? [
                            {
                              key: "remove",
                              label: removeLabel,
                              icon: Trash2,
                              danger: true,
                              onSelect: deleteSelectedRows,
                            },
                          ]
                        : []),
                    ]}
                  />
                  <Button
                    size="sm"
                    variant="ghost"
                    className="hidden md:inline-flex"
                    disabled={bulkDisabled}
                    onClick={() => patchSelectedRows("show")}
                  >
                    <Eye size={14} /> {t("Show")}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="hidden md:inline-flex"
                    disabled={bulkDisabled}
                    onClick={() => patchSelectedRows("hide")}
                  >
                    <EyeOff size={14} /> {hideLabel}
                  </Button>
                  <ActionMenu
                    variant="ghost"
                    size="sm"
                    scrollable
                    disabled={bulkDisabled}
                    className="hidden md:inline-flex"
                    items={[allowRepeats, skipRepeats]}
                  >
                    <Repeat size={14} /> {t("Titles other rows show")} <ChevronDown size={13} />
                  </ActionMenu>
                  {removableCount > 0 ? (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="hidden text-danger md:inline-flex"
                      disabled={saving}
                      onClick={deleteSelectedRows}
                    >
                      <Trash2 size={14} /> {removeLabel}
                    </Button>
                  ) : null}
                </BulkBar>
              );
            })()
          : null}
        {state ?? (
          <div
            ref={workspaceScroll}
            data-workspace-scroll=""
            className="app-scroll isolate [overflow-anchor:none] flex min-h-0 flex-1 flex-col overflow-x-hidden lg:overflow-y-auto"
          >
            <main
              aria-label={t("The page: edit rows right here")}
              className="flex-1 p-3 sm:px-6 sm:py-4"
            >
              {draft ? (
                pageView
              ) : (
                <div className="grid place-items-center p-10">
                  <Spinner size={22} label={t("Loading the page")} />
                </div>
              )}
            </main>
            {saveBar}
            {saveConfirmation ? (
              <div className="z-20 shrink-0 px-4 py-2.5 sm:px-6 lg:sticky lg:bottom-0 [@media(max-height:32rem)]:static">
                {saveConfirmation}
              </div>
            ) : null}
          </div>
        )}
      </Workspace>
      <Drawer
        open={settingsOpen}
        onClose={closeSettings}
        title={t("How Ether picks rows")}
        size="md"
        footer={
          scopePrompt ?? (
            <div className="flex w-full flex-wrap items-center justify-between gap-2">
              {resetControls}
              {pageKey === PAGE_HOME ? (
                <div ref={setSettingsFooter} />
              ) : (
                <Button onClick={closeSettings}>{t("Done")}</Button>
              )}
            </div>
          )
        }
      >
        <div className="space-y-6">
          {tuningBody}
          {settingsBody}
          {pageKey === PAGE_HOME && settingsOpen ? (
            <SaveBarHost drawerFooter={{ target: settingsFooter, onClose: closeSettings }}>
              <ConfigSection
                configKey="personalize"
                groups={HOME_BROWSING}
                label={t("Home")}
                onSaved={() => setPreviewRefresh((revision) => revision + 1)}
              />
            </SaveBarHost>
          ) : null}
        </div>
      </Drawer>
      <Drawer
        open={childPickerOpen}
        onClose={() => setChildPickerOpen(false)}
        title={t("Set up a kid’s viewing")}
        size="sm"
      >
        <div className="grid gap-2">
          {childViewers.map((viewer) => (
            <Button
              key={viewer.id}
              variant="outline"
              onClick={() => {
                setChildPickerOpen(false);
                launchChild(viewer.id);
              }}
            >
              {viewerName(viewer)}
            </Button>
          ))}
        </div>
      </Drawer>
      {childSetup && editingViewer && !editingViewer.isOwner && saved ? (
        <ChildSetup
          key={`child-${editingViewer.id}`}
          viewer={editingViewer}
          currentOnlyFixed={
            variantFor(draft ?? saved, editingViewer.id)?.onlyFixed ??
            (draft ?? saved).onlyFixed ??
            false
          }
          homeRows={(draft?.rows ?? [])
            .flatMap((row) => {
              const effective = effectiveRow(draft!, row, editingViewer.id);
              if (!editorAudienceAllows(effective, editingViewer.id)) return [];
              const chosen =
                effective.placement.mode !== "hide" && row.source.kind !== "picked-by-ether";
              const item = visibleRows.find(({ row: previewRow }) => previewRow.rowId === row.id);
              const items =
                preview?.rows
                  ?.filter((entry) => entry.rowId === row.id)
                  .flatMap((entry) => entry.items ?? []) ?? [];
              const collection = row.source.collectionId ?? row.source.params?.collection;
              const spec = collection ? collectionById.get(collection) : undefined;
              const family =
                spec?.rules.some(
                  (rule) =>
                    rule.field === "genre" &&
                    ["is", "in"].includes(rule.op) &&
                    [rule.value, ...(rule.labels ?? [])]
                      .flat()
                      .some((value) => /^(16|10751|family|animation)$/i.test(String(value))),
                ) ?? false;
              return [
                {
                  id: row.id,
                  title: nameOf(row),
                  items,
                  chosen,
                  family,
                  suggestible:
                    !["continue", "up-next", "collection-cards", FEATURED_BANNER].includes(
                      row.source.kind,
                    ) &&
                    !isLiveRowKind(row.source.kind) &&
                    !row.source.kind.startsWith("surface:"),
                  poster: items[0]?.poster,
                  order: item?.position ?? effective.placement.position ?? Number.MAX_SAFE_INTEGER,
                },
              ];
            })
            .sort((a, b) => a.order - b.order)}
          onClose={() => {
            setChildSetup(false);
            if (params.has("task")) setQuery({ task: null });
          }}
          onComplete={() => {
            setChildSetup(false);
            if (params.has("task")) setQuery({ task: null });
          }}
          onSavePage={async (rating, onlyFixed, selectedRows, libraryRows, recordSave) => {
            const viewer = editingViewer.id;
            if (libraryRows) {
              const results = await Promise.allSettled(
                libraryRows.keys.map(async (key) => {
                  const { page } = await api.page(key);
                  const previous = variantFor(page, viewer)?.onlyFixed ?? page.onlyFixed ?? false;
                  if (previous !== libraryRows.onlyFixed) {
                    await api.putPage(withOnlyFixed(page, viewer, libraryRows.onlyFixed), viewer);
                    recordSave();
                  }
                }),
              );
              const failed = results.find((result) => result.status === "rejected");
              if (failed) throw failed.reason;
            }
            const latest = await api.page(saved.key);
            const current = live.current.draft;
            const commitViewerDraft =
              current && hasPageChanges(saved, current) && saveScope(saved, current) === viewer;
            const rebased = commitViewerDraft
              ? rebasePage(saved, current, latest.page)
              : latest.page;
            if (!rebased) throw new Error(t("Someone else saved this page"));
            const proposed = withChildHomeRows(rebased, viewer, onlyFixed, selectedRows);
            let next = latest;
            if (hasPageChanges(latest.page, proposed)) {
              next = await api.putPage(proposed, viewer);
              recordSave();
            }
            if (commitViewerDraft || !current || !hasPageChanges(saved, current)) {
              clearSubmittedDrafts(saved.key, next.page.revision);
              setRecovery(null);
            } else {
              // A Home setup saves this viewer's rows. Keep edits for anyone else in the editor.
              const remaining = rebasePage(
                saved,
                withChildHomeRows(current, viewer, onlyFixed, selectedRows),
                next.page,
              );
              if (remaining) storeDraft(remaining, next.page.key, next.page.revision);
            }
            setLimits((current) => ({ ...current, [viewer]: rating }));
            setPreviewRefresh((revision) => revision + 1);
            doc.setData(next);
          }}
        />
      ) : null}
      {collectionPlacement && pending && draft ? (
        <Drawer
          open
          onClose={closeDrawer}
          title={t("Where should {row} go?", { row: nameOf(pending.row) })}
          size="sm"
          footer={
            scopePrompt ?? (
              <div className="flex w-full flex-wrap justify-between gap-2">
                <Button
                  variant="outline"
                  onClick={() => {
                    setCollectionPlacement(false);
                    setDrawer({ kind: "add", at: pending.at, picking: false });
                  }}
                >
                  {t("More options")}
                </Button>
                <Button onClick={commitAdd}>{t("Add to {page}", { page: pageName })}</Button>
              </div>
            )
          }
        >
          <div className="space-y-2 p-4">
            <p className="text-sm text-fg-muted">
              {editingViewer
                ? t("Just for {viewer}", { viewer: viewerName(editingViewer) })
                : t("Everyone")}
            </p>
            {(
              [
                [
                  recommendedSlot,
                  recommendedAnchor
                    ? t("Just below {row} (recommended)", { row: recommendedAnchor.name })
                    : t("At the very top"),
                ],
                ...(recommendedSlot > 1 ? ([[1, t("At the very top")]] as const) : []),
                [
                  Math.max(
                    0,
                    ...draft.rows.map(
                      (row) => effectiveRow(draft, row, editingFor).placement.position ?? 0,
                    ),
                    ...display.map(({ position }) => position ?? 0),
                  ) + 1,
                  t("At the end"),
                ],
              ] as const
            ).map(([position, label], index) => (
              <label
                key={label}
                className="flex cursor-pointer items-start gap-3 rounded-lg border border-border bg-surface px-3 py-2.5 text-sm max-md:min-h-10"
              >
                <input
                  type="radio"
                  name="collection-placement"
                  value={index}
                  defaultChecked={index === 0}
                  className="mt-0.5 accent-primary"
                  onChange={() =>
                    setPending({
                      ...pending,
                      beforeId: rowIdAtOrAfter(position - 1),
                      at: position,
                    })
                  }
                />
                {label}
              </label>
            ))}
          </div>
        </Drawer>
      ) : null}
      <RowDrawer
        key={`row-${editingFor ?? "everyone"}`}
        state={drawer}
        row={drawerRow}
        source={drawerSource}
        isNew={drawer?.kind === "add"}
        ctx={{
          pageKey,
          pageName,
          library: pageLibrary,
          libraries,
          sources: pageSources ?? null,
          collections: sources.data?.collections,
          seasonalOptions: sources.data?.seasonalOptions,
          seasonalRowId: draft?.rows.find((row) => row.source.kind === SEASONAL)?.id,
          collectionSpecs: collectionById,
          rowPreviews: preview?.rows?.filter((row) => row.rowId === drawerRow?.id),
          previewPositions,
          rowPositions: new Map(
            [...visibleRows]
              .reverse()
              .flatMap(({ row, position }) =>
                row.rowId && position !== undefined ? [[row.rowId, position] as const] : [],
              ),
          ),
          sourcesError: sources.error,
          viewers: viewers ?? [],
          editingFor: editingViewer,
          rows: draft?.rows
            .map((row) => effectiveRow(draft, row, editingFor))
            .filter((row) => editorAudienceAllows(row, editingFor)),
          position:
            drawer?.kind === "add"
              ? drawer.at
              : (drawerItem?.position ?? (draft?.rows.length ?? 0) + 1),
          visiblePosition: drawerItem?.position,
          visiblePositions: previewPositions.size,
          preview: { ...previewContext, page: previewPage ?? undefined },
          previewRating,
          savedRowIds: savedIds,
          collectionReturn:
            drawer?.kind === "add" && !drawer.replacing
              ? `/recommendations?${new URLSearchParams({
                  page: pageKey,
                  ...(shownViewerId ? { as: String(shownViewerId) } : {}),
                  ...(editingFor ? { editing: String(editingFor) } : {}),
                  position: String(drawer.at),
                  usedPageName: pageName,
                  ...(pageKey === PAGE_HOME
                    ? { before: rowIdAtOrAfter(drawer.beforeIndex ?? drawer.at - 1) ?? "" }
                    : {}),
                  configure: "1",
                  add: "collection:",
                })}`
              : undefined,
          jumpToRow: (id) => {
            jumpRow.current = id;
            closeDrawer();
          },
        }}
        scopePrompt={!collectionPlacement ? scopePrompt : null}
        onClose={cancelRowDrawer}
        onSave={closeDrawer}
        onExitComplete={() => {
          const id = jumpRow.current;
          if (!id) return;
          jumpRow.current = null;
          const row = document.getElementById(`home-row-${id}`);
          row?.focus({ preventScroll: true });
          row?.scrollIntoView({ block: "center" });
        }}
        onPick={pickSource}
        onChange={updateRow}
        onAdd={commitAdd}
        movingExisting={Boolean(pending?.duplicate)}
        onCollectionCreated={() => {
          void sources.reload();
          void collectionSpecs.reload();
        }}
        onAddCopy={pending?.duplicate ? commitCopy : undefined}
        onSplit={drawerFanOut.length > 1 ? splitOpen : undefined}
        splitCount={drawerFanOut.length > 1 ? drawerFanOut.length : undefined}
        onRemove={removeOpen}
        removeLabel={
          drawerOwnRow
            ? t("Remove row")
            : drawerPick && editingViewer
              ? pickedHideLabel(drawerPick, viewerName(editingViewer))
              : undefined
        }
        onChangeSource={changeSource}
        onTab={(tab) => drawer && setDrawer({ ...drawer, tab })}
      />
    </>
  );
}

function draftBaseKey(page: RowPage): string {
  return `ether.recommendations.base:${page.key}@${page.revision}`;
}

function readDraftBase(page: RowPage): RowPage | undefined {
  try {
    return JSON.parse(localStorage.getItem(draftBaseKey(page)) ?? "null") ?? undefined;
  } catch {
    return undefined;
  }
}

function sourceIdentity(row: Pick<PageRow, "source">, source: PageSource): string {
  const { kind, collectionId, params } = row.source;
  const collection = collectionId ?? (kind === "collection" ? params?.collection : undefined);
  return collection
    ? `collection:${collection}`
    : JSON.stringify([
        kind,
        Object.entries(params ?? {})
          .filter(
            ([key, value]) =>
              key !== "count" &&
              value &&
              value !== source.params?.find((param) => param.key === key)?.default,
          )
          .sort(),
      ]);
}

const rotatingSources = new Set([
  "genre-showcase",
  "more-from-person",
  "more-from-studio",
  "more-from-network",
  "era-favourites",
  "world-cinema",
  "because-you-watched",
]);

function previewRowName(row: PreviewRow, sourceTitle?: string): string {
  if (row.ghost && rotatingSources.has(row.kind))
    return row.displayName || sourceTitle || row.title;
  return row.title;
}

function pageForViewer(page: RowPage, viewer: number): RowPage {
  const audienceAllows = (row: PageRow) => {
    const { mode, viewers } = row.placement.audience ?? {};
    return mode === "only"
      ? viewers?.includes(viewer)
      : mode !== "except" || !viewers?.includes(viewer);
  };
  const rows = page.rows
    .map((row) => effectiveRow(page, row, viewer))
    .filter((row) => row.placement.mode !== "hide" && audienceAllows(row))
    .map((row) => ({
      ...row,
      placement: { ...row.placement, audience: { mode: "everyone" as const } },
    }));
  return {
    ...page,
    rows,
    excludedPicks: page.excludedPicks?.filter((pick) => !pick.viewer || pick.viewer === viewer),
    onlyFixed: variantFor(page, viewer)?.onlyFixed ?? page.onlyFixed,
    variants: undefined,
  };
}

function editorAudienceAllows(row: PageRow, viewer: number | null): boolean {
  const audience = row.placement.audience;
  if (audience?.mode === "only")
    return viewer != null && Boolean(audience.viewers?.includes(viewer));
  return audience?.mode !== "except" || viewer == null || !audience.viewers?.includes(viewer);
}

function collectionPosition(
  page: RowPage,
  viewer: number | null,
  requested: number,
  display: DisplayRow[],
): number {
  const shelves = page.rows.filter((row) => row.source.kind !== FEATURED_BANNER);
  if (Number.isInteger(requested) && requested > 0) return Math.min(requested, shelves.length + 1);
  return Math.min(
    shelves.length + 1,
    (preferredProgressRow(page, viewer, display)?.position ?? 0) + 1,
  );
}

function preferredProgressRow(page: RowPage, viewer: number | null, display: DisplayRow[]) {
  const rows = page.rows
    .map((row) => effectiveRow(page, row, viewer))
    .filter((row) => row.placement.mode !== "hide" && editorAudienceAllows(row, viewer));
  for (const kind of ["continue", "up-next"]) {
    const progress = rows.find((row) => row.source.kind === kind);
    if (!progress) continue;
    const visible = display.filter(({ row }) => row.rowId === progress.id && row.kind === kind);
    const position = Math.max(
      progress.placement.position ?? 0,
      ...visible.map((item) => item.position ?? 0),
    );
    if (position > 0) {
      return { position, name: kind === "continue" ? t("Continue Watching") : t("Up Next") };
    }
  }
  const fallback = display.find(
    ({ row, position }) =>
      position != null &&
      row.personal &&
      row.mode === "pinned" &&
      rows.some((entry) => entry.id === row.rowId),
  );
  if (fallback?.position) return { position: fallback.position, name: fallback.row.title };
  const progress = rows.find(
    (row) => row.source.kind === "continue" || row.source.kind === "up-next",
  );
  return progress
    ? {
        position: 1,
        name: progress.source.kind === "continue" ? t("Continue Watching") : t("Up Next"),
      }
    : undefined;
}

function withChildHomeRows(page: RowPage, viewer: number, onlyFixed: boolean, selected: string[]) {
  const previous = variantFor(page, viewer)?.onlyFixed ?? page.onlyFixed ?? false;
  let next = previous === onlyFixed ? page : withOnlyFixed(page, viewer, onlyFixed);
  if (!onlyFixed) return next;
  for (const base of page.rows) {
    const row = effectiveRow(page, base, viewer);
    if (!editorAudienceAllows(row, viewer)) continue;
    const placement = withMode(row.placement, selected.includes(row.id) ? "auto" : "hide");
    if (!equalValue(row.placement, placement))
      next = setOverride(next, viewer, row.id, { placement });
  }
  return next;
}

function withOnlyFixed(page: RowPage, viewer: number, value: boolean): RowPage {
  const variants = [...(page.variants ?? [])];
  const index = variants.findIndex((variant) => variant.viewer === viewer);
  if (index < 0) variants.push({ viewer, rows: [], onlyFixed: value });
  else variants[index] = { ...variants[index]!, onlyFixed: value };
  return { ...page, variants };
}

function viewerSortPriority(viewer: Viewer): number {
  if (viewer.ageLimit) return 2;
  return /(?:kid|child|children|family)s?$/i.test(viewer.username) ||
    /(kids?|child|children|family)/i.test(viewer.title)
    ? 1
    : 0;
}

function isOnPreviewPage(row: PreviewRow): boolean {
  return isShown(row) || (row.emptyReason === "personal" && row.mode !== "hide");
}

function isShown(row: PreviewRow): boolean {
  return (
    !row.ghost &&
    row.mode !== "hide" &&
    !row.emptyReason &&
    (row.kind !== FEATURED_BANNER || Boolean(row.items?.length))
  );
}

function previewTitleOwners(preview: PagePreview) {
  const owners = new Map<string, { hub: string; name: string; title: string; deduped: boolean }>();
  const repeats = new Set(
    (preview.rows ?? []).flatMap((row) =>
      (row.skippedTitles ?? [])
        .filter((item) => item.reason === "earlier_row")
        .map((item) => item.ratingKey),
    ),
  );
  for (const row of preview.rows ?? []) {
    if (!isShown(row) || row.kind === FEATURED_BANNER) continue;
    for (const item of row.items ?? []) {
      if (!owners.has(item.key))
        owners.set(item.key, {
          hub: row.hubId,
          name: row.title,
          title: item.title,
          deduped: repeats.has(item.key),
        });
    }
  }
  return owners;
}
