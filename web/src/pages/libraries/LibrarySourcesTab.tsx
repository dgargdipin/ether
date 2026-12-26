import { Button, Popover } from "@braedonsaunders/appkit-ui";
import { Ellipsis, ExternalLink, Layers, Plus, RefreshCw, Trash2 } from "lucide-react";
import { useState } from "react";
import { useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ExplainInfoButton } from "../../components/Explain";
import { ErrorPanel, LoadingRows, MutationError } from "../../components/feedback";
import { t } from "../../i18n";
import type { Source } from "../../lib/contract";
import { useAsync, useInterval, type AsyncState } from "../../lib/hooks";
import { isSourceComplete, newSourceFromDescriptor } from "../../lib/rules";
import { useStreamEvent } from "../../lib/stream";
import { MenuItem } from "../plugins/MenuItem";
import { librariesApi, type CatalogueSource, type CollectionSource, type Library } from "./api";
import { LibrarySourceIcon, SourceIcon, iptvStatusLabel, sourceLabel } from "./CatalogueSources";
import {
  FolderSourceBrowserBody,
  FolderSourceBrowserFooter,
  useFolderSourceBrowser,
} from "./FolderSourceBrowser";
import { LibraryCollectionSourceRow, collectionSupportsKind } from "./LibraryCollectionSourceRow";
import { LibraryListSourceFields, libraryListSourceID } from "./LibraryListSource";
import { LibrarySourceChoices } from "./LibrarySourceChoices";
import { LibrarySourcePicker, LibrarySourceRow, pickerDescription } from "./LibrarySourceRow";
import { FolderSourceRows } from "./FolderSourceRows";

export function canEditLibrarySources(library: Library) {
  return (
    !library.presentations.adapterOnly &&
    !library.sources?.some((id) => id.startsWith("arr:")) &&
    (library.source === "builtin" ||
      library.source === "catalogue" ||
      library.source === "collection" ||
      (library.source === "plugin" && !!library.kind?.library.catalogueField))
  );
}

const isFolder = (id: string) => /^folder:[1-9]\d*$/.test(id);

