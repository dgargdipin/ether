import { Popover, cn } from "@braedonsaunders/appkit-ui";
import { Check, ChevronDown } from "lucide-react";
import {
  createContext,
  useContext,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
  type RefObject,
} from "react";
import { createPortal } from "react-dom";
import { t } from "../i18n";
import type { HealthItem } from "../lib/health";
import { useMediaQuery } from "../lib/hooks";
import { LEVEL_LABEL, StatusDot } from "./status";

export interface PageTab {
  key: string;
  label: string;
  count?: number;
}

/** One level of a page's tabs. */
export interface TabSet {
  tabs: readonly PageTab[];
  active: string;
  onSelect: (key: string) => void;
  ariaLabel: string;
}

/** The live state of one tab (its id by default): a dot on the tab, the words on its page. */
export type PageStatus = Pick<HealthItem, "level" | "summary"> & {
  id: string;
  /** Opens the place to fix it, from the line on the page. */
  onOpen?: () => void;
};

// Keep the header and page content aligned across both scrolling and split pages.
export const pageGutters = "mx-auto w-full max-w-(--breakpoint-2xl) px-4 sm:px-6";

// ---- second-level tabs -----------------------------------------------------------------

interface SectionsHost {
  sections: TabSet | null;
  setSections: (sections: TabSet | null) => void;
  /** Where the open section's own buttons go: with the page's actions. */
  slot: HTMLElement | null;
  setSlot: (slot: HTMLElement | null) => void;
}
const SectionsContext = createContext<SectionsHost | null>(null);

export function PageSectionsProvider({ children }: { children: ReactNode }) {
  const [sections, setSections] = useState<TabSet | null>(null);
  const [slot, setSlot] = useState<HTMLElement | null>(null);
  const host = useMemo(() => ({ sections, setSections, slot, setSlot }), [sections, slot]);
  return <SectionsContext value={host}>{children}</SectionsContext>;
}

/** The open tab's own tabs, shown in the page header from wherever the content declares them. */
export function PageSections({ actions, ...set }: TabSet & { actions?: ReactNode }) {
  const host = useContext(SectionsContext);
  const latest = useRef(set);
  useLayoutEffect(() => {
    latest.current = set;
  });
  const setSections = host?.setSections;
  const signature = JSON.stringify([set.tabs, set.active, set.ariaLabel]);
  useLayoutEffect(() => {
    setSections?.({ ...latest.current, onSelect: (key) => latest.current.onSelect(key) });
    return () => setSections?.(null);
  }, [setSections, signature]);
  return actions && host?.slot ? createPortal(actions, host.slot) : null;
}

// ---- status ----------------------------------------------------------------------------

const isAlarm = (status?: PageStatus) => status?.level === "error" || status?.level === "warn";

/** Only trouble gets a dot; the words are the dot's name for screen readers. */
function AlarmDot({ status }: { status: (PageStatus | undefined)[] }) {
  const alarm = status.find((item) => item?.level === "error") ?? status.find(isAlarm);
  if (!alarm) return null;
  return (
    <>
      <StatusDot level={alarm.level} className="size-2 [&>span]:size-2" />{" "}
      <span className="sr-only">{LEVEL_LABEL[alarm.level]}</span>
    </>
  );
}

/** The open tab's live state in words, as the first line of its page. */
export function PageStatusLine({ status, active }: { status?: PageStatus[]; active?: string }) {
  const own = status?.find((item) => item.id === active);
  if (!own) return null;
  return (
    <p role="status" className="flex items-center gap-2 text-sm text-fg-muted">
      <StatusDot level={own.level} className="size-2 [&>span]:size-2" />
      <span className="sr-only">{LEVEL_LABEL[own.level]}</span>
      {own.onOpen ? (
        <button
          type="button"
          onClick={own.onOpen}
          className="rounded-sm text-start font-medium text-fg underline-offset-2 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 max-md:min-h-10"
        >
          {own.summary}
        </button>
      ) : (
        own.summary
      )}
    </p>
  );
}

