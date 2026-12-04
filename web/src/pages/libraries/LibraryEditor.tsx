import { conditionsFromBrowse } from "./browser/RuleCondition";
import { compileQuery, readQuery } from "./browser/catalogQuery";
import { isRuleComplete } from "../../lib/rules";
import { sourceName, sourceLabel } from "./CatalogueSources";
import { Button, Checkbox, Input, toast } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, Check, ChevronRight, Layers, Plus, ListFilter, LibraryBig } from "lucide-react";
import { useId, useState, type ComponentProps, type ReactNode } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { librariesApi, type CatalogueSource, type CollectionSource, type Library } from "./api";
import { RulesPanel, type VisibilityRule } from "./browser/LibraryVisibility";
import { AddCatalogueSource, SourceIcon, sourceOwner } from "./CatalogueSources";
import { useStreamEvent } from "../../lib/stream";
import { LibraryMetadataSource } from "./LibraryMetadataSource";
import { libraryListSourceID, LibraryListSourceFields } from "./LibraryListSource";
import { isSourceComplete, newSourceFromDescriptor } from "../../lib/rules";
import type { Source } from "../../lib/contract";
import { textOf } from "../../lib/extend";

export function LibrarySourceRow({
  icon,
  title,
  description,
  ...control
}: {
  icon: ReactNode;
  title: string;
  description?: string;
} & (
  | { onClick: () => void; disabled?: boolean; current?: boolean }
  | {
      checkbox: Pick<
        ComponentProps<typeof Checkbox>,
        "checked" | "disabled" | "onChange" | "className"
      >;
    }
)) {
  const titleId = useId();
  const descriptionId = useId();
  const disabled = "checkbox" in control ? control.checkbox.disabled : control.disabled;
  const current = "onClick" in control && control.current;
  const className = `flex w-full items-center gap-3 rounded-xl border p-4 text-left focus-visible:ring-2 focus-visible:ring-ring/50 has-focus-visible:ring-2 has-focus-visible:ring-ring/50 ${
    disabled ? "opacity-50" : "cursor-pointer hover:bg-surface-hover"
  } ${current ? "border-primary bg-surface-hover" : "border-border"}`;
  const content = (
    <>
      <span className="grid size-5 shrink-0 place-items-center" aria-hidden>
        {icon}
      </span>
      <span className="min-w-0 flex-1">
        <span id={titleId} className="block font-medium">
          {title}
        </span>
        {description ? (
          <span id={descriptionId} className="block text-sm text-fg-muted">
            {description}
          </span>
        ) : null}
      </span>
      {"checkbox" in control ? (
        <Checkbox
          {...control.checkbox}
          aria-labelledby={titleId}
          aria-describedby={description ? descriptionId : undefined}
        />
      ) : null}
      {current ? (
        <Check size={16} className="shrink-0 text-primary" aria-hidden />
      ) : (
        <ChevronRight size={16} className="shrink-0 text-fg-muted" aria-hidden />
      )}
    </>
  );

  return "checkbox" in control ? (
    <label className={className}>{content}</label>
  ) : (
    <button
      type="button"
      className={`${className} focus-visible:outline-none`}
      aria-labelledby={titleId}
      aria-describedby={description ? descriptionId : undefined}
      onClick={control.onClick}
      disabled={disabled}
      aria-current={current ? "true" : undefined}
    >
      {content}
    </button>
  );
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
  const [selected, setSelected] = useState<string[]>([]);
  const [adding, setAdding] = useState(false);
  const [busy, setBusy] = useState(false);
  const registry = useAsync(
    (signal) => librariesApi.catalogueSources(signal, { picker: true }),
    [],
  );
  useStreamEvent("plugins.changed", () => {
    void registry.reload();
  });
  const chosen = registry.data?.filter((source) => selected.includes(source.id)) ?? [];
  if (adding)
    return (
      <AddCatalogueSource onClose={() => setAdding(false)} onAdded={() => void registry.reload()} />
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
  if (step === "tmdb" || step === "all")
    return (
      <LibraryEditor
        sources={selected}
        sourceNames={chosen.map(sourceLabel)}
        allTitles={step === "all"}
        initialName={chosen[0]?.group === "arr" ? sourceName(chosen[0]) : undefined}
        seed={new URLSearchParams({ type: chosen[0]?.mediaTypes[0] ?? "movie" })}
        onBack={() => setStep(chosen[0]?.group === "arr" ? "source" : "narrow")}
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

  const next = async () => {
    const source = chosen[0];
    if (!source) return;
    if (source.group !== "plugin" || !source.pluginId) {
      setStep(source.group === "arr" ? "all" : "narrow");
      return;
    }
    setBusy(true);
    try {
      const setup = await librariesApi.ensurePluginSetup(source.pluginId, source.kindKey);
      const libId = setup.libraries.find((lib) => lib.kindKey === source.kindKey)?.id;
      if (!setup.steps.length) {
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
            {step === "source" ? (
              <Button disabled={busy || !chosen.length} onClick={() => void next()}>
                {t("Continue")}
              </Button>
            ) : null}
          </div>
        </div>
      }
    >
      {step === "narrow" ? (
        <div className="space-y-3">
          <p className="font-medium">{t("What goes in it")}</p>
          <p className="text-sm text-fg-muted">{chosen.map(sourceLabel).join(", ")}</p>
          {[
            {
              key: "all" as const,
              label: tn(
                chosen.length,
                "Everything from this source",
                "Everything from these sources",
              ),
              description: tn(
                chosen.length,
                "Include every title this source provides.",
                "Include every title these sources provide.",
              ),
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
            { label: t("Connected apps"), groups: ["arr"] },
            { label: t("Plugins"), groups: ["plugin", "stremio"] },
          ].map(({ label, groups }) => {
            const rows = registry.data?.filter(
              (source) =>
                groups.includes(source.group) &&
                !source.parameters &&
                `${sourceName(source)} ${source.owner} ${textOf(source.descriptor?.hint)}`
                  .toLocaleLowerCase()
                  .includes(search.trim().toLocaleLowerCase()),
            );
            if (!rows?.length) return null;
            return (
              <section key={label} aria-label={label} className="space-y-2">
                <h3 className="text-sm font-medium text-fg-muted">{label}</h3>
                {rows.map((source) => {
                  const row = {
                    icon: <SourceIcon source={source} />,
                    title: sourceName(source),
                    description: source.descriptor
                      ? textOf(source.descriptor.hint)
                      : source.group === "builtin"
                        ? undefined
                        : source.group === "arr"
                          ? source.mediaTypes[0] === "show"
                            ? t("TV shows")
                            : t("Movies")
                          : sourceOwner(source),
                  };
                  if (source.group === "collection")
                    return (
                      <LibrarySourceRow
                        key={source.id}
                        {...row}
                        description={
                          chosen.length ? t("Choose one source") : t("Choose a collection")
                        }
                        disabled={chosen.length > 0}
                        onClick={() => setStep("collection")}
                      />
                    );
                  if (source.descriptor)
                    return (
                      <LibrarySourceRow
                        key={source.id}
                        {...row}
                        description={chosen.length ? t("Choose one source") : row.description}
                        disabled={chosen.length > 0}
                        onClick={() => setListSource(source)}
                      />
                    );
                  if (source.enabled === false && source.group === "builtin")
                    return (
                      <LibrarySourceRow
                        key={source.id}
                        {...row}
                        description={t("Manage in Integrations")}
                        onClick={() => {
                          onClose();
                          navigate(source.id === "tvdb" ? "/services/overview" : "/services/tmdb");
                        }}
                      />
                    );
                  const exclusive = [source.group, chosen[0]?.group].some(
                    (group) => group === "arr" || group === "plugin",
                  );
                  const incompatible =
                    chosen.length > 0 &&
                    !selected.includes(source.id) &&
                    (exclusive || chosen[0]?.mediaTypes[0] !== source.mediaTypes[0]);
                  return (
                    <LibrarySourceRow
                      key={source.id}
                      {...row}
                      description={
                        incompatible
                          ? exclusive
                            ? t("Choose one source")
                            : t("Can't mix movies and TV shows.")
                          : row.description
                      }
                      checkbox={{
                        checked: selected.includes(source.id),
                        disabled: busy || incompatible,
                        onChange: (event) =>
                          setSelected(
                            event.target.checked
                              ? [...selected, source.id]
                              : selected.filter((id) => id !== source.id),
                          ),
                      }}
                    />
                  );
                })}
              </section>
            );
          })}
          <LibrarySourceRow
            icon={<Plus size={18} />}
            title={t("Add catalogue source")}
            description={t("Connect a Stremio add-on or plugin.")}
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
