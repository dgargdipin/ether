// In rotation: the page's rows that aren't showing right now, and why. A row
// is on the page (showing, or waiting here) or it's removed: Ether adds no
// rows of its own. A page that still lets Ether add its own rows gets a one-time
// choice to move over to rows it lists.
import { Button } from "@braedonsaunders/appkit-ui";
import { RefreshCw, SlidersHorizontal, Sparkles } from "lucide-react";
import { t } from "../../i18n";
import type { NotShown } from "../../lib/pages";

export function RotationSection({
  curated,
  etherFills,
  canSwitch,
  waiting,
  onEditRow,
  onPreviewAs,
  onPreviewAt,
  previewAsLabel,
  previewAtLabel,
  busy = false,
  onUseDefaults,
  onKeepMine,
}: {
  curated: boolean;
  /** The page still lets Ether add rows of its own (its picks). */
  etherFills: boolean;
  /** Editing for everyone: the page itself can be switched over. */
  canSwitch: boolean;
  waiting: NotShown[];
  onEditRow: (rowId: string) => void;
  onPreviewAs: (viewer: number) => void;
  onPreviewAt: (at: string) => void;
  previewAsLabel: (viewer: number) => string;
  previewAtLabel: (at: string) => string;
  /** The default rows are loading: the switch-over waits for them. */
  busy?: boolean;
  onUseDefaults: () => void;
  onKeepMine: () => void;
}) {
  return (
    <section className="space-y-3 rounded-xl border border-border p-4">
      <header className="flex items-start gap-2">
        <RefreshCw size={15} className="mt-1 text-primary" />
        <div>
          <h3 className="text-base font-semibold text-fg">{t("In rotation")}</h3>
          <p className="text-xs text-fg-muted">
            {curated
              ? t("Rows on this page that aren't showing right now, and why.")
              : t(
                  "Auto rows Ether isn't showing right now, and why. Remove a row to take it off the page; add rows with +.",
                )}
          </p>
        </div>
      </header>

      {etherFills && !curated ? (
        <div className="rounded-lg border border-primary/40 bg-primary/5 p-3">
          <div className="flex items-start gap-2">
            <Sparkles size={15} className="mt-0.5 text-primary" />
            <div className="flex-1 space-y-1">
              <div className="font-medium text-fg">
                {t("Ether still adds rows of its own to this page")}
              </div>
              <p className="text-xs text-fg-muted">
                {t(
                  "Those rows aren't listed anywhere. Switch over so every row is on the page: showing, or waiting here.",
                )}
              </p>
            </div>
          </div>
          {canSwitch ? (
            <div className="mt-3 flex flex-wrap gap-2">
              <Button size="sm" disabled={busy} onClick={onUseDefaults}>
                {t("Add the default rows")}
              </Button>
              <Button size="sm" variant="ghost" disabled={busy} onClick={onKeepMine}>
                {t("Keep only my rows")}
              </Button>
            </div>
          ) : (
            <p className="mt-2 text-xs text-fg-muted">
              {t("Edit for Everyone to switch this page over.")}
            </p>
          )}
        </div>
      ) : null}

      {waiting.length ? (
        <div className="space-y-0.5">
          {waiting.map((n, i) => (
            <div
              key={`${n.row ?? n.title}-${i}`}
              className="flex flex-wrap items-center gap-2 rounded-lg px-2 py-1.5 hover:bg-surface"
            >
              {n.row ? (
                <button
                  type="button"
                  className="font-medium text-fg hover:underline"
                  onClick={() => onEditRow(n.row!)}
                >
                  {n.title}
                </button>
              ) : (
                <span className="font-medium text-fg">{n.title}</span>
              )}
              <span className="text-xs text-fg-muted">{n.reason}</span>
              <span className="ml-auto flex gap-1">
                {n.previewAs ? (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="h-7 px-2 text-xs"
                    onClick={() => onPreviewAs(n.previewAs!)}
                  >
                    {t("Preview as {viewer} ›", { viewer: previewAsLabel(n.previewAs) })}
                  </Button>
                ) : null}
                {n.previewAt ? (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="h-7 px-2 text-xs"
                    onClick={() => onPreviewAt(n.previewAt!)}
                  >
                    {t("Preview at {when} ›", { when: previewAtLabel(n.previewAt) })}
                  </Button>
                ) : null}
                {n.row ? (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="h-7 gap-1 px-2 text-xs"
                    onClick={() => onEditRow(n.row!)}
                    aria-label={t("Edit {row}", { row: n.title })}
                  >
                    <SlidersHorizontal size={13} /> {t("Edit")}
                  </Button>
                ) : null}
              </span>
            </div>
          ))}
        </div>
      ) : (
        <p className="px-2 text-sm text-fg-muted">
          {t("Every row of this page is showing right now.")}
        </p>
      )}
    </section>
  );
}
