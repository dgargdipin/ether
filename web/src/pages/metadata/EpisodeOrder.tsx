import {
  Badge,
  Button,
  EmptyState,
  Input,
  Select,
  Spinner,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { Pencil, RotateCcw, Search, Tv } from "lucide-react";
import { useEffect, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { Field } from "../../components/fields";
import { PagedTable } from "../../components/PagedTable";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { getLocale, localized, t, tn } from "../../i18n";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { api, apiFetch, errorMessage } from "../../lib/api";
import type { ShowOrderCard } from "../../lib/contract";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import {
  builtinMetadataSources,
  metadataSources,
  type EpisodeOrder,
  type EpisodeOrderDetails,
  type EpisodeOrderProvenance,
  type MetadataSource,
} from "../../lib/metadataSources";
import type { EtherUser } from "../../lib/types";
import { episodeOrderReason, orderLabel } from "../libraries/browser/TitleEpisodeOrder";
import { TitleInspector } from "../libraries/browser/TitleInspector";
import { MetadataWorkspace } from "./MetadataWorkspace";

type Group = {
  id: string;
  name: string;
  type: number;
  description: string;
  episode_count: number;
  group_count: number;
};
type Preference = { groupId: string; specials: string; inherited?: boolean };
type ReleasePreference = { mode: "automatic" | "tmdb" | "group"; groupId: string };
type Episode = {
  key: string;
  title: string;
  canonicalSeason: number;
  canonicalEpisode: number;
  group: string;
  index: number;
};
const KIND: Record<number, string> = localized(() => ({
  1: t("Original air date"),
  2: t("Absolute"),
  3: t("DVD"),
  4: t("Digital"),
  5: t("Story arc"),
  6: t("Production"),
  7: t("TV"),
}));
type OrderFilter = "all" | "default" | "custom";
const orderFilters = localized(() => [
  { value: "all" as const, label: t("All") },
  { value: "default" as const, label: t("Uses default") },
  { value: "custom" as const, label: t("Custom") },
]);
const viewerLabel = (u: EtherUser) => u.title || u.username;

function sourceNameFor(sourceId: string, sources?: MetadataSource[]) {
  if (sourceId === "tmdb" || sourceId === "tvdb") {
    return builtinMetadataSources[sourceId].name;
  }
  return sources?.find((entry) => entry.id === sourceId)?.name;
}

function sourceLabel(order: EpisodeOrder, sources?: MetadataSource[]) {
  return sourceNameFor(order.source, sources) ?? order.label ?? order.source;
}

function libraryReason(details: EpisodeOrderProvenance, sources?: MetadataSource[]) {
  const order = orderLabel(details.libraryDefault, sources);
  if (!order) return t("No source configured");
  return details.libraryName
    ? t("{order}, from the {library} library", { order, library: details.libraryName })
    : t("Library default ({source})", { source: order });
}

function orderKey(order: EpisodeOrder | null | undefined) {
  return order ? JSON.stringify([order.source, order.kind]) : "";
}

function differsFromDefault(order: EpisodeOrderProvenance | undefined): boolean {
  if (!order) return false;
  return (
    orderKey(order.effective) !== orderKey(order.libraryDefault) ||
    Boolean(order.override && orderKey(order.override) !== orderKey(order.libraryDefault))
  );
}

/** Find a show, then edit its episode order (a record) in a single drawer. */
export function EpisodeOrders() {
  const sources = useAsync(metadataSources, []);
  const tmdbAvailable = sources.data?.some((source) => source.id === "tmdb" && source.configured);
  const [params, setParams] = useSearchParams();
  const titleKey = params.get("title");
  const [filter, setFilter] = useState<OrderFilter>("all");
  const [query, setQuery] = useState("");
  const [submitted, setSubmitted] = useState("");
  const [show, setShow] = useState<ShowOrderCard | null>(null);
  const [busy, setBusy] = useState(false);

  const results = useAsync(
    async (signal) => {
      const searchParams = new URLSearchParams({
        q: submitted,
        type: "show",
        limit: "15",
        episodeOrder: "1",
      });
      const response = await apiFetch<{ items: ShowOrderCard[] | null }>(
        `/catalog/search?${searchParams}`,
        { method: "POST", signal },
      );
      return response.items ?? [];
    },
    [],
    submitted,
  );

  const rows = (results.data ?? []).filter((item) => {
    if (filter === "all") return true;
    if (!item.episodeOrder) return false;
    return differsFromDefault(item.episodeOrder) === (filter === "custom");
  });

  const resetShowOrder = async (item: ShowOrderCard) => {
    setBusy(true);
    try {
      await apiFetch(`/catalog/title/${encodeURIComponent(item.key)}/episode-order`, {
        method: "PUT",
        body: JSON.stringify({ order: null }),
      });
      toast.success(t("Episode order saved"));
      await results.reload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const showPath = (key: string | null) => {
    const next = new URLSearchParams(params);
    if (key) next.set("title", key);
    else next.delete("title");
    return next;
  };

  const rowMenuItems = (item: ShowOrderCard): ContextMenuEntry[] => {
    const items: ContextMenuEntry[] = [
      {
        key: "edit",
        label: t("Edit"),
        icon: Pencil,
        onSelect: () => setShow(item),
      },
      {
        key: "details",
        label: t("Title details"),
        icon: Tv,
        onSelect: () => setParams(showPath(item.key), { preventScrollReset: true }),
      },
    ];
    if (item.episodeOrder?.override) {
      items.push(
        { key: "sep", separator: true },
        {
          key: "reset",
          label: t("Reset to default"),
          icon: RotateCcw,
          disabled: busy,
          onSelect: () => void resetShowOrder(item),
        },
      );
    }
    return items;
  };

  return (
    <>
      <MetadataWorkspace
        list
        aside={null}
        main={
          <>
            <div className="flex flex-wrap items-center gap-2">
              <form
                role="search"
                className="flex flex-wrap items-center gap-2"
                onSubmit={(event) => {
                  event.preventDefault();
                  setSubmitted(query.trim());
                }}
              >
                <Input
                  type="search"
                  className="w-full sm:w-80"
                  aria-label={t("Find a show")}
                  value={query}
                  onChange={(event) => {
                    const value = event.currentTarget.value;
                    setQuery(value);
                    if (!value.trim()) setSubmitted("");
                  }}
                  placeholder={t("Find a show")}
                />
                <Button type="submit" variant="outline">
                  <Search size={14} aria-hidden /> {t("Search")}
                </Button>
              </form>
              <ToolbarPicker<OrderFilter>
                ariaLabel={t("Filter")}
                value={filter}
                options={orderFilters}
                onChange={setFilter}
              />
            </div>
            {results.error ? (
              <ErrorPanel error={results.error} onRetry={() => void results.reload()} />
            ) : results.loading ? (
              <Spinner label={t("Loading…")} />
            ) : (
              <PagedTable<ShowOrderCard>
                rows={rows}
                rowKey={(item) => item.key}
                pageSize={15}
                labels={pagedTableLabels()}
                onRowClick={(item) => setShow(item)}
                rowClassName={() => "cursor-pointer"}
                empty={
                  <EmptyState
                    icon={<Tv />}
                    title={
                      filter !== "all"
                        ? t("Nothing matches")
                        : submitted
                          ? t("No shows match “{query}”.", { query: submitted })
                          : t("No results")
                    }
                  />
                }
                columns={[
                  {
                    key: "show",
                    header: t("Show"),
                    mobileRole: "primary",
                    cell: (item) => (
                      <div className="flex min-w-0 items-center gap-3">
                        <Artwork
                          src={item.poster}
                          alt=""
                          title={item.title}
                          className="aspect-[2/3] w-8 shrink-0 rounded"
                        />
                        <div className="min-w-0">
                          <button
                            type="button"
                            className="block max-w-full break-words text-left font-medium text-fg hover:underline focus-visible:outline-none focus-visible:underline"
                            onClick={(event) => {
                              event.stopPropagation();
                              setShow(item);
                            }}
                          >
                            {item.title}
                          </button>
                          {item.year ? (
                            <span className="block text-xs text-fg-muted">{item.year}</span>
                          ) : null}
                        </div>
                      </div>
                    ),
                  },
                  {
                    key: "order",
                    header: t("Episode order"),
                    cell: ({ episodeOrder: order }) => {
                      if (!order) return <span className="text-fg-muted">—</span>;
                      const custom = differsFromDefault(order);
                      return (
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="text-fg">
                            {orderLabel(order.effective, sources.data ?? undefined) ||
                              t("No source configured")}
                          </span>
                          {custom ? <Badge variant="info">{t("Custom")}</Badge> : null}
                        </div>
                      );
                    },
                  },
                  {
                    key: "actions",
                    header: <span className="sr-only">{t("Actions")}</span>,
                    align: "right",
                    cell: (item) => (
                      <div
                        className="flex justify-end"
                        onClick={(event) => event.stopPropagation()}
                        onKeyDown={(event) => event.stopPropagation()}
                      >
                        <ActionMenu
                          label={t("More actions for {name}", { name: item.title })}
                          disabled={busy}
                          items={rowMenuItems(item)}
                        />
                      </div>
                    ),
                  },
                ]}
              />
            )}
          </>
        }
      />
      {show ? (
        <ShowOrderDrawer
          key={show.key}
          show={show}
          tmdbAvailable={Boolean(tmdbAvailable)}
          sources={sources.data ?? undefined}
          onClose={() => setShow(null)}
          onOrderChanged={() => void results.reload()}
        />
      ) : null}
      {titleKey ? (
        <TitleInspector
          key={titleKey}
          titleKey={titleKey}
          onClose={() => setParams(showPath(null))}
          onMatch={(key) => setParams(showPath(key))}
          onEpisodeOrderSaved={() => void results.reload()}
        />
      ) : null}
    </>
  );
}

function ShowOrderDrawer({
  show,
  tmdbAvailable,
  sources,
  onClose,
  onOrderChanged,
}: {
  show: ShowOrderCard;
  tmdbAvailable: boolean;
  sources?: MetadataSource[];
  onClose: () => void;
  onOrderChanged: () => void;
}) {
  const key = show.key;
  const titleDetail = useAsync(() => api.title(key), [key]);
  const details =
    titleDetail.data && !titleDetail.data.manualType ? titleDetail.data.episodeOrder : undefined;
  const effectiveSource = details?.effective.source ?? show.episodeOrder?.effective.source;
  const tmdbMode = Boolean(tmdbAvailable && effectiveSource === "tmdb");

  const groups = useAsync(
    (signal) =>
      tmdbMode
        ? apiFetch<Group[]>(`/metadata/shows/${key}/groups`, { signal })
        : Promise.resolve([]),
    [key, tmdbMode],
  );
  const users = useAsync(() => (tmdbMode ? api.users() : Promise.resolve([])), [tmdbMode]);

  const releasePath = `/metadata/shows/${key}/release-numbering`;
  const releaseSaved = useAsync(
    (signal) =>
      tmdbMode ? apiFetch<ReleasePreference>(releasePath, { signal }) : Promise.resolve(null),
    [releasePath, tmdbMode],
  );
  const [releasePref, setReleasePref] = useState<ReleasePreference>({
    mode: "automatic",
    groupId: "",
  });
  const [releaseAdopted, setReleaseAdopted] = useState<ReleasePreference | null | undefined>(
    undefined,
  );
  if (releaseSaved.data && releaseSaved.data !== releaseAdopted) {
    setReleaseAdopted(releaseSaved.data);
    setReleasePref(releaseSaved.data);
  }

  const defaultPath = `/metadata/shows/${key}/users/0`;
  const defaultSaved = useAsync(
    (signal) => (tmdbMode ? apiFetch<Preference>(defaultPath, { signal }) : Promise.resolve(null)),
    [defaultPath, tmdbMode],
  );
  const [defaultPref, setDefaultPref] = useState<Preference>({ groupId: "", specials: "last" });
  const [defaultAdopted, setDefaultAdopted] = useState<Preference | null | undefined>(undefined);
  if (defaultSaved.data && defaultSaved.data !== defaultAdopted) {
    setDefaultAdopted(defaultSaved.data);
    setDefaultPref(defaultSaved.data);
  }
  const [defaultEpisodes, setDefaultEpisodes] = useState<Episode[]>([]);

  const [sourceSelection, setSourceSelection] = useState<string | null>(null);
  const [sourceError, setSourceError] = useState(false);
  const [busy, setBusy] = useState(false);
  const [viewer, setViewer] = useState<EtherUser | null>(null);
  // Bumped after any save so the override badges re-read.
  const [version, setVersion] = useState(0);
  useEffect(() => setViewer(null), [key]);

  const sourceCurrent = orderKey(details?.override);
  const sourceValue = sourceSelection ?? sourceCurrent;
  const sourceChosen = details?.options.find((option) => orderKey(option) === sourceValue);
  const sourceDirty = Boolean(details && sourceValue !== sourceCurrent);
  const sourceInvalid = Boolean(sourceValue && !sourceChosen);

  const releaseDirty = Boolean(
    tmdbMode &&
    releaseSaved.data &&
    (releasePref.mode !== releaseSaved.data.mode ||
      releasePref.groupId !== releaseSaved.data.groupId),
  );

  const perform = async (fn: () => Promise<void>) => {
    setBusy(true);
    try {
      await fn();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const previewDefault = () =>
    perform(async () => {
      setDefaultEpisodes(await apiFetch<Episode[]>(`${defaultPath}/preview`, { method: "POST" }));
    });

  const saveAll = () =>
    perform(async () => {
      setSourceError(false);
      let changed = false;

      if (details && sourceDirty && !sourceInvalid) {
        try {
          await apiFetch(`/catalog/title/${encodeURIComponent(key)}/episode-order`, {
            method: "PUT",
            body: JSON.stringify({
              order: sourceChosen ? { source: sourceChosen.source, kind: sourceChosen.kind } : null,
            }),
          });
          setSourceSelection(null);
          changed = true;
        } catch (err) {
          setSourceError(true);
          throw err;
        }
      }

      if (releaseDirty) {
        const nextRelease = await apiFetch<ReleasePreference>(releasePath, {
          method: "PUT",
          body: JSON.stringify(releasePref),
        });
        releaseSaved.setData(nextRelease);
        setReleaseAdopted(nextRelease);
        setReleasePref(nextRelease);
        changed = true;
      }

      if (tmdbMode && defaultSaved.data) {
        const nextDefault = await apiFetch<Preference>(defaultPath, {
          method: "PUT",
          body: JSON.stringify({ groupId: defaultPref.groupId, specials: defaultPref.specials }),
        });
        defaultSaved.setData(nextDefault);
        setDefaultAdopted(nextDefault);
        setDefaultPref(nextDefault);
        setDefaultEpisodes(await apiFetch<Episode[]>(`${defaultPath}/preview`, { method: "POST" }));
        setVersion((v) => v + 1);
        changed = true;
      }

      if (changed) {
        await titleDetail.reload();
        onOrderChanged();
        toast.success(t("Episode order saved"));
      }
    });

  const resetAll = () =>
    perform(async () => {
      setSourceError(false);
      if (details?.override) {
        await apiFetch(`/catalog/title/${encodeURIComponent(key)}/episode-order`, {
          method: "PUT",
          body: JSON.stringify({ order: null }),
        });
        setSourceSelection(null);
      }
      if (tmdbMode && defaultSaved.data) {
        const nextDefault = await apiFetch<Preference>(defaultPath, { method: "DELETE" });
        defaultSaved.setData(nextDefault);
        setDefaultAdopted(nextDefault);
        setDefaultPref(nextDefault);
        setDefaultEpisodes([]);
        setVersion((v) => v + 1);
      }
      await titleDetail.reload();
      onOrderChanged();
      toast.success(tmdbMode ? t("Default reset to aired order") : t("Episode order saved"));
    });

  const canSave = Boolean(
    !busy &&
    !sourceInvalid &&
    ((tmdbMode && Boolean(defaultSaved.data)) || (details && sourceDirty)),
  );
  const showReset = Boolean((tmdbMode && defaultSaved.data) || details?.override);
  const showFooter = Boolean(details || (tmdbMode && defaultSaved.data));

  return (
    <Drawer
      open
      onClose={onClose}
      title={show.title}
      size="lg"
      headerActions={
        tmdbMode && defaultSaved.data ? (
          <Button size="sm" variant="outline" disabled={busy} onClick={() => void previewDefault()}>
            {t("Preview saved order")}
          </Button>
        ) : undefined
      }
      footer={
        showFooter ? (
          <div className="flex w-full flex-wrap items-center justify-between gap-2">
            {showReset ? (
              <Button variant="ghost" disabled={busy} onClick={() => void resetAll()}>
                {tmdbMode ? t("Reset to aired order") : t("Reset to default")}
              </Button>
            ) : (
              <span />
            )}
            <Button disabled={!canSave} onClick={() => void saveAll()}>
              {t("Save episode order")}
            </Button>
          </div>
        ) : undefined
      }
    >
      <div className="space-y-6">
        {details ? (
          <SourceOrderSection
            details={details}
            sources={sources}
            value={sourceValue}
            disabled={busy}
            error={sourceError}
            onChange={setSourceSelection}
          />
        ) : !tmdbMode && titleDetail.loading && !titleDetail.data ? (
          <div className="py-10 text-center">
            <Spinner size={20} label={t("Loading episode orders")} />
          </div>
        ) : !tmdbMode && titleDetail.error ? (
          <ErrorPanel error={titleDetail.error} onRetry={() => void titleDetail.reload()} />
        ) : null}

        {tmdbMode ? (
          groups.error ? (
            <ErrorPanel error={groups.error} onRetry={() => void groups.reload()} />
          ) : groups.loading && !groups.data ? (
            <div className="py-10 text-center">
              <Spinner size={20} label={t("Loading episode orders")} />
            </div>
          ) : (
            <div className={details ? "space-y-6 border-t border-border pt-5" : "space-y-6"}>
              <section className="space-y-3" aria-label={t("Release numbering")}>
                <label htmlFor="release-numbering" className="block text-sm font-semibold text-fg">
                  {t("Release numbering")}
                </label>
                <p className="text-xs text-fg-muted">
                  {t("Release numbering is automatic and separate from display order.")}
                </p>
                {releaseSaved.error ? (
                  <ErrorPanel
                    error={releaseSaved.error}
                    onRetry={() => void releaseSaved.reload()}
                  />
                ) : (
                  <Select
                    sheetTitle={t("Release numbering")}
                    aria-label={t("Release numbering")}
                    id="release-numbering"
                    disabled={!releaseSaved.data || busy}
                    value={
                      releasePref.mode === "group"
                        ? `group:${releasePref.groupId}`
                        : releasePref.mode
                    }
                    onChange={(e) => {
                      const value = e.currentTarget.value;
                      setReleasePref(
                        value.startsWith("group:")
                          ? { mode: "group", groupId: value.slice(6) }
                          : { mode: value as "automatic" | "tmdb", groupId: "" },
                      );
                    }}
                  >
                    <option value="automatic">{t("Automatic")}</option>
                    <option value="tmdb">{t("TMDB as shown")}</option>
                    {(groups.data ?? []).map((g) => (
                      <option key={g.id} value={`group:${g.id}`}>
                        {g.name}
                      </option>
                    ))}
                  </Select>
                )}
              </section>

              <section
                className="space-y-4 border-t border-border pt-5"
                aria-label={t("Default order")}
              >
                <div>
                  <h3 className="text-sm font-semibold text-fg">{t("Default for every viewer")}</h3>
                </div>
                {defaultSaved.error ? (
                  <ErrorPanel
                    error={defaultSaved.error}
                    onRetry={() => void defaultSaved.reload()}
                  />
                ) : !defaultSaved.data ? (
                  <div className="py-6 text-center">
                    <Spinner size={18} label={t("Loading episode order")} />
                  </div>
                ) : (
                  <OrderFields
                    scope="order-default"
                    pref={defaultPref}
                    groups={groups.data ?? []}
                    episodes={defaultEpisodes}
                    disabled={busy}
                    onChange={setDefaultPref}
                  />
                )}
              </section>

              <section
                className="space-y-2 border-t border-border pt-5"
                aria-label={t("Viewer overrides")}
              >
                <div>
                  <h3 className="text-sm font-semibold text-fg">{t("Viewer overrides")}</h3>
                  <p className="text-xs text-fg-muted">
                    {t("Give one viewer a different order for this show.")}
                  </p>
                </div>
                {users.error ? (
                  <ErrorPanel error={users.error} />
                ) : !users.data ? (
                  <Spinner size={16} label={t("Loading viewers")} />
                ) : (
                  <ul className="divide-y divide-border overflow-hidden rounded-lg border border-border">
                    {users.data.map((u) => (
                      <ViewerOverrideRow
                        key={u.id}
                        showKey={key}
                        user={u}
                        version={version}
                        onEdit={() => setViewer(u)}
                        onChanged={() => setVersion((v) => v + 1)}
                      />
                    ))}
                  </ul>
                )}
              </section>
            </div>
          )
        ) : !titleDetail.loading ? (
          <p className="text-xs text-fg-muted">
            {tmdbAvailable
              ? t("Viewer overrides apply to TMDB-ordered shows.")
              : t("TMDB episode groups need TMDB. Manage other orders from the show’s details.")}
          </p>
        ) : null}
      </div>

      {viewer ? (
        <ViewerOrderDrawer
          key={`${key}-${viewer.id}`}
          show={show}
          viewer={viewer}
          groups={groups.data ?? []}
          onClose={() => setViewer(null)}
          onChanged={() => setVersion((v) => v + 1)}
        />
      ) : null}
    </Drawer>
  );
}

function ViewerOrderDrawer({
  show,
  viewer,
  groups,
  onClose,
  onChanged,
}: {
  show: ShowOrderCard;
  viewer: EtherUser;
  groups: Group[];
  onClose: () => void;
  onChanged: () => void;
}) {
  const path = `/metadata/shows/${show.key}/users/${viewer.id}`;
  const saved = useAsync((signal) => apiFetch<Preference>(path, { signal }), [path]);
  const [pref, setPref] = useState<Preference>({ groupId: "", specials: "last" });
  const [episodes, setEpisodes] = useState<Episode[]>([]);
  const [busy, setBusy] = useState(false);
  const [adopted, setAdopted] = useState<typeof saved.data>(undefined);
  if (saved.data && saved.data !== adopted) {
    setAdopted(saved.data);
    setPref(saved.data);
  }
  const inherited = Boolean(saved.data?.inherited);

  const perform = async (fn: () => Promise<void>) => {
    setBusy(true);
    try {
      await fn();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("{show} for {viewer}", {
        show: show.title,
        viewer: viewerLabel(viewer),
      })}
      size="lg"
      headerActions={
        saved.data ? (
          <Button
            size="sm"
            variant="outline"
            disabled={busy}
            onClick={() =>
              void perform(async () =>
                setEpisodes(await apiFetch<Episode[]>(`${path}/preview`, { method: "POST" })),
              )
            }
          >
            {t("Preview saved order")}
          </Button>
        ) : undefined
      }
      footer={
        saved.data ? (
          <div className="flex w-full flex-wrap items-center justify-between gap-2">
            {!inherited ? (
              <Button
                variant="ghost"
                disabled={busy}
                onClick={() =>
                  void perform(async () => {
                    const next = await apiFetch<Preference>(path, { method: "DELETE" });
                    saved.setData(next);
                    setAdopted(next);
                    setPref(next);
                    setEpisodes([]);
                    onChanged();
                    toast.success(t("Uses the default again"));
                  })
                }
              >
                {t("Use default")}
              </Button>
            ) : (
              <span />
            )}
            <Button
              disabled={busy}
              onClick={() =>
                void perform(async () => {
                  const next = await apiFetch<Preference>(path, {
                    method: "PUT",
                    body: JSON.stringify({ groupId: pref.groupId, specials: pref.specials }),
                  });
                  saved.setData(next);
                  setAdopted(next);
                  setPref(next);
                  setEpisodes(await apiFetch<Episode[]>(`${path}/preview`, { method: "POST" }));
                  onChanged();
                  toast.success(t("Episode order saved"));
                })
              }
            >
              {t("Save episode order")}
            </Button>
          </div>
        ) : undefined
      }
    >
      {saved.error ? (
        <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />
      ) : !saved.data ? (
        <div className="py-6 text-center">
          <Spinner size={18} label={t("Loading episode order")} />
        </div>
      ) : (
        <div className="space-y-4">
          {inherited ? (
            <p className="text-sm text-fg-muted">
              {t("This viewer uses the default order. Saving makes a custom order for them.")}
            </p>
          ) : null}
          <OrderFields
            scope={`order-${viewer.id}`}
            pref={pref}
            groups={groups}
            episodes={episodes}
            disabled={busy}
            onChange={setPref}
          />
        </div>
      )}
    </Drawer>
  );
}

function SourceOrderSection({
  details,
  sources,
  value,
  disabled,
  error,
  onChange,
}: {
  details: EpisodeOrderDetails;
  sources?: MetadataSource[];
  value: string;
  disabled: boolean;
  error: boolean;
  onChange: (value: string) => void;
}) {
  const current = orderKey(details.override);
  const defaultSource = sourceLabel(details.libraryDefault, sources);
  const reason = episodeOrderReason(details, sources);
  const gap = details.gap && details.gap.count > 0 ? details.gap : null;

  return (
    <section className="space-y-3" aria-label={t("Source order")}>
      <div>
        <h3 className="text-sm font-semibold text-fg">{t("Source order")}</h3>
        <p className="text-xs text-fg-muted">{reason}</p>
      </div>
      {gap ? (
        <p className="rounded-lg border border-border bg-surface px-3 py-2 text-xs text-fg-muted">
          {t("{source} lists more episodes ({count}). Use this order for this show?", {
            source: sourceLabel(gap.order, sources),
            count: new Intl.NumberFormat(getLocale()).format(gap.count),
          })}
        </p>
      ) : null}
      <Field
        label={t("Episode order")}
        htmlFor="source-episode-order"
        hint={details.override ? libraryReason(details, sources) : undefined}
      >
        <Select
          id="source-episode-order"
          searchable={false}
          sheetTitle={t("Episode order")}
          aria-label={t("Episode order")}
          value={value}
          disabled={disabled}
          onChange={(event) => onChange(event.currentTarget.value)}
        >
          <option value="">
            {defaultSource
              ? t("Library default ({source})", { source: defaultSource })
              : t("No source configured")}
          </option>
          {details.override && !details.options.some((option) => orderKey(option) === current) ? (
            <option value={current} disabled>
              {t("{source} (unavailable)", { source: orderLabel(details.override, sources) })}
            </option>
          ) : null}
          {details.options.map((option) => (
            <option key={orderKey(option)} value={orderKey(option)}>
              {orderLabel(option, sources)}
            </option>
          ))}
        </Select>
      </Field>
      {error ? (
        <p role="alert" className="text-xs text-danger">
          {t("Could not save the episode order")}
        </p>
      ) : null}
    </section>
  );
}

function ViewerOverrideRow({
  showKey,
  user,
  version,
  onEdit,
  onChanged,
}: {
  showKey: string;
  user: EtherUser;
  version: number;
  onEdit: () => void;
  onChanged: () => void;
}) {
  const path = `/metadata/shows/${showKey}/users/${user.id}`;
  const pref = useAsync((signal) => apiFetch<Preference>(path, { signal }), [path, version]);
  const [busy, setBusy] = useState(false);
  const custom = pref.data ? !pref.data.inherited : null;
  const name = viewerLabel(user);

  const resetViewer = async () => {
    setBusy(true);
    try {
      pref.setData(await apiFetch<Preference>(path, { method: "DELETE" }));
      onChanged();
      toast.success(t("Uses the default again"));
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const items: ContextMenuEntry[] = [
    {
      key: "edit",
      label: t("Edit"),
      icon: Pencil,
      onSelect: onEdit,
    },
  ];
  if (custom) {
    items.push(
      { key: "sep", separator: true },
      {
        key: "reset",
        label: t("Use default"),
        icon: RotateCcw,
        disabled: busy,
        onSelect: () => void resetViewer(),
      },
    );
  }

  return (
    <li
      onClick={onEdit}
      className="flex cursor-pointer items-center justify-between gap-3 px-3 py-2 transition-colors hover:bg-surface-hover max-sm:flex-wrap"
    >
      <button
        type="button"
        className="min-w-0 truncate text-left text-sm font-medium text-fg hover:underline focus-visible:outline-none focus-visible:underline"
        onClick={(event) => {
          event.stopPropagation();
          onEdit();
        }}
      >
        {name}
      </button>
      <span className="flex shrink-0 items-center gap-2">
        {custom === null ? null : custom ? (
          <Badge variant="info">{t("Custom for this viewer")}</Badge>
        ) : (
          <Badge variant="secondary">{t("Uses default")}</Badge>
        )}
        <span
          onClick={(event) => event.stopPropagation()}
          onKeyDown={(event) => event.stopPropagation()}
        >
          <ActionMenu
            label={t("More actions for {name}", { name })}
            disabled={busy}
            items={items}
          />
        </span>
      </span>
    </li>
  );
}

/** Shared TMDB episode-order fields and preview table (actions live in the drawer header/footer). */
function OrderFields({
  scope,
  pref,
  groups,
  episodes,
  disabled,
  onChange,
}: {
  scope: string;
  pref: Preference;
  groups: Group[];
  episodes: Episode[];
  disabled: boolean;
  onChange: (next: Preference) => void;
}) {
  const compact = useMediaQuery("(max-width: 767px)");
  const chosen = groups.find((g) => g.id === pref.groupId);
  return (
    <div className="space-y-4">
      <div className="space-y-1.5">
        <label htmlFor={`${scope}-group`} className="block text-sm font-medium text-fg">
          {t("Episode order")}
        </label>
        <Select
          sheetTitle={t("Episode order")}
          aria-label={t("Episode order")}
          id={`${scope}-group`}
          disabled={disabled}
          value={pref.groupId}
          onChange={(e) => onChange({ ...pref, groupId: e.currentTarget.value })}
        >
          <option value="">{t("TMDB aired order")}</option>
          {groups.map((g) => (
            <option key={g.id} value={g.id}>
              {tn(
                g.episode_count,
                "{name} · {kind} · {count} episode",
                "{name} · {kind} · {count} episodes",
                { name: g.name, kind: KIND[g.type] || t("Alternate") },
              )}
            </option>
          ))}
        </Select>
        {groups.length === 0 ? (
          <p className="text-xs text-fg-muted">
            {t("TMDB has no alternate episode orders for this show.")}
          </p>
        ) : chosen?.description ? (
          <p className="text-xs text-fg-muted">{chosen.description}</p>
        ) : null}
      </div>
      <div className="space-y-1.5">
        <label htmlFor={`${scope}-specials`} className="block text-sm font-medium text-fg">
          {t("Specials not in this order")}
        </label>
        <Select
          sheetTitle={t("Specials not in this order")}
          aria-label={t("Specials not in this order")}
          id={`${scope}-specials`}
          disabled={disabled}
          value={pref.specials}
          onChange={(e) => onChange({ ...pref, specials: e.currentTarget.value })}
        >
          <option value="last">{t("After regular episodes")}</option>
          <option value="first">{t("Before regular episodes")}</option>
          <option value="hidden">{t("Hide specials")}</option>
        </Select>
        <p className="text-xs text-fg-muted">
          {t(
            "Specials the order places keep their spot. Hiding specials removes every season 0 episode from browse lists. Episodes the order leaves out appear under Other episodes.",
          )}
        </p>
      </div>
      {episodes.length > 0 ? (
        compact ? (
          <ul className="divide-y divide-border rounded-lg border border-border bg-surface">
            {episodes.map((ep) => (
              <li key={ep.key} className="space-y-1 p-3 text-sm">
                <p className="font-medium text-fg [overflow-wrap:anywhere]">{ep.title}</p>
                <dl className="grid grid-cols-2 gap-2 text-xs text-fg-muted">
                  <div>
                    <dt className="text-fg-subtle">{t("Position")}</dt>
                    <dd className="text-fg">
                      {ep.group} · {ep.index}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-fg-subtle">{t("Original number")}</dt>
                    <dd className="tabular-nums text-fg">
                      {t("S{season} E{episode}", {
                        season: ep.canonicalSeason,
                        episode: ep.canonicalEpisode,
                      })}
                    </dd>
                  </div>
                </dl>
              </li>
            ))}
          </ul>
        ) : (
          <div className="max-h-96 overflow-auto rounded-lg border border-border">
            <table className="w-full text-left text-sm">
              <thead className="sticky top-0 bg-bg-subtle text-xs text-fg-muted">
                <tr>
                  <th className="px-3 py-2 font-medium">{t("Position")}</th>
                  <th className="px-3 py-2 font-medium">{t("Episode")}</th>
                  <th className="px-3 py-2 font-medium">{t("Original number")}</th>
                </tr>
              </thead>
              <tbody>
                {episodes.map((ep) => (
                  <tr className="border-t border-border" key={ep.key}>
                    <td className="px-3 py-2">
                      {ep.group} · {ep.index}
                    </td>
                    <td className="px-3 py-2">{ep.title}</td>
                    <td className="px-3 py-2 tabular-nums">
                      {t("S{season} E{episode}", {
                        season: ep.canonicalSeason,
                        episode: ep.canonicalEpisode,
                      })}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )
      ) : null}
    </div>
  );
}
