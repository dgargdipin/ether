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
  ArrowDownUp,
  ArrowRight,
  ChevronDown,
  ChevronRight,
  Copy,
  ListChecks,
  Folder,
  Heart,
  Layers,
  LayoutGrid,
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
import { ChipGroup } from "../../components/fields";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { PanelHead, Workspace } from "../../components/workspace";
import { api, errorMessage, type CollectionBulkAction } from "../../lib/api";
import type { CollectionOrder, CollectionSpec } from "../../lib/contract";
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
import { DragHandle, SortableList, type DragHandleProps } from "../../components/Sortable";
import { librariesApi, type Library } from "../libraries/api";

// Use the declared scope, as the console's library tab preview does.
function collectionMatchesLibrary(spec: CollectionSpec, library: Library) {
  const kind =
    library.pluginId && library.kindKey
      ? `plugin:${library.pluginId}:${library.kindKey}`
      : library.mediaType;
  const typeMatches = !spec.mediaType || spec.mediaType === "mixed" || spec.mediaType === kind;
  const scope = spec.contentScope;
  if (!scope?.length) return typeMatches;
  return (
    scope.includes("all") ||
    scope.includes(`library:${library.id}`) ||
    (kind !== undefined && scope.includes(kind)) ||
    (library.source === "builtin" &&
      typeMatches &&
      scope.some((value) => /^library:[1-9]\d*$/.test(value)))
  );
}

type FavoriteControls = {
  pending: ReadonlyMap<string, boolean>;
  toggle: (collection: CollectionSpec) => void;
};

