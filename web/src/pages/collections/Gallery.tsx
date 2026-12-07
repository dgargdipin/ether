import { collectionStatus } from "./collectionStatus";
import {
  Badge,
  Button,
  Checkbox,
  EmptyState,
  Input,
  Skeleton,
  toast,
  cn,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowRight,
  ChevronDown,
  ChevronRight,
  Copy,
  ListChecks,
  Folder,
  Layers,
  LayoutGrid,
  PanelLeft,
  LayoutTemplate,
  Pencil,
  Plus,
  Puzzle,
  RefreshCw,
  Search,
  Sparkles,
  Trash2,
  Undo2,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { PluginActionMenu } from "../../viewspec/slots/Slots";
import { BulkBar } from "../../components/BulkBar";
import { Artwork } from "../../components/Artwork";
import { ErrorPanel } from "../../components/feedback";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { PanelHead, Workspace } from "../../components/workspace";
import { api, errorMessage, type CollectionBulkAction } from "../../lib/api";
import type { CollectionSpec } from "../../lib/contract";
import { t, tn } from "../../i18n";
import { relativeTime } from "../../lib/format";
import { clearDraft, draftKey, listDrafts } from "../../lib/history";
import { useAsync } from "../../lib/hooks";
import { addCollectionsToPageHref, addToPageHref } from "../../lib/recommendations";
import { confirmCollectionDeletion, runCollectionBulkAction } from "./bulk";
import { CollectionDetail } from "./CollectionDetail";
import { AddToPageButton } from "./UsedOn";
import { DescribeDialog } from "./DescribeDialog";
import { StremioImportDrawer } from "./StremioImportDrawer";
import { isBlankCollectionSpec, newCollectionHref } from "./links";
type Filter = "all" | "shown" | "hidden";

type CardSelection = {
  checked: Set<string>;
  busy: boolean;
  toggle: (id: string, range?: boolean) => void;
};

function CollectionCheckbox({
  collection,
  selection,
}: {
  collection: CollectionSpec;
  selection: CardSelection;
}) {
  const id = collection.id!;
  return (
    <Checkbox
      aria-label={t("Select {name}", { name: collection.name })}
      checked={selection.checked.has(id)}
      disabled={selection.busy}
      onChange={(e) => selection.toggle(id, (e.nativeEvent as MouseEvent).shiftKey)}
    />
  );
}

function loadUnsavedNewDrafts() {
  return listDrafts<CollectionSpec>("collection").filter((d) => {
    if (!d.id.startsWith("new-")) return false;
    if (isBlankCollectionSpec(d.draft.value)) {
      clearDraft(draftKey("collection", d.id));
      return false;
    }
    return true;
  });
}

export default function CollectionsGallery({
  browseSearch,
  active = true,
}: {
  browseSearch?: string;
  active?: boolean;
}) {
  const [routeParams, setParams] = useSearchParams();
  const params = browseSearch === undefined ? routeParams : new URLSearchParams(browseSearch);
  const [q, setQ] = useState("");
  const [filter, setFilter] = useState<Filter>("all");
  const [describe, setDescribe] = useState(false);
  const [importDrawer, setImportDrawer] = useState<{ open: boolean; addonId?: string }>({
    open: false,
  });
  const [collapsedFolders, setCollapsedFolders] = useState<Set<string>>(() => new Set());
  const [selecting, setSelecting] = useState(false);
  const [checked, setChecked] = useState<Set<string>>(() => new Set());
  const selectionAnchor = useRef<string | null>(null);
  const [busy, setBusy] = useState(false);
  const navigate = useNavigate();
  const collections = useAsync(() => api.collections(), []);
  const viewers = useAsync(() => api.viewers(), []);
  const viewerNames = new Map(viewers.data?.map((v) => [v.id, v.title || v.username]));
  const viewerName = (id: number) => viewerNames.get(id) || t("Viewer {id}", { id });
  const [drafts, setDrafts] = useState(loadUnsavedNewDrafts);
  const importAddonParam = params.get("importAddon");
  useEffect(() => {
    if (importAddonParam) {
      setImportDrawer({ open: true, addonId: importAddonParam });
    }
  }, [importAddonParam]);
  const closeImportDrawer = () => {
    setImportDrawer({ open: false });
    if (params.has("importAddon")) {
      const p = new URLSearchParams(params);
      p.delete("importAddon");
      setParams(p, { replace: true });
    }
  };
  const wasActive = useRef(active);
  useEffect(() => {
    if (active && !wasActive.current) {
      void collections.reload();
      setDrafts(loadUnsavedNewDrafts());
    }
    wasActive.current = active;
  }, [active, collections.reload]);
  const mine = collections.data ?? [];
  const needle = q.trim().toLowerCase();
  const match = (s: { name: string; description?: string; folder?: string }) =>
    !needle || `${s.name} ${s.description ?? ""} ${s.folder ?? ""}`.toLowerCase().includes(needle);
  const items = mine.filter(
    (c) => match(c) && (filter === "all" || c.browseInApps === (filter === "shown")),
  );
  const byPlugin = new Map<string, CollectionSpec[]>();
  for (const item of items) {
    if (!item.rowPluginId) continue;
    const group = byPlugin.get(item.rowPluginId) ?? [];
    group.push(item);
    byPlugin.set(item.rowPluginId, group);
  }
  const byName = (a: CollectionSpec, b: CollectionSpec) => a.name.localeCompare(b.name);
  const collectionGroups = [
    {
      key: "shared",
      label: t("Your library"),
      collections: items.filter((c) => !c.builtIn && !c.ownerUserId),
    },
    {
      key: "viewers",
      label: t("Viewers’ own collections"),
      collections: items.filter((c) => !c.builtIn && c.ownerUserId),
    },
    {
      key: "built-in",
      label: t("Built in"),
      collections: items.filter((c) => c.builtIn && !c.rowPluginId).sort(byName),
    },
    ...Array.from(byPlugin, ([key, collections]) => ({
      key,
      label: t("From {plugin}", { plugin: collections[0]!.rowPluginName || key }),
      collections: collections.sort(byName),
    })).sort((a, b) => a.label.localeCompare(b.label)),
  ];
  const selected = mine.find((c) => c.id === params.get("collection")) ?? items[0];
  const posterView = params.get("view") === "posters";
  const selectMode = selecting;
  const posters = items;
  const visibleDrafts =
    filter !== "all"
      ? []
      : drafts.filter(({ draft }) =>
          match({ ...draft.value, name: draft.value.name || t("Untitled collection") }),
        );
  const matchedIds = collectionGroups.flatMap((group) =>
    group.collections.flatMap((c) => (c.id ? [c.id] : [])),
  );
  const selectedItems = items.filter((c) => c.id && checked.has(c.id));
  const deletableItems = selectedItems.filter((c) => !c.builtIn);
  const clearSelection = () => {
    setSelecting(false);
    setChecked(new Set());
    selectionAnchor.current = null;
  };
  const resetSelection = () => {
    setChecked(new Set());
    selectionAnchor.current = null;
  };
  const toggleChecked = (id: string, order: string[], range = false) => {
    if (busy) return;
    const anchor = selectionAnchor.current;
    selectionAnchor.current = id;
    setChecked((old) => {
      const next = new Set(old);
      const include = !next.has(id);
      const first = range && anchor ? order.indexOf(anchor) : -1;
      const last = order.indexOf(id);
      const ids =
        first >= 0 && last >= 0
          ? order.slice(Math.min(first, last), Math.max(first, last) + 1)
          : [id];
      for (const key of ids) {
        if (include) next.add(key);
        else next.delete(key);
      }
      return next;
    });
  };
  const selection: CardSelection | undefined = selectMode
    ? {
        checked,
        busy,
        toggle: (id, range) => toggleChecked(id, matchedIds, range),
      }
    : undefined;
  const bulkAct = async (action: CollectionBulkAction) => {
    const targets = action === "delete" ? deletableItems : selectedItems;
    if (busy || !targets.length) return;
    setBusy(true);
    try {
      if (action === "delete" && !(await confirmCollectionDeletion(targets))) return;
      const failed = await runCollectionBulkAction(targets, action);
      setChecked(failed);
      selectionAnchor.current = null;
      if (action !== "rebuild") await collections.reload();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };
  const previewLabel = t("Collection preview");
  const setView = (posters: boolean) => {
    const p = new URLSearchParams(params);
    if (posters) p.set("view", "posters");
    else p.delete("view");
    setParams(p);
  };
  const select = (id: string, openPreview = false) => {
    const p = new URLSearchParams(params);
    p.set("collection", id);
    if (openPreview) p.delete("view");
    setParams(p);
    if (window.matchMedia("(max-width: 1023px)").matches)
      document
        .querySelector(`[aria-label="${previewLabel.replace(/"/g, '\\"')}"]`)
        ?.scrollIntoView({ block: "start", behavior: "smooth" });
  };
  const collectionContext: Record<string, string> = {};
  const fromLibrary = params.get("fromLibrary");
  if (fromLibrary) collectionContext.fromLibrary = fromLibrary;
  const returnParams = new URLSearchParams();
  for (const key of ["page", "editing"]) {
    const value = params.get(key);
    if (value) returnParams.set(key, value);
  }
  if (returnParams.size) collectionContext.returnTo = `/recommendations?${returnParams}`;
  const edit = (c: CollectionSpec, section?: "artwork") =>
    navigate(`/collections/${encodeURIComponent(c.id!)}${section ? `?section=${section}` : ""}`);
  const duplicate = (c: CollectionSpec) =>
    navigate(newCollectionHref(collectionContext), {
      state: {
        spec: {
          ...c,
          id: undefined,
          builtIn: false,
          addonSync: undefined,
          name: t("{name} (copy)", { name: c.name }),
          browseInApps: true,
        },
      },
    });
  const resetBuiltIn = async (c: CollectionSpec) => {
    if (!c.id || busy) return;
    setBusy(true);
    try {
      const reset = await api.resetEtherCollection(c.id);
      collections.setData((list) =>
        (list ?? []).map((item) => (item.id === reset.id ? reset : item)),
      );
      toast.success(t("Ether’s default restored"));
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  };
  const act = async (c: CollectionSpec, action: "rebuild" | "delete") => {
    if (!c.id || busy) return;
    setBusy(true);
    const progress = action === "rebuild" ? toast.loading(t("Rebuilding…")) : undefined;
    try {
      if (action === "delete") {
        if (!(await confirmCollectionDeletion([c]))) return;
        await api.deleteCollection(c.id);
        collections.setData((list) => (list ?? []).filter((x) => x.id !== c.id));
        toast.success(t("Collection deleted"));
      } else if (action === "rebuild") {
        const r = await api.rebuildCollection(c.id);
        collections.setData((list) =>
          (list ?? []).map((x) =>
            x.id === c.id ? { ...x, itemCount: r.itemCount, lastBuiltAt: r.lastBuiltAt } : x,
          ),
        );
        toast.success(t("Rebuilt"), {
          id: progress,
          description: tn(r.itemCount, "{name}: {count} title.", "{name}: {count} titles.", {
            name: c.name,
          }),
        });
      }
    } catch (e) {
      toast.error(t("That didn't work"), { id: progress, description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <Workspace
        title={t("Collections")}
        actions={
          <>
            <Button
              variant={selectMode ? "secondary" : "outline"}
              size="sm"
              aria-pressed={selectMode}
              disabled={busy || !mine.length}
              onClick={() => (selectMode ? clearSelection() : setSelecting(true))}
            >
              <ListChecks size={14} /> {t("Select")}
            </Button>
            <div
              role="group"
              aria-label={t("Collection layout")}
              className="flex rounded-lg border border-border bg-bg-subtle p-0.5"
            >
              <Button
                variant={posterView ? "ghost" : "secondary"}
                size="icon"
                className="size-7"
                aria-label={t("Show collection preview")}
                aria-pressed={!posterView}
                onClick={() => setView(false)}
              >
                <PanelLeft size={14} />
              </Button>
              <Button
                variant={posterView ? "secondary" : "ghost"}
                size="icon"
                className="size-7"
                aria-label={t("Show poster gallery")}
                aria-pressed={posterView}
                onClick={() => setView(true)}
              >
                <LayoutGrid size={14} />
              </Button>
            </div>
            {!selectMode && (
              <>
                <Button variant="outline" size="sm" asChild>
                  <Link to="/collections/templates" state={collectionContext}>
                    <LayoutTemplate size={14} /> {t("Templates")}
                  </Link>
                </Button>
                <Button variant="outline" size="sm" onClick={() => setImportDrawer({ open: true })}>
                  <Puzzle size={14} /> {t("Import from Stremio")}
                </Button>
                <Button variant="outline" size="sm" onClick={() => setDescribe(true)}>
                  <Sparkles size={14} /> {t("Describe it")}
                </Button>
                <Button size="sm" onClick={() => navigate(newCollectionHref(collectionContext))}>
                  <Plus size={14} /> {t("New collection")}
                </Button>
              </>
            )}
          </>
        }
        asideLabel={t("Collection library")}
        mainLabel={previewLabel}
        asideClassName="max-lg:max-h-[45vh]"
        aside={
          <>
            {selectMode && (
              <BulkBar
                count={selectedItems.length}
                busy={busy}
                label={t("Collection actions")}
                onClear={clearSelection}
              >
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy || !selectedItems.length}
                  onClick={() => void bulkAct("rebuild")}
                >
                  <RefreshCw size={14} /> {t("Rebuild")}
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy || !selectedItems.length}
                  onClick={() =>
                    navigate(
                      selectedItems.length === 1
                        ? addToPageHref(selectedItems[0]!.id!)
                        : addCollectionsToPageHref(selectedItems.map((c) => c.id!)),
                    )
                  }
                >
                  <Plus size={14} /> {t("Add to a page…")}
                </Button>
                <Button
                  size="sm"
                  variant="destructive"
                  disabled={busy || !deletableItems.length}
                  onClick={() => void bulkAct("delete")}
                >
                  <Trash2 size={14} /> {t("Delete")}
                </Button>
              </BulkBar>
            )}
            <PanelHead>
              <div className="flex items-center gap-1.5">
                <div className="relative min-w-0 flex-1">
                  <Search
                    size={13}
                    className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
                    aria-hidden
                  />
                  <Input
                    type="search"
                    value={q}
                    disabled={selectMode && busy}
                    onChange={(e) => {
                      resetSelection();
                      setQ(e.currentTarget.value);
                    }}
                    placeholder={t("Find a collection…")}
                    aria-label={t("Search collections")}
                    className="h-8 pl-7 text-sm"
                  />
                </div>
                <ToolbarPicker
                  ariaLabel={t("Collection visibility")}
                  value={filter}
                  disabled={selectMode && busy}
                  onChange={(value) => {
                    resetSelection();
                    setFilter(value);
                  }}
                  options={[
                    { value: "all", label: t("All collections") },
                    { value: "shown", label: t("Shown in Collections") },
                    { value: "hidden", label: t("Hidden from Collections") },
                  ]}
                />
              </div>
              {selectMode && (
                <label className="flex w-fit cursor-pointer items-center gap-2 pb-2 text-xs text-fg">
                  <Checkbox
                    checked={matchedIds.length > 0 && selectedItems.length === matchedIds.length}
                    disabled={busy || matchedIds.length === 0}
                    ref={(el) => {
                      if (el)
                        el.indeterminate =
                          selectedItems.length > 0 && selectedItems.length < matchedIds.length;
                    }}
                    onChange={(e) => {
                      selectionAnchor.current = null;
                      setChecked(new Set(e.currentTarget.checked ? matchedIds : []));
                    }}
                  />
                  {t("Select all matches")}
                </label>
              )}
            </PanelHead>
            <div
              className={cn(
                "app-scroll min-h-0 flex-1 space-y-4 overflow-y-auto p-2 sm:p-3",
                selectMode && (posterView ? "pb-28 max-lg:hidden" : "pb-28 max-lg:pb-3"),
              )}
            >
              {visibleDrafts.length ? (
                <section
                  aria-label={t("Unsaved changes")}
                  className="rounded-lg border border-dashed border-border-strong p-2.5"
                >
                  <h2 className="mb-2 text-[11px] font-medium uppercase tracking-wide text-fg-subtle">
                    {t("Unsaved changes")}
                  </h2>
                  {visibleDrafts.map((d) => (
                    <div key={d.id} className="flex items-center gap-2 py-1">
                      <Link
                        to={`/collections/new?draft=${encodeURIComponent(d.id)}`}
                        className="min-w-0 flex-1 truncate text-xs font-medium text-fg hover:underline"
                      >
                        {d.draft.value.name || t("Untitled collection")}
                        <span className="block font-normal text-fg-subtle">
                          {relativeTime(d.draft.savedAt)}
                        </span>
                      </Link>
                      <Button
                        variant="ghost"
                        size="icon"
                        className="size-7"
                        aria-label={t("Discard unsaved changes to {name}", {
                          name: d.draft.value.name || t("Untitled"),
                        })}
                        onClick={() => {
                          clearDraft(draftKey("collection", d.id));
                          setDrafts((ds) => ds.filter((x) => x.id !== d.id));
                        }}
                      >
                        <Undo2 size={13} />
                      </Button>
                    </div>
                  ))}
                </section>
              ) : null}
              {collections.error ? (
                <ErrorPanel error={collections.error} onRetry={() => void collections.reload()} />
              ) : !collections.data ? (
                <div role="status" aria-label={t("Loading collections")} className="space-y-2">
                  {Array.from({ length: 5 }, (_, i) => (
                    <Skeleton key={i} className="h-20 w-full rounded-lg" />
                  ))}
                </div>
              ) : (
                <>
                  {collectionGroups
                    .filter((group) => group.collections.length)
                    .map((group) => (
                      <section key={group.key} aria-label={group.label}>
                        <div className="flex items-center justify-between px-2 text-[11px] text-fg-subtle">
                          <span>{group.label}</span>
                          <span>
                            {tn(
                              group.collections.length,
                              "{count} collection",
                              "{count} collections",
                            )}
                          </span>
                        </div>
                        <CollectionList
                          items={group.collections}
                          viewerName={viewerName}
                          selectedId={selected?.id}
                          selection={selection}
                          onToggleChecked={toggleChecked}
                          collapsedFolders={collapsedFolders}
                          onToggleFolder={(folder) =>
                            setCollapsedFolders((prev) => {
                              const next = new Set(prev);
                              if (next.has(folder)) next.delete(folder);
                              else next.add(folder);
                              return next;
                            })
                          }
                          onSelect={(id) => select(id)}
                          onManageAddon={(addonId) => setImportDrawer({ open: true, addonId })}
                        />
                      </section>
                    ))}
                  {!items.length && !visibleDrafts.length ? <ListEmpty /> : null}
                </>
              )}
            </div>
            {!selectMode && (
              <div className="mt-auto hidden shrink-0 border-t border-border px-4 py-3 lg:block">
                <Link
                  to="/recommendations"
                  className="flex items-center justify-between gap-2 text-xs font-medium text-fg-muted hover:text-primary"
                >
                  <span>{t("Place rows on Home screens")}</span>
                  <ArrowRight size={13} />
                </Link>
              </div>
            )}
          </>
        }
        mainClassName={selectMode ? "pb-44 sm:pb-24" : undefined}
        main={
          collections.error ? (
            <div className="p-6">
              <ErrorPanel error={collections.error} onRetry={() => void collections.reload()} />
            </div>
          ) : !collections.data ? (
            <div className="space-y-5 p-6">
              <Skeleton className="h-56 w-full rounded-xl" />
              <Skeleton className="h-60 w-full rounded-xl" />
            </div>
          ) : posterView && posters.length ? (
            <section className="p-5 sm:p-6" aria-label={t("Collection posters")}>
              <div className="mb-5 flex flex-wrap items-baseline justify-between gap-2">
                <h2 className="text-sm font-semibold text-fg">{t("Your collections")}</h2>
                <span className="text-xs text-fg-muted">
                  {tn(posters.length, "{count} collection", "{count} collections")}
                </span>
              </div>
              <div
                className={cn(
                  "grid gap-x-4 gap-y-6",
                  selectMode
                    ? "grid-cols-[repeat(auto-fill,minmax(min(100%,8rem),1fr))]"
                    : "grid-cols-[repeat(auto-fill,minmax(9rem,1fr))]",
                )}
              >
                {posters.map((c) => (
                  <article key={c.id} className="group relative min-w-0">
                    {selection && c.id && (
                      <label className="absolute end-2 top-2 z-10 grid size-8 cursor-pointer place-items-center rounded-md bg-surface shadow-sm">
                        <CollectionCheckbox collection={c} selection={selection} />
                      </label>
                    )}
                    <button
                      type="button"
                      aria-label={
                        selection
                          ? t("Select {name}", { name: c.name })
                          : t("Open {name} preview", { name: c.name })
                      }
                      aria-pressed={selection ? checked.has(c.id!) : undefined}
                      tabIndex={selection ? -1 : undefined}
                      disabled={selection && busy}
                      onClick={(e) =>
                        selection ? selection.toggle(c.id!, e.shiftKey) : select(c.id!, true)
                      }
                      className="block w-full rounded-lg text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/60"
                    >
                      <div
                        className={cn(
                          "relative aspect-[2/3] overflow-hidden rounded-lg ring-1 ring-border transition group-hover:ring-primary/50",
                          selection && checked.has(c.id!) && "ring-2 ring-primary",
                        )}
                      >
                        <Artwork
                          src={api.artworkUrl(
                            c.id!,
                            450,
                            [c.updatedAt, c.lastBuiltAt].filter(Boolean).join("-"),
                          )}
                          alt={t("{name} collection poster", { name: c.name })}
                          title={c.name}
                          className="size-full"
                        />
                      </div>
                      <span className="mt-2 block truncate text-sm font-medium text-fg">
                        {c.name}
                      </span>
                      <span className="mt-0.5 block text-xs text-fg-muted">
                        {collectionStatus(c)}
                      </span>
                    </button>
                    {!selectMode && (
                      <Button
                        variant="ghost"
                        size="sm"
                        className="mt-1 h-7 px-0 text-xs text-fg-muted"
                        aria-label={t("Customise {name} artwork", { name: c.name })}
                        onClick={() => edit(c, "artwork")}
                      >
                        <Pencil size={12} /> {t("Customise artwork")}
                      </Button>
                    )}
                  </article>
                ))}
              </div>
            </section>
          ) : selected ? (
            <CollectionDetail
              key={selected.id}
              spec={selected}
              actions={
                selectMode ? undefined : (
                  <>
                    <Button size="sm" onClick={() => edit(selected)}>
                      <Pencil size={14} /> {t("Edit collection")}
                    </Button>
                    <Button variant="outline" size="sm" onClick={() => edit(selected, "artwork")}>
                      <LayoutGrid size={14} /> {t("Artwork")}
                    </Button>
                    <AddToPageButton spec={selected} variant="button" />
                    <PluginActionMenu
                      slot="actionMenu.collection"
                      recordId={String(selected.id)}
                      onRefresh={() => void collections.reload()}
                      label={t("Collection actions")}
                      items={[
                        {
                          key: "duplicate",
                          label: t("Duplicate"),
                          icon: Copy,
                          onSelect: () => duplicate(selected),
                        },
                        {
                          key: "rebuild",
                          label: t("Rebuild now"),
                          icon: RefreshCw,
                          disabled: busy,
                          onSelect: () => void act(selected, "rebuild"),
                        },
                        { key: "sep", separator: true as const },
                        ...(selected.builtIn && selected.id?.startsWith("ether-row-")
                          ? [
                              {
                                key: "reset-built-in",
                                label: t("Reset to Ether’s default"),
                                icon: Undo2,
                                disabled: busy,
                                onSelect: () => void resetBuiltIn(selected),
                              },
                            ]
                          : [
                              {
                                key: "delete",
                                label: t("Delete"),
                                icon: Trash2,
                                danger: true,
                                disabled: busy || selected.builtIn,
                                onSelect: () => void act(selected, "delete"),
                              },
                            ]),
                      ]}
                    />
                  </>
                )
              }
            />
          ) : (
            <EmptyState
              icon={<Layers />}
              title={t("Make room for a great collection")}
              description={t(
                "Start with a template, describe an idea, or build a collection from scratch.",
              )}
              className="px-6 py-20"
              action={
                <Button variant="outline" asChild>
                  <Link to="/collections/templates" state={collectionContext}>
                    <LayoutTemplate size={14} /> {t("Browse templates")}
                  </Link>
                </Button>
              }
            />
          )
        }
      />
      <DescribeDialog
        open={describe}
        onClose={() => setDescribe(false)}
        onApply={(spec) =>
          navigate(newCollectionHref(collectionContext), { state: { spec, described: true } })
        }
        onSaved={(saved) =>
          navigate(`/collections/${encodeURIComponent(saved.id!)}`, {
            state: { savedCollection: saved.id, described: true },
          })
        }
      />
      <StremioImportDrawer
        open={importDrawer.open}
        initialAddonId={importDrawer.addonId}
        onClose={closeImportDrawer}
        onImported={() => void collections.reload()}
      />
    </>
  );
}

const ROW =
  "flex w-full items-center gap-3 rounded-lg px-2.5 py-2.5 text-left transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/60";
const ACTIVE = "bg-primary-subtle text-fg ring-1 ring-inset ring-primary/30";
const INACTIVE = "text-fg hover:bg-surface-hover";

function CollectionList({
  items,
  viewerName,
  selectedId,
  selection,
  onToggleChecked,
  collapsedFolders,
  onToggleFolder,
  onSelect,
  onManageAddon,
}: {
  items: CollectionSpec[];
  viewerName: (id: number) => string;
  selectedId?: string;
  selection?: CardSelection;
  onToggleChecked: (id: string, order: string[], range?: boolean) => void;
  collapsedFolders: Set<string>;
  onToggleFolder: (folder: string) => void;
  onSelect: (id: string) => void;
  onManageAddon: (addonId: string) => void;
}) {
  const hasFolders = items.some((c) => Boolean(c.folder?.trim()));
  if (!hasFolders) {
    return (
      <ul className="space-y-1">
        {items.map((c) => (
          <CollectionRow
            key={c.id}
            collection={c}
            owner={c.ownerUserId ? viewerName(c.ownerUserId) : undefined}
            selected={selectedId === c.id}
            selection={selection}
            onSelect={onSelect}
          />
        ))}
      </ul>
    );
  }

  // Group items by folder in first-appearance order while keeping ungrouped items inline.
  type Group =
    | { kind: "item"; item: CollectionSpec }
    | { kind: "folder"; name: string; items: CollectionSpec[]; addonId?: string };
  const groups: Group[] = [];
  const folderMap = new Map<string, Extract<Group, { kind: "folder" }>>();
  for (const c of items) {
    const folder = c.folder?.trim();
    if (!folder) {
      groups.push({ kind: "item", item: c });
      continue;
    }
    const key = folder.toLowerCase();
    let group = folderMap.get(key);
    if (!group) {
      group = { kind: "folder", name: folder, items: [] };
      folderMap.set(key, group);
      groups.push(group);
    }
    group.items.push(c);
    if (!group.addonId && c.addonSync?.addonId) group.addonId = c.addonSync.addonId;
  }

  const rowSelection = selection && {
    ...selection,
    toggle: (id: string, range?: boolean) => {
      const order = groups.flatMap((g) =>
        g.kind === "item"
          ? [g.item.id!]
          : collapsedFolders.has(g.name)
            ? []
            : g.items.map((c) => c.id!),
      );
      onToggleChecked(id, order, range);
    },
  };

  return (
    <div className="space-y-2">
      {groups.map((g, idx) => {
        if (g.kind === "item") {
          return (
            <ul key={g.item.id ?? `item-${idx}`} className="space-y-1">
              <CollectionRow
                collection={g.item}
                selected={selectedId === g.item.id}
                selection={rowSelection}
                onSelect={onSelect}
              />
            </ul>
          );
        }
        const collapsed = collapsedFolders.has(g.name);
        const removedCount = g.items.filter((x) => x.addonSync?.removed).length;
        return (
          <section
            key={`folder-${g.name}`}
            aria-label={g.name}
            className="rounded-lg border border-border/70 bg-bg-subtle/40 p-1"
          >
            <div className="flex items-center gap-1 px-1 py-1">
              <button
                type="button"
                onClick={() => onToggleFolder(g.name)}
                aria-expanded={!collapsed}
                className="flex min-w-0 flex-1 items-center gap-1.5 rounded px-1 py-0.5 text-left text-xs font-semibold text-fg hover:bg-surface-hover"
              >
                {collapsed ? (
                  <ChevronRight size={13} aria-hidden className="shrink-0 text-fg-subtle" />
                ) : (
                  <ChevronDown size={13} aria-hidden className="shrink-0 text-fg-subtle" />
                )}
                <Folder size={13} aria-hidden className="shrink-0 text-fg-muted" />
                <span className="truncate">{g.name}</span>
                <span className="shrink-0 tabular-nums text-[11px] font-normal text-fg-subtle">
                  {g.items.length}
                </span>
                {removedCount > 0 ? (
                  <Badge variant="warning" className="ml-auto shrink-0 text-[10px]">
                    {tn(removedCount, "{count} removed", "{count} removed")}
                  </Badge>
                ) : null}
              </button>
              {g.addonId ? (
                <Button
                  variant="ghost"
                  size="icon"
                  className="size-6 shrink-0"
                  aria-label={t("Manage {folder} import", { folder: g.name })}
                  onClick={() => onManageAddon(g.addonId!)}
                >
                  <RefreshCw size={12} />
                </Button>
              ) : null}
            </div>
            {!collapsed ? (
              <ul className="mt-1 space-y-1">
                {g.items.map((c) => (
                  <CollectionRow
                    key={c.id}
                    collection={c}
                    owner={c.ownerUserId ? viewerName(c.ownerUserId) : undefined}
                    selected={selectedId === c.id}
                    selection={rowSelection}
                    onSelect={onSelect}
                  />
                ))}
              </ul>
            ) : null}
          </section>
        );
      })}
    </div>
  );
}

function CollectionRow({
  collection: c,
  owner,
  selected,
  selection,
  onSelect,
}: {
  collection: CollectionSpec;
  owner?: string;
  selected: boolean;
  selection?: CardSelection;
  onSelect: (id: string) => void;
}) {
  const removed = Boolean(c.addonSync?.removed);
  return (
    <li className="relative">
      {selection && c.id && (
        <label className="absolute inset-y-0 start-0 z-10 grid w-10 cursor-pointer place-items-center">
          <CollectionCheckbox collection={c} selection={selection} />
        </label>
      )}
      <button
        type="button"
        onClick={(e) => (selection ? selection.toggle(c.id!, e.shiftKey) : onSelect(c.id!))}
        aria-label={
          selection ? t("Select {name}", { name: c.name }) : t("Preview {name}", { name: c.name })
        }
        aria-current={!selection && selected ? "true" : undefined}
        aria-pressed={selection ? selection.checked.has(c.id!) : undefined}
        tabIndex={selection ? -1 : undefined}
        disabled={selection?.busy}
        className={cn(
          ROW,
          (selection ? selection.checked.has(c.id!) : selected) ? ACTIVE : INACTIVE,
          selection && "ps-10",
        )}
      >
        <Artwork
          src={c.id ? api.artworkUrl(c.id, 120, c.updatedAt) : undefined}
          alt=""
          title={c.name}
          className="aspect-[2/3] w-10 shrink-0 rounded shadow-sm ring-1 ring-border"
        />
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-medium">{c.name}</span>
          <span className="mt-1 block text-[11px] text-fg-muted">
            {collectionStatus(c)}
            {c.updates ? null : ` · ${mediaLabel(c)}`}
            {owner ? ` · ${owner}` : null}
          </span>
          {c.updates && c.description ? (
            <span className="mt-1 block truncate text-[11px] text-fg-muted">
              {t(c.description)}
            </span>
          ) : null}
        </span>
        {removed ? <span className="text-xs text-warning">{t("Removed from add-on")}</span> : null}
      </button>
    </li>
  );
}
function mediaLabel(c: CollectionSpec) {
  return c.mediaType === "show"
    ? t("TV shows")
    : c.mediaType === "mixed"
      ? t("Movies & TV")
      : t("Movies");
}
function ListEmpty() {
  return (
    <p className="px-3 py-8 text-center text-xs text-fg-muted">{t("No collections to show.")}</p>
  );
}