// ---- tabs ------------------------------------------------------------------------------

interface MenuTab extends PageTab {
  current: boolean;
  nested?: boolean;
  status?: PageStatus;
  onSelect: () => void;
}

/** A tab that opens a menu: the tabs that do not fit, a tab's sections, or every tab. */
function TabMenu({
  label,
  items,
  open: selected,
  className,
  children,
}: {
  label: string;
  items: MenuTab[];
  /** The trigger is itself a tab, open or not. */
  open?: boolean;
  className: string;
  children: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const close = () => {
    setOpen(false);
    trigger.current?.focus({ preventScroll: true });
  };
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key === "Escape" || event.key === "Tab") {
      event.preventDefault();
      event.stopPropagation();
      return close();
    }
    const rows = [...event.currentTarget.querySelectorAll<HTMLElement>("[role=menuitemradio]")];
    const at = rows.indexOf(document.activeElement as HTMLElement);
    const next = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: rows.length - 1 }[event.key];
    if (next === undefined) return;
    event.preventDefault();
    rows[(next + rows.length) % rows.length]?.focus();
  };
  return (
    <Popover
      open={open}
      onOpenChange={setOpen}
      align="start"
      className="w-56 max-w-[calc(100vw-1rem)]"
      trigger={
        <button
          ref={trigger}
          type="button"
          role={selected === undefined ? undefined : "tab"}
          aria-selected={selected}
          aria-haspopup="menu"
          aria-expanded={open}
          onClick={() => setOpen(!open)}
          className={className}
        >
          {children}
          <ChevronDown size={14} className="shrink-0 opacity-70" aria-hidden />
        </button>
      }
    >
      <div
        ref={(menu) => {
          if (!menu || menu.contains(document.activeElement)) return;
          const rows = menu.querySelectorAll<HTMLElement>("[role=menuitemradio]");
          const current = [...rows].find((row) => row.getAttribute("aria-checked") === "true");
          (current ?? rows[0])?.focus({ preventScroll: true });
        }}
        role="menu"
        aria-label={label}
        className="max-h-[min(28rem,70dvh)] overflow-y-auto p-1"
        onKeyDown={onKeyDown}
      >
        {items.map((item) => (
          <button
            key={`${item.nested ? "section" : "tab"}:${item.key}`}
            type="button"
            role="menuitemradio"
            aria-checked={item.current}
            onClick={() => {
              close();
              item.onSelect();
            }}
            className={cn(
              "flex min-h-10 w-full items-center gap-2 rounded-md py-1.5 pe-2.5 text-start text-sm hover:bg-surface-hover focus-visible:bg-surface-hover focus-visible:outline-none md:min-h-8",
              item.nested ? "ps-7" : "ps-2.5",
              item.current ? "font-medium text-primary" : "text-fg",
            )}
          >
            <span className="min-w-0 flex-1">{item.label}</span>
            <AlarmDot status={[item.status]} />
            <TabCount count={item.count} />
            {item.current ? <Check size={14} className="shrink-0" aria-hidden /> : null}
          </button>
        ))}
      </div>
    </Popover>
  );
}

function TabCount({ count }: { count?: number }) {
  if (count === undefined) return null;
  return (
    <>
      {" "}
      <span className="rounded-full bg-bg-subtle px-1.5 text-[11px] font-medium text-fg-muted">
        {count}
      </span>
    </>
  );
}

const menuTabs = (set: TabSet, status: PageStatus[] = [], sections?: TabSet | null): MenuTab[] =>
  set.tabs.flatMap((tab) => {
    const open = tab.key === set.active;
    const own: MenuTab = {
      ...tab,
      current: open && !sections,
      status: status.find((item) => item.id === tab.key),
      onSelect: () => set.onSelect(tab.key),
    };
    if (!open || !sections) return [own];
    return [own, ...menuTabs(sections).map((section) => ({ ...section, nested: true }))];
  });

