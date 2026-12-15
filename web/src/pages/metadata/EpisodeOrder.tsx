import { Badge, Button, Input, Select, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { Search, Tv, ArrowRight } from "lucide-react";
import { useEffect, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { Artwork } from "../../components/Artwork";
import { MetadataWorkspace } from "./MetadataWorkspace";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { Section } from "../../components/layout";
import { localized, t, tn } from "../../i18n";
import { api, apiFetch, errorMessage } from "../../lib/api";
import type { ShowOrderCard, TitleCard } from "../../lib/contract";
import type { EtherUser } from "../../lib/types";
import { useAsync } from "../../lib/hooks";
import { metadataSources } from "../../lib/metadataSources";
import { TitleInspector } from "../libraries/browser/TitleInspector";
import { episodeOrderReason } from "../libraries/browser/TitleEpisodeOrder";

type Group = {
  id: string;
  name: string;
  type: number;
  description: string;
  episode_count: number;
  group_count: number;
};
type Preference = { groupId: string; specials: string; inherited?: boolean };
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
const viewerLabel = (u: EtherUser) => u.title || u.username;

/** Find a show, then edit its episode order (a record) in a drawer. */
export function EpisodeOrders() {
  const sources = useAsync(metadataSources, []);
  const tmdbAvailable = sources.data?.some((source) => source.id === "tmdb" && source.configured);
  const [params, setParams] = useSearchParams();
  const titleKey = params.get("title");
  const [query, setQuery] = useState("");
  const [submitted, setSubmitted] = useState("");
  const [results, setResults] = useState<ShowOrderCard[] | null>(null);
  const [show, setShow] = useState<TitleCard | null>(null);
  const [busy, setBusy] = useState(false);
  const search = async (term: string) => {
    if (!term.trim()) return;
    setSubmitted(term);
    setBusy(true);
    try {
      const searchParams = new URLSearchParams({
        q: term.trim(),
        type: "show",
        limit: "15",
        episodeOrder: "1",
      });
      const response = await apiFetch<{ items: ShowOrderCard[] | null }>(
        `/catalog/search?${searchParams}`,
        { method: "POST" },
      );
      setResults(response.items ?? []);
    } catch (e) {
      toast.error(t("Search failed"), { description: errorMessage(e) });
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

  return (
    <>
      <MetadataWorkspace
        aside={
          <>
            <Section title={t("Episode order")}>
              {tmdbAvailable === false ? (
                <p className="mb-3 text-sm text-fg-muted">
                  {t("TMDB episode groups need TMDB. Manage other orders from the show’s details.")}
                </p>
              ) : null}
              <form
                className="flex max-w-xl gap-2"
                onSubmit={(e) => {
                  e.preventDefault();
                  void search(query);
                }}
              >
                <Input
                  aria-label={t("Find a show")}
                  value={query}
                  onChange={(e) => setQuery(e.currentTarget.value)}
                  placeholder={t("Show title")}
                />
                <Button type="submit" variant="outline" disabled={busy || !query.trim()}>
                  <Search size={14} /> {t("Search")}
                </Button>
              </form>
            </Section>
          </>
        }
        main={
          results === null ? (
            <div className="metadata-empty">
              <Tv size={24} />
              <h2>{t("Select a show")}</h2>
            </div>
          ) : (
            <div>
              <div className="metadata-preview-toolbar">
                <div>
                  <h2>{tn(results.length, "{count} series found", "{count} series found")}</h2>
                </div>
              </div>
              {results.length ? (
                <div className="grid gap-3 sm:grid-cols-2">
                  {results.map((item) => {
                    const order = item.episodeOrder;
                    const viewerOverrides = tmdbAvailable && order?.effective.source === "tmdb";
                    return (
                      <article
                        key={item.key}
                        className="flex items-start gap-3 rounded-xl border border-border bg-surface p-3"
                      >
                        <Artwork
                          src={item.poster}
                          alt=""
                          title={item.title}
                          className="aspect-[2/3] w-14 shrink-0 rounded-md"
                        />
                        <div className="min-w-0 flex-1 space-y-1">
                          <h3 className="text-sm font-medium">{item.title}</h3>
                          <p className="text-xs text-fg-muted">{item.year || t("TV series")}</p>
                          {order ? (
                            <p className="text-xs text-fg-muted">{episodeOrderReason(order)}</p>
                          ) : null}
                          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 pt-1">
                            <Link
                              to={{ search: showPath(item.key).toString() }}
                              className="inline-flex items-center gap-1 text-xs font-medium text-primary hover:underline"
                              aria-label={t("Episode order for {title}", { title: item.title })}
                            >
                              {t("Episode order")} <ArrowRight size={12} aria-hidden />
                            </Link>
                            {viewerOverrides ? (
                              <button
                                type="button"
                                onClick={() => setShow(item)}
                                className="text-xs text-fg-muted hover:underline"
                                aria-label={
                                  item.year
                                    ? t("{title} ({year})", { title: item.title, year: item.year })
                                    : item.title
                                }
                              >
                                {t("Viewer overrides")}
                              </button>
                            ) : null}
                          </div>
                          {order && order.effective.source !== "tmdb" ? (
                            <p className="text-xs text-fg-muted">
                              {t("Viewer overrides apply to TMDB-ordered shows.")}
                            </p>
                          ) : null}
                        </div>
                      </article>
                    );
                  })}
                </div>
              ) : (
                <p className="text-sm text-fg-muted">
                  {t("No shows match “{query}”.", { query: submitted })}
                </p>
              )}
            </div>
          )
        }
      />
      {show && tmdbAvailable ? <ShowOrderDrawer show={show} onClose={() => setShow(null)} /> : null}
      {titleKey ? (
        <TitleInspector
          key={titleKey}
          titleKey={titleKey}
          openEpisodeOrder
          onClose={() => setParams(showPath(null))}
          onMatch={(key) => setParams(showPath(key))}
          onEpisodeOrderSaved={() => void search(submitted)}
        />
      ) : null}
    </>
  );
}

function ShowOrderDrawer({ show, onClose }: { show: TitleCard | null; onClose: () => void }) {
  const key = show?.key ?? null;
  const groups = useAsync(
    (signal) =>
      key ? apiFetch<Group[]>(`/metadata/shows/${key}/groups`, { signal }) : Promise.resolve([]),
    [key],
  );
  const users = useAsync(() => api.users(), []);
  const [viewer, setViewer] = useState<EtherUser | null>(null);
  // Bumped after any save so the override badges re-read.
  const [version, setVersion] = useState(0);
  useEffect(() => setViewer(null), [key]);
  return (
    <Drawer
      open={show !== null}
      onClose={onClose}
      title={show?.title ?? t("Episode order")}

      size="lg"
    >
      {!show ? null : groups.error ? (
        <ErrorPanel error={groups.error} onRetry={() => void groups.reload()} />
      ) : groups.loading && !groups.data ? (
        <div className="py-10 text-center">
          <Spinner size={20} label={t("Loading episode orders")} />
        </div>
      ) : (
        <div className="space-y-6">
          <ReleaseNumberingEditor key={show.key} showKey={show.key} groups={groups.data ?? []} />
          <section className="space-y-4" aria-label={t("Default order")}>
            <div>
              <h3 className="text-sm font-semibold text-fg">{t("Default for every viewer")}</h3>
            </div>
            <OrderEditor
              showKey={show.key}
              viewerId={0}
              groups={groups.data ?? []}
              onChanged={() => setVersion((v) => v + 1)}
            />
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
              <ul className="divide-y divide-border rounded-lg border border-border">
                {users.data.map((u) => (
                  <ViewerOverrideRow
                    key={u.id}
                    showKey={show.key}
                    user={u}
                    version={version}
                    onEdit={() => setViewer(u)}
                  />
                ))}
              </ul>
            )}
          </section>
        </div>
      )}
      <Drawer
        open={viewer !== null}
        onClose={() => setViewer(null)}
        title={
          viewer
            ? t("{show} for {viewer}", {
                show: show?.title ?? t("Show"),
                viewer: viewerLabel(viewer),
              })
            : t("Viewer order")
        }

        size="lg"
      >
        {show && viewer ? (
          <OrderEditor
            showKey={show.key}
            viewerId={viewer.id}
            groups={groups.data ?? []}
            onChanged={() => setVersion((v) => v + 1)}
          />
        ) : null}
      </Drawer>
    </Drawer>
  );
}

function ViewerOverrideRow({
  showKey,
  user,
  version,
  onEdit,
}: {
  showKey: string;
  user: EtherUser;
  version: number;
  onEdit: () => void;
}) {
  const pref = useAsync(
    (signal) => apiFetch<Preference>(`/metadata/shows/${showKey}/users/${user.id}`, { signal }),
    [showKey, user.id, version],
  );
  const custom = pref.data ? !pref.data.inherited : null;
  return (
    <li className="flex items-center justify-between gap-3 px-3 py-2">
      <span className="min-w-0 truncate text-sm text-fg">{viewerLabel(user)}</span>
      <span className="flex shrink-0 items-center gap-2">
        {custom === null ? null : custom ? (
          <Badge variant="info">{t("Custom for this viewer")}</Badge>
        ) : (
          <Badge variant="secondary">{t("Uses default")}</Badge>
        )}
        <Button
          variant="outline"
          size="sm"
          aria-label={t("Edit order for {viewer}", { viewer: viewerLabel(user) })}
          onClick={onEdit}
        >
          {custom ? t("Edit") : t("Customise")}
        </Button>
      </span>
    </li>
  );
}

/** One scope's order: the owner default (viewer 0) or a single viewer's override. */
function OrderEditor({
  showKey,
  viewerId,
  groups,
  onChanged,
}: {
  showKey: string;
  viewerId: number;
  groups: Group[];
  onChanged: () => void;
}) {
  const path = `/metadata/shows/${showKey}/users/${viewerId}`;
  const saved = useAsync((signal) => apiFetch<Preference>(path, { signal }), [path]);
  const [pref, setPref] = useState<Preference>({ groupId: "", specials: "last" });
  const [episodes, setEpisodes] = useState<Episode[]>([]);
  const [busy, setBusy] = useState(false);
  // Adopt the stored preference in the render that delivers it; an effect
  // could replace a choice made before it ran.
  const [adopted, setAdopted] = useState<typeof saved.data>(undefined);
  if (saved.data && saved.data !== adopted) {
    setAdopted(saved.data);
    setPref(saved.data);
  }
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
  if (saved.error) return <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />;
  if (!saved.data)
    return (
      <div className="py-6 text-center">
        <Spinner size={18} label={t("Loading episode order")} />
      </div>
    );
  const scope = viewerId ? `order-${viewerId}` : "order-default";
  const chosen = groups.find((g) => g.id === pref.groupId);
  const inherited = viewerId !== 0 && saved.data.inherited;
  return (
    <div className="space-y-4">
      {inherited ? (
        <p className="text-sm text-fg-muted">
          {t("This viewer uses the default order. Saving makes a custom order for them.")}
        </p>
      ) : null}
      <div className="space-y-1.5">
        <label htmlFor={`${scope}-group`} className="block text-sm font-medium text-fg">
          {t("Episode order")}
        </label>
        <Select
          sheetTitle={t("Episode order")}
          aria-label={t("Episode order")}
          id={`${scope}-group`}
          value={pref.groupId}
          onChange={(e) => setPref({ ...pref, groupId: e.currentTarget.value })}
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
          value={pref.specials}
          onChange={(e) => setPref({ ...pref, specials: e.currentTarget.value })}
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
      <div className="flex flex-wrap gap-2">
        <Button
          disabled={busy}
          onClick={() =>
            void perform(async () => {
              const next = await apiFetch<Preference>(path, {
                method: "PUT",
                body: JSON.stringify({ groupId: pref.groupId, specials: pref.specials }),
              });
              saved.setData(next);
              setEpisodes(await apiFetch<Episode[]>(`${path}/preview`, { method: "POST" }));
              onChanged();
              toast.success(t("Episode order saved"));
            })
          }
        >
          {t("Save episode order")}
        </Button>
        <Button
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
        {viewerId === 0 || !inherited ? (
          <Button
            variant="ghost"
            disabled={busy}
            onClick={() =>
              void perform(async () => {
                saved.setData(await apiFetch<Preference>(path, { method: "DELETE" }));
                setEpisodes([]);
                onChanged();
                toast.success(
                  viewerId ? t("Uses the default again") : t("Default reset to aired order"),
                );
              })
            }
          >
            {viewerId ? t("Use default") : t("Reset to aired order")}
          </Button>
        ) : null}
      </div>
      {episodes.length > 0 ? (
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
      ) : null}
    </div>
  );
}

type ReleasePreference = { mode: "automatic" | "tmdb" | "group"; groupId: string };
function ReleaseNumberingEditor({ showKey, groups }: { showKey: string; groups: Group[] }) {
  const path = `/metadata/shows/${showKey}/release-numbering`;
  const saved = useAsync((signal) => apiFetch<ReleasePreference>(path, { signal }), [path]);
  const [pref, setPref] = useState<ReleasePreference>({ mode: "automatic", groupId: "" });
  const [adopted, setAdopted] = useState<typeof saved.data>(undefined);
  const [busy, setBusy] = useState(false);
  if (saved.data && saved.data !== adopted) {
    setAdopted(saved.data);
    setPref(saved.data);
  }
  if (saved.error) return <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />;
  return (
    <section className="space-y-3" aria-label={t("Release numbering")}>
      <label htmlFor="release-numbering" className="block text-sm font-semibold text-fg">
        {t("Release numbering")}
      </label>
      <p className="text-xs text-fg-muted">
        {t("Release numbering is automatic and separate from display order.")}
      </p>
      <Select
        sheetTitle={t("Release numbering")}
        aria-label={t("Release numbering")}
        id="release-numbering"
        disabled={!saved.data || busy}
        value={pref.mode === "group" ? `group:${pref.groupId}` : pref.mode}
        onChange={(e) => {
          const value = e.currentTarget.value;
          setPref(
            value.startsWith("group:")
              ? { mode: "group", groupId: value.slice(6) }
              : { mode: value as "automatic" | "tmdb", groupId: "" },
          );
        }}
      >
        <option value="automatic">{t("Automatic")}</option>
        <option value="tmdb">{t("TMDB as shown")}</option>
        {groups.map((g) => (
          <option key={g.id} value={`group:${g.id}`}>
            {g.name}
          </option>
        ))}
      </Select>
      <Button
        disabled={!saved.data || busy}
        onClick={() => {
          setBusy(true);
          void apiFetch<ReleasePreference>(path, { method: "PUT", body: JSON.stringify(pref) })
            .then((next) => {
              saved.setData(next);
              toast.success(t("Release numbering saved"));
            })
            .catch((e: unknown) => toast.error(errorMessage(e)))
            .finally(() => setBusy(false));
        }}
      >
        {t("Save")}
      </Button>
    </section>
  );
}
