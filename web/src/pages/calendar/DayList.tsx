import { ChevronRight, Moon } from "lucide-react";
import { getLocale, t } from "../../i18n";
import { Badges, EntryArt, StateChip, ViewerStack, entryLabel, wideArt } from "./parts";
import { entrySubtitle, stateOn, type CalendarEntry, type CalendarViewer } from "./model";

/** One day's releases in the calendar drawer. */
export function DayList({
  entries,
  today,
  viewers,
  onOpen,
}: {
  entries: CalendarEntry[];
  today: string;
  viewers: Map<number, CalendarViewer>;
  onOpen: (e: CalendarEntry) => void;
}) {
  if (entries.length === 0) {
    return (
      <p className="flex items-center gap-2 px-3 py-4 text-sm text-fg-muted">
        <Moon size={14} aria-hidden /> {t("Nothing scheduled")}
      </p>
    );
  }

  // The calendar groups releases by their published UTC date.
  const timeFormat = new Intl.DateTimeFormat(getLocale(), {
    hour: "numeric",
    minute: "2-digit",
    timeZone: "UTC",
    timeZoneName: "short",
  });

  return (
    <ul className="w-full space-y-3">
      {entries.map((e) => {
        const state = stateOn(e, today);
        const landscape = Boolean(wideArt(e));
        const airTime = e.airAt ? timeFormat.format(new Date(e.airAt)) : undefined;
        return (
          <li key={e.id}>
            <button
              type="button"
              onClick={() => onOpen(e)}
              aria-label={[entryLabel(e, state), airTime].filter(Boolean).join(", ")}
              className="group flex w-full cursor-pointer items-center gap-3 rounded-xl border border-border bg-bg-subtle p-3 text-left transition-colors hover:border-border-strong hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring sm:gap-4 sm:p-4"
            >
              <EntryArt
                entry={e}
                variant={landscape ? "wide" : "poster"}
                className={
                  landscape
                    ? "aspect-[4/3] w-24 shrink-0 rounded-lg sm:aspect-video sm:w-44"
                    : "aspect-[2/3] w-[4.5rem] shrink-0 rounded-lg sm:w-[5.5rem]"
                }
              />
              <span className="min-w-0 flex-1">
                <span className="block text-base leading-tight font-semibold tracking-tight text-fg [overflow-wrap:anywhere] sm:text-xl">
                  {e.title}
                </span>
                <span className="mt-1 block text-xs text-fg-muted [overflow-wrap:anywhere] sm:text-sm">
                  {entrySubtitle(e)}
                </span>
                {airTime ? (
                  <time dateTime={e.airAt} className="mt-0.5 block text-xs text-fg-muted">
                    {airTime}
                  </time>
                ) : null}
                <span className="mt-2 flex flex-wrap items-center gap-x-2 gap-y-1.5">
                  <StateChip state={state} />
                  <Badges entry={e} />
                  <ViewerStack entry={e} viewers={viewers} size={22} max={3} />
                </span>
              </span>
              <ChevronRight
                size={16}
                aria-hidden
                className="shrink-0 text-fg-subtle group-hover:text-fg group-focus-visible:text-fg"
              />
            </button>
          </li>
        );
      })}
    </ul>
  );
}
