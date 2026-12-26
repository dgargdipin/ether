import { isRuleComplete, isSourceComplete, newSourceFromDescriptor } from "../../lib/rules";
import { sourceName, sourceLabel } from "./CatalogueSources";
import { Button, toast } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, ListFilter, LibraryBig } from "lucide-react";
import { useEffect, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { getLocale, t } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import {
  librariesApi,
  libraryKindLabel,
  type CatalogueSource,
  type CollectionSource,
  type Library,
  type LibraryKind,
} from "./api";
import { RulesPanel, type VisibilityRule } from "./browser/LibraryVisibility";
import { useStreamEvent } from "../../lib/stream";
import { LibraryMetadataSource } from "./LibraryMetadataSource";
import {
  FolderSourceBrowserBody,
  FolderSourceBrowserFooter,
  useFolderSourceBrowser,
} from "./FolderSourceBrowser";
import type { LocalPreviewCounts } from "./localFoldersApi";
import { TitlesComeFrom } from "./TitlesComeFrom";
import { libraryListSourceID, LibraryListSourceFields } from "./LibraryListSource";
import { LibraryCollectionSourceRow } from "./LibraryCollectionSourceRow";
import { LibrarySourceChoices } from "./LibrarySourceChoices";

function inferFolderMediaType(
  folderPaths: string[],
  previews: Record<string, LocalPreviewCounts>,
): string {
  let movies = 0;
  let shows = 0;
  let personal = 0;
  let hasAny = false;
  for (const path of folderPaths) {
    const counts = previews[path];
    if (!counts) continue;
    hasAny = true;
    movies += counts.movies;
    shows += counts.shows;
    personal += counts.personal;
  }
  if (!hasAny) return "";
  if (movies === 0 && shows === 0 && personal > 0) return "home-video";
  if (movies > 0 && shows === 0 && personal === 0) return "movie";
  if (shows > 0 && movies === 0 && personal === 0) return "show";
  return "";
}

/**
 * Create a library from the Libraries page: first choose where titles come
 * from (TMDB catalogue, local folders, or an installed content-kind plugin),
 * then either add visible rules, pick folders, or walk the plugin's setup wizard.
 */
export function NewLibraryDrawer({
  startWithFolder = false,
  onClose,
  onCreated,
  onPluginOpened,
}: {
  startWithFolder?: boolean;
  onClose: () => void;
  onCreated: (lib: Library) => void;
  onPluginOpened: (libId?: number) => void;
}) {
  const [step, setStep] = useState<"source" | "narrow" | "tmdb" | "all" | "collection" | "anime">(
    "source",
  );
  const navigate = useNavigate();
  const [search, setSearch] = useState("");
  const [picked, setPicked] = useState<CatalogueSource[]>([]);
  const [folderPaths, setFolderPaths] = useState<string[]>([]);
  const [folderPreviews, setFolderPreviews] = useState<Record<string, LocalPreviewCounts>>({});
  const [browsing, setBrowsing] = useState(startWithFolder);
  const selected = picked[0];
  const [pluginChoice, setPluginChoice] = useState<{ library: Library; sources: string[] } | null>(
    null,
  );
  const [busy, setBusy] = useState(false);
  const registry = useAsync(
    (signal) => librariesApi.catalogueSourcesRegistry(signal, { picker: true }),
    [],
  );
  useStreamEvent("plugins.changed", () => {
    void registry.reload();
  });
  useStreamEvent("livetv.changed", () => {
    void registry.reload();
  });
  const folderBrowser = useFolderSourceBrowser({
    active: browsing,
    onClose: () => setBrowsing(false),
    onSave: async (path, preview) => {
      setFolderPaths((current) => (current.includes(path) ? current : [...current, path]));
      setFolderPreviews((current) => ({ ...current, [path]: preview }));
    },
  });
  const registeredKinds = registry.data?.kinds;
  if (pluginChoice) {
    const save = async () => {
      setBusy(true);
      try {
        await librariesApi.patch(pluginChoice.library.id, { sources: pluginChoice.sources });
        onPluginOpened(pluginChoice.library.id);
      } catch (error) {
        toast.error(errorMessage(error));
      } finally {
        setBusy(false);
      }
    };
    return (
      <Drawer
        open
        title={pluginChoice.library.name}
        onClose={onClose}
        footer={
          <div className="flex w-full flex-wrap justify-between gap-2">
            <Button variant="ghost" onClick={() => setPluginChoice(null)}>
              {t("Back")}
            </Button>
            <Button disabled={busy} onClick={() => void save()}>
              {t("Save")}
            </Button>
          </div>
        }
      >
        <TitlesComeFrom
          library={pluginChoice.library}
          sources={pluginChoice.sources}
          onChange={(next) => setPluginChoice({ ...pluginChoice, sources: next })}
        />
      </Drawer>
    );
  }
  if (step === "tmdb" || step === "all") {
    const choices = picked.filter((source) => source.descriptor);
    const baseKinds = registeredKinds ?? [
      { key: "movie", label: "Movies" },
      { key: "show", label: "TV shows" },
    ];
    const kinds = baseKinds.filter((kind) =>
      picked.every((source) => source.mediaTypes.includes(kind.key)),
    );
    const canMix =
      !choices.length &&
      picked.every(
        (source) =>
          source.group !== "arr" &&
          source.mediaTypes.some((kind) => kind === "movie" || kind === "show"),
      );
    if (!picked.length) {
      if (kinds.every((kind) => kind.key !== "")) {
        kinds.unshift({ key: "", label: "Movies & TV shows" });
      }
      if (kinds.every((kind) => kind.key !== "home-video")) {
        kinds.push({ key: "home-video", label: "Home videos" });
      }
    } else if (canMix) {
      const hasMovie = picked.some((source) => source.mediaTypes.includes("movie"));
      const hasShow = picked.some((source) => source.mediaTypes.includes("show"));
      if (hasMovie && hasShow && kinds.every((kind) => kind.key !== "")) {
        kinds.push({ key: "", label: "Movies & TV shows" });
      }
    }
    const defaultMediaType = !picked.length
      ? inferFolderMediaType(folderPaths, folderPreviews)
      : kinds[0]?.key;
    return (
      <LibraryEditor
        sources={picked.filter((source) => !source.descriptor).map((source) => source.id)}
        sourceNames={[...picked.map(sourceLabel), ...folderPaths]}
        folderPaths={folderPaths}
        listSources={choices}
        kinds={kinds}
        allTitles={step === "all"}
        initialName={
          selected?.group === "arr" || selected?.group === "iptv" ? sourceName(selected) : undefined
        }
        mediaType={defaultMediaType}
        onBack={() => setStep("narrow")}
        onClose={onClose}
        onCreated={onCreated}
      />
    );
  }
  if (step === "anime")
    return (
      <LibraryEditor
        kinds={registeredKinds?.filter((kind) => kind.key === "movie" || kind.key === "show")}
        mediaType="show"
        initialName={t("Anime")}
        initialRules={[
          {
            name: t("Anime keyword"),
            action: "show",
            mediaType: "show",
            match: "all",
            rules: [{ field: "keyword", op: "in", value: ["anime"] }],
          },
          {
            name: t("Japanese animation"),
            action: "show",
            mediaType: "show",
            match: "all",
            rules: [
              {
                field: "language",
                op: "in",
                value: ["ja"],
                label: new Intl.DisplayNames([getLocale()], { type: "language" }).of("ja"),
              },
              { field: "genre", op: "in", value: ["Animation"] },
            ],
          },
        ]}
        initialFallback="hide"
        onBack={() => setStep("source")}
        onClose={onClose}
        onCreated={onCreated}
      />
    );
  if (step === "collection")
    return (
      <CollectionLibraryEditor
        onBack={() => setStep("source")}
        onClose={onClose}
        onCreated={onCreated}
      />
    );

  const pick = async (source: CatalogueSource) => {
    if (source.group === "collection") {
      setStep("collection");
      return;
    }
    if (source.group !== "plugin" || !source.pluginId || source.descriptor) {
      setPicked((current) =>
        current.some((item) => item.id === source.id)
          ? current.filter((item) => item.id !== source.id)
          : [...current, source],
      );
      return;
    }
    setBusy(true);
    try {
      const setup = await librariesApi.ensurePluginSetup(source.pluginId, source.kindKey);
      const libId = setup.libraries.find((lib) => lib.kindKey === source.kindKey)?.id;
      if (!setup.steps.length) {
        if (libId && source.selectable) {
          const library = await librariesApi.get(libId);
          setPluginChoice({ library, sources: [source.id] });
          return;
        }
        onPluginOpened(libId);
        return;
      }
      onClose();
      navigate(`/plugins/installed?plugin=${encodeURIComponent(source.pluginId)}&tab=setup`);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const card =
    "flex w-full items-center gap-3 rounded-xl border border-border p-4 text-left hover:bg-surface-hover";
  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library")}
      size="lg"
      footer={
        browsing ? (
          <FolderSourceBrowserFooter
            browser={folderBrowser}
            submitLabel={t("Add folder")}
            onBack={() => setBrowsing(false)}
            onCancel={onClose}
          />
        ) : (
          <div className="flex w-full flex-wrap items-center justify-between gap-3">
            {step === "narrow" ? (
              <Button variant="ghost" onClick={() => setStep("source")}>
                <ArrowLeft size={14} />
                {t("Back")}
              </Button>
            ) : (
              <span />
            )}
            <div className="flex gap-2">
              <Button variant="ghost" onClick={onClose}>
                {t("Cancel")}
              </Button>
              {step === "source" ? (
                <Button
                  disabled={picked.length + folderPaths.length === 0}
                  onClick={() => setStep("narrow")}
                >
                  {t("Continue")}
                </Button>
              ) : null}
            </div>
          </div>
        )
      }
    >
      {browsing ? (
        <FolderSourceBrowserBody browser={folderBrowser} />
      ) : step === "narrow" ? (
        <div className="space-y-3">
          <p className="font-medium">{t("What goes in it")}</p>

          {[
            {
              key: "all" as const,
              label: t("Everything from this source"),
              description: t("Include every title this source provides."),
              icon: <LibraryBig size={20} />,
            },
            {
              key: "tmdb" as const,
              label: t("Add rules"),
              description: t("Narrow it with genres, years, ratings, or keywords."),
              icon: <ListFilter size={20} />,
            },
          ].map((option) => (
            <button
              key={option.key}
              type="button"
              className={card}
              onClick={() => setStep(option.key)}
            >
              {option.icon}
              <span>
                <span className="block font-medium">{option.label}</span>
                <span className="block text-sm text-fg-muted">{option.description}</span>
              </span>
            </button>
          ))}
        </div>
      ) : (
        <LibrarySourceChoices
          heading={t("Where do titles come from?")}
          search={search}
          onSearch={setSearch}
          sources={registry.data?.sources}
          loading={registry.loading}
          error={registry.error}
          onRetry={() => void registry.reload()}
          onClose={onClose}
          onPick={(source) => void pick(source)}
          picked={picked}
          busy={busy}
          isDisabled={(source) =>
            source.group !== "collection" &&
            (source.group !== "plugin" || !!source.descriptor) &&
            !picked.some((item) => item.id === source.id) &&
            !source.mediaTypes.some((kind) =>
              picked.every((item) => item.mediaTypes.includes(kind)),
            ) &&
            !(
              source.group !== "arr" &&
              !source.descriptor &&
              source.mediaTypes.some((kind) => kind === "movie" || kind === "show") &&
              picked.every(
                (item) =>
                  item.group !== "arr" &&
                  !item.descriptor &&
                  item.mediaTypes.some((kind) => kind === "movie" || kind === "show"),
              )
            )
          }
          folderPaths={folderPaths}
          onFolders={() => setBrowsing(true)}
          onRemoveFolder={(path) =>
            setFolderPaths((current) => current.filter((item) => item !== path))
          }
          onAnime={() => setStep("anime")}
          showIntegrations
        />
      )}
    </Drawer>
  );
}

/** Create a source library with the same visible rules editor used on its Rules tab. */
export function LibraryEditor({
  allTitles,
  listSources = [],
  folderPaths,
  kinds,
  initialName,
  initialRules,
  initialFallback,
  sourceNames,
  sources,
  mediaType,
  onBack,
  onClose,
  onCreated,
}: {
  sourceNames?: string[];
  allTitles?: boolean;
  initialName?: string;
  initialRules?: VisibilityRule[];
  initialFallback?: string;
  listSources?: CatalogueSource[];
  folderPaths?: string[];
  kinds?: LibraryKind[];
  sources?: string[];
  mediaType?: string;
  onBack?: () => void;
  onClose: () => void;
  onCreated: (lib: Library) => void;
}) {
  const loadedKinds = useAsync(
    (signal) =>
      kinds
        ? Promise.resolve(kinds)
        : librariesApi.catalogueSourcesRegistry(signal).then((r) => r.kinds),
    [],
  );
  const availableKinds = kinds ?? loadedKinds.data ?? [];
  const initialType = mediaType ?? availableKinds[0]?.key ?? "movie";
  const [rules, setRules] = useState<VisibilityRule[]>(initialRules ?? []);
  const [fallback, setFallback] = useState(initialFallback ?? "show");
  const [name, setName] = useState(initialName ?? "");
  const [type, setType] = useState<string>(initialType);
  const [typeTouched, setTypeTouched] = useState(false);
  useEffect(() => {
    if (!typeTouched && mediaType !== undefined && mediaType !== type) {
      setType(mediaType);
    }
  }, [mediaType, type, typeTouched]);
  const makeLists = (kind: string) =>
    listSources.map((choice) =>
      newSourceFromDescriptor(choice.descriptor!, kind === "show" ? "show" : "movie"),
    );
  const [lists, setLists] = useState(() => makeLists(type));
  const updateType = (next: string) => {
    setTypeTouched(true);
    setType(next);
    setMetadataSource("");
    setLists(makeLists(next));
    setRules(rules.map((rule) => ({ ...rule, mediaType: next || "mixed" })));
  };
  const kindOptions = availableKinds.map((kind) => ({
    value: kind.key,
    label: libraryKindLabel(kind),
  }));
  const [saving, setSaving] = useState(false);
  const [metadataSource, setMetadataSource] = useState("");
  const save = async () => {
    setSaving(true);
    try {
      const lib = await librariesApi.create(
        name.trim(),
        type,
        type === "home-video" ? [] : rules,
        type === "home-video" ? "show" : fallback,
        undefined,
        lists.length
          ? [...(sources ?? []), ...lists.map((list) => libraryListSourceID(type, list))]
          : sources,
        type === "home-video" ? undefined : metadataSource || undefined,
        folderPaths,
      );
      toast.success(t("Library created"));
      onCreated(lib);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library")}
      size="lg"
      footer={
        <div className="flex w-full flex-wrap items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span />
          )}
          <span className="flex flex-wrap gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={
                saving ||
                !name.trim() ||
                lists.some((list) => !isSourceComplete(list)) ||
                !rules.every((r) => r.rules.every(isRuleComplete))
              }
              onClick={() => void save()}
            >
              {t("Create library")}
            </Button>
          </span>
        </div>
      }
    >
      <div className="flex flex-col gap-4">
        {kindOptions.length > 1 ? (
          <Segmented
            ariaLabel={t("What goes in it")}
            value={type}
            onChange={updateType}
            options={kindOptions}
          />
        ) : null}
        {listSources.map((choice, index) => (
          <LibraryListSourceFields
            key={choice.id}
            choice={choice}
            source={lists[index]!}
            onChange={(next) => setLists(lists.map((item, i) => (i === index ? next : item)))}
            type={type}
          />
        ))}
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("Comedies the kids can watch")}
            aria-label={t("Library name")}
          />
        </label>
        {type !== "home-video" ? (
          <label className="library-field">
            <span>{t("Details from")}</span>
            <LibraryMetadataSource
              mediaType={type}
              value={metadataSource}
              onChange={setMetadataSource}
              disabled={saving}
            />
          </label>
        ) : null}
        {allTitles && sourceNames?.length ? (
          <p className="text-sm text-fg-muted">
            {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
          </p>
        ) : null}
        {!allTitles && type !== "home-video" ? (
          <>
            <RulesPanel
              sources={
                sources ??
                (type === ""
                  ? ["tmdb-movies", "tmdb-tv"]
                  : [type === "show" ? "tmdb-tv" : "tmdb-movies"])
              }
              rules={rules}
              fallback={fallback}
              onRules={(next, nextFallback) => {
                setRules(next);
                if (nextFallback !== undefined) setFallback(nextFallback);
              }}
              onFallback={setFallback}
              region=""
              mediaType={type === "movie" || type === "show" ? type : undefined}
            />
          </>
        ) : null}
      </div>
    </Drawer>
  );
}

