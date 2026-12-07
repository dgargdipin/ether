import { conditionsFromBrowse } from "./browser/RuleCondition";
import { compileQuery, readQuery } from "./browser/catalogQuery";
import { isRuleComplete } from "../../lib/rules";
import { sourceName, sourceLabel } from "./CatalogueSources";
import { Button, Input, toast } from "@braedonsaunders/appkit-ui";
import {
  ArrowLeft,
  Check,
  ChevronRight,
  Layers,
  Link2,
  ListFilter,
  LibraryBig,
  Film,
  Tv,
} from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { librariesApi, type CatalogueSource, type CollectionSource, type Library } from "./api";
import { RulesPanel, type VisibilityRule } from "./browser/LibraryVisibility";
import { AddStremioCatalogue, SourceIcon, sourceOwner } from "./CatalogueSources";
import { useStreamEvent } from "../../lib/stream";
import { LibraryMetadataSource } from "./LibraryMetadataSource";
import { TitlesComeFrom } from "./TitlesComeFrom";
import { libraryListSourceID, LibraryListSourceFields } from "./LibraryListSource";
import { isSourceComplete, newSourceFromDescriptor } from "../../lib/rules";
import type { Source } from "../../lib/contract";
import { textOf } from "../../lib/extend";

function LibrarySourceRow({
  icon,
  title,
  description,
  singleLine,
  ...control
}: {
  icon: ReactNode;
  title: string;
  description: string;
  singleLine?: boolean;
} & (
  | { to: string; onClick: () => void }
  | { onClick: () => void; disabled?: boolean; current?: boolean }
)) {
  const titleId = useId();
  const descriptionId = useId();
  const disabled = "disabled" in control && control.disabled;
  const current = "current" in control && control.current;
  const props = {
    className: `flex w-full items-center gap-3 rounded-xl border p-4 text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 ${
      disabled ? "opacity-50" : "cursor-pointer hover:bg-surface-hover"
    } ${current ? "border-primary bg-surface-hover" : "border-border"}`,
    "aria-labelledby": titleId,
    "aria-describedby": descriptionId,
    onClick: control.onClick,
  };
  const content = (
    <>
      <span className="grid size-5 shrink-0 place-items-center" aria-hidden>
        {icon}
      </span>
      <span className="min-w-0 flex-1">
        <span id={titleId} className={`block font-medium ${singleLine ? "truncate" : ""}`}>
          {title}
        </span>
        <span
          id={descriptionId}
          className={`block text-sm text-fg-muted ${singleLine ? "truncate" : ""}`}
        >
          {description}
        </span>
      </span>
      {current ? (
        <Check size={16} className="shrink-0 text-primary" aria-hidden />
      ) : (
        <ChevronRight size={16} className="shrink-0 text-fg-muted" aria-hidden />
      )}
    </>
  );

  return "to" in control ? (
    <Link {...props} to={control.to}>
      {content}
    </Link>
  ) : (
    <button
      {...props}
      type="button"
      disabled={disabled}
      aria-current={current ? "true" : undefined}
    >
      {content}
    </button>
  );
}

function pickerDescription(source: CatalogueSource) {
  switch (source.id) {
    case "tmdb-movies":
      return t("Every movie on TMDB");
    case "tmdb-tv":
      return t("Every show on TMDB");
    case "manual":
      return t("Titles you add yourself");
    case "stevenlu":
      return t("A public list of movies people are talking about");
  }
  if (source.group === "builtin" && source.enabled === false) return t("Manage in Integrations");
  if (source.group === "collection") return t("Choose a collection");
  if (source.group === "arr") return source.mediaTypes[0] === "show" ? t("TV shows") : t("Movies");
  return textOf(source.descriptor?.hint) || sourceOwner(source);
}

/**
 * Create a library from the Libraries page: first choose where titles come
 * from (TMDB catalogue or an installed content-kind plugin), then either
 * add visible rules or walk the plugin's setup wizard.
 */
