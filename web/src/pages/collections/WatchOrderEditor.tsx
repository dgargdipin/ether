import { Button, SearchSelect } from "@braedonsaunders/appkit-ui";
import { ChevronRight, Plus } from "lucide-react";
import { useState } from "react";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { TitleSearch } from "../../components/pickers";
import { titleSubtitle } from "../../components/Poster";
import { arrayMove, DragHandle, SortableList } from "../../components/Sortable";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { useTitle } from "../../lib/titles";
import { shortCode, titleScheduleApi } from "../libraries/browser/titleSchedule";

export function WatchOrderEditor({
  keys,
  onChange,
}: {
  keys: string[];
  onChange: (keys: string[]) => void;
}) {
  const [adding, setAdding] = useState(false);
  const [type, setType] = useState("movie");
  const [show, setShow] = useState<TitleCard>();
  const [selected, setSelected] = useState<string>();
  const [known, setKnown] = useState<Record<string, TitleCard>>({});
  const add = (card: TitleCard) => {
    if (keys.includes(card.key)) return;
    setKnown((previous) => ({ ...previous, [card.key]: card }));
    onChange([...keys, card.key]);
    setAdding(false);
    setShow(undefined);
  };
  const selectedIndex = selected ? keys.indexOf(selected) : -1;
  return (
    <div className="mx-auto w-full max-w-3xl space-y-3" id="sources-section">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-sm font-semibold">{t("Watch order")}</h2>
        <Button variant="outline" onClick={() => setAdding(true)}>
          <Plus size={16} /> {t("Add")}
        </Button>
      </div>
      <SortableList
        items={keys}
        getId={(key) => key}
        onReorder={onChange}
        className="space-y-1.5"
        renderItem={(key, handle) => (
          <WatchOrderRow
            itemKey={key}
            hint={known[key]}
            handle={handle}
            onOpen={() => setSelected(key)}
          />
        )}
      />
      {adding ? (
        <Drawer
          open
          title={show?.title ?? t("Add")}
          onClose={() => {
            setAdding(false);
            setShow(undefined);
          }}
        >
          {show ? (
            <EpisodePicker
              show={show}
              picked={keys}
              onPick={add}
              onBack={() => setShow(undefined)}
            />
          ) : (
            <TitleSearch
              key={type}
              type={type}
              excludeKeys={new Set(keys)}
              action={type === "show" ? "open" : "add"}
              onPick={(card) => (card.type === "show" ? setShow(card) : add(card))}
              searchAction={
                <SearchSelect
                  {...searchSelectLabels()}
                  aria-label={t("Type")}
                  value={type}
                  onChange={(value) => setType(value)}
                  options={[
                    { value: "movie", label: t("Movies") },
                    { value: "show", label: t("TV shows") },
                  ]}
                />
              }
            />
          )}
        </Drawer>
      ) : null}
      {selected && selectedIndex >= 0 ? (
        <WatchOrderItemDrawer
          itemKey={selected}
          hint={known[selected]}
          onClose={() => setSelected(undefined)}
          onUp={
            selectedIndex > 0
              ? () => onChange(arrayMove(keys, selectedIndex, selectedIndex - 1))
              : undefined
          }
          onDown={
            selectedIndex + 1 < keys.length
              ? () => onChange(arrayMove(keys, selectedIndex, selectedIndex + 1))
              : undefined
          }
          onRemove={() => {
            onChange(keys.filter((key) => key !== selected));
            setSelected(undefined);
          }}
        />
      ) : null}
    </div>
  );
}

