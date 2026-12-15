import { t } from "../../i18n";
import { Button, Input, Switch, toast } from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp, Pencil, Trash2 } from "lucide-react";
import { useCallback, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useApp } from "../../app-context";
import { Drawer } from "../../components/Drawer";
import { MutationError } from "../../components/feedback";
import { NumberInput, type TestState } from "../../components/fields";
import { LevelBadge, StatusDot } from "../../components/status";
import { SettingsRow } from "../../components/SettingsRow";
import { ApiError, errorMessage } from "../../lib/api";
import type { HealthItem } from "../../lib/health";

/** Shared building blocks for the Streaming pages (Sources, Releases, Playback). */

export type Errors = Record<string, string>;

export function swap<T>(list: T[], i: number, j: number): T[] {
  if (j < 0 || j >= list.length) return list;
  const next = [...list];
  [next[i], next[j]] = [next[j] as T, next[i] as T];
  return next;
}

/** Server field errors for one record, keyed by the field name after `prefix`. */
export function recordErrors(e: unknown, prefix: string): Errors {
  if (!(e instanceof ApiError) || !e.fields) return {};
  const out: Errors = {};
  for (const f of e.fields) {
    if (f.field.startsWith(prefix)) out[f.field.slice(prefix.length)] = f.message;
    else out[f.field] = f.message;
  }
  return out;
}

/** Report a failed list action (reorder, remove) without losing the page. */
export function toastError(title: string, e: unknown) {
  toast.error(title, { description: errorMessage(e) });
}

function Help({ help, error }: { help?: ReactNode; error?: string }) {
  if (!help && !error) return null;
  return (
    <>
      {help}
      {error ? (
        <span className="block text-xs text-danger" role="alert">
          {error}
        </span>
      ) : null}
    </>
  );
}

export function TextRow({
  setting,
  label,
  value,
  onChange,
  error,
  placeholder,
  help,
  type,
  readOnly,
}: {
  setting?: string;
  label: string;
  value: string;
  onChange: (v: string) => void;
  error?: string;
  placeholder?: string;
  help?: ReactNode;
  type?: string;
  readOnly?: boolean;
}) {
  return (
    <SettingsRow
      setting={setting}
      title={label}
      description={<Help help={help} error={error} />}
      control={
        <Input
          aria-label={label}
          aria-invalid={error ? true : undefined}
          type={type}
          readOnly={readOnly}
          value={value}
          placeholder={placeholder}
          onChange={(e) => onChange(e.currentTarget.value)}
          className="sm:w-72"
          spellCheck={false}
        />
      }
    />
  );
}

export function NumRow({
  setting,
  label,
  value,
  onChange,
  error,
  help,
  min,
  max,
  unit,
}: {
  setting?: string;
  label: string;
  value: number;
  onChange: (n: number) => void;
  error?: string;
  help?: ReactNode;
  min?: number;
  max?: number;
  unit?: string;
}) {
  return (
    <SettingsRow
      setting={setting}
      title={label}
      description={<Help help={help} error={error} />}
      control={
        <span className="flex items-center gap-2">
          <NumberInput
            aria-label={label}
            value={value}
            min={min}
            max={max}
            step={1}
            className="w-28"
            onChange={(n) => onChange(Math.round(n))}
          />
          {unit ? <span className="text-sm text-fg-muted">{unit}</span> : null}
        </span>
      }
    />
  );
}

export function BoolRow({
  setting,
  label,
  value,
  onChange,
  help,
}: {
  setting?: string;
  label: string;
  value: boolean;
  onChange: (v: boolean) => void;
  help?: ReactNode;
}) {
  return (
    <SettingsRow
      setting={setting}
      title={label}
      description={help}
      control={
        <Switch
          checked={value}
          onChange={(e) => onChange(e.currentTarget.checked)}
          aria-label={label}
        />
      }
    />
  );
}

