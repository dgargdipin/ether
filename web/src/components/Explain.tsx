import { Info } from "lucide-react";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { useNavigate } from "react-router-dom";
import { t } from "../i18n";
import { useLocale } from "../i18n/react";
import { explainEntry, type Explain } from "../lib/explain";
import { settingsIndex } from "../lib/settings-index";
import { settingHref } from "./SettingFocus";

/**
 * Built-in explanations: a setting row with an entry gets a sentence under its
 * name (its `summary`) and an "i" button. The button opens a panel with the
 * detail (what it does, impact, best for, avoid when, suggestion, default,
 * example, related settings). Only one panel is open at a time; each panel is
 * placed from its own button.
 */
interface ExplainApi {
  openId: string | null;
  setOpenId: (id: string | null) => void;
}

const ExplainContext = createContext<ExplainApi | null>(null);

export function ExplainProvider({ children }: { children: ReactNode }) {
  const [openId, setOpenIdState] = useState<string | null>(null);
  const setOpenId = useCallback((id: string | null) => setOpenIdState(id), []);
  const api = useMemo(() => ({ openId, setOpenId }), [openId, setOpenId]);
  return <ExplainContext.Provider value={api}>{children}</ExplainContext.Provider>;
}

const PANEL_WIDTH = 420;
const EDGE = 8;
const GAP = 6;

/** Fixed position under (or over) the button, clamped to the viewport. */
function placement(button: HTMLElement): CSSProperties {
  const rect = button.getBoundingClientRect();
  const width = Math.min(PANEL_WIDTH, window.innerWidth - 2 * EDGE);
  const cap = window.innerHeight * 0.7;
  const below = window.innerHeight - rect.bottom - GAP - EDGE;
  const above = rect.top - GAP - EDGE;
  const flip = below < Math.min(cap, 320) && above > below;
  return {
    position: "fixed",
    left: Math.max(EDGE, Math.min(rect.left, window.innerWidth - width - EDGE)),
    width,
    ...(flip ? { bottom: window.innerHeight - rect.top + GAP } : { top: rect.bottom + GAP }),
    maxHeight: Math.max(120, Math.min(cap, flip ? above : below)),
  };
}

function Part({ title, children }: { title: string; children?: ReactNode }) {
  if (!children) return null;
  return (
    <div className="mt-3">
      <h3 className="text-xs font-semibold uppercase tracking-wide text-fg-muted">{title}</h3>
      <p className="mt-0.5 text-sm leading-snug text-fg">{children}</p>
    </div>
  );
}

function RelatedLinks({ keys, onJump }: { keys: string[]; onJump: () => void }) {
  const navigate = useNavigate();
  const { locale } = useLocale();
  const index = useMemo(() => settingsIndex(), [locale]);
  const items = keys.flatMap((key) => {
    const hit = index.find((s) => s.key === key);
    const label = explainEntry(key)?.label ?? hit?.title;
    return label ? [{ key, label, hit }] : [];
  });
  if (items.length === 0) return null;
  return (
    <div className="mt-3">
      <h3 className="text-xs font-semibold uppercase tracking-wide text-fg-muted">
        {t("Related settings")}
      </h3>
      <ul className="mt-0.5 flex flex-wrap gap-x-3 gap-y-1">
        {items.map(({ key, label, hit }) => (
          <li key={key}>
            {hit ? (
              <button
                type="button"
                className="text-sm text-primary underline underline-offset-2 hover:text-primary-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
                onClick={() => {
                  onJump();
                  navigate(settingHref(hit.href, hit.key, hit.more));
                }}
              >
                {label}
              </button>
            ) : (
              <span className="text-sm text-fg">{label}</span>
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}

function ExplainPanel({
  entry,
  button,
  panelId,
  onClose,
  onJump,
}: {
  entry: Explain;
  button: HTMLElement;
  panelId: string;
  onClose: () => void;
  onJump: () => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [style, setStyle] = useState<CSSProperties>(() => placement(button));
  useLayoutEffect(() => {
    const update = () => setStyle(placement(button));
    update();
    window.addEventListener("scroll", update, true);
    window.addEventListener("resize", update);
    return () => {
      window.removeEventListener("scroll", update, true);
      window.removeEventListener("resize", update);
    };
  }, [button]);
  useEffect(() => {
    ref.current?.focus({ preventScroll: true });
  }, []);
  useEffect(() => {
    const onDown = (e: PointerEvent) => {
      const el = e.target as Node | null;
      if (el && (ref.current?.contains(el) || button.contains(el))) return;
      onClose();
    };
    document.addEventListener("pointerdown", onDown, true);
    return () => document.removeEventListener("pointerdown", onDown, true);
  }, [button, onClose]);
  const titleId = `${panelId}-title`;
  return (
    <div
      ref={ref}
      id={panelId}
      role="dialog"
      aria-labelledby={titleId}
      tabIndex={-1}
      onKeyDown={(e) => {
        if (e.key === "Escape") {
          e.stopPropagation();
          onClose();
          button.focus();
        }
      }}
      style={{ ...style, zIndex: 80 }}
      className="overflow-auto rounded-lg border border-border bg-elevated p-4 shadow-lg focus-visible:outline-none"
    >
      <p id={titleId} className="text-sm font-semibold text-fg">
        {entry.label}
      </p>
      <Part title={t("What it does")}>{entry.what}</Part>
      <Part title={t("Impact")}>{entry.impact}</Part>
      <Part title={t("Best for")}>{entry.bestFor}</Part>
      <Part title={t("Avoid when")}>{entry.avoidWhen}</Part>
      <Part title={t("Suggestion")}>{entry.suggestion}</Part>
      <Part title={t("Default")}>{entry.default}</Part>
      <Part title={t("Example")}>{entry.example}</Part>
      {entry.related?.length ? <RelatedLinks keys={entry.related} onJump={onJump} /> : null}
    </div>
  );
}

/** The circled "i" after a row's label. Renders nothing without an entry. */
export function ExplainInfoButton({ id }: { id: string | undefined }) {
  const ctx = useContext(ExplainContext);
  const entry = explainEntry(id);
  const ref = useRef<HTMLButtonElement>(null);
  const panelId = useId();
  const isOpen = Boolean(id) && ctx?.openId === id;
  const close = useCallback(() => ctx?.setOpenId(null), [ctx]);
  // Escape anywhere closes the panel and puts focus back on the button.
  useEffect(() => {
    if (!isOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      close();
      ref.current?.focus();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [isOpen, close]);
  if (!ctx || !entry?.what || !id) return null;
  return (
    <>
      <button
        ref={ref}
        type="button"
        aria-label={t("About {label}", { label: entry.label })}
        aria-expanded={isOpen}
        aria-controls={isOpen ? panelId : undefined}
        onClick={(e) => {
          e.preventDefault();
          e.stopPropagation();
          ctx.setOpenId(isOpen ? null : id);
        }}
        className="ml-1.5 inline-flex h-5 w-5 shrink-0 translate-y-0.5 items-center justify-center rounded-full text-fg-muted hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        <Info size={14} aria-hidden />
      </button>
      {isOpen && ref.current
        ? createPortal(
            <ExplainPanel
              entry={entry}
              button={ref.current}
              panelId={panelId}
              onClose={close}
              onJump={close}
            />,
            document.body,
          )
        : null}
    </>
  );
}