export function NewLibraryDrawer({
  onClose,
  onCreated,
  onPluginOpened,
}: {
  onClose: () => void;
  onCreated: (lib: Library) => void;
  onPluginOpened: (libId?: number) => void;
}) {
  const [step, setStep] = useState<"source" | "narrow" | "tmdb" | "all" | "collection">("source");
  const navigate = useNavigate();
  const [search, setSearch] = useState("");
  const [listSource, setListSource] = useState<CatalogueSource | null>(null);
  const [selected, setSelected] = useState<CatalogueSource | null>(null);
  const [adding, setAdding] = useState(false);
  const [pluginChoice, setPluginChoice] = useState<{ library: Library; sources: string[] } | null>(
    null,
  );
  const [busy, setBusy] = useState(false);
  const registry = useAsync(
    (signal) => librariesApi.catalogueSources(signal, { picker: true }),
    [],
  );
  useStreamEvent("plugins.changed", () => {
    void registry.reload();
  });
  const query = search.trim().toLocaleLowerCase();
  const sources = registry.data ?? [];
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
          <div className="flex justify-between gap-2">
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
  if (adding)
    return (
      <AddStremioCatalogue
        onClose={() => setAdding(false)}
        onAdded={() => void registry.reload()}
      />
    );
  if (listSource)
    return (
      <LibraryEditor
        listSource={listSource}
        allTitles
        seed={new URLSearchParams({ type: listSource.mediaTypes[0] ?? "movie" })}
        onBack={() => setListSource(null)}
        onClose={onClose}
        onCreated={onCreated}
      />
    );
  if (selected && (step === "tmdb" || step === "all"))
    return (
      <LibraryEditor
        sources={[selected.id]}
        sourceNames={[sourceLabel(selected)]}
        allTitles={step === "all"}
        initialName={selected.group === "arr" ? sourceName(selected) : undefined}
        seed={new URLSearchParams({ type: selected.mediaTypes[0] ?? "movie" })}
        onBack={() => setStep(selected.group === "arr" ? "source" : "narrow")}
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
    if (source.descriptor) {
      setListSource(source);
      return;
    }
    if (source.group !== "plugin" || !source.pluginId) {
      setSelected(source);
      setStep(source.group === "arr" ? "all" : "narrow");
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
        <div className="flex items-center justify-between gap-3">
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
          </div>
        </div>
      }
    >
      {step === "narrow" && selected ? (
        <div className="space-y-3">
          <p className="font-medium">{t("What goes in it")}</p>
          <p className="text-sm text-fg-muted">{sourceLabel(selected)}</p>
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
        <div className="space-y-4">
          <p className="font-medium">{t("Where do titles come from?")}</p>
          <Input
            aria-label={t("Search sources")}
            placeholder={t("Search sources")}
            value={search}
            onChange={(event) => setSearch(event.target.value)}
          />
          {registry.loading && !registry.data ? <LoadingRows rows={2} /> : null}
          {registry.error ? (
            <ErrorPanel error={registry.error} onRetry={() => void registry.reload()} />
          ) : null}
          {[
            { label: t("Included with Ether"), groups: ["builtin", "collection"] },
            { label: t("Lists and discovery"), groups: ["list"] },
            { label: t("Integrations"), groups: ["arr"] },
            { label: t("Plugins"), groups: ["plugin", "stremio"] },
          ].map(({ label, groups }) => {
            if (!registry.data) return null;
            const rows = sources.filter(
              (source) =>
                groups.includes(source.group) &&
                !source.parameters &&
                `${sourceName(source)} ${source.owner} ${pickerDescription(source)}`
                  .toLocaleLowerCase()
                  .includes(query),
            );
            const connectHint = t("Connect in Integrations");
            const missing = groups.includes("arr")
              ? [
                  { title: "Radarr", mediaType: "movie", icon: <Film size={18} /> },
                  { title: "Sonarr", mediaType: "show", icon: <Tv size={18} /> },
                ].filter(
                  ({ title, mediaType }) =>
                    `${title} ${connectHint}`.toLocaleLowerCase().includes(query) &&
                    !sources.some(
                      (source) => source.group === "arr" && source.mediaTypes.includes(mediaType),
                    ),
                )
              : [];
            if (!rows.length && !missing.length) return null;
            return (
              <section key={label} aria-label={label} className="space-y-2">
                <h3 className="text-sm font-medium text-fg-muted">{label}</h3>
                {rows.map((source) => {
                  const row = {
                    icon: <SourceIcon source={source} />,
                    title: sourceName(source),
                    description: pickerDescription(source),
                    singleLine: true,
                  };
                  return source.group === "builtin" && source.enabled === false ? (
                    <LibrarySourceRow
                      key={source.id}
                      {...row}
                      to={source.id === "tvdb" ? "/services/overview" : "/services/tmdb"}
                      onClick={onClose}
                    />
                  ) : (
                    <LibrarySourceRow
                      key={source.id}
                      {...row}
                      disabled={busy}
                      onClick={() => void pick(source)}
                    />
                  );
                })}
                {missing.map(({ title, icon }) => (
                  <LibrarySourceRow
                    key={title}
                    icon={icon}
                    title={title}
                    description={connectHint}
                    singleLine
                    to="/services/overview"
                    onClick={onClose}
                  />
                ))}
              </section>
            );
          })}
          <LibrarySourceRow
            icon={<Link2 size={18} />}
            title={t("Stremio add-on")}
            description={t("Paste an add-on's manifest link")}
            singleLine
            onClick={() => setAdding(true)}
          />
        </div>
      )}
    </Drawer>
  );
}