export function OrderButtons({
  label,
  i,
  n,
  onMove,
  disabled,
}: {
  label: string;
  i: number;
  n: number;
  onMove: (d: -1 | 1) => void;
  disabled?: boolean;
}) {
  return (
    <span className="flex">
      <Button
        variant="ghost"
        size="icon"
        className="size-8"
        onClick={() => onMove(-1)}
        disabled={disabled || i === 0}
        aria-label={t("Move {name} up", { name: label })}
      >
        <ArrowUp size={14} />
      </Button>
      <Button
        variant="ghost"
        size="icon"
        className="size-8"
        onClick={() => onMove(1)}
        disabled={disabled || i === n - 1}
        aria-label={t("Move {name} down", { name: label })}
      >
        <ArrowDown size={14} />
      </Button>
    </span>
  );
}

/** One record in a list: summary on the left, status and actions on the right. */
export function RecordItem({
  title,
  description,
  meta,
  editLabel,
  onEdit,
  order,
}: {
  title: ReactNode;
  description?: ReactNode;
  meta?: ReactNode;
  /** Accessible name of the edit button, e.g. "Edit Primary news". */
  editLabel: string;
  onEdit: () => void;
  order?: ReactNode;
}) {
  return (
    <li className="flex flex-wrap items-center gap-3 px-5 py-3">
      <div className="min-w-0 flex-1 basis-48">
        <p className="truncate text-sm font-medium text-fg">{title}</p>
        {description ? <p className="text-xs text-fg-muted">{description}</p> : null}
      </div>
      {meta ? <div className="flex flex-wrap items-center gap-2">{meta}</div> : null}
      <div className="flex items-center gap-1">
        {order}
        <Button variant="outline" size="sm" onClick={onEdit} aria-label={editLabel}>
          <Pencil size={13} /> {t("Edit")}
        </Button>
      </div>
    </li>
  );
}

/** Connection test state per record id. */
export function useTests() {
  const [tests, setTests] = useState<Record<string, TestState>>({});
  const runTest = useCallback(
    (
      key: string,
      fn: () => Promise<{
        ok: boolean;
        message?: string;
        detail?: string;
        error?: string;
        durationMs: number;
      }>,
    ) => {
      setTests((s) => ({ ...s, [key]: { status: "running" } }));
      fn().then(
        (r) =>
          setTests((s) => ({
            ...s,
            [key]: r.ok
              ? { status: "ok", durationMs: r.durationMs, message: r.message, detail: r.detail }
              : {
                  status: "fail",
                  message: r.error ?? r.message ?? t("failed"),
                  detail: r.detail,
                },
          })),
        (e) =>
          setTests((s) => ({ ...s, [key]: { status: "fail", message: (e as Error).message } })),
      );
    },
    [],
  );
  const reset = useCallback((key: string) => {
    setTests((s) => {
      const next = { ...s };
      delete next[key];
      return next;
    });
  }, []);
  return { tests, runTest, reset };
}

/** Live health for the parts of the server a page controls, shown above its tabs. */
export function HealthStrip({
  ids,
  extra = [],
}: {
  ids: HealthItem["id"][];
  extra?: HealthItem[];
}) {
  const { health, dashboard } = useApp();
  if (!dashboard) return null;
  // Only what the owner uses: an unused source ("off") is left out.
  const items = ids
    .map((id) => extra.find((h) => h.id === id) ?? health.find((h) => h.id === id))
    .filter((h): h is HealthItem => !!h && h.level !== "off");
  if (!items.length) return null;
  return (
    <ul
      aria-label={t("Status")}
      className={`grid gap-3 sm:grid-cols-2 ${items.length >= 3 ? "xl:grid-cols-4" : ""}`}
    >
      {items.map((h) => (
        <li key={h.id}>
          <Link
            to={h.href}
            className="flex h-full items-start gap-3 rounded-xl border border-border bg-surface px-4 py-3 transition-colors hover:bg-surface-hover"
          >
            <StatusDot level={h.level} className="mt-1.5" />
            <span className="min-w-0 flex-1">
              <span className="flex items-center justify-between gap-2 text-sm font-medium text-fg">
                {h.label}
                <LevelBadge level={h.level} label={h.statusLabel} />
              </span>
              <span className="mt-0.5 block text-xs leading-snug text-pretty text-fg-muted">
                {h.summary}
              </span>
            </span>
          </Link>
        </li>
      ))}
    </ul>
  );
}

/**
 * Create/edit one record (provider, indexer, profile, rule) in a drawer. The
 * draft lives in the caller; closing without saving discards it.
 */
