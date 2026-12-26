import { useCollectionLibraries } from "./ContentScope";
import {
  collectionPreviewError,
  collectionStatus,
  previewCount,
  previewCountHelp,
  previewScores,
} from "./collectionStatus";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  EmptyState,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  CalendarClock,
  Filter,
  Folder,
  Layers,
  Puzzle,
  RefreshCw,
  LayoutList,
  SearchX,
} from "lucide-react";
import { useState, type ReactNode } from "react";
import { Artwork } from "../../components/Artwork";
import { ErrorPanel, PosterSkeletons } from "../../components/feedback";
import { CollectionItemDrawer } from "./CollectionItemDrawer";
import { PosterGrid } from "../../components/Poster";
import { RemovedTitlesDrawer } from "./RemovedTitlesDrawer";
import { editCollectionMembers } from "./members";
import { api, errorMessage } from "../../lib/api";
import type {
  CollectionSort,
  CollectionSpec,
  CollectionTemplate,
  TitleCard,
} from "../../lib/contract";
import { localized, t, tn } from "../../i18n";
import { relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  REFRESH_OPTIONS,
  describeRule,
  describeSource,
  paramField,
  paramOptions,
  sourceDescriptor,
  type SourceDescriptor,
  previewableSpec,
} from "../../lib/rules";
import { useRegistry } from "../../lib/extend";
import { ArtworkPreview } from "./SettingsPanels";
import { automaticUseLabel, useCollectionUsage, usedOnSummary } from "./UsedOn";

/** Each sort as it reads mid-sentence ("Sorted by release date"). */
const SORT_PHRASE = localized<Record<CollectionSort, string>>(() => ({
  popularity: t("popularity"),
  rating: t("rating"),
  released: t("release date"),
  latestEpisode: t("latest aired episode"),
  latestSeasonPremiere: t("latest season premiere"),
  added: t("date added"),
  title: t("title"),
  personal: t("personal fit"),
  random: t("shuffle"),
  source: t("source order"),
}));

