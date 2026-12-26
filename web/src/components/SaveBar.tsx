import { createPortal } from "react-dom";
import { Button } from "@braedonsaunders/appkit-ui";
import { RotateCcw, Save } from "lucide-react";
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
  type ReactNode,
} from "react";
import { t, tn } from "../i18n";
import { setSaveBarDirty } from "../lib/console-editing";
import { MutationError } from "./feedback";

/**
 * Draft state for a singleton form edited in place. `dirty` compares by value,
 * so typing a field back to its saved value clears the save bar.
 */
export function useDraft<T>(saved: T | null | undefined) {
  const savedKey = useMemo(() => JSON.stringify(saved ?? null), [saved]);
  const [draft, setDraft] = useState<T | null>(() =>
    saved == null ? null : structuredClone(saved),
  );
  // Adopt a new saved value in the render that delivers it. An effect would
  // run after that render is shown and could discard an edit made meanwhile.
  const [adopted, setAdopted] = useState(savedKey);
  // Compare only after edits settle, keeping the bar active while pending.
  const [comparison, setComparison] = useState({ draft, savedKey, dirty: false });
  if (adopted !== savedKey) {
    const next = saved == null ? null : structuredClone(saved);
    setAdopted(savedKey);
    setDraft(next);
    setComparison({ draft: next, savedKey, dirty: false });
  }
  useEffect(() => {
    const timer = window.setTimeout(() => {
      setComparison({
        draft,
        savedKey,
        dirty: draft !== null && JSON.stringify(draft) !== savedKey,
      });
    }, 150);
    return () => window.clearTimeout(timer);
  }, [draft, savedKey]);
  const dirty =
    draft !== null &&
    (comparison.draft !== draft || comparison.savedKey !== savedKey || comparison.dirty);
  const reset = useCallback(() => {
    const next = saved == null ? null : structuredClone(saved);
    setDraft(next);
    setComparison({ draft: next, savedKey, dirty: false });
  }, [savedKey]);
  // Advance the baseline for an edit saved independently of the draft.
  function rebase(nextSaved: T, updateDraft: (current: T) => T) {
    setAdopted(JSON.stringify(nextSaved));
    setDraft((current) => (current === null ? nextSaved : updateDraft(current)));
  }
  return { draft, setDraft, dirty, reset, rebase };
}

/** Warn before a reload or tab close while edits are unsaved. */
export function useUnsavedGuard(dirty: boolean) {
  useEffect(() => {
    if (!dirty) return;
    const onBeforeUnload = (e: BeforeUnloadEvent) => {
      e.preventDefault();
      e.returnValue = "";
    };
    window.addEventListener("beforeunload", onBeforeUnload);
    return () => window.removeEventListener("beforeunload", onBeforeUnload);
  }, [dirty]);
}

interface SaveBarProps {
  dirty: boolean;
  saving?: boolean;
  onSave: () => void | Promise<void>;
  onDiscard: () => void | Promise<void>;
  error?: unknown;
  saveLabel?: string;
  message?: ReactNode;
  details?: ReactNode;
  hidden?: boolean;
  reserveSpace?: boolean;
  disabled?: boolean;
}

type Registry = {
  set: (id: string, props: SaveBarProps | null) => void;
};

const SaveBarContext = createContext<Registry | null>(null);
const SaveBarSpaceContext = createContext(0);

/**
 * Collects every in-place form on the page into one bar: several independent
 * forms (each saving to its own endpoint) still show a single Save/Discard.
 */
export type DrawerSaveFooter = { target: HTMLElement | null; onClose: () => void };

export function SaveBarHost({
  children,
  drawerFooter,
}: {
  children: ReactNode;
  drawerFooter?: DrawerSaveFooter;
}) {
  const [space, setSpace] = useState(0);
  const [forms, setForms] = useState<Record<string, SaveBarProps>>({});
  const registry = useMemo<Registry>(
    () => ({
      set: (id, props) =>
        setForms((all) => {
          if (!props) {
            if (!(id in all)) return all;
            const next = { ...all };
            delete next[id];
            return next;
          }
          return { ...all, [id]: props };
        }),
    }),
    [],
  );
  const list = Object.values(forms);
  const dirty = list.filter((f) => f.dirty);
  const errors = list.filter((f) => f.error).map((f) => f.error);
  const single = dirty.length === 1 ? dirty[0]! : null;
  const actions: SaveBarProps = {
    dirty: dirty.length > 0,
    saving: list.some((f) => f.saving),
    disabled: dirty.some((f) => f.disabled),
    error: errors[0],
    message:
      single?.message ??
      (dirty.length > 1
        ? tn(
            dirty.length,
            "{count} section has unsaved changes",
            "{count} sections have unsaved changes",
          )
        : undefined),
    saveLabel: single?.saveLabel,
    details: single?.details,
    hidden: single?.hidden,
    reserveSpace: list.some((f) => f.reserveSpace && (f.dirty || f.error)),
    onSave: async () => {
      for (const f of dirty) await f.onSave();
    },
    onDiscard: () => dirty.forEach((f) => f.onDiscard()),
  };
  return (
    <SaveBarContext.Provider value={registry}>
      <SaveBarSpaceContext.Provider value={drawerFooter ? 0 : space}>
        {children}
      </SaveBarSpaceContext.Provider>
      {drawerFooter ? (
        <DrawerSaveActions {...actions} footer={drawerFooter} />
      ) : (
        <SaveBarView {...actions} onSpaceChange={setSpace} />
      )}
    </SaveBarContext.Provider>
  );
}

