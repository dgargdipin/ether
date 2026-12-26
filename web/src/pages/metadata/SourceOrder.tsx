import { ChevronRight } from "lucide-react";
import { Link } from "react-router-dom";
import { DragHandle, SortableList } from "../../components/Sortable";
import { t } from "../../i18n";

export type SourceChoice = { id: string; label: string; setup?: string; mark?: string };

export function SourceOrder({
  label,
  sources,
  order,
  onChange,
  disabled,
  keepOne,
}: {
  label: string;
  sources: SourceChoice[];
  order: string[];
  onChange: (order: string[]) => void;
  disabled?: boolean;
  keepOne?: boolean;
}) {
  const byId = new Map(sources.map((source) => [source.id, source]));
  const activeIds = order.filter((id) => byId.has(id) && !byId.get(id)?.setup);
  const activeItems = activeIds.map((id) => byId.get(id)!);
  const inactiveConfigured = sources.filter(
    (source) => !source.setup && !activeIds.includes(source.id),
  );
  const setupItems = sources.filter((source) => Boolean(source.setup));
  const canReorderActive = !disabled && activeItems.length > 1;
  const hasConfiguredRows = activeItems.length > 0 || inactiveConfigured.length > 0;

  const toggle = (id: string, isActive: boolean) => {
    onChange(isActive ? order.filter((source) => source !== id) : [...order, id]);
  };

  const renderMark = (name: string, mark?: string) =>
    mark && mark !== name ? (
      <span
        aria-hidden
        className="shrink-0 rounded border border-border/70 bg-bg-subtle px-1.5 py-0.5 text-[10px] font-semibold leading-none tracking-wide text-fg-muted"
      >
        {mark}
      </span>
    ) : null;

  return (
    <div role="group" aria-label={label} className="w-full min-w-0">
      {hasConfiguredRows || setupItems.length > 0 ? (
        <div className="w-full min-w-0 overflow-hidden rounded-lg border border-border bg-surface/60">
          {activeItems.length > 0 ? (
            <SortableList
              items={activeItems}
              getId={(item) => item.id}
              canDrag={() => canReorderActive}
              onReorder={(next) => {
                const nextIds = next.map((item) => item.id);
                const preserved = order.filter((id) => !activeIds.includes(id));
                onChange([...nextIds, ...preserved]);
              }}
              className="divide-y divide-border"
              renderItem={({ id, label: name, mark }, handle) => (
                <div className="flex min-h-9 w-full min-w-0 items-center gap-2 px-2 py-1.5">
                  <DragHandle
                    handle={handle}
                    label={t("Reorder {source}", { source: name })}
                    className={
                      canReorderActive
                        ? "-ml-0.5 h-6 w-5 shrink-0"
                        : "-ml-0.5 h-6 w-5 shrink-0 cursor-default opacity-35 hover:bg-transparent hover:text-fg-subtle"
                    }
                  />
                  <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2">
                    <input
                      type="checkbox"
                      className="size-3.5 shrink-0 accent-primary"
                      checked
                      disabled={disabled || (keepOne && activeItems.length === 1)}
                      onChange={() => toggle(id, true)}
                    />
                    <span className="min-w-0 flex-1 text-xs font-medium leading-snug text-fg">
                      {name}
                    </span>
                  </label>
                  {renderMark(name, mark)}
                </div>
              )}
            />
          ) : null}

          {inactiveConfigured.length > 0 ? (
            <ul
              className={
                activeItems.length > 0
                  ? "divide-y divide-border border-t border-border bg-bg-subtle/35"
                  : "divide-y divide-border"
              }
            >
              {inactiveConfigured.map(({ id, label: name, mark }) => (
                <li
                  key={id}
                  className="flex min-h-9 w-full min-w-0 items-center justify-between gap-2 px-2 py-1.5"
                >
                  {activeItems.length > 0 ? (
                    <span aria-hidden className="-ml-0.5 h-6 w-5 shrink-0" />
                  ) : null}
                  <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2">
                    <input
                      type="checkbox"
                      className="size-3.5 shrink-0 accent-primary"
                      checked={false}
                      disabled={disabled}
                      onChange={() => toggle(id, false)}
                    />
                    <span className="min-w-0 flex-1 text-xs leading-snug text-fg-muted">
                      {name}
                    </span>
                  </label>
                  {renderMark(name, mark)}
                </li>
              ))}
            </ul>
          ) : null}

          {setupItems.length > 0 ? (
            <div className={hasConfiguredRows ? "border-t border-border" : undefined}>
              <p className="bg-bg-subtle/40 px-2.5 py-1 text-[10px] font-medium uppercase tracking-wider text-fg-muted">
                {t("Not configured")}
              </p>
              <ul className="divide-y divide-border border-t border-border">
                {setupItems.map(({ id, label: name, setup }) => (
                  <li key={id} className="w-full min-w-0">
                    <Link
                      to={setup!}
                      aria-label={t("Set up {source}", { source: name })}
                      className="flex min-h-9 w-full min-w-0 items-center justify-between gap-2 px-2.5 py-1.5 text-xs leading-snug text-fg-muted transition-colors hover:bg-surface-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-primary"
                    >
                      <span className="min-w-0 flex-1">{name}</span>
                      <ChevronRight size={13} aria-hidden className="shrink-0 text-fg-subtle" />
                    </Link>
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}