export function RecordDrawer({
  summary,
  afterFields,
  fileLocked = false,
  lockNote,
  enabled,
  onEnabledChange,
  open,
  title,
  description,
  onClose,
  onSave,
  saving = false,
  saveLabel,
  saveDisabled,
  onRemove,
  removeLabel = t("Remove"),
  removeDisabled,
  subtabs,
  tools,
  error,
  children,
}: {
  summary?: ReactNode;
  afterFields?: ReactNode;
  fileLocked?: boolean;
  lockNote?: string;
  enabled?: boolean;
  onEnabledChange?: (enabled: boolean) => void;
  open: boolean;
  title: ReactNode;
  description?: ReactNode;
  onClose: () => void;
  onSave: () => void;
  saving?: boolean;
  saveLabel: string;
  /** Holds the save back until the record is ready, e.g. a preview has loaded. */
  saveDisabled?: boolean;
  /** Shown for existing records only. */
  onRemove?: () => void;
  removeLabel?: string;
  removeDisabled?: boolean;
  subtabs?: ReactNode;
  /** Extra footer controls on the left, e.g. a connection test. */
  tools?: ReactNode;
  error?: unknown;
  children: ReactNode;
}) {
  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={title}
      description={description}
      subtabs={subtabs}
      size="lg"
      footer={
        <div className="flex w-full flex-wrap items-center gap-2">
          {tools}
          {onRemove && !fileLocked ? (
            <Button
              variant="ghost"
              size="sm"
              className="text-danger"
              onClick={onRemove}
              disabled={saving || removeDisabled}
            >
              <Trash2 size={14} /> {removeLabel}
            </Button>
          ) : null}
          <span className="flex-1" />
          <Button variant="ghost" size="sm" onClick={onClose} disabled={saving}>
            {fileLocked ? t("Close") : t("Cancel")}
          </Button>
          {fileLocked ? null : (
            <Button size="sm" onClick={onSave} disabled={saving || saveDisabled}>
              {saving ? t("Saving…") : saveLabel}
            </Button>
          )}
        </div>
      }
    >
      <div className="space-y-4">
        {summary}
        {error ? <MutationError error={error} /> : null}
        {fileLocked ? (
          <p role="status" className="rounded-md border border-border px-3 py-2 text-sm">
            {lockNote ?? t("Set by the sources file")}
          </p>
        ) : null}
        <fieldset disabled={fileLocked} className="min-w-0 space-y-4">
          {onEnabledChange ? (
            <label className="flex items-center justify-between gap-3 rounded-md border border-border px-3 py-2 text-sm">
              <span className="font-medium">{t("Enabled")}</span>
              <Switch
                aria-label={t("Enabled")}
                checked={enabled ?? true}
                onChange={(e) => onEnabledChange(e.currentTarget.checked)}
              />
            </label>
          ) : null}
          {children}
        </fieldset>
        {afterFields}
      </div>
    </Drawer>
  );
}

// Reassign priority when the owner reorders accounts, leaving declared rows fixed.
export function orderProviders<T extends { id: string; priority: number }>(
  list: T[],
  locked: (id: string) => boolean,
  lockNote?: (id: string) => string | undefined,
): T[] {
  const out = [...list];
  let start = 0;
  let previous = -1;
  let previousLockNote: string | undefined;
  for (let i = 0; i < list.length; i++) {
    const provider = list[i]!;
    if (!locked(provider.id)) continue;
    const count = i - start;
    const currentLockNote = lockNote?.(provider.id);
    if (
      start > 0 &&
      (provider.priority < previous || (count > 0 && provider.priority - count <= previous))
    ) {
      throw new Error(
        currentLockNote ??
          previousLockNote ??
          t("The sources file fixes some priorities. Choose another position or change the file."),
      );
    }
    for (let j = start; j < i; j++) {
      out[j] = { ...list[j]!, priority: provider.priority - (i - j) };
    }
    start = i + 1;
    previous = provider.priority;
    previousLockNote = currentLockNote;
  }
  for (let i = start; i < list.length; i++) {
    out[i] = { ...list[i]!, priority: previous + 1 + i - start };
  }
  return out;
}