/**
 * Create a library from one owner collection (an MDBList or Trakt list, a
 * smart rule, a hand-made list…): the library shows exactly that
 * collection's titles, typed movie or show like a filter library. New
 * libraries are console-only until "Show in apps" is turned on (§15.3).
 * The collection can change later; the library always follows it, and an
 * empty or deleted collection simply shows nothing.
 */
export function CollectionLibraryEditor({
  sourceIds,
  sourceNames,
  sourceType,
  collectionId: initialCollectionId,
  onBack,
  onClose,
  onCreated,
}: {
  sourceIds?: string[];
  sourceNames?: string[];
  sourceType?: string;
  collectionId?: number;
  onBack?: () => void;
  onClose: () => void;
  onCreated: (lib: Library) => void;
}) {
  const sources = useAsync((signal) => librariesApi.collectionSourcesRegistry(signal), []);
  const [name, setName] = useState("");
  const [collectionId, setCollectionId] = useState<number | null>(initialCollectionId ?? null);
  const [saving, setSaving] = useState(false);
  const [metadataSource, setMetadataSource] = useState("");

  const collections: CollectionSource[] = sources.data?.collections ?? [];
  const registeredKinds: LibraryKind[] = sources.data?.kinds ?? [];
  const selected = collections.find((c) => c.id === collectionId) ?? null;
  const collectionKindKeys = (c: CollectionSource | null) => {
    const allKeys = registeredKinds.map((k) => k.key);
    if (!c) return allKeys;
    if (c.mediaTypes) return c.mediaTypes;
    if (c.mediaType !== "mixed") return [c.mediaType];
    return allKeys;
  };
  const allowedKeys = collectionKindKeys(selected);
  const [type, setType] = useState<string>(sourceType ?? "");
  const effectiveType = allowedKeys.includes(type) ? type : (allowedKeys[0] ?? "");
  const kindOptions = registeredKinds
    .filter((kind) => allowedKeys.includes(kind.key))
    .map((kind) => ({ value: kind.key, label: libraryKindLabel(kind) }));
  const chooseCollection = (c: CollectionSource) => {
    const keys = collectionKindKeys(c);
    setCollectionId(c.id);
    setMetadataSource("");
    setType(sourceType && keys.includes(sourceType) ? sourceType : (keys[0] ?? ""));
    if (!name.trim()) setName(c.name);
  };

  const save = async () => {
    if (collectionId === null || !effectiveType) return;
    setSaving(true);
    try {
      const lib = await librariesApi.createCollection(
        name.trim(),
        collectionId,
        effectiveType,
        undefined,
        sourceIds,
        effectiveType === "home-video" ? undefined : metadataSource || undefined,
      );
      toast.success(t("Library created"));
      onCreated(lib);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library from a collection")}
      size="lg"
      footer={
        <div className="flex w-full flex-wrap items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span />
          )}
          <span className="flex flex-wrap gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={saving || collectionId === null || !effectiveType || !name.trim()}
              onClick={() => void save()}
            >
              {t("Create library")}
            </Button>
          </span>
        </div>
      }
    >
      <div className="flex flex-col gap-4">
        {sources.loading && !sources.data ? <LoadingRows rows={3} /> : null}
        {sources.error ? (
          <ErrorPanel error={sources.error} onRetry={() => void sources.reload()} />
        ) : null}
        {!sources.loading && collections.length === 0 ? (
          <p className="text-sm text-fg-muted">
            <Link
              to="/collections"
              onClick={onClose}
              className="font-medium text-primary underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
            >
              {t("Create a collection")}
            </Link>
          </p>
        ) : null}
        {collections.length > 0 ? (
          <div className="library-field">
            <span>{t("Collection")}</span>
            <div className="flex flex-col gap-1">
              {collections.map((c) => (
                <LibraryCollectionSourceRow
                  key={c.id}
                  collection={c}
                  current={c.id === collectionId}
                  onClick={() => chooseCollection(c)}
                />
              ))}
            </div>
          </div>
        ) : null}
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("MDBList picks")}
            aria-label={t("Library name")}
          />
        </label>
        {effectiveType && effectiveType !== "home-video" && !effectiveType.startsWith("plugin:") ? (
          <label className="library-field">
            <span>{t("Details from")}</span>
            <LibraryMetadataSource
              mediaType={effectiveType}
              value={metadataSource}
              onChange={setMetadataSource}
              disabled={saving}
            />
          </label>
        ) : null}
        {selected && !effectiveType ? (
          <p className="text-sm text-fg-muted">{t("No titles yet")}</p>
        ) : null}
        {sourceNames?.length ? (
          <p className="text-sm text-fg-muted">
            {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
          </p>
        ) : (
          <>
            {" "}
            {kindOptions.length > 0 ? (
              <div className="library-field">
                <span>{t("What goes in it")}</span>
                <Segmented
                  ariaLabel={t("What goes in it")}
                  value={effectiveType}
                  onChange={(value) => {
                    if (sourceType) return;
                    setType(value);
                    setMetadataSource("");
                  }}
                  options={kindOptions}
                />
              </div>
            ) : null}
          </>
        )}
      </div>
    </Drawer>
  );
}