/** Words on the header's own bottom line, never a box: boxes are buttons. */
const TAB =
  "relative flex shrink-0 items-center gap-1.5 whitespace-nowrap px-3 text-sm font-medium transition-colors focus-visible:z-10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/60 max-md:min-h-10";
const TAB_OFF = "text-fg-muted hover:text-fg";
const TAB_ON =
  "text-primary after:absolute after:inset-x-3 after:-bottom-px after:h-0.5 after:rounded-full after:bg-primary";

/** Text for measuring only: drawn by CSS, so it is never on the page twice. */
function Ink({ children, className }: { children: string | number; className?: string }) {
  return <span data-ink={children} className={cn("before:content-[attr(data-ink)]", className)} />;
}

/** The least a lone tab needs to stay readable beside the actions. */
const LONE_TAB_WIDTH = 88;

/**
 * Tabs on one row, centred on the page between the title and the actions.
 * What does not fit goes under More; when only the open tab fits, it opens
 * the whole list itself.
 */
export function HeaderTabs({
  set,
  sections,
  status = [],
}: {
  set: TabSet;
  sections?: TabSet | null;
  status?: PageStatus[];
}) {
  const root = useRef<HTMLDivElement>(null);
  const measure = useRef<HTMLDivElement>(null);
  const [fit, setFit] = useState({ shown: Infinity, shift: 0, room: 0 });
  const openAt = Math.max(
    0,
    set.tabs.findIndex((tab) => tab.key === set.active),
  );
  useLayoutEffect(() => {
    const strip = root.current;
    const row = strip?.parentElement;
    const ruler = measure.current;
    if (!strip || !row || !ruler) return;
    const lead = strip.previousElementSibling as HTMLElement | null;
    const rest = strip.nextElementSibling as HTMLElement | null;
    const update = () => {
      if (!row.clientWidth) return;
      const rowWidth = row.clientWidth - 1; // Fractional widths must not wrap the row.
      const gap = parseFloat(getComputedStyle(row).columnGap) || 0;
      const side = (el: HTMLElement | null) => {
        if (!el) return 0;
        const needs = Number(el.dataset.needs) || el.getBoundingClientRect().width;
        return gap + Math.min(needs, rowWidth);
      };
      const widths = Array.from(ruler.children, (el) => el.getBoundingClientRect().width);
      const more = widths.pop() ?? 0;
      const own = widths[openAt] ?? 0;
      let room = rowWidth - side(lead) - side(rest);
      // Too narrow to read even the open tab: the actions wrap to their own line.
      if (room < Math.min(own, LONE_TAB_WIDTH)) room = rowWidth - side(lead);
      let used = widths.reduce((sum, width) => sum + width, 0);
      let shown = Infinity;
      if (used > room) {
        used = own + more;
        shown = 0;
        for (const [i, width] of widths.entries()) {
          if (i !== openAt) {
            if (used + width > room) break;
            used += width;
          }
          shown = i + 1;
        }
      }
      const spare = room - used;
      const centre = (rowWidth - used) / 2 - side(lead);
      // A lone tab stays by the title, and a studio toolbar keeps the room it needs.
      const stay = shown <= 1 || (centre > spare && rest?.dataset.needs);
      const shift = stay ? 0 : Math.floor(Math.max(0, Math.min(centre, spare)));
      setFit((old) =>
        old.shown === shown && old.shift === shift && old.room === room
          ? old
          : { shown, shift, room },
      );
    };
    update();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(update);
    for (const el of [row, lead, rest, ruler]) if (el) observer.observe(el);
    return () => observer.disconnect();
  });

  const all = menuTabs(set, status);
  const shown = all.filter((_, i) => i < fit.shown || i === openAt);
  const hidden = all.filter((tab) => !shown.includes(tab));
  const lone = hidden.length > 0 && shown.length === 1;
  const section = sections?.tabs.find((tab) => tab.key === sections.active);
  const sectionOf = (tab: MenuTab) =>
    tab.key === set.active && section?.label !== tab.label ? section?.label : undefined;
  const face = (tab: MenuTab) => (
    <>
      <span className="min-w-0 truncate" title={lone ? tab.label : undefined}>
        {tab.label}
      </span>
      <TabCount count={tab.count} />
      <AlarmDot status={[tab.status]} />
      {sectionOf(tab) ? (
        <>
          {" "}
          <span className="truncate font-normal text-fg-muted">· {sectionOf(tab)}</span>
        </>
      ) : null}
    </>
  );
  return (
    <div
      ref={root}
      style={{ marginInlineStart: fit.shift, maxWidth: lone ? fit.room : undefined }}
      className="relative -my-2.5 flex shrink-0 self-stretch sm:-my-3"
    >
      <div aria-hidden inert className="invisible absolute h-0 w-0 overflow-hidden">
        <div ref={measure} className="flex w-max">
          {all.map((tab) => (
            <span key={tab.key} className={TAB}>
              <Ink>{tab.label}</Ink>
              {tab.count !== undefined ? (
                <Ink className="px-1.5 text-[11px]">{tab.count}</Ink>
              ) : null}
              {isAlarm(tab.status) ? <span className="size-2" /> : null}
              {sectionOf(tab) ? (
                <>
                  <Ink className="font-normal">{`· ${sectionOf(tab)}`}</Ink>
                  <ChevronDown size={14} />
                </>
              ) : null}
            </span>
          ))}
          <span className={TAB}>
            <Ink>{t("More")}</Ink>
            <span className="size-2" />
            <ChevronDown size={14} />
          </span>
        </div>
      </div>
      <div role="tablist" aria-label={set.ariaLabel} className="flex min-w-0">
        {shown.map((tab) => {
          const open = tab.key === set.active;
          return lone || (open && sections) ? (
            <TabMenu
              key={tab.key}
              open={open}
              label={lone ? set.ariaLabel : sections!.ariaLabel}
              items={lone ? menuTabs(set, status, sections) : menuTabs(sections!)}
              className={cn(TAB, open ? TAB_ON : TAB_OFF, lone && "min-w-0 shrink")}
            >
              <span className="flex min-w-0 items-center gap-1.5">{face(tab)}</span>
            </TabMenu>
          ) : (
            <button
              key={tab.key}
              type="button"
              role="tab"
              aria-selected={open}
              title={tab.status?.summary}
              onClick={tab.onSelect}
              className={cn(TAB, open ? TAB_ON : TAB_OFF)}
            >
              {face(tab)}
            </button>
          );
        })}
      </div>
      {hidden.length && !lone ? (
        <TabMenu label={set.ariaLabel} items={hidden} className={cn(TAB, TAB_OFF)}>
          {t("More")}
          <AlarmDot status={hidden.map((tab) => tab.status)} />
        </TabMenu>
      ) : null}
    </div>
  );
}