function EpisodePicker({
  show,
  picked,
  onPick,
  onBack,
}: {
  show: TitleCard;
  picked: string[];
  onPick: (card: TitleCard) => void;
  onBack: () => void;
}) {
  const schedule = useAsync((signal) => titleScheduleApi.show(show.key, signal), [show.key]);
  const [season, setSeason] = useState("");
  const seasons = schedule.data?.seasons ?? [];
  const active = season || (seasons[0] ? String(seasons[0].season) : "");
  const episodes = useAsync(
    (signal) =>
      active === ""
        ? Promise.resolve([])
        : titleScheduleApi.season(show.key, Number(active), signal),
    [show.key, active],
  );
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="ghost" onClick={onBack}>
          {t("Back")}
        </Button>
        {seasons.length ? (
          <SearchSelect
            {...searchSelectLabels()}
            aria-label={t("Choose a season")}
            value={active}
            onChange={setSeason}
            options={seasons.map((item) => ({ value: String(item.season), label: item.title }))}
          />
        ) : null}
      </div>
      {schedule.error ? (
        <ErrorPanel error={schedule.error} onRetry={schedule.reload} />
      ) : episodes.error ? (
        <ErrorPanel error={episodes.error} onRetry={episodes.reload} />
      ) : schedule.loading || episodes.loading ? (
        <LoadingRows />
      ) : episodes.data?.length ? (
        <ul className="space-y-1.5">
          {episodes.data
            .filter((item) => String(item.season) === active)
            .map((item) => (
              <li key={item.key}>
                <Button
                  variant="ghost"
                  className="h-auto w-full justify-between gap-2 py-2 text-left whitespace-normal max-md:min-h-10"
                  disabled={picked.includes(item.key)}
                  onClick={() =>
                    onPick({
                      key: item.key,
                      type: "episode",
                      title: item.title,
                      showTitle: show.title,
                      poster: item.still ?? show.poster,
                      season: item.season,
                      episode: item.episode,
                    })
                  }
                >
                  <span>
                    {shortCode(item)} · {item.title}
                  </span>
                  <Plus size={15} />
                </Button>
              </li>
            ))}
        </ul>
      ) : (
        <p>{t("No episodes")}</p>
      )}
    </div>
  );
}

function WatchOrderRow({
  itemKey,
  hint,
  handle,
  onOpen,
}: {
  itemKey: string;
  hint?: TitleCard;
  handle: Parameters<typeof DragHandle>[0]["handle"];
  onOpen: () => void;
}) {
  const loaded = useTitle(hint ? undefined : itemKey);
  const card = hint ?? loaded;
  const name = card?.title ?? t("Title {id}", { id: itemKey });
  return (
    <div className="flex items-center gap-2 rounded-md border border-border bg-surface px-2">
      <DragHandle handle={handle} label={t("Reorder {name}", { name })} />
      <button
        type="button"
        onClick={onOpen}
        className="flex min-w-0 flex-1 items-center gap-3 rounded-md p-2 text-left hover:bg-surface-hover"
      >
        <Artwork src={card?.poster} alt="" className="h-11 w-8 shrink-0 rounded" />
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-medium">{name}</span>
          {card ? (
            <span className="block truncate text-xs text-fg-muted">
              {titleSubtitle(card) || t("Movie")}
            </span>
          ) : null}
        </span>
        <ChevronRight className="shrink-0 text-fg-muted" size={16} />
      </button>
    </div>
  );
}

function WatchOrderItemDrawer({
  itemKey,
  hint,
  onClose,
  onUp,
  onDown,
  onRemove,
}: {
  itemKey: string;
  hint?: TitleCard;
  onClose: () => void;
  onUp?: () => void;
  onDown?: () => void;
  onRemove: () => void;
}) {
  const loaded = useTitle(hint ? undefined : itemKey);
  const card = hint ?? loaded;
  return (
    <Drawer open title={card?.title ?? t("Title {id}", { id: itemKey })} onClose={onClose}>
      <div className="flex flex-wrap gap-2">
        <Button variant="outline" onClick={onUp} disabled={!onUp}>
          {t("Move up")}
        </Button>
        <Button variant="outline" onClick={onDown} disabled={!onDown}>
          {t("Move down")}
        </Button>
        <Button variant="outline" onClick={onRemove}>
          {t("Remove")}
        </Button>
      </div>
    </Drawer>
  );
}