type Filter = "all" | "shown" | "hidden" | "favorites";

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
  const [libraryFilter, setLibraryFilter] = useState(0);
  const libraries = useAsync((signal) => librariesApi.list(signal), []);
  const selectedLibrary = libraries.data?.find((library) => library.id === libraryFilter);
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
  const favoriteWrites = useRef(new Map<string, { favorite: boolean }>());
  const collections = useAsync(async () => {
    const writesAtStart = new Map(favoriteWrites.current);
    const list = await api.collections();
    // A list request that overlapped a save may still contain the old heart.
    return list.map((c) => {
      if (!c.id) return c;
      const write = favoriteWrites.current.get(c.id);
      return write && write !== writesAtStart.get(c.id) ? { ...c, ...write } : c;
    });
  }, []);
  const order = useAsync(() => api.collectionOrder(), []);
  const [savingOrder, setSavingOrder] = useState(false);
  const mode = order.data?.mode ?? "existing";
  const saveOrder = async (nextMode: CollectionOrder, ids?: string[]) => {
    setSavingOrder(true);
    if (selected?.id && !params.has("collection")) {
      const next = new URLSearchParams(params);
      next.set("collection", selected.id);
      setParams(next, { replace: true });
    }
    try {
      order.setData(await api.setCollectionOrder(nextMode, ids));
      await collections.reload();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setSavingOrder(false);
    }
  };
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
      void libraries.reload();
      void order.reload();
      setDrafts(loadUnsavedNewDrafts());
    }
    wasActive.current = active;
  }, [active, collections.reload, libraries.reload, order.reload]);
  const [pendingFavorites, setPendingFavorites] = useState(new Map<string, boolean>());
  const favorites: FavoriteControls = {
    pending: pendingFavorites,
    toggle: async (c) => {
      const id = c.id!;
      if (pendingFavorites.has(id)) return;
      const favorite = !c.favorite;
      setPendingFavorites((previous) => new Map(previous).set(id, favorite));
      try {
        await api.setCollectionFavorite(id, favorite);
        favoriteWrites.current.set(id, { favorite });
        collections.setData((list) =>
          (list ?? []).map((item) => (item.id === id ? { ...item, favorite } : item)),
        );
      } catch (e) {
        toast.error(t("That didn't work"), { description: errorMessage(e) });
      } finally {
        setPendingFavorites((previous) => {
          const next = new Map(previous);
          next.delete(id);
          return next;
        });
      }
    },
  };
  const mine = (collections.data ?? []).map((c) =>
    c.id && pendingFavorites.has(c.id) ? { ...c, favorite: pendingFavorites.get(c.id) } : c,
  );
  const needle = q.trim().toLowerCase();
  const match = (s: { name: string; description?: string; folder?: string }) =>
    !needle || `${s.name} ${s.description ?? ""} ${s.folder ?? ""}`.toLowerCase().includes(needle);
  const inLibrary = (spec: CollectionSpec) =>
    !selectedLibrary || collectionMatchesLibrary(spec, selectedLibrary);
  const items = mine.filter(
    (c) =>
      match(c) &&
      inLibrary(c) &&
      (filter === "all" ||
        (filter === "favorites" ? c.favorite : c.browseInApps === (filter === "shown"))),
  );
  const ordered = items;
  const reorder = (nextItems: CollectionSpec[]) => {
    const visible = new Set(nextItems.map((c) => c.id));
    let index = 0;
    const ids = mine.map((c) => (visible.has(c.id) ? nextItems[index++]!.id! : c.id!));
    void saveOrder("custom", ids);
  };
  const selected =
    ordered.find((c) => c.id === params.get("collection")) ??
    (needle ? ordered.find((c) => c.name.trim().toLowerCase() === needle) : undefined) ??
    ordered[0];
  const selectMode = selecting;
  const visibleDrafts =
    filter !== "all"
      ? []
      : drafts.filter(
          ({ draft }) =>
            inLibrary(draft.value) &&
            match({ ...draft.value, name: draft.value.name || t("Untitled collection") }),
        );
  const matchedIds = items.flatMap((c) => (c.id ? [c.id] : []));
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
  const select = (id: string) => {
    const p = new URLSearchParams(params);
    p.set("collection", id);
    p.delete("view");
    setParams(p);
    if (window.matchMedia("(max-width: 1023px)").matches)
      document
        .querySelector(`[aria-label="${previewLabel.replace(/"/g, '\\"')}"]`)
        ?.scrollIntoView({ block: "start", behavior: "smooth" });
  };
  const collectionContext: Record<string, string> = {};
  for (const key of ["fromLibrary", "page", "editing"] as const) {
    const value = params.get(key);
    if (value) collectionContext[key] = value;
  }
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
        (list ?? []).map((item) =>
          item.id === reset.id ? { ...reset, favorite: item.favorite } : item,
        ),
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
                      if (params.has("collection")) {
                        const next = new URLSearchParams(params);
                        next.delete("collection");
                        setParams(next, { replace: true });
                      }
                    }}
                    placeholder={t("Find a collection…")}
                    aria-label={t("Search collections")}
                    className="h-8 pl-7 text-sm"
                  />
                </div>
                <ToolbarPicker
                  ariaLabel={t("Collection visibility")}
                  className="max-w-[38%] shrink-0 px-1.5"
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
                    { value: "favorites", label: t("Favourites") },
                  ]}
                />
                <ToolbarPicker<CollectionOrder>
                  ariaLabel={t("Order")}
                  iconOnly
                  trigger={<ArrowDownUp size={15} className="shrink-0" aria-hidden />}
                  className="shrink-0 gap-0.5 px-1"
                  value={mode}
                  disabled={savingOrder || !collections.data || (selectMode && busy)}
                  onChange={(value) => {
                    resetSelection();
                    void saveOrder(value);
                  }}
                  options={[
                    { value: "existing", label: t("Original order") },
                    { value: "alphabetical", label: t("Alphabetical") },
                    { value: "newest", label: t("Newest collections") },
                    { value: "updated", label: t("Recently updated") },
                    { value: "size", label: t("Most titles") },
                    { value: "custom", label: t("Custom") },
                  ]}
                />
              </div>
              {!!libraries.data?.length && (
                <fieldset
                  disabled={selectMode && busy}
                  className="app-scroll max-h-32 min-w-0 overflow-y-auto p-0.5"
                >
                  <ChipGroup
                    ariaLabel={t("Library")}
                    size="sm"
                    value={[selectedLibrary?.id ?? 0]}
                    options={[
                      { value: 0, label: t("All libraries") },
                      ...libraries.data.map((library) => ({
                        value: library.id,
                        label: library.name,
                      })),
                    ]}
                    onChange={(next) => {
                      resetSelection();
                      setLibraryFilter(next.at(-1) ?? 0);
                    }}
                  />
                </fieldset>
              )}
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
                selectMode && "pb-28 max-lg:pb-3",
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
                  <CollectionList
                    items={items}
                    favorites={favorites}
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
                    custom={mode === "custom"}
                    canReorder={!savingOrder && !selectMode}
                    onReorder={reorder}
                  />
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
                  <span>{t("Place rows on Home Screens")}</span>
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
          ) : selected ? (
            <CollectionDetail
              key={selected.id}
              spec={selected}
              onMembersChanged={selectMode ? undefined : () => void collections.reload()}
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
  favorites,
  viewerName,
  selectedId,
  selection,
  onToggleChecked,
  collapsedFolders,
  onToggleFolder,
  onSelect,
  onManageAddon,
  custom,
  canReorder,
  onReorder,
}: {
  items: CollectionSpec[];
  favorites: FavoriteControls;
  viewerName: (id: number) => string;
  selectedId?: string;
  selection?: CardSelection;
  onToggleChecked: (id: string, order: string[], range?: boolean) => void;
  collapsedFolders: Set<string>;
  onToggleFolder: (folder: string) => void;
  onSelect: (id: string) => void;
  onManageAddon: (addonId: string) => void;
  custom: boolean;
  canReorder: boolean;
  onReorder: (items: CollectionSpec[]) => void;
}) {
  const category = (c: CollectionSpec) =>
    c.rowPluginId
      ? t("From {plugin}", { plugin: c.rowPluginName || c.rowPluginId })
      : c.builtIn
        ? t("Built in")
        : c.ownerUserId
          ? t("Viewers’ own collections")
          : t("Your library");
  const groups: { category: string; folder: string; start: number; items: CollectionSpec[] }[] = [];
  for (const [index, c] of items.entries()) {
    const label = category(c);
    const folder = c.folder?.trim() ?? "";
    const previous = groups.at(-1);
    if (previous?.category === label && previous.folder.toLowerCase() === folder.toLowerCase()) {
      previous.items.push(c);
    } else {
      groups.push({ category: label, folder, start: index, items: [c] });
    }
  }
  const rowSelection = selection && {
    ...selection,
    toggle: (id: string, range?: boolean) =>
      onToggleChecked(
        id,
        groups.flatMap((g) => (collapsedFolders.has(g.folder) ? [] : g.items.map((c) => c.id!))),
        range,
      ),
  };

  return (
    <SortableList
      items={items}
      getId={(c) => c.id!}
      canDrag={() => canReorder}
      onReorder={onReorder}
      className="space-y-2"
      renderItem={(c, handle) => (
        <ul>
          <CollectionRow
            collection={c}
            favorites={favorites}
            owner={c.ownerUserId ? viewerName(c.ownerUserId) : undefined}
            selected={selectedId === c.id}
            selection={rowSelection}
            onSelect={onSelect}
            handle={canReorder || custom ? handle : undefined}
            custom={custom}
          />
        </ul>
      )}
      renderRows={(rows) =>
        groups.map((g, index) => {
          const collapsed = collapsedFolders.has(g.folder);
          const label = groups[index - 1]?.category !== g.category;
          const addonId = g.items.find((c) => c.addonSync?.addonId)?.addonSync?.addonId;
          const removed = g.items.filter((c) => c.addonSync?.removed).length;
          return (
            <section key={g.items[0]?.id} aria-label={label ? g.category : undefined}>
              {label && <h2 className="px-2 text-[11px] text-fg-subtle">{g.category}</h2>}
              <div
                className={cn(g.folder && "rounded-lg border border-border/70 bg-bg-subtle/40 p-1")}
              >
                {g.folder && (
                  <div className="flex items-center gap-1 px-1 py-1">
                    <button
                      type="button"
                      onClick={() => onToggleFolder(g.folder)}
                      aria-expanded={!collapsed}
                      className="flex min-w-0 flex-1 items-center gap-1.5 rounded px-1 py-0.5 text-left text-xs font-semibold text-fg hover:bg-surface-hover"
                    >
                      {collapsed ? (
                        <ChevronRight size={13} aria-hidden />
                      ) : (
                        <ChevronDown size={13} aria-hidden />
                      )}
                      <Folder size={13} aria-hidden />
                      <span className="truncate">{g.folder}</span>
                      <span className="text-fg-subtle">{g.items.length}</span>
                      {removed > 0 && (
                        <Badge variant="warning" className="ml-auto shrink-0 text-[10px]">
                          {tn(removed, "{count} removed", "{count} removed")}
                        </Badge>
                      )}
                    </button>
                    {addonId && (
                      <Button
                        variant="ghost"
                        size="icon"
                        className="size-6 shrink-0"
                        aria-label={t("Manage {folder} import", { folder: g.folder })}
                        onClick={() => onManageAddon(addonId)}
                      >
                        <RefreshCw size={12} />
                      </Button>
                    )}
                  </div>
                )}
                {!collapsed && (
                  <div className="space-y-1">{rows.slice(g.start, g.start + g.items.length)}</div>
                )}
              </div>
            </section>
          );
        })
      }
    />
  );
}