/** Read-only preview of a saved collection or a template, without opening an editor. */
export function CollectionDetail({
  spec,
  template,
  actions,
  onMembersChanged,
}: {
  spec: CollectionSpec;
  template?: CollectionTemplate;
  actions: ReactNode;
  onMembersChanged?: () => void;
}) {
  const [selectedItem, setSelectedItem] = useState<TitleCard | null>(null);
  const [showRemoved, setShowRemoved] = useState(false);
  const [editingMembers, setEditingMembers] = useState(false);
  const editableId =
    onMembersChanged && !template && !spec.sources.some(({ kind }) => kind.startsWith("ether-row:"))
      ? spec.id
      : undefined;
  const changeMember = async (key: string, restore: boolean) => {
    if (!editableId || editingMembers) return;
    setEditingMembers(true);
    try {
      await editCollectionMembers(editableId, restore ? { restore: [key] } : { remove: [key] });
      if (!restore) setSelectedItem(null);
      onMembersChanged?.();
      reload();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setEditingMembers(false);
    }
  };
  const sourceKinds = useRegistry("collectionSource");
  const savedId =
    !template &&
    spec.sources.some(
      ({ kind }) => kind !== "catalog" && kind !== "titles" && !kind.startsWith("ether-row:"),
    )
      ? spec.id
      : undefined;
  const previewKey = JSON.stringify(previewableSpec(spec));
  const preview = useAsync(
    async (signal) => ({
      key: previewKey,
      result: await api.previewCollection(
        previewableSpec(spec),
        signal,
        undefined,
        savedId ? "true" : undefined,
      ),
    }),
    [previewKey, savedId, spec.lastBuiltAt],
  );
  const saved = useAsync(
    (signal) => (savedId ? api.savedCollectionBuild(savedId, signal) : Promise.resolve(undefined)),
    [savedId, spec.lastBuiltAt],
  );
  const currentPreview =
    !savedId || preview.data?.key === previewKey ? preview.data?.result : undefined;
  const savedItems = savedId ? saved.data?.items : undefined;
  const nextItems = !preview.error && savedItems ? currentPreview?.buildItems : undefined;
  const savedKeys = new Set(savedItems?.map(({ key }) => key));
  const nextKeys = new Set(nextItems?.map(({ key }) => key));
  const additions = nextItems?.filter(({ key }) => !savedKeys.has(key)) ?? [];
  const removals = new Set(
    nextItems ? savedItems?.filter(({ key }) => !nextKeys.has(key)).map(({ key }) => key) : [],
  );
  const removedKeys = new Set(spec.excludeKeys);
  const items = (
    savedId ? [...(savedItems ?? []), ...additions] : (currentPreview?.items ?? [])
  ).filter(({ key }) => !removedKeys.has(key));
  const heroItem = savedId ? savedItems?.[0] : items[0];
  const builtAt = savedId ? saved.data?.lastBuiltAt : spec.lastBuiltAt;
  const buildTime = builtAt
    ? t("Built {when}", { when: relativeTime(builtAt) })
    : t("Not built yet");
  const summary = savedItems
    ? [
        tn(savedItems.length, "{count} title", "{count} titles"),
        buildTime,
        additions.length || removals.size
          ? t("Next rebuild adds {added}, removes {removed}", {
              added: additions.length,
              removed: removals.size,
            })
          : null,
      ]
        .filter(Boolean)
        .join(" · ")
    : "";
  const reload = () => {
    void preview.reload();
    if (savedId) void saved.reload();
  };
  const usage = useCollectionUsage(template ? undefined : spec.id);
  const automaticUse = automaticUseLabel(usage.pickedOn);
  const generated = spec.sources.some(({ kind }) => kind.startsWith("ether-row:"));
  const refresh = REFRESH_OPTIONS.find((r) => r.value === spec.refresh)?.label ?? spec.refresh;
  const sort = SORT_PHRASE[spec.sort] ?? spec.sort;
  // Source order, shuffle and personal fit have no direction to show.
  const sorted =
    spec.sort === "source" || spec.sort === "random" || spec.sort === "personal"
      ? t("Sorted by {sort}", { sort })
      : spec.sortDesc
        ? t("Sorted by {sort} (descending)", { sort })
        : t("Sorted by {sort} (ascending)", { sort });
  const rotation = !spec.rotate
    ? ""
    : spec.rotate.every === "weekly"
      ? tn(spec.rotate.size, "Rotates {count} title weekly", "Rotates {count} titles weekly")
      : tn(spec.rotate.size, "Rotates {count} title daily", "Rotates {count} titles daily");
  const kindLabel = useCollectionLibraries().find(
    (library) => library.mediaType === spec.mediaType,
  )?.label;
  const selectedKinds = spec.contentScope?.some(
    (scope) => scope.startsWith("plugin:") || scope === "all",
  );
  const catalogSource =
    spec.mediaType === "movie"
      ? t("Movies")
      : spec.mediaType === "show"
        ? t("TV shows")
        : kindLabel || t("Everything in your catalogue");
  const rules = (
    <details
      open={template ? true : undefined}
      className="group rounded-lg border border-border bg-surface"
    >
      <summary className="flex cursor-pointer items-center gap-2 p-3 text-xs font-medium text-fg marker:content-none max-md:min-h-10">
        <Filter size={13} className="text-fg-muted" /> {t("How titles are selected")}{" "}
        <span className="ml-auto text-fg-subtle group-open:hidden">{t("View rules ↓")}</span>
      </summary>
      <div className="space-y-4 border-t border-border p-4 text-xs text-fg-muted">
        <div>
          <h4 className="mb-1.5 font-medium text-fg">{t("Sources")}</h4>
          <ul className="space-y-1">
            {spec.sources.map((source, index) => {
              const descriptors = sourceKinds.descriptors as SourceDescriptor[];
              const descriptor = sourceDescriptor(descriptors, source.kind);
              if (
                source.kind === "tmdbDiscover" &&
                source.params.with_type === "2" &&
                Object.keys(source.params).every((key) =>
                  ["with_type", "vote_count.gte"].includes(key),
                )
              ) {
                const votes = Number(source.params["vote_count.gte"]);
                return (
                  <li key={index}>
                    {t("Limited series")}
                    {votes > 0
                      ? ` · ${describeRule({ field: "votes", op: "gte", value: votes })}`
                      : null}
                  </li>
                );
              }
              const role =
                source.kind === "tmdbPerson"
                  ? paramOptions(paramField(descriptor, "role")).find(
                      (option) => option.value === source.role,
                    )?.label
                  : undefined;
              return (
                <li key={index}>
                  {source.kind === "catalog" ? catalogSource : describeSource(source, descriptors)}
                  {role ? ` · ${role}` : null}
                </li>
              );
            })}
          </ul>
        </div>
        <div>
          <h4 className="mb-1.5 font-medium text-fg">
            {spec.match === "any" ? t("Match any rule") : t("Match every rule")}
          </h4>
          {spec.rules.length ? (
            <ul className="space-y-1">
              {spec.rules.map((r, i) => (
                <li key={i}>{describeRule(r, Boolean(template))}</li>
              ))}
            </ul>
          ) : (
            <p>{t("No additional rules.")}</p>
          )}
        </div>
        {spec.exclude.length ? (
          <div>
            <h4 className="mb-1.5 font-medium text-fg">{t("Exclude")}</h4>
            <ul className="space-y-1">
              {spec.exclude.map((r, i) => (
                <li key={i}>{describeRule(r, Boolean(template))}</li>
              ))}
            </ul>
          </div>
        ) : null}
        <p>
          {sorted}
          {rotation ? ` · ${rotation}` : ""}.
        </p>
      </div>
    </details>
  );
  return (
    <div className="min-w-0">
      <section
        className="relative isolate overflow-hidden border-b border-border bg-surface"
        aria-labelledby="collection-title"
      >
        {heroItem ? (
          <>
            <Artwork
              src={heroItem.backdrop ?? heroItem.poster}
              alt=""
              title=""
              icon={<span />}
              className="pointer-events-none absolute inset-0 -z-10 opacity-15"
              imgClassName="object-cover"
            />
            <div className="pointer-events-none absolute inset-0 -z-10 bg-gradient-to-t from-surface via-surface/80 to-surface/40" />
          </>
        ) : null}
        <div className="flex items-start gap-5 p-4 sm:gap-5 sm:p-6">
          <div className="hidden w-28 shrink-0 sm:block">
            {!template && spec.id ? (
              <Artwork
                src={api.artworkUrl(
                  spec.id,
                  300,
                  [spec.updatedAt, spec.lastBuiltAt].filter(Boolean).join("-"),
                )}
                alt={t("{name} collection poster", { name: spec.name })}
                title={spec.name}
                className="aspect-[2/3] w-full rounded-md shadow-md ring-1 ring-border"
              />
            ) : (
              <ArtworkPreview spec={spec} items={items} />
            )}
          </div>
          <div className="min-w-0 flex-1 py-1">
            <div className="mb-3 flex flex-wrap items-center gap-2">
              <span className="text-[10px] font-semibold uppercase tracking-[0.14em] text-fg-muted">
                {template
                  ? t("{category} template", { category: t(template.category) })
                  : t("Collection preview")}
              </span>
              {!template && spec.folder ? (
                <Badge variant="secondary">
                  <Folder size={10} className="mr-1" aria-hidden />
                  {spec.folder}
                </Badge>
              ) : null}
              {!template && spec.addonSync && !spec.addonSync.removed ? (
                <Badge variant="secondary">
                  <Puzzle size={10} className="mr-1" aria-hidden />
                  {t("Synced from {addon}", {
                    addon: spec.addonSync.addonName || spec.addonSync.addonId,
                  })}
                </Badge>
              ) : null}
              {!template && spec.addonSync?.removed ? (
                <Badge variant="warning">{t("Removed from add-on")}</Badge>
              ) : null}
            </div>
            <h2
              id="collection-title"
              className="text-2xl font-semibold leading-tight tracking-tight text-fg xl:text-3xl"
            >
              {spec.name}
            </h2>
            {spec.builtIn && spec.id === "ether-row-newly-available-episodes" ? (
              <p className="mt-2 text-sm text-fg-muted">{t("Available as a row on Home only.")}</p>
            ) : null}
            {spec.description ? (
              <p className="mt-2 max-w-xl text-sm leading-relaxed text-fg-muted">
                {spec.updates ? t(spec.description) : spec.description}
              </p>
            ) : null}
            <div className="mt-3 flex flex-wrap items-center gap-2 text-xs text-fg-subtle">
              {spec.updates ? (
                <span>{collectionStatus(spec)}</span>
              ) : (
                <span>
                  {spec.mediaType === "show"
                    ? t("TV shows")
                    : spec.mediaType === "mixed"
                      ? selectedKinds
                        ? t("Mixed content")
                        : t("Movies & TV shows")
                      : kindLabel || t("Movies")}
                </span>
              )}
              {(() => {
                const pickedOnly =
                  spec.sources.length > 0 && spec.sources.every((s) => s.kind === "titles");
                const pickedCount = spec.sources.reduce(
                  (n, s) => n + (s.kind === "titles" && Array.isArray(s.keys) ? s.keys.length : 0),
                  0,
                );
                const loneCatalog =
                  spec.sources.length === 0 ||
                  (spec.sources.length === 1 && spec.sources[0]?.kind === "catalog");
                return (
                  <>
                    {!spec.updates || spec.rules.length ? (
                      <>
                        <span aria-hidden>·</span>
                        <span>
                          {spec.rules.length
                            ? tn(spec.rules.length, "{count} rule", "{count} rules")
                            : pickedOnly
                              ? tn(
                                  pickedCount,
                                  "{count} hand-picked title",
                                  "{count} hand-picked titles",
                                )
                              : loneCatalog
                                ? catalogSource
                                : spec.sources
                                    .map((s) =>
                                      describeSource(
                                        s,
                                        sourceKinds.descriptors as SourceDescriptor[],
                                      ),
                                    )
                                    .join(" · ")}
                        </span>
                      </>
                    ) : null}
                    {spec.limit > 0 && !(pickedOnly && pickedCount <= spec.limit) ? (
                      <>
                        <span aria-hidden>·</span>
                        <span>{tn(spec.limit, "Up to {count} title", "Up to {count} titles")}</span>
                      </>
                    ) : null}
                  </>
                );
              })()}
            </div>
            <div className="mt-5 flex flex-wrap items-center gap-1.5">{actions}</div>
          </div>
        </div>
        <dl className="grid grid-cols-1 gap-3 border-t border-border bg-surface/60 px-4 py-4 sm:grid-cols-3 sm:gap-0 sm:px-6">
          <Readout
            icon={<LayoutList size={13} />}
            label={t("Used on")}
            value={
              usage.data?.length || !automaticUse
                ? usedOnSummary(usage.data, undefined, usage.pickedOn)
                : automaticUse
            }
            detail={!template && usage.data?.length ? automaticUse : undefined}
          />
          <Readout
            icon={<Layers size={13} />}
            label={t("Show in Collections")}
            value={spec.browseInApps ? t("On") : t("Off")}
          />
          <Readout
            icon={<CalendarClock size={13} />}
            label={t("Updates")}
            value={spec.updates ? collectionStatus(spec) : refresh}
            detail={spec.updates || (savedId && !saved.data) ? undefined : buildTime}
          />
        </dl>
      </section>
      <div className="space-y-6 p-4 sm:p-6">
        {template ? rules : null}
        {!template && spec.addonSync?.removed ? (
          <Alert variant="warning">
            <AlertDescription>
              {t(
                "This catalogue is no longer listed by {addon}. Its existing titles are kept until you edit or delete this collection, or restore the catalogue in the add-on.",
                { addon: spec.addonSync.addonName || spec.addonSync.addonId },
              )}
            </AlertDescription>
          </Alert>
        ) : null}
        <section aria-labelledby="collection-titles">
          <div className="mb-4 flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
              <h3 id="collection-titles" className="text-sm font-semibold text-fg">
                {template ? t("A taste of this template") : t("In this collection")}
              </h3>
              <span
                aria-live="polite"
                className="text-xs tabular-nums text-fg-muted"
                title={!savedId && currentPreview ? previewCountHelp() : undefined}
              >
                {savedId ? summary : currentPreview ? previewCount(currentPreview) : ""}
              </span>
              {preview.loading ? <Spinner size={12} label={t("Loading title preview")} /> : null}
            </div>
            {editableId && removedKeys.size > 0 ? (
              <Button variant="outline" size="sm" onClick={() => setShowRemoved(true)}>
                {t("Removed titles")}
              </Button>
            ) : null}
            <Button
              variant="ghost"
              size="sm"
              className="h-7 px-2 text-xs"
              disabled={preview.loading || Boolean(savedId && saved.loading)}
              onClick={reload}
            >
              <RefreshCw size={12} /> {t("Refresh preview")}
            </Button>
          </div>
          {currentPreview?.warnings?.map((w) => (
            <Alert key={w} variant="warning" className="mb-3">
              <AlertDescription>{t(w)}</AlertDescription>
            </Alert>
          ))}
          {preview.error ? (
            <ErrorPanel error={collectionPreviewError(preview.error)} onRetry={reload} />
          ) : null}
          {savedId && saved.error ? <ErrorPanel error={saved.error} onRetry={reload} /> : null}
          {savedId && currentPreview && !preview.error && !currentPreview.buildItems ? (
            <p className="mb-3 text-xs text-fg-muted">
              {t("Changes for the next rebuild are unavailable.")}
            </p>
          ) : null}
          {!(savedId ? savedItems : currentPreview) ? (
            !(savedId ? saved.error : preview.error) && <PosterSkeletons count={12} />
          ) : !savedId && preview.error ? null : items.length ? (
            <>
              <PosterGrid
                items={items}
                onSelect={template ? undefined : setSelectedItem}
                itemClassName={({ key }) => (removals.has(key) ? "opacity-60" : undefined)}
                caption={(item) => {
                  const scores = previewScores(item, spec);
                  const leaving = removals.has(item.key);
                  const status = leaving
                    ? t("Leaves on next rebuild")
                    : savedItems && !savedKeys.has(item.key)
                      ? t("Next rebuild")
                      : null;
                  return status ? (
                    <>
                      {scores ? <span className="mb-1 block">{scores}</span> : null}
                      <Badge
                        variant={leaving ? "warning" : "secondary"}
                        className="whitespace-normal"
                      >
                        {status}
                      </Badge>
                    </>
                  ) : (
                    scores
                  );
                }}
              />
              {savedId ? null : (
                <p className="mt-4 text-[11px] text-fg-subtle">
                  {generated
                    ? t(
                        "Home Screens shows what each viewer sees after applying page rules and removing repeated titles.",
                      )
                    : t("Preview of current catalogue matches.")}
                </p>
              )}
            </>
          ) : savedId || !currentPreview?.warnings?.length ? (
            <EmptyState
              icon={<SearchX />}
              title={savedId ? t("No saved titles yet") : t("No titles match yet")}
              description={
                savedId
                  ? undefined
                  : template
                    ? t("Try customising this template to match more of your catalogue.")
                    : t("Edit the collection to broaden its sources or rules.")
              }
              className="py-10"
            />
          ) : null}
        </section>
        {template ? null : rules}
      </div>
      {showRemoved ? (
        <RemovedTitlesDrawer
          keys={[...removedKeys]}
          disabled={editingMembers}
          onClose={() => setShowRemoved(false)}
          onRestore={(key) => void changeMember(key, true)}
        />
      ) : null}
      {selectedItem ? (
        <CollectionItemDrawer
          key={selectedItem.key}
          item={selectedItem}
          onClose={() => setSelectedItem(null)}
          onLibraryChange={reload}
          memberAction={
            editableId &&
            !selectedItem.itemRef &&
            (selectedItem.type === "movie" || selectedItem.type === "show") ? (
              <Button
                size="sm"
                variant="outline"
                disabled={editingMembers}
                onClick={() => void changeMember(selectedItem.key, false)}
              >
                {t("Remove from collection")}
              </Button>
            ) : undefined
          }
        />
      ) : null}
    </div>
  );
}

function Readout({
  icon,
  label,
  value,
  detail,
}: {
  icon: ReactNode;
  label: string;
  value: string;
  detail?: string;
}) {
  return (
    <div className="min-w-0 border-t border-border pt-3 first:border-t-0 first:pt-0 sm:border-l sm:border-t-0 sm:px-5 sm:pt-0 sm:first:border-l-0 sm:first:pl-0">
      <dt className="flex items-center gap-1.5 text-[10px] font-medium uppercase tracking-wide text-fg-subtle">
        <span className="hidden sm:inline">{icon}</span>
        {label}
      </dt>
      <dd className="mt-1 break-words text-xs font-medium leading-relaxed text-fg">{value}</dd>
      {detail ? (
        <dd className="mt-0.5 text-[11px] leading-relaxed text-fg-muted">{detail}</dd>
      ) : null}
    </div>
  );
}