export function LibrarySourcesTab({
  library,
  onSaved,
}: {
  library: Library;
  onSaved: (saved?: Library) => Promise<void>;
}) {
  const navigate = useNavigate();
  const ids = library.sources ?? [];
  const fromCollection = library.source === "collection";
  const plugin = library.source === "plugin";
  const registry = useAsync(
    (signal) =>
      fromCollection
        ? Promise.resolve([])
        : librariesApi.catalogueSources(signal, { librarySources: plugin }),
    [JSON.stringify(ids), fromCollection, plugin],
  );
  const collections = useAsync(
    (signal) => (fromCollection ? librariesApi.listCollectionSources(signal) : Promise.resolve([])),
    [fromCollection],
  );
  useStreamEvent("plugins.changed", () => void registry.reload());
  useStreamEvent("livetv.changed", () => void registry.reload());

  const [editor, setEditor] = useState<{ id?: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [menuID, setMenuID] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const collection = collections.data?.find((item) => item.id === library.collectionId);
  const fixed =
    library.source === "builtin"
      ? library.mediaType === "show"
        ? "tmdb-tv"
        : "tmdb-movies"
      : undefined;
  const load = fromCollection ? collections : registry;

  const attached = registry.data?.filter((source) => ids.includes(source.id)) ?? [];
  const editedSource = attached.find((source) => source.id === editor?.id);
  useInterval(
    registry.reloadIfIdle,
    attached.some(
      (source) => source.health === "loading" || (source.parameters && source.health === "unknown"),
    )
      ? 3000
      : null,
  );

  const mutate = async (action: () => Promise<void>) => {
    setMenuID(null);
    setBusy(true);
    setError(null);
    try {
      await action();
    } catch (error) {
      setError(error);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-3">
      {!fromCollection ? (
        <div className="flex justify-end">
          <Button variant="outline" disabled={busy} onClick={() => setEditor({})}>
            <Plus size={16} />
            {t("Add source")}
          </Button>
        </div>
      ) : null}
      <MutationError error={error} />
      {load.loading && !load.data ? <LoadingRows rows={2} /> : null}
      {load.error ? <ErrorPanel error={load.error} onRetry={() => void load.reload()} /> : null}
      {load.data && !fromCollection && ids.length === 0 ? (
        <p className="text-sm text-fg-muted">{t("No sources yet")}</p>
      ) : null}
      {load.data && (fromCollection || ids.length > 0) ? (
        <FolderSourceRows
          libraryId={library.id}
          sources={ids}
          inSourcesTab
          onChanged={() => void onSaved()}
        >
          {fromCollection ? (
            <li className="flex items-center gap-2" data-setting="library-collection-source">
              {collection ? (
                <LibraryCollectionSourceRow collection={collection} onClick={() => setEditor({})} />
              ) : (
                <LibrarySourceRow
                  icon={<Layers size={18} />}
                  title={t("Collection")}
                  description={t("Unavailable")}
                  muted
                  onClick={() => setEditor({})}
                />
              )}
              <ExplainInfoButton id="library-collection-source" />
            </li>
          ) : (
            ids
              .filter((id) => !isFolder(id))
              .map((id) => {
                const source = attached.find((entry) => entry.id === id);
                const iptv = source?.group === "iptv";
                const manageHref = iptv
                  ? source.integrationId
                    ? `/sources/iptv?source=${encodeURIComponent(source.integrationId)}`
                    : "/sources/iptv"
                  : source?.pluginId
                    ? `/plugins/installed?plugin=${encodeURIComponent(source.pluginId)}&tab=setup`
                    : id === "tmdb-movies" || id === "tmdb-tv"
                      ? "/services/tmdb"
                      : "/services/overview";
                const label = source ? sourceLabel(source) : t("Source");
                const unavailable = !source || source.enabled === false;
                const details = iptv
                  ? iptvStatusLabel(source, library.mediaType)
                  : source
                    ? pickerDescription(source, library.mediaType)
                    : "";
                const description = [unavailable ? t("Unavailable") : "", details]
                  .filter(Boolean)
                  .join(" · ");
                return (
                  <li key={id}>
                    <LibrarySourceRow
                      icon={
                        source ? (
                          <SourceIcon source={source} />
                        ) : (
                          <LibrarySourceIcon library={library} />
                        )
                      }
                      title={label}
                      description={description}
                      disabled={busy}
                      muted={unavailable}
                      onClick={() => setEditor({ id })}
                      actions={
                        <Popover
                          open={menuID === id}
                          onOpenChange={(open) => setMenuID(open ? id : null)}
                          align="end"
                          className="w-56 p-1"
                          trigger={
                            <Button
                              size="sm"
                              variant="ghost"
                              aria-label={t("More actions")}
                              aria-haspopup="menu"
                              aria-expanded={menuID === id}
                              disabled={busy}
                              onClick={() => setMenuID(menuID === id ? null : id)}
                            >
                              <Ellipsis size={18} />
                            </Button>
                          }
                        >
                          <div role="menu" aria-label={label}>
                            {iptv || source?.parameters ? (
                              <MenuItem
                                icon={<RefreshCw size={14} />}
                                label={source.health === "loading" ? t("Syncing…") : t("Sync now")}
                                disabled={source.health === "loading" || (iptv && !source.enabled)}
                                onClick={() =>
                                  void mutate(async () => {
                                    if (iptv) await librariesApi.syncCatalogueSource(id);
                                    else await librariesApi.sync(library.id);
                                    await registry.reload();
                                  })
                                }
                              />
                            ) : null}
                            <MenuItem
                              icon={<ExternalLink size={14} />}
                              label={
                                iptv
                                  ? t("Manage in IPTV")
                                  : source?.pluginId
                                    ? t("Manage {app}", { app: source.owner })
                                    : t("Manage in Integrations")
                              }
                              onClick={() => {
                                setMenuID(null);
                                navigate(manageHref);
                              }}
                            />
                            {id !== fixed ? (
                              <MenuItem
                                icon={<Trash2 size={14} />}
                                label={t("Remove")}
                                danger
                                disabled={ids.length <= 1}
                                onClick={() =>
                                  void mutate(async () => {
                                    await onSaved(
                                      await librariesApi.patch(library.id, {
                                        sources: ids.filter((item) => item !== id),
                                      }),
                                    );
                                  })
                                }
                              />
                            ) : null}
                          </div>
                        </Popover>
                      }
                    />
                  </li>
                );
              })
          )}
        </FolderSourceRows>
      ) : null}
      {load.data && (fromCollection || ids.length === 1) ? (
        <p className="text-sm text-fg-muted">{t("A library needs at least one source.")}</p>
      ) : null}
      {editor?.id && editor.id === fixed ? (
        <Drawer
          open
          size="lg"
          title={editedSource ? sourceLabel(editedSource) : t("Source")}
          onClose={() => setEditor(null)}
          footer={<Button onClick={() => setEditor(null)}>{t("Close")}</Button>}
        >
          <p className="text-sm text-fg-muted">
            {editedSource && editedSource.enabled !== false
              ? pickerDescription(editedSource, library.mediaType)
              : t("Unavailable")}
          </p>
        </Drawer>
      ) : editor ? (
        <LibrarySourceDrawer
          library={library}
          sourceID={editor.id}
          source={editedSource}
          collections={collections}
          onClose={() => setEditor(null)}
          onSaved={async (saved) => {
            await onSaved(saved);
            await registry.reload();
          }}
        />
      ) : null}
    </div>
  );
}

function LibrarySourceDrawer({
  library,
  sourceID,
  source,
  collections,
  onClose,
  onSaved,
}: {
  library: Library;
  sourceID?: string;
  source?: CatalogueSource;
  collections: AsyncState<CollectionSource[]>;
  onClose: () => void;
  onSaved: (saved?: Library) => Promise<void>;
}) {
  const ids = library.sources ?? [];
  const plugin = library.source === "plugin";
  const fromCollection = library.source === "collection";
  const editing = !!sourceID || fromCollection;
  const preferredType = library.mediaType || source?.mediaTypes[0] || "movie";
  const [search, setSearch] = useState("");
  const [choice, setChoice] = useState(source?.parameters ? source : null);
  const [parameters, setParameters] = useState<Source | undefined>(source?.parameters);
  const [type, setType] = useState(preferredType);
  const [collection, setCollection] = useState(library.collectionId);
  const [browsing, setBrowsing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const picker = useAsync(
    (signal) =>
      fromCollection
        ? Promise.resolve(undefined)
        : librariesApi.catalogueSourcesRegistry(signal, { picker: true, librarySources: plugin }),
    [fromCollection, plugin],
  );
  useStreamEvent("plugins.changed", () => void picker.reload());
  useStreamEvent("livetv.changed", () => void picker.reload());
  const nextID = choice && (parameters ? libraryListSourceID(type, parameters) : choice.id);
  const folderAllowed = !plugin && !fromCollection;
  const close = () => {
    if (!busy && !folderBrowser.saving) onClose();
  };
  const folderBrowser = useFolderSourceBrowser({
    active: browsing,
    onClose,
    onSave: async (path) => {
      const saved = await librariesApi.patch(library.id, {
        sources: sourceID ? ids.filter((item) => item !== sourceID) : ids,
        folderPaths: [path],
      });
      await onSaved(saved);
    },
  });
  const save = async () => {
    if (busy || (fromCollection ? !collection : !nextID)) return;
    setBusy(true);
    setError(null);
    try {
      const saved = await librariesApi.patch(
        library.id,
        fromCollection
          ? { collectionId: collection }
          : {
              sources: sourceID
                ? ids.map((id) => (id === sourceID ? nextID : id))
                : [...ids, nextID],
            },
      );
      await onSaved(saved);
      onClose();
    } catch (error) {
      setError(error);
    } finally {
      setBusy(false);
    }
  };
  const options = picker.data?.sources.filter((option) => {
    if (option.group === "folder" || option.group === "collection" || option.group === "arr")
      return false;
    if (plugin)
      return (
        option.selectable &&
        option.enabled &&
        option.pluginId === library.pluginId &&
        option.kindKey === library.kindKey
      );
    if (option.group === "plugin" && !option.descriptor) return false;
    return library.mediaType
      ? option.mediaTypes.includes(library.mediaType)
      : option.mediaTypes.some((kind) => kind === "movie" || kind === "show");
  });

  return (
    <Drawer
      open
      size="lg"
      title={editing ? t("Change source") : t("Add source")}
      onClose={close}
      footer={
        browsing ? (
          <FolderSourceBrowserFooter
            browser={folderBrowser}
            submitLabel={editing ? t("Save") : t("Add folder")}
            onBack={() => setBrowsing(false)}
            onCancel={close}
          />
        ) : (
          <div className="flex w-full flex-wrap justify-end gap-2">
            {choice?.descriptor && !fromCollection ? (
              <Button
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  setChoice(null);
                  setParameters(undefined);
                }}
              >
                {t("Back")}
              </Button>
            ) : null}
            <Button variant="ghost" disabled={busy} onClick={close}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={
                busy ||
                (fromCollection
                  ? !collection || collection === library.collectionId
                  : !nextID ||
                    nextID === sourceID ||
                    ids.includes(nextID) ||
                    (!!parameters && !isSourceComplete(parameters)))
              }
              onClick={() => void save()}
            >
              {t("Save")}
            </Button>
          </div>
        )
      }
    >
      <MutationError error={error} />
      {browsing ? (
        <FolderSourceBrowserBody browser={folderBrowser} />
      ) : fromCollection ? (
        <LibrarySourcePicker search={search} onSearch={setSearch}>
          {collections.error ? (
            <ErrorPanel error={collections.error} onRetry={() => void collections.reload()} />
          ) : null}
          {collections.loading && !collections.data ? <LoadingRows rows={2} /> : null}
          <div className="space-y-2">
            {collections.data
              ?.filter(
                (item) =>
                  collectionSupportsKind(item, preferredType) &&
                  item.name.toLocaleLowerCase().includes(search.trim().toLocaleLowerCase()),
              )
              .map((item) => (
                <LibraryCollectionSourceRow
                  key={item.id}
                  collection={item}
                  current={item.id === collection}
                  disabled={busy}
                  onClick={() => setCollection(item.id)}
                />
              ))}
          </div>
        </LibrarySourcePicker>
      ) : choice?.descriptor && parameters ? (
        <LibraryListSourceFields
          choice={choice}
          source={parameters}
          onChange={setParameters}
          type={type}
          onType={library.mediaType ? undefined : setType}
          kinds={picker.data?.kinds}
        />
      ) : (
        <LibrarySourceChoices
          search={search}
          onSearch={setSearch}
          sources={options}
          loading={picker.loading}
          error={picker.error}
          onRetry={() => void picker.reload()}
          onClose={close}
          onFolders={folderAllowed ? () => setBrowsing(true) : undefined}
          busy={busy}
          picked={choice ? [choice] : []}
          isDisabled={(option) => ids.includes(option.id) || option.enabled === false}
          onPick={(option) => {
            const media =
              library.mediaType ||
              (option.mediaTypes.includes(preferredType)
                ? preferredType
                : (option.mediaTypes[0] ?? "movie"));
            setChoice(option);
            setType(media);
            setParameters(
              option.descriptor
                ? newSourceFromDescriptor(option.descriptor, media === "show" ? "show" : "movie")
                : undefined,
            );
          }}
        />
      )}
    </Drawer>
  );
}