function CollectionRow({
  collection: c,
  favorites,
  owner,
  selected,
  selection,
  onSelect,
  handle,
  custom,
}: {
  collection: CollectionSpec;
  favorites: FavoriteControls;
  owner?: string;
  selected: boolean;
  selection?: CardSelection;
  onSelect: (id: string) => void;
  handle?: DragHandleProps;
  custom: boolean;
}) {
  const removed = Boolean(c.addonSync?.removed);
  return (
    <li className="group relative">
      {!selection && handle && (
        <DragHandle
          handle={handle}
          label={t("Move {name}", { name: c.name })}
          className={cn(
            "absolute start-1 top-1/2 z-10 -translate-y-1/2",
            !custom && "opacity-0 group-hover:opacity-100 focus:opacity-100",
          )}
        />
      )}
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
          (selection || handle) && "ps-10",
          c.id && "pe-11",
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
      {c.id && (
        <Button
          variant="ghost"
          size="icon"
          className={cn(
            "absolute end-2 top-1/2 size-8 -translate-y-1/2",
            c.favorite && "text-primary",
          )}
          aria-label={c.favorite ? t("Remove from favorites") : t("Add to favorites")}
          aria-disabled={favorites.pending.has(c.id)}
          onClick={() => favorites.toggle(c)}
        >
          <Heart size={16} className={c.favorite ? "fill-current" : undefined} aria-hidden />
        </Button>
      )}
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