function DrawerSaveActions({
  footer,
  dirty,
  saving,
  disabled,
  error,
  onSave,
  onDiscard,
}: SaveBarProps & { footer: DrawerSaveFooter }) {
  useUnsavedGuard(dirty);
  if (!footer.target) return null;
  return createPortal(
    <div className="flex w-full flex-wrap items-center justify-end gap-2">
      {error ? <MutationError error={error} /> : null}
      {dirty ? (
        <>
          <Button type="button" variant="outline" disabled={saving} onClick={onDiscard}>
            {t("Cancel")}
          </Button>
          <Button type="button" disabled={saving || disabled} onClick={() => void onSave()}>
            {saving ? t("Saving…") : t("Save")}
          </Button>
        </>
      ) : (
        <Button type="button" variant="outline" onClick={footer.onClose}>
          {t("Done")}
        </Button>
      )}
    </div>,
    footer.target,
  );
}

/**
 * The one save affordance for in-place forms: it appears only while there are
 * unsaved changes. Inside a `SaveBarHost` it merges into the page's bar.
 */
export function SaveBar(props: SaveBarProps) {
  const registry = useContext(SaveBarContext);
  const space = useContext(SaveBarSpaceContext);
  const id = useId();
  const latest = useRef(props);
  latest.current = props;
  const { dirty, saving, error, message, saveLabel, disabled, details, hidden, reserveSpace } =
    props;
  useEffect(() => {
    if (!registry) return;
    registry.set(id, {
      dirty,
      saving,
      error,
      message,
      saveLabel,
      disabled,
      details,
      hidden,
      reserveSpace,
      onSave: () => latest.current.onSave(),
      onDiscard: () => latest.current.onDiscard(),
    });
  }, [
    registry,
    id,
    dirty,
    saving,
    error,
    message,
    saveLabel,
    disabled,
    details,
    hidden,
    reserveSpace,
  ]);
  useEffect(() => () => registry?.set(id, null), [registry, id]);
  if (registry) {
    return reserveSpace && !hidden && (dirty || error) ? <SaveBarSpace height={space} /> : null;
  }
  return <SaveBarView {...props} />;
}

function SaveBarSpace({ height }: { height: number }) {
  return <div aria-hidden="true" className="shrink-0" style={{ height }} />;
}

function SaveBarView({
  dirty,
  saving = false,
  onSave,
  onDiscard,
  error,
  saveLabel = t("Save changes"),
  message = t("You have unsaved changes"),
  disabled = false,
  details,
  hidden = false,
  reserveSpace = false,
  onSpaceChange,
}: SaveBarProps & { onSpaceChange?: (height: number) => void }) {
  useUnsavedGuard(dirty);
  const id = useId();
  const bar = useRef<HTMLDivElement>(null);
  const [space, setSpace] = useState(0);
  const updateSpace = onSpaceChange ?? setSpace;
  const visible = !hidden && Boolean(dirty || error);
  useEffect(() => {
    if (!dirty) return;
    return setSaveBarDirty(id);
  }, [dirty, id]);
  useEffect(() => {
    if (!visible || !dirty) return;
    const handleSave = (event: KeyboardEvent) => {
      if (
        event.defaultPrevented ||
        event.altKey ||
        event.shiftKey ||
        !(event.metaKey || event.ctrlKey) ||
        event.key.toLowerCase() !== "s" ||
        document.querySelector('[aria-modal="true"], [data-ui-overlay], #appkit-confirm-title')
      )
        return;
      event.preventDefault();
      if (!saving && !disabled && !event.repeat) void onSave();
    };
    window.addEventListener("keydown", handleSave);
    return () => window.removeEventListener("keydown", handleSave);
  }, [visible, dirty, saving, disabled, onSave]);
  useLayoutEffect(() => {
    const element = bar.current;
    if (!visible || !reserveSpace || !element) {
      updateSpace(0);
      return;
    }
    const measure = () => {
      const bottom = parseFloat(getComputedStyle(element).bottom) || 0;
      updateSpace(element.offsetHeight + bottom);
    };
    measure();
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    observer?.observe(element);
    window.addEventListener("resize", measure);
    return () => {
      observer?.disconnect();
      window.removeEventListener("resize", measure);
    };
  }, [visible, reserveSpace, updateSpace]);
  if (!visible) return null;
  return (
    <>
      {reserveSpace && !onSpaceChange ? <SaveBarSpace height={space} /> : null}
      <div
        ref={bar}
        role="region"
        aria-label={t("Unsaved changes")}
        className="bulk-bar-enter fixed inset-x-3 bottom-[calc(4.25rem+env(safe-area-inset-bottom))] z-40 mx-auto max-w-2xl rounded-xl border border-border bg-elevated px-4 py-3 shadow-lg lg:bottom-5"
      >
        {error ? (
          <div className="mb-3">
            <MutationError error={error} />
          </div>
        ) : null}
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="text-sm text-fg-muted">{dirty ? message : t("Changes not saved")}</div>
          <div className="flex gap-2">
            <Button variant="ghost" size="sm" onClick={onDiscard} disabled={!dirty || saving}>
              <RotateCcw size={14} /> {t("Discard")}
            </Button>
            <Button size="sm" onClick={() => void onSave()} disabled={!dirty || saving || disabled}>
              <Save size={14} /> {saving ? t("Saving…") : saveLabel}
            </Button>
          </div>
        </div>
        {details}
      </div>
    </>
  );
}