/** Create a source library with the same visible rules editor used on its Rules tab. */
export function LibraryEditor({
  allTitles,
  listSource,
  initialName,
  sourceNames,
  sources,
  seed,
  onBack,
  onClose,
  onCreated,
}: {
  sourceNames?: string[];
  allTitles?: boolean;
  initialName?: string;
  listSource?: CatalogueSource;
  sources?: string[];
  seed?: URLSearchParams;
  onBack?: () => void;
  onClose: () => void;
  onCreated: (lib: Library) => void;
}) {
  const [seededRules] = useState<VisibilityRule[]>(() => {
    const predicate = {
      ...compileQuery(readQuery(seed?.get("filters") ?? null), seed?.get("viewer") ?? ""),
      ...(seed?.get("genre") ? { genres: [seed.get("genre")] } : {}),
      ...(seed?.get("decade")
        ? { yearFrom: Number(seed.get("decade")), yearTo: Number(seed.get("decade")) + 9 }
        : {}),
      ...(seed?.get("q")?.trim() ? { query: seed.get("q")!.trim() } : {}),
    };
    // A type-only source choice is the full source pool. Only an actual
    // saved browse predicate needs an initial Show rule and a Hide default.
    const conditions = conditionsFromBrowse(predicate);
    if (allTitles || conditions.length === 0) return [];
    return [
      {
        name: "",
        action: "show",
        mediaType: seed?.get("type") === "show" ? "show" : "movie",
        match: "all",
        rules: conditions,
      },
    ];
  });
  const [rules, setRules] = useState(seededRules);
  const [fallback, setFallback] = useState(seededRules.length ? "hide" : "show");
  const [name, setName] = useState(initialName ?? "");
  const [type, setType] = useState<"movie" | "show">(
    seed?.get("type") === "show" ? "show" : "movie",
  );
  const [list, setList] = useState<Source | null>(() =>
    listSource?.descriptor ? newSourceFromDescriptor(listSource.descriptor, type) : null,
  );
  const [saving, setSaving] = useState(false);
  const [metadataSource, setMetadataSource] = useState("");
  const save = async () => {
    setSaving(true);
    try {
      const lib = await librariesApi.create(
        name.trim(),
        type,
        rules,
        fallback,
        undefined,
        list ? [libraryListSourceID(type, list)] : sources,
        metadataSource || undefined,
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
        <div className="flex items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span className="text-xs text-fg-muted">
              {t("Starts console-only. Turn on “Show in apps” in its Settings when ready.")}
            </span>
          )}
          <span className="flex gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={
                saving ||
                !name.trim() ||
                (list != null && !isSourceComplete(list)) ||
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
        {listSource && list ? (
          <LibraryListSourceFields
            choice={listSource}
            source={list}
            onChange={setList}
            type={type}
            onType={(next) => {
              setType(next);
              setMetadataSource("");
            }}
          />
        ) : null}
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("Comedies the kids can watch")}
            aria-label={t("Library name")}
          />
        </label>
        <label className="library-field">
          <span>{t("Details from")}</span>
          <LibraryMetadataSource
            mediaType={type}
            value={metadataSource}
            onChange={setMetadataSource}
            disabled={saving}
          />
        </label>
        {allTitles && sourceNames?.length ? (
          <p className="text-sm text-fg-muted">
            {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
          </p>
        ) : null}
        {!allTitles ? (
          <>
            {sourceNames?.length ? (
              <p className="text-sm text-fg-muted">
                {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
              </p>
            ) : (
              <>
                {" "}
                <div className="library-field">
                  <span>{t("What goes in it")}</span>
                  <Segmented
                    ariaLabel={t("What goes in it")}
                    value={type}
                    onChange={
                      sources?.length
                        ? () => {}
                        : (next) => {
                            setType(next === "show" ? "show" : "movie");
                            setMetadataSource("");
                            setRules(rules.map((rule) => ({ ...rule, mediaType: next })));
                          }
                    }
                    options={[
                      { value: "movie", label: t("Movies") },
                      { value: "show", label: t("TV shows") },
                    ]}
                  />
                </div>
              </>
            )}
            <RulesPanel
              sources={sources ?? [type === "show" ? "tmdb-tv" : "tmdb-movies"]}
              rules={rules}
              fallback={fallback}
              onRules={(next, nextFallback) => {
                setRules(next);
                if (nextFallback !== undefined) setFallback(nextFallback);
              }}
              onFallback={setFallback}
              region=""
              mediaType={type as "movie" | "show"}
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
  const sources = useAsync((signal) => librariesApi.listCollectionSources(signal), []);
  const [name, setName] = useState("");
  const [collectionId, setCollectionId] = useState<number | null>(initialCollectionId ?? null);
  const [saving, setSaving] = useState(false);
  const [metadataSource, setMetadataSource] = useState("");

  const collections: CollectionSource[] = sources.data ?? [];
  const selected = collections.find((c) => c.id === collectionId) ?? null;
  // A typed library shows one media type; a mixed collection is offered as
  // movies (the catalogue browse keeps only movie members) but the owner
  // may switch to shows.
  const [type, setType] = useState<"movie" | "show">(
    sourceType === "show" || selected?.mediaType === "show" ? "show" : "movie",
  );
  const chooseCollection = (c: CollectionSource) => {
    setCollectionId(c.id);
    setMetadataSource("");
    setType(sourceType === "show" || (!sourceType && c.mediaType === "show") ? "show" : "movie");
    if (!name.trim()) setName(c.name);
  };

  const save = async () => {
    if (collectionId === null) return;
    setSaving(true);
    try {
      const lib = await librariesApi.createCollection(
        name.trim(),
        collectionId,
        type,
        undefined,
        sourceIds,
        metadataSource || undefined,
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
        <div className="flex items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span className="text-xs text-fg-muted">
              {t("Starts console-only. Turn on “Show in apps” in its Settings when ready.")}
            </span>
          )}
          <span className="flex gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={saving || collectionId === null || !name.trim()}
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
              className="font-medium text-primary underline"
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
                <LibrarySourceRow
                  key={c.id}
                  icon={<Layers size={18} />}
                  title={c.name}
                  description={tn(c.itemCount, "{count} title", "{count} titles")}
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
        <label className="library-field">
          <span>{t("Details from")}</span>
          <LibraryMetadataSource
            mediaType={type}
            value={metadataSource}
            onChange={setMetadataSource}
            disabled={saving}
          />
        </label>
        {sourceNames?.length ? (
          <p className="text-sm text-fg-muted">
            {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
          </p>
        ) : (
          <>
            {" "}
            <div className="library-field">
              <span>{t("What goes in it")}</span>
              <Segmented
                ariaLabel={t("What goes in it")}
                value={type}
                onChange={(value) => {
                  if (sourceType) return;
                  setType(value);
                  setMetadataSource("");
                }}
                options={[
                  { value: "movie", label: t("Movies") },
                  { value: "show", label: t("TV shows") },
                ]}
              />
            </div>
          </>
        )}
        <p className="text-sm text-fg-muted">
          {t(
            "The library shows exactly this collection's titles and follows it as it changes. If the collection is deleted, the library simply shows nothing.",
          )}
        </p>
      </div>
    </Drawer>
  );
}
