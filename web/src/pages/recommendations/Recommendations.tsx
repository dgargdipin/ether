// Recommendations: the designer for every page of rows (design §2.6). A slim
// toolbar picks the page, who it's edited for and how it's previewed; the
// page settings live in a drawer. The page itself takes the full width: it
// is the only list of rows, and it is the live preview.
// One drawer adds and edits rows. Every edit goes into one page draft, kept
// in local storage until Save or Discard.
import {
  Button,
  EmptyState,
  Input,
  Popover,
  Select,
  SearchSelect,
  Spinner,
  Switch,
  cn,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  AlertTriangle,
  ArrowDown,
  ArrowUp,
  Ellipsis,
  ChevronDown,
  ChevronRight,
  Eye,
  X,
  GripVertical,
  Library,
  Plus,
  RotateCcw,
  Save,
  Settings2,
  ShieldCheck,
  Sparkles,
  Undo2,
} from "lucide-react";
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
} from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { Artwork } from "../../components/Artwork";
import { editCollectionHref } from "../collections/links";
import { RatingLimitRow } from "../../components/UserLimits";
import {
  equalValue,
  hasPageChanges,
  pageSettingKeys,
  rebasePage,
  rowEdits,
  saveScope,
  variantEdits,
} from "./draftChanges";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { SubtabNav } from "../../components/layout";
import { useViewers, viewerName } from "../../components/pickers";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { Workspace } from "../../components/workspace";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { ApiError, api, errorMessage, isAbort } from "../../lib/api";
import type { Device, Viewer } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import {
  PAGE_HOME,
  FEATURED_BANNER,
  audienceNeedsViewer,
  variantFor,
  clearOverride,
  deviceLabel,
  effectiveLength,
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
  type PageLength,
  type PageRow,
  type PageSource,
  type PageSummary,
  type PagePreview,
  type PreviewRow,
  type RowPage,
  type RowPlacement,
} from "../../lib/pages";
import {
  collectionIdsFromAddParam,
  pageFitsCollection,
  recommendationContext,
  rememberRecommendationContext,
} from "../../lib/recommendations";
import { RowDrawer, type DrawerState } from "./RowDrawer";
import {
  RatingBadge,
  RowBody,
  previewCountReason,
  previewHiddenReason,
  VelaOnlyChip,
  episodeCaption,
  placementLabel,
} from "./RowVisuals";
import { checkLivePreview } from "./previewRatings";
import { ChildSetup } from "./ChildSetup";
import { TuningPanel } from "./TuningPanel";

const DEVICES: Device[] = ["tv", "mobile", "desktop", "web"];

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

