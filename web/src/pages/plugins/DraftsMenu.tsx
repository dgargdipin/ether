import { Badge, Button, Popover, toast } from "@braedonsaunders/appkit-ui";
import { ChevronDown, X } from "lucide-react";
import { useId, useRef, useState } from "react";
import { t } from "../../i18n";
import { ApiError, apiFetch, errorMessage } from "../../lib/api";
import { formatDateTime } from "../../lib/format";
import type { StudioProjectSummary } from "./studio-types";

export function DraftsMenu({
  drafts,
  current,
  disabled,
  onOpen,
  onDiscarded,
  onDiscarding,
}: {
  drafts: StudioProjectSummary[];
  current?: string;
  disabled?: boolean;
  onOpen: (id: string) => boolean;
  onDiscarded: (ids: string[]) => void;
  onDiscarding: (busy: boolean) => void;
}) {
  const [open, setOpen] = useState(false);
  const [confirm, setConfirm] = useState<StudioProjectSummary[] | null>(null);
  const [busy, setBusy] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const menuId = useId();
  const ordered = [...drafts].sort((a, b) => Date.parse(b.updatedAt) - Date.parse(a.updatedAt));

  const close = (restoreFocus = true) => {
    setOpen(false);
    setConfirm(null);
    if (restoreFocus) trigger.current?.focus();
  };

  const discard = async (targets: StudioProjectSummary[]) => {
    setBusy(true);
    onDiscarding(true);
    const results = await Promise.allSettled(
      targets.map(async ({ id }) => {
        try {
          await apiFetch(`/plugins/studio/projects/${encodeURIComponent(id)}`, {
            method: "DELETE",
          });
        } catch (e) {
          if (!(e instanceof ApiError && e.status === 404)) throw e;
        }
        return id;
      }),
    );
    const removed = results.flatMap((result) =>
      result.status === "fulfilled" ? [result.value] : [],
    );
    const failed = results.find((result) => result.status === "rejected");
    setBusy(false);
    onDiscarding(false);
    setConfirm(null);
    if (removed.length === drafts.length) close();
    if (failed) toast.error(errorMessage(failed.reason));
    if (removed.length) onDiscarded(removed);
  };

  if (!ordered.length) return null;

  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        if (next) setOpen(true);
        else close(false);
      }}
      align="end"
      className="w-72 p-1 max-sm:left-2! max-sm:right-2! max-sm:w-auto"
      trigger={
        <Button
          ref={trigger}
          size="sm"
          variant="outline"
          aria-haspopup="dialog"
          aria-expanded={open}
          aria-controls={open ? menuId : undefined}
          onClick={() => (open ? close() : setOpen(true))}
        >
          {t("Drafts")} <ChevronDown size={14} aria-hidden />
        </Button>
      }
    >
      <div id={menuId} onKeyDown={(e) => e.key === "Escape" && close()}>
        <ul aria-label={t("Drafts")} className="max-h-[45dvh] overflow-y-auto">
          {ordered.map((draft, index) => (
            <li key={draft.id} className="flex items-center gap-1">
              <button
                autoFocus={index === 0}
                type="button"
                aria-current={draft.id === current ? "true" : undefined}
                disabled={disabled || busy || !!confirm}
                onClick={() => {
                  if (onOpen(draft.id)) close();
                }}
                className="min-w-0 flex-1 rounded-md px-2 py-1.5 text-left hover:bg-surface-hover focus-visible:bg-surface-hover disabled:opacity-60"
              >
                <span className="flex items-center gap-2">
                  <span className="truncate text-sm text-fg" title={draft.name}>
                    {draft.name}
                  </span>
                  {draft.id === current ? <Badge>{t("Current")}</Badge> : null}
                </span>
                <time dateTime={draft.updatedAt} className="block text-xs text-fg-muted">
                  {formatDateTime(draft.updatedAt)}
                </time>
              </button>
              <Button
                size="sm"
                className="size-8 shrink-0 p-0"
                variant="ghost"
                disabled={disabled || busy || !!confirm}
                aria-label={t("Discard {name}?", { name: draft.name })}
                title={t("Discard {name}?", { name: draft.name })}
                onClick={() => setConfirm([draft])}
              >
                <X size={15} aria-hidden />
              </Button>
            </li>
          ))}
        </ul>
        {confirm ? (
          <div className="space-y-2 border-t border-border p-2">
            <p className="break-words text-sm">
              {confirm.length > 1
                ? t("Discard all drafts?")
                : t("Discard {name}?", { name: confirm[0]!.name })}
            </p>
            <div className="flex justify-end gap-2">
              <Button
                autoFocus
                size="sm"
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  setConfirm(null);
                  trigger.current?.focus();
                }}
              >
                {t("Cancel")}
              </Button>
              <Button
                size="sm"
                variant="destructive"
                disabled={disabled || busy}
                onClick={() => void discard(confirm)}
              >
                {t("Discard")}
              </Button>
            </div>
          </div>
        ) : ordered.length > 1 ? (
          <div className="border-t border-border p-1">
            <Button
              size="sm"
              variant="ghost"
              className="w-full justify-start text-danger"
              disabled={disabled || busy}
              onClick={() => setConfirm(ordered)}
            >
              {t("Discard all drafts")}
            </Button>
          </div>
        ) : null}
      </div>
    </Popover>
  );
}