// ---- the header ------------------------------------------------------------------------

/** Beside tabs, a phone shows an action's icon; its text stays its accessible name. */
const ICON_ONLY_ON_PHONES =
  "max-sm:[&_button:has(>svg)]:w-10 max-sm:[&_button:has(>svg)]:gap-0 max-sm:[&_button:has(>svg)]:px-0 max-sm:[&_button:has(>svg)]:text-[0px]";

/** Every console page's header: one row with the title, its tabs and its actions. */
export function PageHeader({
  title,
  leading,
  titleIcon,
  titleBadges,
  showTitleBadgesOnPhone = false,
  subtitle,
  actions,
  toolbar = false,
  status,
  notices,
  tabs,
}: {
  title: string;
  /** Before the title, such as a small back link. */
  leading?: ReactNode;
  titleIcon?: ReactNode;
  titleBadges?: ReactNode;
  showTitleBadgesOnPhone?: boolean;
  /** A short aside after the title, on wide screens. */
  subtitle?: ReactNode;
  actions?: ReactNode;
  /** The actions are a full-width studio toolbar that folds itself. */
  toolbar?: boolean;
  /** Live state of the tabs; never a row of its own. */
  status?: PageStatus[];
  /** Something is wrong or needs an answer; takes no room otherwise. */
  notices?: ReactNode;
  tabs?: TabSet;
}) {
  const host = useContext(SectionsContext);
  const sections = host?.sections;
  const strip = tabs && tabs.tabs.length > 1 ? tabs : undefined;
  // The tabs fold before a studio toolbar's own controls do.
  const toolbarNeeds = useMediaQuery("(min-width: 1800px)") ? 1100 : 680;
  return (
    <header className="shrink-0 border-b border-border bg-surface">
      <div className={cn(pageGutters, "space-y-2", toolbar && "max-w-none")}>
        <div
          className={cn(
            "flex min-h-12 flex-wrap items-center gap-x-3 py-2.5 sm:min-h-14 sm:gap-x-4 sm:py-3",
            strip ? "gap-y-4" : "gap-y-2",
          )}
        >
          <div
            className={cn(
              "flex min-w-0 items-center gap-2",
              strip ? "max-w-[45%] shrink-0" : "flex-[1_1_10rem] sm:flex-[1_1_12rem]",
            )}
          >
            {leading ? <div className="shrink-0">{leading}</div> : null}
            {titleIcon}
            <h1
              className={cn(
                "flex min-w-0 items-center gap-2 text-xl font-semibold text-fg sm:text-2xl",
                showTitleBadgesOnPhone && "max-sm:gap-1",
              )}
            >
              <span className={cn("min-w-0", strip ? "truncate" : "break-words md:truncate")}>
                {title}
              </span>
              {titleBadges ? (
                <span
                  className={cn(
                    "flex shrink-0 gap-2",
                    strip && !showTitleBadgesOnPhone && "max-sm:hidden",
                  )}
                >
                  {titleBadges}
                </span>
              ) : null}
            </h1>
            {subtitle ? (
              <p
                className={cn(
                  "hidden min-w-0 truncate text-sm text-fg-muted",
                  strip ? "2xl:block" : "lg:block",
                )}
              >
                {subtitle}
              </p>
            ) : null}
          </div>
          {strip ? <HeaderTabs set={strip} sections={sections} status={status} /> : null}
          {actions || sections ? (
            <div
              data-needs={toolbar ? toolbarNeeds : undefined}
              style={toolbar ? { minWidth: `min(100%, ${toolbarNeeds}px)` } : undefined}
              className={cn(
                "flex max-w-full items-center gap-2 empty:hidden",
                toolbar
                  ? "flex-1"
                  : [
                      "flex-wrap sm:justify-end",
                      strip ? ["ms-auto shrink-0", ICON_ONLY_ON_PHONES] : "min-w-0 sm:ms-auto",
                    ],
              )}
            >
              {actions}
              <div ref={host?.setSlot} className="flex items-center gap-2 empty:hidden" />
            </div>
          ) : null}
        </div>
        {notices}
      </div>
    </header>
  );
}

/**
 * Run a tab switch without moving the viewport: every scroll ancestor of
 * `root` keeps its offset, and Chrome's scroll anchoring is turned off on the
 * app scroller so a shorter panel can't pull the page to the top.
 */
export function keepScroll(root: RefObject<HTMLElement | null>, change: () => void) {
  const positions: [HTMLElement, number][] = [];
  let node: HTMLElement | null = root.current;
  while (node) {
    if (node.classList.contains("app-scroll")) node.style.overflowAnchor = "none";
    positions.push([node, node.scrollTop]);
    node = node.parentElement;
  }
  change();
  requestAnimationFrame(() => {
    for (const [element, top] of positions) element.scrollTop = top;
  });
}