function LengthInput({
  label,
  value,
  placeholder,
  onChange,
}: {
  label: string;
  value: number | undefined;
  placeholder?: number;
  onChange: (n: number | undefined) => void;
}) {
  return (
    <Input
      aria-label={label}
      type="number"
      inputMode="numeric"
      min={1}
      max={50}
      className="h-8 w-16"
      placeholder={placeholder ? String(placeholder) : undefined}
      value={value ?? ""}
      onChange={(e) => {
        const raw = e.currentTarget.value;
        if (raw === "") return onChange(undefined);
        const n = Math.round(Number(raw));
        if (Number.isFinite(n)) onChange(Math.min(50, Math.max(1, n)));
      }}
    />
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
  onDrop,
  dropIndex,
  dropTarget,
}: {
  at: number;
  onAdd: (at: number) => void;
  active?: boolean;
  onDrop?: () => void;
  /** The row a drop here lands before (-1: the end), for touch drags. */
  dropIndex?: number;
  dropTarget?: boolean;
}) {
  const [over, setOver] = useState(false);
  const line = cn(
    "h-px flex-1 transition-colors",
    active || over || dropTarget
      ? "h-0.5 bg-primary"
      : "bg-border-subtle group-hover/gap:bg-primary/50 group-focus-within/gap:bg-primary/50",
  );
  return (
    <div
      className="group/gap flex h-7 items-center gap-2 px-2"
      data-drop-index={dropIndex}
      onDragOver={(e) => {
        if (!onDrop) return;
        e.preventDefault();
        setOver(true);
      }}
      onDragLeave={() => setOver(false)}
      onDrop={(e) => {
        e.preventDefault();
        setOver(false);
        onDrop?.();
      }}
    >
      <div className={line} />
      <button
        type="button"
        aria-label={t("Add a row at position {at}", { at })}
        onClick={() => onAdd(at)}
        className={cn(
          "inline-flex h-7 shrink-0 items-center gap-1 rounded-full border px-2.5 text-xs font-medium transition-colors",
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

interface DisplayRow {
  row: PreviewRow;
  /** 1-based position in the editor list. */
  position?: number;
  index: number;
}

function PageRowView({
  item,
  title,
  position,
  pickedFor,
  justFor,
  rotating,
  rotatingDetail,
  previewLabels,
  onSkippedSetting,
  pageRow,
  unavailable,
  emptyHint,
  selected,
  fresh,
  provisional,
  showRating,
  onEdit,
  onBannerContents,
  onPin,
  onHide,
  onRemove,
  removeForEveryone,
  pageName,
  hideFor,
  onReset,
  onPreviewAs,
  onPreviewAt,
  onMove,
  canMoveUp,
  canMoveDown,
  onDragStart,
  onDragEnd,
  onDropBefore,
  onTouchDrag,
  dropTarget,
  showWhy,
  menuOpen,
  onMenuChange,
}: {
  item: DisplayRow;
  title: string;
  position?: number;
  pickedFor?: string;
  justFor?: string;
  rotating: boolean;
  rotatingDetail?: string;
  previewLabels: ReadonlyMap<string, string>;
  onSkippedSetting: (reason: NonNullable<PreviewRow["skippedTitles"]>[number]["reason"]) => void;
  pageRow?: PageRow;
  unavailable: boolean;
  emptyHint?: string;
  selected: boolean;
  fresh: boolean;
  provisional: boolean;
  showRating: boolean;
  hideFor?: string;
  onEdit: () => void;
  onBannerContents?: () => void;
  onPin: () => void;
  onHide: () => void;
  onRemove: () => void;
  removeForEveryone: boolean;
  pageName: string;
  onReset?: () => void;
  onPreviewAs?: () => void;
  onPreviewAt?: () => void;
  onMove: (direction: -1 | 1) => void;
  canMoveUp: boolean;
  canMoveDown: boolean;
  onDragStart: () => void;
  onDragEnd: () => void;
  onDropBefore: () => void;
  onTouchDrag: (event: ReactPointerEvent) => void;
  dropTarget: boolean;
  showWhy: boolean;
  menuOpen: boolean;
  onMenuChange: (open: boolean) => void;
}) {
  const { row } = item;
  const [over, setOver] = useState(false);
  const banner = row.kind === FEATURED_BANNER;
  const mode = row.mode ?? pageRow?.placement.mode ?? "auto";
  const pinnedPosition = position ?? pageRow?.placement.position;
  const personal = row.personal || row.kind === "continue" || row.kind === "up-next";
  const draggable = Boolean(pageRow && !banner && mode === "pinned" && !unavailable);
  const pinLabel = mode === "pinned" ? placementLabel("auto") : t("Keep in this spot");
  const hideLabel =
    mode === "hide"
      ? t("Show again")
      : rotating
        ? t("Hide the whole row for {viewer} (others keep it)", { viewer: hideFor ?? "" })
        : t("Hide for {viewer} (others keep it)", { viewer: hideFor ?? "" });
  const placeholder = row.emptyReason === "personal";
  const posters = placeholder ? [] : (row.items ?? []).slice(0, banner ? 6 : 10);
  return (
    <section
      aria-label={position ? t("#{n}: {title}", { n: position, title }) : title}
      draggable={draggable}
      onClick={(event) => {
        if (
          pageRow &&
          !(event.target as Element).closest("button, a, summary, details, [data-ui-overlay]")
        )
          onEdit();
      }}
      data-drop-index={banner ? undefined : item.index}
      onDragStart={(event) => {
        if (!draggable) return;
        event.dataTransfer.effectAllowed = "move";
        event.dataTransfer.setData("text/plain", row.hubId);
        onDragStart();
      }}
      onDragEnd={onDragEnd}
      onDragOver={(event) => {
        if (banner) return;
        event.preventDefault();
        setOver(true);
      }}
      onDragLeave={() => setOver(false)}
      onDrop={(event) => {
        if (banner) return;
        event.preventDefault();
        setOver(false);
        onDropBefore();
      }}
      className={cn(
        "relative rounded-xl border border-border bg-surface px-3 py-3 sm:px-4",
        selected && "ring-2 ring-primary",
        fresh && "border-dashed border-primary/70",
        (over || dropTarget) && "ring-2 ring-primary",
        unavailable && "bg-surface/40",
      )}
    >
      <div className="flex flex-wrap items-center gap-2">
        {draggable ? (
          <span
            className="cursor-grab touch-none p-1 text-fg-subtle"
            onPointerDown={onTouchDrag}
            title={t("Drag to move")}
            aria-hidden
          >
            <GripVertical size={16} />
          </span>
        ) : null}
        {mode === "pinned" && pinnedPosition ? (
          <span className="rounded bg-bg-subtle px-1.5 py-0.5 text-xs font-semibold tabular-nums text-fg-muted">
            {placementLabel("pinned", pinnedPosition)}
          </span>
        ) : null}
        {banner ? (
          <span className="text-xs font-medium text-primary">{t("Top banner")}</span>
        ) : null}
        <button
          type="button"
          disabled={!pageRow}
          onClick={onEdit}
          aria-label={t("Edit {row}", { row: title })}
          title={
            pageRow
              ? undefined
              : provisional
                ? t("Not added yet")
                : t("Ether adds this row. It can’t be edited here.")
          }
          className="text-left text-sm font-semibold text-fg enabled:hover:underline sm:text-base"
        >
          {title}
        </button>
        <div className="ml-auto flex items-center gap-0.5">
          {draggable ? (
            <>
              <Button
                data-row-move=""
                variant="ghost"
                size="sm"
                className="size-8 px-0"
                disabled={!canMoveUp}
                aria-label={t("Move up")}
                title={t("Move up")}
                onClick={() => onMove(-1)}
              >
                <ArrowUp size={15} />
              </Button>
              <Button
                data-row-move=""
                variant="ghost"
                size="sm"
                className="size-8 px-0"
                disabled={!canMoveDown}
                aria-label={t("Move down")}
                title={t("Move down")}
                onClick={() => onMove(1)}
              >
                <ArrowDown size={15} />
              </Button>
            </>
          ) : null}
          {pageRow && mode === "auto" && !banner && !unavailable && position != null ? (
            <Button variant="outline" size="sm" onClick={onPin}>
              {t("Keep in this spot")}
            </Button>
          ) : null}
          {pageRow ? (
            <Popover
              open={menuOpen}
              onOpenChange={onMenuChange}
              align="end"
              className="min-w-48 p-1.5"
              trigger={
                <Button
                  variant="ghost"
                  size="sm"
                  className="size-8 px-0"
                  aria-label={t("Actions for {row}", { row: title })}
                  aria-haspopup="menu"
                  aria-expanded={menuOpen}
                  onClick={() => onMenuChange(!menuOpen)}
                >
                  <Ellipsis size={19} />
                </Button>
              }
            >
              <div
                role="menu"
                aria-label={t("Actions for {row}", { row: title })}
                className="grid gap-0.5"
              >
                <RowAction label={t("Edit")} onClick={onEdit} close={() => onMenuChange(false)} />
                {banner && onBannerContents ? (
                  <RowAction
                    label={t("Choose what it features")}
                    onClick={onBannerContents}
                    close={() => onMenuChange(false)}
                  />
                ) : null}
                {!banner && (mode === "pinned" || (mode === "auto" && unavailable)) ? (
                  <RowAction label={pinLabel} onClick={onPin} close={() => onMenuChange(false)} />
                ) : null}
                {hideFor ? (
                  <RowAction label={hideLabel} onClick={onHide} close={() => onMenuChange(false)} />
                ) : null}
                {onReset ? (
                  <RowAction
                    label={t("Reset to Everyone")}
                    onClick={onReset}
                    close={() => onMenuChange(false)}
                  />
                ) : null}
                <RowAction
                  label={
                    banner
                      ? mode === "hide"
                        ? t("Show the banner")
                        : t("Hide the banner")
                      : t("Remove from {page}", { page: pageName })
                  }
                  onClick={onRemove}
                  close={() => onMenuChange(false)}
                  danger
                />
                {!banner ? (
                  <p className="px-2 py-1 text-xs text-fg-muted">
                    {removeForEveryone
                      ? t("For everyone. Keeps all titles.")
                      : t("Keeps all titles.")}
                  </p>
                ) : null}
              </div>
            </Popover>
          ) : null}
        </div>
      </div>
      <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-fg-muted">
        {banner ? (
          <span>
            {row.bannerSource
              ? t("The first big poster is from {row}, chosen for each viewer.", {
                  row: t(row.bannerSource),
                })
              : row.look?.bannerSource === "first-row"
                ? t("The first row on this page")
                : t("Vela picks featured titles from the rows this viewer can see.")}
          </span>
        ) : mode === "pinned" ? (
          <>
            {justFor ? <span>{t("Just for {viewer}", { viewer: justFor })}</span> : null}
            {personal && !placeholder ? (
              <span>{t("Each viewer sees their own titles")}</span>
            ) : null}
          </>
        ) : mode === "auto" ? (
          <>
            <span>{placementLabel("auto")}</span>
            {position != null ? (
              <span className="text-fg-subtle">
                {t("Now #{position} for {viewer}", {
                  position,
                  viewer: pickedFor ?? t("a typical viewer"),
                })}
              </span>
            ) : null}
          </>
        ) : null}
        {!pageRow && !provisional && !unavailable ? (
          <span>{t("Ether adds this row. It can’t be edited here.")}</span>
        ) : null}
        {banner ? (
          <span>{t("Only on Vela Home, on devices and styles that show a banner.")}</span>
        ) : null}
        {rotating ? (
          <span>
            {row.kind === "because-you-watched"
              ? t("Changes with what they watch")
              : t("Changes daily")}
          </span>
        ) : null}
        {rotatingDetail ? <span>{rotatingDetail}</span> : null}
        {provisional ? (
          <span>{t("Not added yet")}</span>
        ) : fresh ? (
          <span>{t("New · in the draft")}</span>
        ) : null}
        {row.present.surface ? <VelaOnlyChip /> : null}
      </div>
      {!unavailable && posters.length ? (
        <div className="mt-2 flex gap-2 overflow-x-auto pb-0.5">
          {posters.map((poster) => {
            const episode = poster.type === "episode";
            return (
              <div
                key={poster.key}
                title={poster.title}
                className={cn("shrink-0", banner && "w-full", episode && !banner && "w-36 sm:w-44")}
              >
                <div
                  className={cn(
                    "relative overflow-hidden rounded-md bg-bg-subtle",
                    banner
                      ? "h-28 sm:h-32"
                      : episode
                        ? "aspect-video"
                        : "aspect-[2/3] w-14 sm:w-[4.25rem]",
                  )}
                >
                  <Artwork
                    src={banner || episode ? poster.backdrop || poster.poster : poster.poster}
                    fallbackSrc={banner ? poster.poster : undefined}
                    alt={poster.title}
                    title={poster.title}
                    className="size-full"
                  />
                  {banner ? (
                    <div className="absolute inset-0 flex items-end bg-gradient-to-r from-black/80 via-black/30 to-transparent p-4 text-xl font-semibold text-white sm:text-2xl">
                      {poster.title}
                    </div>
                  ) : null}
                  {showRating ? (
                    <span className="absolute left-0.5 top-0.5">
                      <RatingBadge rating={poster.contentRating} />
                    </span>
                  ) : null}
                </div>
                {episode && !banner ? (
                  <>
                    <p className="mt-1 truncate text-xs text-fg">{poster.title}</p>
                    <p className="truncate text-xs text-fg-muted">{episodeCaption(poster)}</p>
                  </>
                ) : null}
              </div>
            );
          })}
        </div>
      ) : null}
      {unavailable || placeholder || (!banner && !posters.length) ? (
        <p className="mt-1 text-xs text-fg-muted">
          {emptyHint ??
            (row.pageFull ? t("May not show: the page is full") : previewHiddenReason(row)) ??
            (row.present.surface?.surface === "sports.tonight"
              ? t("Shows tonight’s sports in Vela")
              : row.present.surface
                ? t("Drawn by {plugin} in Vela", {
                    plugin: row.present.surface.pluginName || row.present.surface.plugin,
                  })
                : unavailable
                  ? t("Not in this preview")
                  : t("No matching titles"))}
        </p>
      ) : null}
      {onPreviewAs ||
      onPreviewAt ||
      (showWhy && (row.why || row.reason || row.note || row.flags?.length || row.keptRepeats)) ? (
        <details className="mt-2 text-xs text-fg-muted">
          <summary className="cursor-pointer">{t("Row details")}</summary>
          {showWhy && !unavailable && !placeholder && !posters.length ? (
            <RowBody row={row} showRating={showRating} />
          ) : null}
          {row.skippedTitles?.length ? (
            <ul className="my-2 list-disc space-y-1 ps-5">
              {row.skippedTitles.map((item) => {
                const earlier =
                  item.earlierRowTitle ??
                  (item.earlierRowHubId ? previewLabels.get(item.earlierRowHubId) : undefined);
                return (
                  <li key={`${item.ratingKey}:${item.reason}`}>
                    <span className="font-medium">{item.title}</span> ·{" "}
                    {
                      {
                        earlier_row: earlier
                          ? t("Already shows in {row}", { row: earlier })
                          : t("Already shows in an earlier row"),
                        home_overlap: t("Already shows on Home"),
                        watched: t("Already watched"),
                        restriction: t("Hidden by this viewer’s limits"),
                      }[item.reason]
                    }{" "}
                    <button
                      type="button"
                      className="text-primary underline"
                      onClick={() => onSkippedSetting(item.reason)}
                    >
                      {
                        {
                          earlier_row: t("Keep this row whole"),
                          home_overlap: t("Skip titles Home already shows"),
                          watched: t("Hide watched"),
                          restriction: t("Content rating limit"),
                        }[item.reason]
                      }
                    </button>
                  </li>
                );
              })}
            </ul>
          ) : null}
          {row.why === "Picked for this page" ? t("Picked for this page") : row.why || row.reason}
          {row.note ? <p>{row.note}</p> : null}
          {row.flags?.map((flag) => (
            <p key={flag}>{flag}</p>
          ))}
          {row.keptRepeats ? (
            <p>
              {tn(
                row.keptRepeats,
                "Kept {count} title also shown above so this row stays full",
                "Kept {count} titles also shown above so this row stays full",
              )}
            </p>
          ) : null}
          {onPreviewAs ? (
            <Button size="sm" variant="ghost" onClick={onPreviewAs}>
              {t("Preview as")}
            </Button>
          ) : null}
          {onPreviewAt ? (
            <Button size="sm" variant="ghost" onClick={onPreviewAt}>
              {t("Preview at {when} ›", { when: formatPreviewAt(new Date(row.previewAt!)) })}
            </Button>
          ) : null}
        </details>
      ) : null}
    </section>
  );
}

function RowAction({
  label,
  onClick,
  close,
  danger,
}: {
  label: string;
  onClick: () => void;
  close: () => void;
  danger?: boolean;
}) {
  return (
    <button
      type="button"
      role="menuitem"
      className={cn(
        "rounded-md px-3 py-2 text-left text-sm hover:bg-bg-muted focus-visible:ring-2 focus-visible:ring-primary",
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
  previewingCopy?: boolean;
}

export default function Recommendations() {
  const [params, setParams] = useSearchParams();
  const page =
    params.get("page") ?? (params.has("add") ? null : (recommendationContext()?.page ?? PAGE_HOME));
  return (
    <PageEditor key={page ?? "choose-page"} pageKey={page} params={params} setParams={setParams} />
  );
}

function PageEditor({
  pageKey,
  params,
  setParams,
}: {
  pageKey: string | null;
  params: URLSearchParams;
  setParams: ReturnType<typeof useSearchParams>[1];
}) {
  const { locale } = useLocale();
  const navigate = useNavigate();
  const addParam = params.get("add");
  const asParam = params.get("as");
  const explicitEditor = params.get("editing");
  const selectedScreen =
    asParam ?? explicitEditor ?? (pageKey ? rememberedScreen(pageKey) : "everyone");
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
  const [scopeRequest, setScopeRequest] = useState<{ run: (viewer: number | null) => void } | null>(
    null,
  );
  const [launcher, setLauncher] = useState(() => {
    try {
      return localStorage.getItem("ether.recommendations.hide-tasks") !== "1";
    } catch {
      return true;
    }
  });
  const [guidedTask, setGuidedTask] = useState<"child" | "hide" | "order" | null>(null);
  const [availableOpen, setAvailableOpen] = useState(false);
  const [rowMenu, setRowMenu] = useState<string | null>(null);
  const [rowDetails, setRowDetails] = useState(false);
  const screenPicker = useRef<HTMLDivElement>(null);
  const rowList = useRef<HTMLDivElement>(null);
  const scopePromptRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!scopeRequest) return;
    scopePromptRef.current?.querySelector("button")?.focus({ preventScroll: true });
  }, [scopeRequest]);
  const positionParam = Number(params.get("position"));
  useEffect(() => {
    if (pageKey) rememberRecommendationContext(pageKey, editingFor);
    if (pageKey && asParam) {
      try {
        localStorage.setItem(`ether.recommendations.screen:${pageKey}`, asParam);
      } catch {
        /* Storage can be unavailable. */
      }
    }
  }, [pageKey, editingFor, asParam]);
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
        { replace: true },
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
  const [changeDetails, setChangeDetails] = useState(false);
  const [limits, setLimits] = useState<Record<number, string>>({});
  const [ratingDraft, setRatingDraft] = useState<{ viewer: number; value: string } | null>(null);
  const [savingRating, setSavingRating] = useState(false);
  const [previewRefresh, setPreviewRefresh] = useState(0);
  if (doc.data !== adopted) {
    setAdopted(doc.data);
    if (doc.data) {
      const incoming = normalizePins(doc.data.page);
      const kept = loadDraft(incoming.key, incoming.revision);
      const stored = !kept && peekDraft(incoming.key);
      const stale = stored && stored.revision < incoming.revision ? normalizePins(stored) : null;
      const base = stale ? readDraftBase(stale) : undefined;
      const diverged =
        stale &&
        hasPageChanges(incoming, stale) &&
        (!base || hasPageChanges(normalizePins(base), stale));
      const rebased = diverged && base ? rebasePage(base, stale, incoming) : null;
      setRecovery(diverged && !rebased ? { page: stale, base } : null);
      setOriginalBase(null);
      setDraft(normalizePins(kept ?? rebased ?? incoming));
    } else setDraft(null);
  }
  const normalizedSaved = useMemo(
    () => (doc.data ? normalizePins(doc.data.page) : null),
    [doc.data],
  );
  const saved = originalBase?.key === pageKey ? originalBase : normalizedSaved;
  const dirty = Boolean(draft && saved && hasPageChanges(saved, draft));
  useEffect(() => {
    if (!draft || !saved) return;
    storeDraft(dirty ? draft : null, saved.key, saved.revision);
    if (!recovery) clearSubmittedDrafts(saved.key, saved.revision - 1);
    if (dirty) {
      try {
        localStorage.setItem(draftBaseKey(saved), JSON.stringify(saved));
      } catch {
        /* Storage can be unavailable. */
      }
    }
  }, [draft, saved, dirty, recovery]);
  // No "Leave site?" prompt: the draft is kept in local storage, which is
  // what "kept if you leave" promises.

  const [dismissedLimits, setDismissedLimits] = useState<number[]>([]);
  const [saveSummary, setSaveSummary] = useState<{
    message: string;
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
  const [device, setDevice] = useState<Device>("tv");
  const [at, setAt] = useState<Date | null>(null);
  const [moveNotice, setMoveNotice] = useState<{ id: string; text: string } | null>(null);
  const [dedupeMove, setDedupeMove] = useState<{ context: string; preview: PagePreview } | null>(
    null,
  );
  const [unfinishedChild, setUnfinishedChild] = useState<number | null>(null);
  const [hidePreview, setHidePreview] = useState<{
    context: string;
    before: PagePreview;
    row: string;
  } | null>(null);
  const [childSetup, setChildSetup] = useState(() => params.get("task") === "child");
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [settingsTab, setSettingsTab] = useState<"settings" | "tuning">("settings");
  const [saving, setSaving] = useState(false);
  const [conflict, setConflict] = useState(false);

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
  const [previewResult, setPreviewResult] = useState<{ context: string; data: PagePreview } | null>(
    null,
  );
  const [previewFailure, setPreviewFailure] = useState<{ sig: string; error: unknown } | null>(
    null,
  );
  const [previewing, setPreviewing] = useState(false);
  const atIso = (at ?? null)?.toISOString() ?? null;
  const previewSig = previewPage
    ? JSON.stringify({
        p: dirty || pendingShown ? previewPage : null,
        k: previewPage.key,
        r: previewPage.revision,
        v: previewAs,
        editingFor,
        refresh: previewRefresh,
        device,
        atIso,
      })
    : null;
  const contextKey = JSON.stringify([pageKey, editingFor, previewAs, device, atIso]);
  const dedupeContext = JSON.stringify([pageKey, previewAs, device, atIso]);
  const response = previewResult?.context === contextKey ? previewResult.data : null;
  const previewRating =
    previewAs != null
      ? (limits[previewAs] ??
        response?.access?.ageLimit ??
        viewers?.find(({ id }) => id === previewAs)?.ageLimit)
      : undefined;
  const preview = useMemo(() => {
    if (!response || !previewRating || !response.rows) return response;
    const rows = response.rows.map((row) => checkLivePreview(row, previewRating));
    const removed = response.rows.filter(
      (row, index) => !row.ghost && rows[index]?.ghost && !row.pageFull,
    );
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
  const previewError = previewFailure?.sig === previewSig ? previewFailure?.error : null;
  const previewContext = useMemo(
    () => ({
      ...(previewAs !== null ? { viewer: previewAs } : {}),
      device,
      at: atIso ?? new Date().toISOString(),
      // Use the same instant for the page and the Content tab, including when set to Now.
    }),
    [previewAs, device, atIso, previewSig],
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
          setPreviewResult({ context: contextKey, data: p });
          setPreviewFailure(null);
        })
        .catch((e) => {
          if (!ctl.signal.aborted && !isAbort(e)) setPreviewFailure({ sig: previewSig, error: e });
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
  }, [previewSig, contextKey]);

  // ---- derived ----------------------------------------------------------------------
  const viewerById = useMemo(() => new Map((viewers ?? []).map((v) => [v.id, v])), [viewers]);
  const editingViewer = editingFor != null ? (viewerById.get(editingFor) ?? null) : null;
  const previewViewer = previewAs != null ? (viewerById.get(previewAs) ?? null) : null;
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

  const nameOf = (row?: PageRow) => {
    if (!row) return t("Row");
    const source = sourceByKind.get(row.source.kind);
    const collection = row.source.collectionId ?? row.source.params?.collection;
    const previewRow = preview?.rows?.find((entry) => entry.rowId === row.id);
    return (
      row.name ||
      (collection &&
        (collectionById.get(collection)?.name ??
          source?.collectionNames?.[collection] ??
          source?.refs?.find((ref) => ref.value === collection)?.label)) ||
      (previewRow && previewRowName(previewRow, source?.title)) ||
      (row.source.kind === "continue" ? t("Continue Watching") : source?.title) ||
      t("Row")
    );
  };
  const display: DisplayRow[] = useMemo(() => {
    const stored = previewPage?.rows ?? [];
    const storedIds = new Set(stored.map((row) => row.id));
    const byKind = new Map<string, (typeof stored)[number][]>();
    for (const row of stored)
      byKind.set(row.source.kind, [...(byKind.get(row.source.kind) ?? []), row]);
    const visibleKeys = new Set(
      (preview?.rows ?? [])
        .filter((row) => row.rowId && !row.ghost && !row.pageFull && !row.emptyReason)
        .map((row) => `${row.rowId}:${row.library ?? ""}`),
    );
    const rows = (preview?.rows ?? []).flatMap((entry) => {
      const row =
        !entry.rowId && entry.present.rowId && storedIds.has(entry.present.rowId)
          ? { ...entry, rowId: entry.present.rowId }
          : entry;
      if (row.ghost && visibleKeys.has(`${row.rowId}:${row.library ?? ""}`)) return [];
      if (row.rowId && storedIds.has(row.rowId)) return [row];
      const matches = byKind.get(row.kind);
      if (!row.rowId && matches?.length === 1) return [{ ...row, rowId: matches[0]!.id }];
      return !row.rowId && isShown(row) ? [row] : [];
    });
    // The editor owns the list. A viewer's preview can omit even a fixed row.
    for (const row of stored) {
      if (rows.some((r) => r.rowId === row.id)) continue;
      rows.push({
        hubId: row.id,
        rowId: row.id,
        mode: row.placement.mode,
        ghost: true,
        look: row.look,
        personal: false,
        present: {},
        kind: row.source.kind,
        title: nameOf(row),
        items: [],
      });
    }
    // The server puts personal placeholders among its diagnostics. On the shared screen,
    // give fixed placeholders their configured slots without disturbing the served row order.
    const banners: PreviewRow[] = [];
    const visible: PreviewRow[] = [];
    const unavailable: PreviewRow[] = [];
    const fixedPersonal: PreviewRow[] = [];
    const automaticPersonal: PreviewRow[] = [];
    for (const row of rows) {
      if (!isOnPreviewPage(row)) unavailable.push(row);
      else if (row.kind === FEATURED_BANNER) banners.push(row);
      else if (row.emptyReason === "personal") {
        (row.mode === "pinned" ? fixedPersonal : automaticPersonal).push(row);
      } else visible.push(row);
    }
    const positionOf = (row: PreviewRow) =>
      stored.find((entry) => entry.id === row.rowId)?.placement.position ?? 1;
    fixedPersonal.sort((a, b) => positionOf(a) - positionOf(b));
    const configuredOrder = new Map(stored.map((row, index) => [row.id, index]));
    const configuredIndex = (row: PreviewRow) =>
      configuredOrder.get(row.rowId ?? "") ?? Number.MAX_SAFE_INTEGER;
    automaticPersonal.sort((a, b) => configuredIndex(a) - configuredIndex(b));
    const automaticSlots = visible.flatMap((row, index) => (row.mode === "auto" ? [index] : []));
    // Keep fixed rows in their slots. Insert placeholders among suggested rows in page order.
    for (const row of automaticPersonal) {
      const following = automaticSlots.find(
        (index) => configuredIndex(visible[index]!) > configuredIndex(row),
      );
      if (following == null) visible.push(row);
      else {
        visible.splice(following, 0, row);
        for (let i = 0; i < automaticSlots.length; i++) {
          if (automaticSlots[i]! >= following) automaticSlots[i] = automaticSlots[i]! + 1;
        }
      }
    }
    for (const row of fixedPersonal) {
      visible.splice(Math.min(positionOf(row) - 1, visible.length), 0, row);
    }
    const ordered = [...banners, ...visible, ...unavailable];
    let position = 0;
    return ordered.map((row, index) => ({
      row,
      index,
      position: row.kind !== FEATURED_BANNER && isOnPreviewPage(row) ? ++position : undefined,
    }));
  }, [preview, previewPage, sourceByKind, collectionById, editingFor]);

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
      let at = collectionPosition(draft, editingFor, positionParam, display);
      for (const id of collectionIdsFromAddParam(addParam)) {
        if (alreadyOnPage.has(id)) continue;
        const row = linkedRow("collection", id);
        if (!row) continue;
        row.id = newRowId(next.rows.map((entry) => entry.id));
        row.placement = withMode(row.placement, "pinned", at);
        next = insertPending(next, { row, beforeId: null, at }, true);
        at++;
      }
      if (next !== draft) setDraft(next);
      setQuery({ page: draft.key, add: null, position: null });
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
        if (existingRow?.placement.mode === "pinned" && !positionParam) {
          setPending(null);
          setDrawer({ kind: "edit", rowId: existingRow.id });
        } else {
          const selectedRow = existingRow ?? row;
          const addedRow = {
            ...selectedRow,
            placement: withMode(
              selectedRow.placement,
              row.source.kind === FEATURED_BANNER ? "auto" : "pinned",
              at,
            ),
          };
          if (kind === "collection" && !positionParam && !existingRow) {
            setPending({ row: addedRow, beforeId: null, at });
            setCollectionPlacement(true);
          } else {
            setPending(null);
            setDraft(insertPending(draft, { row: addedRow, beforeId: null, at }, true));
            setDrawer({ kind: "edit", rowId: addedRow.id });
          }
        }
        setQuery({ page: draft.key, add: null, position: null });
      } else {
        if (row)
          setPending({
            row: {
              ...row,
              placement: withMode(
                row.placement,
                row.source.kind === FEATURED_BANNER ? "auto" : "pinned",
                at,
              ),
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
    setQuery,
    preview,
    previewError,
    display,
  ]);

  // ---- edits --------------------------------------------------------------------------
  /**
   * Every edit goes through here, and pins stay unique: the row that just
   * got a position (`prefer`) keeps it, rows it lands on move down one.
   */
  const update = (fn: (p: RowPage) => RowPage, prefer?: string) =>
    setDraft((d) => (d ? normalizePins(fn(d), prefer) : d));
  /** Applies a Look/Placement change for whoever is being edited for. */
  const [placementEdits] = useState(() => readPlacementEdits(pageKey));
  const { explicitMoves, shiftedRows } = placementEdits;
  useEffect(() => {
    if (!pageKey || !draft || !saved) return;
    try {
      const keep = (ids: Set<string>) =>
        [...ids].filter((id) => id.startsWith(`${saved.revision}:`));
      sessionStorage.setItem(
        `ether.placementEdits:${pageKey}`,
        JSON.stringify({
          explicit: dirty ? keep(explicitMoves) : [],
          shifted: dirty ? keep(shiftedRows) : [],
        }),
      );
    } catch {
      /* Storage can be unavailable. */
    }
  }, [dirty, draft, saved, pageKey, explicitMoves, shiftedRows]);
  const moveKey = (scope: number | null, id: string) =>
    `${saved?.revision}:${scope ?? "shared"}:${id}`;
  const updateRow = (row: PageRow, scope = editingFor) => {
    if (!draft) return;
    if (pending && pending.row.id === row.id) {
      setPending({ ...pending, row });
      return;
    }
    const base = rowOf(row.id);
    const before = base ? effectiveRow(draft, base, scope) : undefined;
    if (before?.placement.position !== row.placement.position) {
      explicitMoves.add(moveKey(scope, row.id));
      shiftedRows.delete(moveKey(scope, row.id));
    }
    if (before?.placement.mode === "pinned" && row.placement.mode === "auto") {
      update((p) => {
        let next =
          scope == null
            ? replaceRow(p, row)
            : setOverride(p, scope, row.id, { look: row.look, placement: row.placement });
        const released = before.placement;
        for (const savedRow of p.rows) {
          if (savedRow.id === row.id || savedRow.source.kind === FEATURED_BANNER) continue;
          const candidate = effectiveRow(p, savedRow, scope);
          const placement = candidate.placement;
          if (
            placement.mode !== "pinned" ||
            (placement.position ?? 0) <= (released.position ?? 0) ||
            !equalValue(placement.audience, released.audience) ||
            !equalValue(placement.when, released.when) ||
            !equalValue(placement.devices, released.devices)
          )
            continue;
          const shifted = withMode(placement, "pinned", placement.position! - 1);
          shiftedRows.add(moveKey(scope, candidate.id));
          next =
            scope == null
              ? replaceRow(next, { ...candidate, placement: shifted })
              : setOverride(next, scope, candidate.id, { placement: shifted });
        }
        return next;
      }, row.id);
      return;
    }
    if (scope != null) {
      update(
        (p) => setOverride(p, scope, row.id, { look: row.look, placement: row.placement }),
        row.id,
      );
    } else {
      update((p) => {
        if (
          row.placement.mode !== "pinned" ||
          before?.placement.position === row.placement.position
        )
          return replaceRow(p, row);
        const others = p.rows.filter(
          (other) => other.id !== row.id && other.source.kind !== FEATURED_BANNER,
        );
        const beforeId = others[(row.placement.position ?? 1) - 1]?.id ?? null;
        return pinRowsInListOrder(insertRow(p, row, beforeId));
      });
    }
  };
  const rowOf = (id: string | undefined) =>
    id && draft ? draft.rows.find((r) => r.id === id) : undefined;
  const effective = (id: string | undefined) => {
    const r = rowOf(id);
    return r && draft ? effectiveRow(draft, r, editingFor) : undefined;
  };

  /** The page row displayed at or after a position, to insert or move before it. */
  const rowIdAtOrAfter = (index: number, skip?: string): string | null => {
    for (let i = index; i < display.length; i++) {
      const id = display[i]!.row.rowId;
      if (id && id !== skip && rowOf(id)) return id;
    }
    return null;
  };

  const openAdd = (at: number, beforeIndex?: number) => {
    setPending(null);
    setDrawer({ kind: "add", at, picking: true, beforeIndex });
  };
  const openRow = (d: DisplayRow) => {
    const id = d.row.rowId;
    if (!id || pending?.row.id === id || !rowOf(id)) return;
    setPending(null);
    setDrawer({ kind: "edit", rowId: id, hubId: d.row.hubId });
  };
  const pickSource = (source: PageSource, params: Record<string, string>) => {
    if (!draft || drawer?.kind !== "add") return;
    const index = drawer.beforeIndex ?? display.findIndex((d) => d.position === drawer.at);
    const beforeId = index < 0 ? null : rowIdAtOrAfter(index);
    const keep = pending?.row;
    const collectionCards = source.kind === "collection-cards";
    const row = rowForSource(source, params, {
      page: draft,
      editingFor,
      libraries: collectionCards ? undefined : keep?.scope.libraries,
      perLibrary: collectionCards ? undefined : keep?.scope.perLibrary,
    });
    const existing =
      !keep && source.kind !== FEATURED_BANNER
        ? draft.rows.find(
            (candidate) =>
              sourceIdentity(candidate, source) === sourceIdentity(row, source) &&
              editorAudienceAllows(effectiveRow(draft, candidate, editingFor), editingFor),
          )
        : undefined;
    setPending({
      duplicate: existing ? row : undefined,
      row: existing
        ? {
            ...effectiveRow(draft, existing, editingFor),
            placement: withMode(
              effectiveRow(draft, existing, editingFor).placement,
              "pinned",
              Math.min(
                drawer.at,
                draft.rows.filter((row) => row.source.kind !== FEATURED_BANNER).length,
              ),
            ),
          }
        : keep
          ? {
              ...row,
              id: keep.id,
              collectionPage: collectionCards ? keep.collectionPage : undefined,
              look: collectionCards && keep.source.kind !== source.kind ? {} : keep.look,
              placement:
                source.kind === FEATURED_BANNER ? withMode(keep.placement, "auto") : keep.placement,
            }
          : {
              ...row,
              placement: withMode(
                row.placement,
                source.kind === FEATURED_BANNER ? "auto" : "pinned",
                drawer.at,
              ),
            },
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
    setPending(null);
    setDrawer(null);
    setCollectionPlacement(false);
    if (params.get("row") || params.get("add")) setQuery({ row: null, add: null });
  };
  function insertPending(page: RowPage, entry: Pending, trackShifts = false) {
    if (editingFor != null) {
      const existing = page.rows.some((row) => row.id === entry.row.id);
      if (entry.row.placement.mode !== "pinned") {
        return existing
          ? setOverride(page, editingFor, entry.row.id, {
              placement: entry.row.placement,
              look: entry.row.look,
            })
          : insertRow(page, entry.row, entry.beforeId);
      }
      const base = { ...entry.row, placement: withMode(entry.row.placement, "auto") };
      let next = existing ? page : insertRow(page, base, null);
      let occupied = entry.row.placement.position ?? entry.at;
      const shownIds = new Set(
        display.filter((item) => item.position != null).map((item) => item.row.rowId),
      );
      const fixed = page.rows
        .map((row) => effectiveRow(page, row, editingFor))
        .filter(
          (row) =>
            row.id !== entry.row.id &&
            shownIds.has(row.id) &&
            row.placement.mode === "pinned" &&
            editorAudienceAllows(row, editingFor),
        )
        .sort((a, b) => (a.placement.position ?? 0) - (b.placement.position ?? 0));
      for (const row of fixed) {
        const position = row.placement.position ?? 0;
        if (position === occupied) {
          if (trackShifts) shiftedRows.add(moveKey(editingFor, row.id));
          next = setOverride(next, editingFor, row.id, {
            placement: withMode(row.placement, "pinned", ++occupied),
          });
        }
      }
      return setOverride(next, editingFor, base.id, {
        placement: entry.row.placement,
        look: entry.row.look,
      });
    }
    if (entry.row.placement.mode !== "pinned") return insertRow(page, entry.row, entry.beforeId);
    {
      // Keep all earlier anchors. Only move a run of pins occupying the chosen spot.
      let occupied = entry.row.placement.position ?? entry.at;
      const affected = page.rows
        .filter((row) => row.placement.mode === "pinned" && editorAudienceAllows(row, null))
        .sort((a, b) => a.placement.position! - b.placement.position!);
      let next = page;
      for (const row of affected) {
        if (row.id === entry.row.id || row.placement.position !== occupied) continue;
        if (trackShifts) shiftedRows.add(moveKey(null, row.id));
        next = replaceRow(next, {
          ...row,
          placement: withMode(row.placement, "pinned", ++occupied),
        });
      }
      return normalizePins(insertRow(next, entry.row, null), entry.row.id);
    }
  }
  const commitAdd = () => {
    if (!pending || !pendingComplete) return;
    update((p) => insertPending(p, pending, true), pending.row.id);
    closeDrawer();
  };
  const removeStoredRow = (rowId: string, scope = editingFor) => {
    const row = rowOf(rowId);
    if (!row) return;
    if (scope == null) update((p) => pinRowsInListOrder(removeRow(p, rowId)));
    else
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
  const removeOpen = () => {
    if (drawer?.kind !== "edit") return;
    removeStoredRow(drawer.rowId);
    closeDrawer();
  };
  const firstFreePin = (id?: string) => {
    const positions = new Set(
      draft?.rows
        .filter((row) => row.id !== id && row.source.kind !== FEATURED_BANNER)
        .map((row) => effectiveRow(draft, row, editingFor).placement)
        .filter((placement) => placement.mode === "pinned")
        .map((placement) => placement.position),
    );
    let position = 1;
    while (positions.has(position)) position++;
    return position;
  };
  const pinRow = (d: DisplayRow, scope: number | null) => {
    const base = rowOf(d.row.rowId);
    if (!base || !draft) return;
    const row = effectiveRow(draft, base, scope);
    if ((d.row.mode ?? row.placement.mode) === "pinned") {
      updateRow({ ...row, placement: withMode(row.placement, "auto") }, scope);
    } else {
      const position = d.position ?? firstFreePin(row.id);
      moveTo(d, position, scope);
      setMoveNotice({
        id: row.id,
        text: t(
          "This row is now set to Always #{position}. Choose Ether picks to let it move again.",
          { position },
        ),
      });
    }
  };

  const rowKey = (row: PageRow) => {
    const defaults = new Map(
      sourceByKind.get(row.source.kind)?.params?.map((p) => [p.key, p.default]),
    );
    const params = Object.entries(row.source.params ?? {})
      .filter(([key, value]) => key !== "count" && value && value !== defaults.get(key))
      .sort();
    return JSON.stringify([row.source.kind, params]);
  };
  const missingDefaults = (page: RowPage, template: RowPage): PageRow[] => {
    const have = new Set(page.rows.map(rowKey));
    const ids = new Set(page.rows.map((row) => row.id));
    const pins = new Set(
      page.rows.filter((r) => r.placement.mode === "pinned").map((r) => r.placement.position),
    );
    const missing: PageRow[] = [];
    for (const row of template.rows) {
      const key = rowKey(row);
      if (have.has(key)) continue;
      const id = ids.has(row.id) ? newRowId(ids) : row.id;
      const placement =
        row.placement.mode === "pinned" && pins.has(row.placement.position)
          ? withMode(row.placement, "auto")
          : row.placement;
      missing.push({ ...row, id, placement });
      have.add(key);
      ids.add(id);
    }
    return missing;
  };
  // Drag and drop: the dropped order stays put until the next preview arrives.
  const dragging = useRef<string | null>(null);
  const dropBefore = (targetIndex: number | null) => {
    const hub = dragging.current;
    dragging.current = null;
    const dragged = display.find((d) => d.row.hubId === hub);
    if (!dragged) return;
    const target = targetIndex == null ? undefined : display[targetIndex];
    if (target?.row.hubId === hub) return;
    withScope((scope) => {
      if (target && target.row.rowId === dragged.row.rowId) {
        const base = rowOf(dragged.row.rowId);
        const from = dragged.row.library;
        const to = target.row.library;
        if (!base || !from || !to || from === to || scope != null) return;
        const supported = sourceByKind.get(base.source.kind)?.libraries;
        const order = [
          ...(base.scope.libraries?.length
            ? base.scope.libraries
            : (supported ??
              display.filter((d) => d.row.rowId === base.id).flatMap((d) => d.row.library ?? []))),
        ].filter((id) => id !== from);
        const at = order.indexOf(to);
        order.splice(at < 0 ? order.length : at, 0, from);
        update((p) => replaceRow(p, { ...base, scope: { ...base.scope, libraries: order } }));
        return;
      }
      const last = display.filter((entry) => entry.position != null).at(-1)?.position ?? 1;
      const position = target?.position
        ? Math.max(
            1,
            target.position -
              Number(dragged.position != null && dragged.position < target.position),
          )
        : last;
      moveTo(dragged, position, scope);
    });
  };

  function moveTo(item: DisplayRow, position: number, scope: number | null) {
    const base = rowOf(item.row.rowId);
    if (!base || !draft || base.source.kind === FEATURED_BANNER) return;
    const row = effectiveRow(draft, base, scope);
    const moved = { ...row, placement: withMode(row.placement, "pinned", position) };
    explicitMoves.add(moveKey(scope, row.id));
    shiftedRows.delete(moveKey(scope, row.id));
    if (preview) setDedupeMove({ context: dedupeContext, preview });
    if (
      scope != null &&
      !hasOverride(draft, scope, row.id) &&
      base.placement.audience.mode !== "only"
    ) {
      const viewer = viewerById.get(scope);
      if (viewer)
        setMoveNotice({
          id: row.id,
          text: t("This change is just for {viewer}. Everyone else keeps their order.", {
            viewer: viewerName(viewer),
          }),
        });
    }
    const from = item.position;
    if (scope == null || from == null || from === position) {
      updateRow(moved, scope);
      return;
    }
    // A viewer's move shifts the intervening fixed shelves without touching
    // everyone's layout or fixing an automatic shelf in place.
    update((page) => {
      let next = page;
      const shifted = new Set([row.id]);
      const direction = from < position ? -1 : 1;
      for (const candidate of visibleRows) {
        const slot = candidate.position;
        const id = candidate.row.rowId;
        if (slot == null || !id || shifted.has(id)) continue;
        if (direction < 0 ? slot <= from || slot > position : slot >= from || slot < position)
          continue;
        const shelf = page.rows.find((entry) => entry.id === id);
        if (!shelf) continue;
        const placement = effectiveRow(page, shelf, scope).placement;
        if (placement.mode !== "pinned") continue;
        shifted.add(id);
        shiftedRows.add(moveKey(scope, id));
        next = setOverride(next, scope, id, {
          placement: withMode(placement, "pinned", slot + direction),
        });
      }
      return setOverride(next, scope, row.id, { placement: moved.placement });
    }, row.id);
  }

  // Touch screens have no HTML drag and drop: the row's handle follows the
  // finger, the row or gap under it lights up, and lifting drops there.
  const [touchOver, setTouchOver] = useState<number | null>(null);
  const touchDrag = (e: ReactPointerEvent, hub: string) => {
    if (e.pointerType === "mouse") return;
    e.preventDefault();
    dragging.current = hub;
    const scroller =
      (e.currentTarget as HTMLElement).closest<HTMLElement>("[data-workspace-scroll]") ??
      (document.scrollingElement as HTMLElement | null);
    let over: number | null = null;
    const move = (ev: PointerEvent) => {
      ev.preventDefault();
      const el = document.elementFromPoint(ev.clientX, ev.clientY)?.closest("[data-drop-index]");
      over = el ? Number(el.getAttribute("data-drop-index")) : null;
      setTouchOver(over);
      if (!scroller) return;
      const r = scroller.getBoundingClientRect();
      if (ev.clientY < r.top + 120) scroller.scrollBy(0, -18);
      else if (ev.clientY > Math.min(r.bottom, window.innerHeight) - 80) scroller.scrollBy(0, 18);
    };
    const end = (ev: PointerEvent) => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", end);
      window.removeEventListener("pointercancel", end);
      setTouchOver(null);
      if (ev.type === "pointerup" && over != null) dropBefore(over < 0 ? null : over);
      else dragging.current = null;
    };
    window.addEventListener("pointermove", move, { passive: false });
    window.addEventListener("pointerup", end);
    window.addEventListener("pointercancel", end);
  };

  // ---- page settings (Everyone, or the viewer's variant) ----------------------------
  const length: PageLength = draft ? effectiveLength(draft, editingFor) : {};
  const setLength = (l: PageLength, scope = editingFor) => {
    const clean: PageLength = {};
    if (l.rows) clean.rows = l.rows;
    const byDevice = Object.fromEntries(Object.entries(l.byDevice ?? {}).filter(([, v]) => v));
    if (Object.keys(byDevice).length) clean.byDevice = byDevice;
    if (scope != null) {
      update((p) => {
        const variants = [...(p.variants ?? [])];
        const i = variants.findIndex((v) => v.viewer === scope);
        const base = i >= 0 ? variants[i]! : { viewer: scope, rows: [] };
        const next = { ...base, length: clean };
        if (i >= 0) variants[i] = next;
        else variants.push(next);
        return { ...p, variants };
      });
    } else update((p) => ({ ...p, length: clean }));
  };
  const [previewOpen, setPreviewOpen] = useState(false);
  const [perDevice, setPerDevice] = useState(false);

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
                    (placement.mode === "pinned" || !(variant.onlyFixed ?? next.page.onlyFixed))
                  );
                })
                .map((row) => ({ viewer: variant.viewer, row: row.id })),
            )
          : [];
      setSaveSummary({
        previewViewer: editingViewer?.id,
        message: editingViewer
          ? t("Saved. {viewer}’s {page} updated.", {
              viewer: viewerName(editingViewer),
              page: pageName,
            })
          : t("Saved. {page} updated.", { page: pageName }),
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
                held ? "pinned" : "hide",
                held
                  ? Math.min(
                      50,
                      1 +
                        latest.page.rows.reduce(
                          (last, row) =>
                            Math.max(
                              last,
                              effectiveRow(latest.page, row, viewer).placement.position ?? 0,
                            ),
                          0,
                        ),
                    )
                  : undefined,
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
    clearSubmittedDrafts(saved.key, saved.revision);
    setRecovery(null);
    setOriginalBase(null);
    setDraft(normalizePins(doc.data?.page ?? saved));
    setPending(null);
    setDrawer(null);
  };
  const loadTheirs = async () => {
    if (!draft || !saved) return;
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
      setRecovery({ page: draft, base: saved });
      setOriginalBase(null);
      setConflict(false);
      doc.setData(latest);
      setDraft(latest.page);
    } catch (error) {
      toast.error(errorMessage(error));
    }
  };
  const recover = () => {
    if (!recovery || recovery.page.key !== pageKey) return;
    setOriginalBase(recovery.base ?? null);
    setDraft(recovery.page);
    setConflict(true);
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
  const withTemplate = async (apply: (p: RowPage, tpl: RowPage) => RowPage) => {
    if (!draft || !pageKey || editingFor != null || loadingTemplate) return false;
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
      return false;
    }
    if (id !== templateRequest.current) return false;
    setLoadingTemplate(false);
    const now = live.current;
    if (now.pageKey !== asked.pageKey || now.editingFor != null || now.draft !== asked.draft) {
      toast.error(t("The page changed while the default rows loaded: try again"));
      return false;
    }
    setDraft(normalizePins(apply(asked.draft, tpl)));
    return true;
  };
  const resetPage = async () => {
    const done = await withTemplate((p, tpl) => ({ ...tpl, key: p.key, revision: p.revision }));
    if (!done) return;
    setConfirmReset(false);
    toast.success(t("Default rows are in the draft: save the page to keep them"));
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
  let implicitShift = false;
  let shiftedUp = false;
  if (draft && saved) {
    const sharedEdits = rowEdits(saved, draft);
    const activeMoves = draft.rows.filter((row) => {
      const prior = saved.rows.find((entry) => entry.id === row.id);
      return (
        prior &&
        prior.placement.position !== row.placement.position &&
        explicitMoves.has(moveKey(null, row.id))
      );
    });
    for (const edit of sharedEdits) {
      if (
        (activeMoves.length || shiftedRows.has(moveKey(null, edit.id))) &&
        edit.old &&
        edit.row &&
        edit.moved &&
        !explicitMoves.has(moveKey(null, edit.id)) &&
        equalValue(
          { ...edit.old, placement: withMode(edit.old.placement, "auto") },
          { ...edit.row, placement: withMode(edit.row.placement, "auto") },
        ) &&
        edit.old.placement.mode === edit.row.placement.mode
      ) {
        implicitShift = true;
        shiftedUp ||= (edit.row.placement.position ?? 0) < (edit.old.placement.position ?? 0);
        continue;
      }
      const row = nameOf(edit.row ?? edit.old);
      changeList.push(
        !edit.old
          ? edit.row?.placement.position
            ? t("Added {row} at #{position}", { row, position: edit.row.placement.position })
            : t("Added {row}", { row })
          : !edit.row
            ? t("Removed {row}", { row })
            : edit.row.placement.mode !== edit.old.placement.mode &&
                edit.row.placement.mode !== "hide"
              ? t("{row} · {placement}", {
                  row,
                  placement: placementLabel(edit.row.placement.mode, edit.row.placement.position),
                })
              : edit.moved
                ? t("Moved {row}", { row })
                : t("Changed {row}", { row }),
      );
    }
    for (const row of activeMoves) {
      if (!sharedEdits.some((edit) => edit.id === row.id))
        changeList.push(t("Moved {row}", { row: nameOf(row) }));
    }
    for (const edit of variantEdits(saved, draft)) {
      const viewer = viewerById.get(edit.viewer);
      const name = viewer ? viewerName(viewer) : String(edit.viewer);
      for (const item of edit.rows) {
        const draftRow = draft.rows.find((row) => row.id === item.id);
        const savedRow = saved.rows.find((row) => row.id === item.id);
        const row = nameOf(draftRow ?? savedRow);
        const before = savedRow ? effectiveRow(saved, savedRow, edit.viewer).placement : undefined;
        const after = draftRow ? effectiveRow(draft, draftRow, edit.viewer).placement : undefined;
        if (!savedRow && draftRow) continue;
        const positionOnly =
          before?.mode === "pinned" &&
          after?.mode === "pinned" &&
          before.position !== after.position &&
          equalValue(withMode(before, "auto"), withMode(after, "auto")) &&
          equalValue(item.old?.look ?? savedRow?.look, item.row?.look ?? draftRow?.look);
        if (
          positionOnly &&
          !explicitMoves.has(moveKey(edit.viewer, item.id)) &&
          (shiftedRows.has(moveKey(edit.viewer, item.id)) ||
            (edit.viewer === previewAs &&
              preview &&
              !preview.rows?.some((entry) => entry.rowId === item.id && isShown(entry))))
        ) {
          implicitShift = true;
          shiftedUp ||= (after?.position ?? 0) < (before?.position ?? 0);
          continue;
        }
        changeList.push(
          after?.mode === "hide" && before?.mode !== "hide"
            ? t("Hid {row} for {viewer}", { row, viewer: name })
            : before?.mode === "hide" && after?.mode !== "hide"
              ? t("Showed {row} again for {viewer}", { row, viewer: name })
              : after && after.mode !== before?.mode && after.mode !== "hide"
                ? t("{row} for {viewer} · {placement}", {
                    row,
                    viewer: name,
                    placement: placementLabel(after.mode, after.position),
                  })
                : after?.mode === "pinned" && after.position && before?.position !== after.position
                  ? t("Moved {row} to #{position} for {viewer}", {
                      row,
                      position: after.position,
                      viewer: name,
                    })
                  : t("Changed {row} for {viewer}", { row, viewer: name }),
        );
      }
      if (edit.length) changeList.push(t("Changed page length for {viewer}", { viewer: name }));
      if (edit.onlyFixed)
        changeList.push(t("Changed row suggestions for {viewer}", { viewer: name }));
    }
    for (const key of pageSettingKeys) {
      if (!equalValue(saved[key], draft[key])) {
        changeList.push(
          {
            length: t("Changed page length"),
            tuning: t("Changed page tuning"),
            skipHome: t("Changed whether to skip titles already on Home"),
            onlyFixed: t("Changed row suggestions"),
          }[key],
        );
      }
    }
  }
  const changes = changeList.length;
  if (implicitShift)
    changeList.push(
      shiftedUp ? t("Other rows moved to make room") : t("Other rows moved down to make room"),
    );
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
  const affectedLabel =
    affected.length === 1 && affected[0]
      ? t("Affects only {viewer}", { viewer: viewerName(affected[0]) })
      : affected.length > 0
        ? t("Affects {viewers} viewers", { viewers: affected.length })
        : null;
  const onlyFixed = draft
    ? (variantFor(draft, editingFor)?.onlyFixed ?? draft.onlyFixed ?? false)
    : false;
  const setOnlyFixed = (value: boolean) => {
    if (editingFor == null) return;
    update((page) => withOnlyFixed(page, editingFor, value));
  };
  const configuredRating =
    previewViewer &&
    (limits[previewViewer.id] ??
      (preview?.access?.viewer === previewViewer.id
        ? preview.access.ageLimit
        : previewViewer.ageLimit));
  const hasNoRatingLimit =
    previewViewer && !configuredRating && !dismissedLimits.includes(previewViewer.id);
  const visibleRows = display.filter(({ row }) => isOnPreviewPage(row));
  const firstRowKind = visibleRows.find(({ position }) => position === 1)?.row.kind;
  const recommendedAnchor = draft ? preferredProgressRow(draft, editingFor, display) : undefined;
  const recommendedSlot = (recommendedAnchor?.position ?? 0) + 1;
  const openRecommendedAdd = () =>
    withScope(() =>
      openAdd(recommendedSlot, display.find((item) => item.position === recommendedSlot)?.index),
    );
  const unavailableRows = display.filter(({ row }) => !isOnPreviewPage(row));
  const provisionalRowId =
    pendingShown && !draft?.rows.some(({ id }) => id === pendingShown.row.id)
      ? pendingShown.row.id
      : undefined;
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
  const previewLabels = new Map(visibleRows.map(({ row }) => [row.hubId, row.title]));
  const previewPositions = new Map(
    visibleRows.flatMap(({ row, position }) =>
      position == null ? [] : [[row.hubId, position] as const],
    ),
  );
  const shownViewer = shownViewerId == null ? undefined : viewerById.get(shownViewerId);
  const shownName = shownViewer ? viewerName(shownViewer) : undefined;

  function withScope(run: (viewer: number | null) => void) {
    if (shownViewerId && !explicitEditor && !scopes[shownViewerId]) {
      setScopeRequest({ run });
    } else {
      run(editingFor);
    }
  }
  function chooseScope(scope: "everyone" | "viewer", action = scopeRequest) {
    if (!shownViewerId) return;
    const next = { ...scopes, [shownViewerId]: scope };
    setScopes(next);
    try {
      sessionStorage.setItem("ether.recommendations.scopes", JSON.stringify(next));
    } catch {
      /* Storage can be unavailable. */
    }
    setScopeRequest(null);
    setQuery({ editing: null, as: String(shownViewerId) });
    action?.run(scope === "viewer" ? shownViewerId : null);
  }

  function chooseScreen(value: string) {
    closeDrawer();
    setRowMenu(null);
    setScopeRequest(null);
    setQuery({ editing: null, as: value, row: null, add: null });
    if (guidedTask === "child" && Number(value)) {
      const viewer = viewerById.get(Number(value));
      if (viewer && !viewer.isOwner) {
        launchChild(viewer.id);
        setGuidedTask(null);
      }
    }
    if (guidedTask === "hide" && Number(value)) {
      const row = visibleRows.find(
        (entry) => entry.row.kind !== FEATURED_BANNER && entry.row.rowId,
      );
      if (row) setRowMenu(row.row.hubId);
    }
  }

  const actions = (
    <div className="flex flex-wrap items-center gap-2">
      {dirty ? (
        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            aria-expanded={changeDetails}
            onClick={() => setChangeDetails(!changeDetails)}
          >
            {tn(changes, "{count} change", "{count} changes")}
          </Button>
        </div>
      ) : null}
      {dirty && affectedLabel ? (
        <span className="text-xs text-fg-muted">{affectedLabel}</span>
      ) : null}
      {dirty && incompleteAudience ? (
        <span className="text-xs text-fg-muted">
          {t("Choose at least one viewer for this row.")}
        </span>
      ) : null}
      <Button
        variant="outline"
        size="sm"
        onClick={() => void discard()}
        disabled={!dirty || saving}
      >
        <Undo2 size={14} /> {t("Discard")}
      </Button>
      <Button
        size="sm"
        onClick={() => void save()}
        disabled={!dirty || saving || Boolean(incompleteAudience)}
      >
        <Save size={14} /> {saving ? t("Saving…") : t("Save")}
      </Button>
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
        title={t("Home screens")}
        subtitle={
          addParam?.startsWith("collections:")
            ? t("Which page should the collections go on?")
            : t("Which page should the row go on?")
        }
      >
        <div className="mx-auto max-w-lg space-y-2 p-6">
          {originViewer && originViewer !== "everyone" && !waitingForViewer ? (
            <label className="flex items-center justify-between gap-3 rounded-lg border border-border p-3 text-sm">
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
        onChange={(tuning) => editingFor == null && update((p) => ({ ...p, tuning }))}
        pageName={pageName}
        viewerName={editingViewer ? viewerName(editingViewer) : null}
        dials={editingFor == null}
      />
    </div>
  ) : null;
  const pageRows = draft?.rows.filter((row) => row.source.kind !== FEATURED_BANNER) ?? [];
  const pageLength = draft ? effectiveLength(draft, previewAs) : {};
  const rowLimit =
    pageLength.byDevice?.[device] ?? pageLength.rows ?? doc.data?.defaultLength ?? 20;
  const fixedCount = visibleRows.filter(
    ({ row }) => row.kind !== FEATURED_BANNER && row.mode === "pinned",
  ).length;
  const settingsBody = draft ? (
    <div className="space-y-5">
      {editingFor == null ? (
        <div className="space-y-2">
          <Button
            variant="outline"
            size="sm"
            disabled={!pageRows.length}
            onClick={() => {
              const allPinned = draft.rows.every(
                (r) => r.source.kind === FEATURED_BANNER || r.placement.mode === "pinned",
              );
              update((p) =>
                pinRowsInListOrder({
                  ...p,
                  rows: p.rows.map((row) =>
                    row.source.kind === FEATURED_BANNER
                      ? row
                      : {
                          ...row,
                          placement: withMode(row.placement, allPinned ? "auto" : "pinned"),
                        },
                  ),
                }),
              );
            }}
          >
            {pageRows.length &&
            draft.rows.every(
              (r) => r.source.kind === FEATURED_BANNER || r.placement.mode === "pinned",
            )
              ? t("Let Ether place all rows")
              : t("Keep all rows in this order")}
          </Button>
        </div>
      ) : null}
      <Section title={t("Length")}>
        <Line
          label={t("Up to")}
          hint={t("Rows with a set position keep it when they have titles. Ether fills the gaps.")}
        >
          <span className="flex items-center gap-2">
            <LengthInput
              label={t("Up to how many rows")}
              value={length.rows}
              placeholder={doc.data?.defaultLength}
              onChange={(n) => setLength({ ...length, rows: n })}
            />
            {t("rows")}
          </span>
        </Line>
        <button
          type="button"
          aria-expanded={perDevice || Boolean(length.byDevice)}
          onClick={() => setPerDevice(!perDevice)}
          className="flex w-full items-center justify-between border-t border-border-subtle pt-3 text-left text-fg-muted"
        >
          {t("Different length per device")}
          {perDevice || length.byDevice ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
        </button>
        {perDevice || length.byDevice
          ? DEVICES.map((d) => (
              <Line key={d} label={deviceLabel(d)}>
                <LengthInput
                  label={t("Rows on {device}", { device: deviceLabel(d) })}
                  value={length.byDevice?.[d]}
                  placeholder={length.rows || doc.data?.defaultLength}
                  onChange={(n) =>
                    setLength({ ...length, byDevice: { ...length.byDevice, [d]: n } })
                  }
                />
              </Line>
            ))
          : null}
      </Section>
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
                update((p) => ({ ...p, skipHome: skipHome ? undefined : false }));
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
    setPending(null);
    setDrawer(null);
    setSettingsTab("settings");
    setSettingsOpen(true);
  };

  // ---- the toolbar ---------------------------------------------------------------------
  const scopePrompt =
    scopeRequest && shownName ? (
      <div
        ref={scopePromptRef}
        role="group"
        aria-label={t("Who should see this change?")}
        className="mt-2 flex flex-wrap items-center gap-2 rounded-lg border border-primary/45 bg-primary-subtle px-3 py-2 text-sm"
      >
        <p className="mr-auto font-medium">
          {t("Change this for everyone, or just for {viewer}?", { viewer: shownName })}
        </p>
        <Button variant="outline" size="sm" onClick={() => chooseScope("everyone")}>
          {t("Everyone")}
        </Button>
        <Button size="sm" onClick={() => chooseScope("viewer")}>
          {t("Just for {viewer}", { viewer: shownName })}
        </Button>
        <Button variant="ghost" size="sm" onClick={() => setScopeRequest(null)}>
          {t("Cancel")}
        </Button>
      </div>
    ) : null;

  const toolbar = (
    <div className="sticky top-0 z-20 border-b border-border bg-bg/95 px-3 py-2 backdrop-blur sm:px-6">
      {guidedTask === "hide" ? (
        <p
          role="status"
          className="mb-2 max-w-full whitespace-normal break-words text-sm text-fg-muted"
        >
          {t("Choose a viewer, then use the row’s menu to hide it.")}
        </p>
      ) : null}
      <div className="flex flex-wrap items-center gap-2">
        <ToolbarPicker
          ariaLabel={t("Page")}
          value={pageKey}
          onChange={(v) => {
            setPending(null);
            setDrawer(null);
            setQuery({ page: v, row: null, add: null });
          }}
          searchable
          className="order-1 min-w-0 max-w-[60vw] justify-start text-left font-semibold sm:max-w-xs"
          trigger={
            <span className="inline-flex min-w-0 items-center gap-1.5">
              {pageKey === PAGE_HOME ? (
                <Sparkles size={13} className="shrink-0 text-primary" />
              ) : (
                <Library size={13} className="shrink-0 text-primary" />
              )}
              <span className="truncate">{dirty ? `${pageName} •` : pageName}</span>
            </span>
          }
          options={[
            ...(pageOptions.length
              ? pageOptions
              : [{ value: pageKey, label: pageName, group: "", icon: null, hint: "" }]),
          ]}
        />
        <div
          ref={screenPicker}
          className="order-1 inline-flex min-w-0 items-center gap-2 text-xs font-medium text-fg-muted"
        >
          {t("Showing")}
          <SearchSelect
            ariaLabel={t("Whose screen")}
            className="max-w-64"
            value={shown}
            searchPlaceholder={t("Search viewers by name")}
            searchable
            onChange={chooseScreen}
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
                  label:
                    pageKey === PAGE_HOME
                      ? t("{viewer}’s {page}", { viewer: viewerName(viewer), page: pageName })
                      : viewerName(viewer),
                })),
            ]}
          />
        </div>
        <Popover
          open={previewOpen}
          onOpenChange={setPreviewOpen}
          align="start"
          className="w-80 space-y-3 p-3"
          trigger={
            <Button
              variant="outline"
              size="sm"
              className="order-2 gap-1.5"
              onClick={() => setPreviewOpen(!previewOpen)}
              aria-haspopup="dialog"
              aria-expanded={previewOpen}
            >
              <Eye size={13} />{" "}
              {t("Preview on: {device} · {when}", {
                device: deviceLabel(device),
                when: at ? formatPreviewAt(at) : t("Now"),
              })}
              <ChevronDown size={13} />
            </Button>
          }
        >
          <Line label={t("Device")}>
            <Select
              aria-label={t("Device")}
              value={device}
              onChange={(e) => setDevice(e.currentTarget.value as Device)}
            >
              {DEVICES.map((d) => (
                <option key={d} value={d}>
                  {deviceLabel(d)}
                </option>
              ))}
            </Select>
          </Line>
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
        <span className="order-2 ml-auto flex items-center gap-2 sm:order-3">
          {previewing ? <Spinner size={12} label={t("Building the page")} /> : null}
          <Button
            variant="outline"
            size="sm"
            className="h-8 gap-1.5"
            onClick={() => withScope(openSettings)}
          >
            <Settings2 size={14} />
            {t("Page settings")}
          </Button>
        </span>
      </div>
      {scopePrompt}
      {guidedTask === "child" ? (
        <p className="mt-2 max-w-full whitespace-normal break-words text-sm text-fg-muted">
          {t("Choose the viewer you want to set up as a child.")}
        </p>
      ) : null}
    </div>
  );

  const saveConfirmation =
    saveSummary && !dirty && !childSetup ? (
      <div className="mb-4 rounded-lg border border-success/40 bg-success-subtle px-3 py-2 text-sm">
        <div className="flex items-center justify-between gap-3">
          <p role="status" className="font-medium">
            {saveSummary.message}
          </p>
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
            className="inline-flex font-medium text-primary underline"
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
                className="text-primary underline"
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
  const saveBar =
    !childSetup && dirty ? (
      <div className="sticky bottom-0 z-20 mt-auto shrink-0 border-t border-border bg-surface/95 px-4 py-2.5 shadow-lg backdrop-blur sm:px-6">
        {dirty ? (
          <div className="text-sm">
            {actions}
            {changeDetails && (
              <ul
                tabIndex={0}
                className="max-h-[min(10rem,30dvh)] list-disc overflow-y-auto overscroll-contain ps-5 text-xs"
              >
                {changeList.map((change, index) => (
                  <li key={index}>{change}</li>
                ))}
              </ul>
            )}
          </div>
        ) : null}
      </div>
    ) : null;

  const startOrder = () => {
    setGuidedTask("order");
    rowList.current
      ?.querySelector<HTMLButtonElement>("button[data-row-move]:enabled")
      ?.focus({ preventScroll: true });
  };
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

  const startViewerTask = (task: "child" | "hide") => {
    if (shownViewer && task === "child" && !shownViewer.isOwner) {
      launchChild(shownViewer.id);
    } else if (shownViewer && task === "hide") {
      setGuidedTask("hide");
      rowList.current
        ?.querySelector<HTMLButtonElement>('button[aria-haspopup="menu"]')
        ?.focus({ preventScroll: true });
    } else {
      setGuidedTask(task);
      screenPicker.current?.querySelector("button")?.click();
    }
  };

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

  const hideForShownViewer = (row: PreviewRow) => {
    if (!shownViewerId || !draft) return;
    const viewer = shownViewerId;
    const base = rowOf(row.rowId);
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

  const renderRow = (item: DisplayRow, index: number, unavailable = false) => {
    const row = item.row;
    const stored = previewPage?.rows.find((entry) => entry.id === row.rowId);
    const placement =
      stored && previewPage ? effectiveRow(previewPage, stored, shownViewerId) : stored;
    const editPlacement =
      stored && previewPage ? effectiveRow(previewPage, stored, editingFor) : stored;
    const source = sourceByKind.get(row.kind);
    const split = row.rowId && (rotatingInstances.get(row.rowId) ?? 0) > 1;
    const title = split ? row.title : previewRowName(row, stored?.name ? undefined : source?.title);
    const scopedMode = shownViewerId ? placement?.placement.mode : editPlacement?.placement.mode;
    const justFor =
      shownName &&
      stored &&
      previewPage &&
      (placement?.placement.audience.mode === "only" ||
        variantFor(previewPage, shownViewerId)?.rows.some(
          (override) => override.row === stored.id && override.placement,
        ));
    const removeForEveryone = Boolean(stored && stored.placement.audience.mode !== "only");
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
          title={title}
          rotatingDetail={
            rotatingSources.has(row.kind) && row.displayName !== title ? row.displayName : undefined
          }
          rotating={rotatingSources.has(row.kind)}
          position={item.position}
          pageRow={
            rowOf(row.rowId) ? (scopedMode === "hide" ? placement : editPlacement) : undefined
          }
          unavailable={unavailable}
          emptyHint={
            previewCountReason(row) ??
            (row.present.surface && row.emptyReason === "no-titles"
              ? t("Hidden when empty")
              : undefined)
          }
          showRating={Boolean(shownViewer && preview?.access)}
          pickedFor={shownName}
          justFor={justFor ? shownName : undefined}
          previewLabels={previewLabels}
          onSkippedSetting={(reason) => {
            if (reason === "restriction" && shownViewerId)
              navigate(`/viewers/${shownViewerId}/limits`);
            else if (reason === "home_overlap") withScope(openSettings);
            else if (row.rowId && rowOf(row.rowId))
              withScope(() => {
                setPending(null);
                setDrawer({ kind: "edit", rowId: row.rowId!, tab: "content" });
              });
          }}
          selected={Boolean(editingRowId && row.rowId === editingRowId)}
          fresh={Boolean(row.rowId && !savedIds.has(row.rowId))}
          provisional={Boolean(provisionalRowId && provisionalRowId === row.rowId)}
          showWhy={rowDetails}
          menuOpen={row.hubId === rowMenu}
          onMenuChange={(open) => setRowMenu(open ? row.hubId : null)}
          onEdit={() => withScope(() => openRow(item))}
          onBannerContents={
            row.kind === FEATURED_BANNER
              ? () => {
                  if (!source?.collectionId || !row.rowId || !pageKey) {
                    withScope(() => openRow(item));
                    return;
                  }
                  const back = new URLSearchParams({ page: pageKey, row: row.rowId });
                  if (editingFor) back.set("editing", String(editingFor));
                  navigate(editCollectionHref(source.collectionId, `/recommendations?${back}`));
                }
              : undefined
          }
          onPin={() => withScope((scope) => pinRow(item, scope))}
          onHide={() => hideForShownViewer(row)}
          removeForEveryone={removeForEveryone}
          pageName={pageName}
          onRemove={() => {
            if (!row.rowId) return;
            if (removeForEveryone && row.kind !== FEATURED_BANNER) {
              removeStoredRow(row.rowId, null);
              return;
            }
            withScope((scope) => {
              if (row.kind === FEATURED_BANNER && stored && draft) {
                const current = effectiveRow(draft, stored, scope);
                updateRow(
                  {
                    ...current,
                    placement: withMode(
                      current.placement,
                      current.placement.mode === "hide" ? "auto" : "hide",
                    ),
                  },
                  scope,
                );
              } else {
                removeStoredRow(row.rowId!, scope);
              }
            });
          }}
          hideFor={shownName}
          onReset={
            shownViewerId && row.rowId && draft && hasOverride(draft, shownViewerId, row.rowId)
              ? () => update((p) => clearOverride(p, shownViewerId, row.rowId!))
              : undefined
          }
          onPreviewAs={row.previewAs ? () => chooseScreen(String(row.previewAs)) : undefined}
          onPreviewAt={row.previewAt ? () => setAt(new Date(row.previewAt!)) : undefined}
          canMoveUp={index > 0 && visibleRows[index - 1]?.row.kind !== FEATURED_BANNER}
          canMoveDown={index < visibleRows.length - 1}
          onMove={(direction) => {
            const target = visibleRows[index + direction];
            if (!target?.position) return;
            if (target.row.rowId === row.rowId) {
              dragging.current = row.hubId;
              dropBefore(target.index);
            } else {
              withScope((scope) => moveTo(item, target.position!, scope));
            }
          }}
          onDragStart={() => (dragging.current = row.hubId)}
          onDragEnd={() => (dragging.current = null)}
          onDropBefore={() => dropBefore(item.index)}
          onTouchDrag={(event) => touchDrag(event, row.hubId)}
          dropTarget={touchOver === item.index}
        />
        {moveNotice && dirty && moveNotice.id === row.rowId ? (
          <p role="status" className="px-4 py-1 text-xs text-primary">
            {moveNotice.text}
          </p>
        ) : null}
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
    <div className="mx-auto max-w-6xl">
      <header className="mb-4">
        <h2 className="text-2xl font-semibold tracking-tight text-fg sm:text-3xl">{pageName}</h2>
        <p className="mt-1 text-sm text-fg-muted">
          {pageKey === PAGE_HOME && !shownName
            ? t("This is your Home screen: what every app shows first.")
            : t(
                "This is what {viewer} sees first on {page}. Drag to reorder or click a row to change it.",
                {
                  viewer: shownName ?? t("a typical viewer"),
                  page: pageName,
                },
              )}
        </p>
        <p className="mt-1 text-xs text-fg-muted">
          {appsLine(summary?.apps, pageKey === PAGE_HOME, locale)}
          {preview ? (
            <span>
              {" · "}
              {t("Rows shown: {count}", {
                count: visibleRows.filter(
                  ({ position, row }) =>
                    position != null && (!provisionalRowId || row.rowId !== provisionalRowId),
                ).length,
              })}
              {visibleRows.some(({ row }) => row.kind === FEATURED_BANNER) ? (
                <>
                  {" · "}
                  {t("Top banner")}
                </>
              ) : null}
            </span>
          ) : null}
        </p>
        {preview?.personalPicksPendingFor ? (
          <p className="mt-2 text-sm text-fg-muted" role="status">
            {t("Personal picks are still being prepared for {viewer}", {
              viewer: preview.personalPicksPendingFor,
            })}
          </p>
        ) : null}
      </header>
      {saveConfirmation}
      {launcher ? (
        <div className="mb-4 flex flex-wrap items-center gap-2 rounded-xl border border-border bg-surface p-2.5">
          <Button
            size="sm"

            onClick={openRecommendedAdd}
          >
            <Plus size={15} /> {t("Add a row")}
          </Button>
          <Button
            variant="outline"
            size="sm"
            onClick={startOrder}
            disabled={visibleRows.filter(({ position }) => position != null).length < 2}
          >
            {t("Change the order")}
          </Button>
          <Button variant="outline" size="sm" onClick={() => startViewerTask("hide")}>
            {t("Hide a row for someone")}
          </Button>
          <Button variant="outline" size="sm" onClick={() => startViewerTask("child")}>
            {pageKey === PAGE_HOME ? t("Make a kid’s Home") : t("Set up a kid’s viewing")}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            className="ml-auto size-8 px-0"
            aria-label={t("Dismiss")}
            onClick={() => {
              setLauncher(false);
              try {
                localStorage.setItem("ether.recommendations.hide-tasks", "1");
              } catch {
                /* Storage may be disabled. */
              }
            }}
          >
            <X size={14} />
          </Button>
        </div>
      ) : (
        <div className="mb-3 flex gap-2">
          <Button size="sm" onClick={openRecommendedAdd}>
            <Plus size={15} /> {t("Add a row")}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            onClick={() => {
              setLauncher(true);
              try {
                localStorage.removeItem("ether.recommendations.hide-tasks");
              } catch {
                /* Storage may be disabled. */
              }
            }}
          >
            {t("Show setup shortcuts")}
          </Button>
        </div>
      )}

      {shownViewerId &&
      (unfinishedChild === shownViewerId || unfinishedSetup(shownViewerId)) &&
      !childSetup ? (
        <p
          role="status"
          className="mb-3 rounded-lg border border-warning/40 bg-warning-subtle px-3 py-2 text-sm"
        >
          {t("{viewer} isn’t set up yet", { viewer: shownName ?? "" })}
        </p>
      ) : null}
      {shownName && (explicitEditor || scopes[shownViewerId!]) ? (
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-primary/35 bg-primary-subtle px-3 py-2 text-sm font-medium text-fg">
          <span>
            {editingViewer
              ? t("Changing {page} just for {viewer}", { page: pageName, viewer: shownName })
              : t("Changing {page} for everyone", { page: pageName })}
          </span>
          <Button variant="outline" size="sm" onClick={() => setScopeRequest({ run: () => {} })}>
            {t("Change who this is for")}
          </Button>
        </div>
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
      {recovery?.page.key === pageKey ? (
        <Button variant="outline" size="sm" className="mb-3" onClick={recover}>
          {t("Recover draft")}
        </Button>
      ) : null}
      {shownViewer ? (
        <details className="mb-3 rounded-lg border border-border px-3 py-2 text-sm">
          <summary className="cursor-pointer font-medium">{t("Viewer access")}</summary>
          {!editingViewer && shownName ? (
            <Button
              variant="outline"
              size="sm"
              className="mt-2"
              onClick={() => chooseScope("viewer")}
            >
              {t("Just for {viewer}", { viewer: shownName })}
            </Button>
          ) : null}
          {editingViewer ? (
            <div className="mb-3 rounded-lg border border-border px-3 py-2 text-sm">
              <div className="flex items-center justify-between gap-2">
                <div className="inline-flex items-center gap-2">
                  <Switch
                    id="recommendations-allow-suggestions"
                    checked={!onlyFixed}
                    onChange={(event) => setOnlyFixed(!event.currentTarget.checked)}
                  />
                  <label htmlFor="recommendations-allow-suggestions">
                    {t("Let Ether add rows")}
                  </label>
                </div>
                <span>
                  {t("Content rating limit")} · {configuredRating || t("Unrestricted")}
                </span>
              </div>
              {onlyFixed && preview ? (
                <p className="mt-2 text-fg-muted">
                  {t("{viewer} will only see: {rows}", {
                    viewer: viewerName(editingViewer),
                    rows:
                      new Intl.ListFormat(locale).format(
                        visibleRows
                          .filter(({ row }) => row.kind !== FEATURED_BANNER)
                          .map(({ row }) => row.title),
                      ) || t("No rows"),
                  })}
                </p>
              ) : null}
            </div>
          ) : null}
          {shownViewer && !shownViewer.isOwner ? (
            <Button variant="ghost" size="sm" onClick={() => startViewerTask("child")}>
              {t("Set up {viewer} as a child", { viewer: viewerName(shownViewer) })}
            </Button>
          ) : null}
          {(hasNoRatingLimit || (editingViewer && !configuredRating && !editingViewer.isOwner)) &&
          previewViewer ? (
            <div
              className={cn(
                "mb-3 flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border px-3 py-2 text-xs text-fg-muted",
                editingViewer ? "border-warning/40 bg-warning-subtle" : "border-border",
              )}
            >
              <span>
                {editingViewer && !editingViewer.isOwner
                  ? t("{viewer} can still browse everything, including R-rated titles.", {
                      viewer: viewerName(editingViewer),
                    })
                  : t("Rows on {page} don’t limit what {viewer} can browse.", {
                      page: pageName,
                      viewer: viewerName(previewViewer),
                    })}
              </span>
              <Link
                to={`/viewers/${previewViewer.id}/limits`}
                className="font-medium text-primary hover:underline"
              >
                {t("Set Parental controls →")}
              </Link>
              {editingViewer && !editingViewer.isOwner ? (
                <div className="w-full">
                  <RatingLimitRow
                    value={ratingDraft?.viewer === editingViewer.id ? ratingDraft.value : ""}
                    onChange={(value) => setRatingDraft({ viewer: editingViewer.id, value })}
                  />
                  <Button
                    size="sm"
                    disabled={
                      savingRating || !ratingDraft?.value || ratingDraft.viewer !== editingViewer.id
                    }
                    onClick={async () => {
                      if (!ratingDraft || ratingDraft.viewer !== editingViewer.id) return;
                      setSavingRating(true);
                      try {
                        const updated = await api.updateUser(editingViewer.id, {
                          maxContentRating: ratingDraft.value,
                        });
                        setLimits((current) => ({
                          ...current,
                          [editingViewer.id]: updated?.maxContentRating ?? ratingDraft.value,
                        }));
                        setPreviewRefresh((revision) => revision + 1);
                        toast.success(t("Rating limit saved"));
                      } catch (error) {
                        toast.error(errorMessage(error));
                      } finally {
                        setSavingRating(false);
                      }
                    }}
                  >
                    {t("Set a content rating limit")}
                  </Button>
                </div>
              ) : null}
              <Button
                variant="ghost"
                size="sm"
                className="ml-auto h-6 px-1"
                aria-label={t("Dismiss")}
                onClick={() => setDismissedLimits([...dismissedLimits, previewViewer.id])}
              >
                <X size={13} />
              </Button>
            </div>
          ) : null}
          {preview?.access ? (
            <div
              className="mb-4 flex flex-wrap items-center gap-x-4 gap-y-2 rounded-xl border border-primary/30 bg-primary-subtle/40 px-4 py-3 text-sm"
              aria-label={t("Viewer access")}
            >
              <span className="inline-flex items-center gap-1.5 font-semibold text-fg">
                <ShieldCheck size={16} className="text-primary" />
                {preview.access.ageLimit
                  ? t("{viewer} · age limit {limit}", {
                      viewer: preview.access.name,
                      limit: preview.access.ageLimit,
                    })
                  : preview.access.name}
              </span>
              <span className="text-fg-muted">
                {preview.access.unrated === "hidden"
                  ? t("Unrated titles hidden")
                  : t("Unrated titles shown")}
              </span>
              <span className="text-fg-muted">
                {preview.access.hiddenLibraries?.length
                  ? t("Sees {seen} of {total} libraries (not {hidden})", {
                      seen: preview.access.librariesSeen,
                      total: preview.access.librariesTotal,
                      hidden: preview.access.hiddenLibraries.join(", "),
                    })
                  : t("Sees all {total} libraries", { total: preview.access.librariesTotal })}
              </span>
              <Link
                to={`/viewers/${preview.access.viewer}`}
                className="ml-auto text-sm font-medium text-primary hover:underline"
              >
                {t("Change in Viewers ›")}
              </Link>
            </div>
          ) : null}
        </details>
      ) : null}
      {previewError ? (
        <ErrorPanel error={previewError} />
      ) : !preview ? (
        <div className="grid place-items-center p-10">
          <Spinner size={22} label={t("Building the page")} />
        </div>
      ) : (
        <div
          ref={rowList}
          className={cn(
            "space-y-2",
            device === "tv" &&
              "rounded-[1.35rem] border-4 border-border bg-bg-subtle/45 p-2 ring-1 ring-border-subtle sm:p-3",
          )}
        >
          {device === "tv" ? (
            <div aria-hidden className="flex justify-center pb-1">
              <span className="h-1 w-10 rounded-full bg-border" />
            </div>
          ) : null}
          {guidedTask === "order" ? (
            <p
              role="status"
              className="rounded-lg border border-primary/35 bg-primary-subtle p-2.5 text-sm"
            >
              {t(
                "Use the arrows on rows with a set position. For other rows, choose Keep in this spot first.",
              )}
            </p>
          ) : null}
          {visibleRows.map((item, index) => (
            <div key={item.row.hubId}>
              {renderRow(item, index)}
              {item.row.kind !== FEATURED_BANNER ? (
                <InsertGap
                  at={item.position! + 1}
                  onAdd={(position) => withScope(() => openAdd(position, item.index + 1))}
                  active={drawer?.kind === "add" && drawer.beforeIndex === item.index + 1}
                  onDrop={() => dropBefore(visibleRows[index + 1]?.index ?? null)}
                  dropIndex={visibleRows[index + 1]?.index ?? -1}
                  dropTarget={touchOver === (visibleRows[index + 1]?.index ?? -1)}
                />
              ) : null}
            </div>
          ))}
          {!visibleRows.length ? (
            <EmptyState
              icon={<Sparkles />}
              title={t("No rows to show right now")}
              description={
                unavailableRows.length
                  ? t("See the available rows below or choose Add a row.")
                  : undefined
              }
              action={
                !launcher ? (
                  <Button size="sm" onClick={openRecommendedAdd}>
                    <Plus size={15} /> {t("Add a row")}
                  </Button>
                ) : undefined
              }
            />
          ) : null}
          {unavailableRows.length ? (
            <details
              open={availableOpen}
              onToggle={(event) => setAvailableOpen(event.currentTarget.open)}
              className="rounded-xl border border-border bg-surface px-3 py-2.5"
            >
              <summary className="cursor-pointer font-medium">
                {t("More rows Ether can add ({count})", { count: unavailableRows.length })}
              </summary>
              <div className="mt-3 space-y-2">
                {unavailableRows.map((item, index) => (
                  <div key={item.row.hubId}>{renderRow(item, index, true)}</div>
                ))}
              </div>
            </details>
          ) : null}
          <details className="rounded-xl border border-border px-3 py-2.5 text-sm text-fg-muted">
            <summary className="cursor-pointer font-medium">{t("Page details")}</summary>
            <p className="my-2">
              {t(
                "Ether picks up to {count} rows per viewer using their watch history and your Tuning. Most suggested rows need {minimum} matching titles. Ether skips titles already shown above.",
                { count: Math.max(0, rowLimit - fixedCount), minimum: 12 },
              )}
            </p>
            <div className="flex flex-wrap items-center gap-2">
              <label className="flex items-center gap-2">
                {t("Viewers see up to")}
                <LengthInput
                  label={t("Up to how many rows")}
                  value={length.rows}
                  placeholder={doc.data?.defaultLength}
                  onChange={(rows) => withScope((scope) => setLength({ ...length, rows }, scope))}
                />
                {t("rows")}
              </label>
              <Button
                variant="ghost"
                size="sm"
                aria-pressed={rowDetails}
                onClick={() => setRowDetails(!rowDetails)}
              >
                {t("Row details")}
              </Button>
              {editingFor == null ? (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={loadingTemplate}
                  onClick={() =>
                    withScope((scope) => {
                      if (scope == null)
                        void withTemplate((p, template) => ({
                          ...p,
                          rows: [...p.rows, ...missingDefaults(p, template)],
                        }));
                    })
                  }
                >
                  {t("Add suggested rows")}
                </Button>
              ) : null}
            </div>
          </details>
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
      <Workspace title={t("Home screens")}>
        {state ?? (
          <div
            data-workspace-scroll=""
            className="app-scroll flex min-h-0 flex-1 flex-col overflow-y-auto overflow-x-hidden bg-bg"
          >
            {toolbar}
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
          </div>
        )}
      </Workspace>
      <Drawer
        open={settingsOpen}
        onClose={() => {
          setSettingsOpen(false);
          setConfirmReset(false);
        }}
        title={t("Page settings")}
        size="md"
        footer={
          <div className="flex w-full flex-wrap items-center justify-between gap-2">
            {resetControls}
            <Button onClick={() => setSettingsOpen(false)}>{t("Done")}</Button>
          </div>
        }
      >
        <div className="space-y-4">
          <SubtabNav
            ariaLabel={t("Page settings")}
            active={settingsTab}
            onSelect={(k) => setSettingsTab(k as "settings" | "tuning")}
            tabs={[
              { key: "settings", label: t("Settings") },
              { key: "tuning", label: t("Tuning") },
            ]}
          />
          {settingsTab === "tuning" ? tuningBody : settingsBody}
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
              const ownRow =
                row.placement.audience.mode === "only" &&
                row.placement.audience.viewers?.length === 1 &&
                row.placement.audience.viewers[0] === editingViewer.id;
              const existing = variantFor(draft!, editingViewer.id)?.rows.find(
                (entry) => entry.row === row.id,
              )?.placement;
              const curated =
                variantFor(draft!, editingViewer.id)?.onlyFixed ?? draft!.onlyFixed ?? false;
              const chosen =
                effective.placement.mode !== "hide" &&
                (row.source.kind === FEATURED_BANNER
                  ? curated
                  : effective.placement.mode === "pinned" &&
                    (ownRow ||
                      curated ||
                      (existing?.mode === "pinned" &&
                        (row.placement.mode !== "pinned" ||
                          explicitMoves.has(moveKey(editingViewer.id, row.id))))));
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
                    ![
                      "continue",
                      "up-next",
                      "live",
                      "live-now",
                      "collection-cards",
                      FEATURED_BANNER,
                    ].includes(row.source.kind) && !row.source.kind.startsWith("surface:"),
                  poster: items[0]?.poster,
                  order: item?.position ?? effective.placement.position ?? Number.MAX_SAFE_INTEGER,
                },
              ];
            })
            .sort((a, b) => a.order - b.order)}
          onClose={() => {
            rememberUnfinishedSetup(editingViewer.id, true);
            setUnfinishedChild(editingViewer.id);
            setChildSetup(false);
            if (params.has("task")) setQuery({ task: null });
          }}
          onComplete={() => {
            rememberUnfinishedSetup(editingViewer.id, false);
            setUnfinishedChild(null);
            setChildSetup(false);
            if (params.has("task")) setQuery({ task: null });
          }}
          onSavePage={async (rating, onlyFixed, selectedRows, libraryRows) => {
            const viewer = editingViewer.id;
            if (libraryRows)
              await Promise.all(
                libraryRows.keys.map(async (key) => {
                  const { page } = await api.page(key);
                  const previous = variantFor(page, viewer)?.onlyFixed ?? page.onlyFixed ?? false;
                  if (previous !== libraryRows.onlyFixed)
                    await api.putPage(withOnlyFixed(page, viewer, libraryRows.onlyFixed), viewer);
                }),
              );
            const latest = await api.page(saved.key);
            const current = live.current.draft;
            const commitViewerDraft =
              current && hasPageChanges(saved, current) && saveScope(saved, current) === viewer;
            const rebased = commitViewerDraft
              ? rebasePage(saved, current, latest.page)
              : latest.page;
            if (!rebased) throw new Error(t("Someone else saved this page"));
            const proposed = withChildBannerDefault(
              withChildHomeRows(rebased, viewer, onlyFixed, selectedRows),
              viewer,
            );
            const next = hasPageChanges(latest.page, proposed)
              ? await api.putPage(proposed, viewer)
              : latest;
            if (commitViewerDraft || !current || !hasPageChanges(saved, current)) {
              clearSubmittedDrafts(saved.key, next.page.revision);
              setRecovery(null);
            } else {
              // A Home setup saves this viewer's rows. Keep edits for anyone else in the editor.
              const remaining = rebasePage(
                saved,
                withChildBannerDefault(
                  withChildHomeRows(current, viewer, onlyFixed, selectedRows),
                  viewer,
                ),
                next.page,
              );
              if (remaining) storeDraft(remaining, next.page.key, next.page.revision);
            }
            setLimits((current) => ({ ...current, [viewer]: rating }));
            setPreviewRefresh((revision) => revision + 1);
            doc.setData(next);
            setSaveSummary({
              previewViewer: viewer,
              message: t("Saved. {viewer}’s {page} updated.", {
                viewer: viewerName(editingViewer),
                page: pageName,
              }),
              shared: [],
            });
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
                [0, t("Let Ether choose for each viewer")],
              ] as const
            ).map(([position, label], index) => (
              <label
                key={label}
                className="flex cursor-pointer items-start gap-3 rounded-lg border border-border bg-surface px-3 py-2.5 text-sm"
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
                      row: {
                        ...pending.row,
                        placement: withMode(
                          pending.row.placement,
                          position ? "pinned" : "auto",
                          position || undefined,
                        ),
                      },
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
              : (drawerItem?.position ?? firstFreePin(editingRowId)),
          visiblePosition: drawerItem?.position,
          visiblePositions: previewPositions.size,
          firstProgressTitle:
            firstRowKind === "continue"
              ? t("Continue Watching")
              : firstRowKind === "up-next"
                ? t("Up Next")
                : undefined,
          preview: { ...previewContext, page: previewPage ?? undefined },
          previewRating,
        }}
        onClose={closeDrawer}
        onPick={pickSource}
        onChange={updateRow}
        onMove={
          drawer?.kind === "edit" && drawerItem
            ? (position) => moveTo(drawerItem, position, editingFor)
            : undefined
        }
        onAdd={commitAdd}
        movingExisting={Boolean(pending?.duplicate)}
        previewingCopy={Boolean(pending?.previewingCopy)}
        onCollectionCreated={() => {
          void sources.reload();
          void collectionSpecs.reload();
        }}
        onAddCopy={
          pending?.duplicate
            ? () =>
                setPending({
                  ...pending,
                  row: {
                    ...pending.duplicate!,
                    placement: withMode(
                      pending.duplicate!.placement,
                      "pinned",
                      pending.row.placement.position ?? pending.at,
                    ),
                  },
                  duplicate: undefined,
                  previewingCopy: true,
                })
            : undefined
        }
        onRemove={removeOpen}
        onChangeSource={changeSource}
        onTab={(tab) => drawer && setDrawer({ ...drawer, tab })}
      />
    </>
  );
}

function appsLine(apps: string[] | undefined, home: boolean, locale: string): string | null {
  if (!apps?.length && !home) return null;
  const labels = [
    { id: "vela", names: ["Vela"] },
    { id: "silo", names: ["Silo"] },
    { id: "mediaBrowser", names: ["Jellyfin", "Emby"] },
    { id: "plex", names: ["Plex"] },
  ];
  const names = labels.filter(({ id }) => home || apps?.includes(id)).flatMap((app) => app.names);
  return t("Applies to: {apps}", {
    apps: new Intl.ListFormat(locale, { type: "unit" }).format(names),
  });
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

function sourceIdentity(row: PageRow, source: PageSource): string {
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
    ...pinRowsInListOrder({ ...page, rows }),
    length: variantFor(page, viewer)?.length ?? page.length,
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

function withChildBannerDefault(page: RowPage, viewer: number): RowPage {
  if (page.key !== "home") return page;
  let next = page;
  for (const row of page.rows) {
    if (row.source.kind !== FEATURED_BANNER) continue;
    const override = variantFor(page, viewer)?.rows.find((entry) => entry.row === row.id);
    if (override?.look?.bannerSource) continue;
    const effective = effectiveRow(page, row, viewer);
    if (!editorAudienceAllows(effective, viewer)) continue;
    next = setOverride(next, viewer, row.id, {
      look: { ...effective.look, bannerSource: "first-row" },
    });
  }
  return next;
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
  const positions = new Map(
    selected
      .filter((id) => page.rows.some((row) => row.id === id && row.source.kind !== FEATURED_BANNER))
      .map((id, index) => [id, index + 1]),
  );
  for (const base of page.rows) {
    const row = effectiveRow(page, base, viewer);
    if (!editorAudienceAllows(row, viewer)) continue;
    const banner = row.source.kind === FEATURED_BANNER;
    const position = positions.get(row.id);
    if (selected.includes(row.id)) {
      const placement = withMode(row.placement, banner ? "auto" : "pinned", position);
      if (!equalValue(row.placement, placement))
        next = setOverride(next, viewer, row.id, { placement });
    } else if (row.placement.mode === "pinned" || (banner && row.placement.mode !== "hide")) {
      next = setOverride(next, viewer, row.id, { placement: withMode(row.placement, "hide") });
    }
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
  return isShown(row) || (row.emptyReason === "personal" && row.mode !== "hide" && !row.pageFull);
}

function isShown(row: PreviewRow): boolean {
  return (
    !row.ghost &&
    row.mode !== "hide" &&
    !row.pageFull &&
    !row.emptyReason &&
    (row.kind !== FEATURED_BANNER || Boolean(row.items?.length))
  );
}

function rememberedScreen(page: string): string {
  try {
    return localStorage.getItem(`ether.recommendations.screen:${page}`) ?? "everyone";
  } catch {
    return "everyone";
  }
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

function readPlacementEdits(page: string | null) {
  try {
    const stored = JSON.parse(sessionStorage.getItem(`ether.placementEdits:${page}`) ?? "{}") as {
      explicit?: string[];
      shifted?: string[];
    };
    return { explicitMoves: new Set(stored.explicit), shiftedRows: new Set(stored.shifted) };
  } catch {
    return { explicitMoves: new Set<string>(), shiftedRows: new Set<string>() };
  }
}

function unfinishedSetup(viewer: number): boolean {
  try {
    return localStorage.getItem(`ether.childSetup.pending:${viewer}`) === "yes";
  } catch {
    return false;
  }
}

function rememberUnfinishedSetup(viewer: number, pending: boolean) {
  try {
    const key = `ether.childSetup.pending:${viewer}`;
    if (pending) localStorage.setItem(key, "yes");
    else localStorage.removeItem(key);
  } catch {
    /* Storage may be unavailable. */
  }
}
