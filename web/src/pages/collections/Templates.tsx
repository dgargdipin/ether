import {
  Badge,
  Button,
  Checkbox,
  EmptyState,
  Input,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Check, ChevronLeft, LayoutTemplate, Plus, Search } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { Workspace } from "../../components/workspace";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { api, errorMessage } from "../../lib/api";
import type {
  CollectionTemplate,
  CollectionTemplateBundlePreview,
  CollectionSpec,
  TitleCard,
} from "../../lib/contract";
import { addCollectionsToPageHref, addToPageHref } from "../../lib/recommendations";
import { useAsync } from "../../lib/hooks";
import { normalizeSpec, previewableSpec } from "../../lib/rules";
import { CollectionDetail } from "./CollectionDetail";
import { ArtworkPreview } from "./SettingsPanels";
import { newCollectionHref } from "./links";
import { DescribeDialog } from "./DescribeDialog";
import { clearDraft } from "../../lib/history";

type MediaFilter = "all" | "movie" | "show";

function nameKey(name: string) {
  return name.trim().replace(/\s+/g, " ").toLocaleLowerCase();
}

function matchesTemplateMedia(mediaType: string | undefined, filter: MediaFilter): boolean {
  if (filter === "all") return true;
  if (filter === "movie") return !mediaType || mediaType === "movie" || mediaType === "mixed";
  return mediaType === "show" || mediaType === "mixed";
}

function bundleSummary({ willCreate, willSkip }: CollectionTemplateBundlePreview) {
  return tn(
    willCreate,
    "{count} to create ({skipped} already present)",
    "{count} to create ({skipped} already present)",
    { skipped: willSkip },
  );
}

export default function CollectionTemplates({ active = true }: { active?: boolean }) {
  const { locale } = useLocale();
  const navigate = useNavigate();
  const location = useLocation();
  const start = (active ? location.state : location.state?.templateStart) as {
    name?: string;
    draftKey?: string;
    returnTo?: string;
    fromLibrary?: string;
    page?: string;
    editing?: string;
    mediaType?: string;
    addedCollection?: CollectionSpec;
  } | null;
  const templateContext: Record<string, string> = {};
  if (start?.returnTo) templateContext.returnTo = start.returnTo;
  if (start?.fromLibrary) templateContext.fromLibrary = start.fromLibrary;
  if (start?.page) templateContext.page = start.page;
  if (start?.editing) templateContext.editing = start.editing;
  const origin = new URLSearchParams(start?.returnTo?.split("?")[1]);
  const originPage = origin.get("page") ?? start?.page ?? null;
  const viewer = origin.get("editing") ?? start?.editing ?? null;
  const viewerContext = Boolean(viewer && viewer !== "everyone");
  const position = origin.get("position") ?? undefined;
  const placement =
    viewer || originPage
      ? { viewer: viewer ?? "", page: originPage ?? undefined, position }
      : undefined;
  const pages = useAsync(
    () => (originPage || start?.fromLibrary ? api.pages() : Promise.resolve([])),
    [originPage, start?.fromLibrary],
  );
  const contextualMedia = pages.data?.find((page) =>
    originPage ? page.key === originPage : String(page.library) === start?.fromLibrary,
  )?.mediaType;
  const galleryParams = new URLSearchParams(origin);
  if (start?.page && !galleryParams.has("page")) galleryParams.set("page", start.page);
  if (start?.editing && !galleryParams.has("editing")) galleryParams.set("editing", start.editing);
  if (start?.fromLibrary) galleryParams.set("fromLibrary", start.fromLibrary);
  const [describePrompt, setDescribePrompt] = useState<string | null>(null);
  const abandonStart = () => {
    if (start?.draftKey) clearDraft(start.draftKey);
  };
  const catalogue = useAsync(() => Promise.all([api.templates(), api.templateBundles()]), []);
  const [query, setQuery] = useState("");
  const [category, setCategory] = useState("all");
  const [filterOverride, setMediaFilter] = useState<MediaFilter | null>(null);
  const mediaFilter =
    filterOverride ??
    (start?.mediaType === "show" || start?.mediaType === "movie"
      ? start.mediaType
      : (contextualMedia ??
        (originPage === "tv" ? "show" : originPage === "movies" ? "movie" : "all")));
  const resolvingContext =
    !filterOverride &&
    !start?.mediaType &&
    Boolean(originPage || start?.fromLibrary) &&
    pages.loading;
  const collections = useAsync(() => api.collections(), []);
  const [recentlyAdded, setRecentlyAdded] = useState<CollectionSpec[]>([]);
  const [success, setSuccess] = useState<CollectionSpec[]>([]);
  const savedFromEditor = active ? start?.addedCollection : undefined;
  useEffect(() => {
    if (!savedFromEditor) return;
    setRecentlyAdded((previous) => [...previous, savedFromEditor]);
    setSuccess([savedFromEditor]);
  }, [savedFromEditor]);
  const recordCreated = (created: CollectionSpec[] | null) => {
    if (!created?.length) return;
    setRecentlyAdded((previous) => [...previous, ...created]);
    setSuccess((previous) => [...previous, ...created]);
  };
  const existingCollections = [...(collections.data ?? []), ...recentlyAdded];
  const successIds = success.flatMap((collection) => collection.id ?? []);
  const [checked, setChecked] = useState<string[]>([]);
  const scroller = useRef<HTMLDivElement>(null);
  const scrollTop = useRef<number | null>(null);
  useEffect(() => {
    if (active && scrollTop.current !== null && scroller.current) {
      scroller.current.scrollTop = scrollTop.current;
      scrollTop.current = null;
    }
  }, [active]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [bundlePreview, setBundlePreview] = useState<CollectionTemplateBundlePreview | null>(null);
  const [selectedTemplates, setSelectedTemplates] = useState<string[]>([]);
  const [templates, rawBundles] = catalogue.data ?? [[], []];
  const bundles = [...rawBundles].sort(
    (a, b) => Number(a.category === "Library") - Number(b.category === "Library"),
  );
  const bundledIds = new Set(bundles.flatMap((bundle) => bundle.templateIds));
  const needle = query.trim().toLocaleLowerCase();

  // Keep the category picker in the same order as the template sections.
  const allById = new Map(templates.map((template) => [template.id, template]));
  const orderedCategories = [
    ...new Set([
      ...templates
        .filter((template) => !bundledIds.has(template.id))
        .map((template) => template.category),
      ...bundles.flatMap((bundle) =>
        bundle.templateIds
          .map((id) => allById.get(id)?.category)
          .filter((c): c is string => Boolean(c)),
      ),
      ...templates.map((template) => template.category),
    ]),
  ];
  const mediaTemplates = templates.filter((template) =>
    matchesTemplateMedia(template.spec.mediaType, mediaFilter),
  );
  const categoryCounts = new Map<string, number>();
  for (const template of mediaTemplates) {
    categoryCounts.set(template.category, (categoryCounts.get(template.category) ?? 0) + 1);
  }
  const categories = orderedCategories.filter((value) => (categoryCounts.get(value) ?? 0) > 0);
  const activeCategory = category !== "all" && !categoryCounts.has(category) ? "all" : category;

  const matching = mediaTemplates.filter(
    (template) =>
      (activeCategory === "all" || template.category === activeCategory) &&
      [template.name, template.description, template.category, ...(template.tags ?? [])].some(
        (text) =>
          t(text).toLocaleLowerCase().includes(needle) || text.toLocaleLowerCase().includes(needle),
      ),
  );
  const byId = new Map(matching.map((template) => [template.id, template]));
  const more = new Map<string, CollectionTemplate[]>();
  for (const template of matching) {
    if (bundledIds.has(template.id)) continue;
    const group = more.get(template.category) ?? [];
    group.push(template);
    more.set(template.category, group);
  }
  const selected = selectedId ? byId.get(selectedId) : undefined;
  const visibleBundles = bundles.flatMap((bundle) => {
    const cards = bundle.templateIds.flatMap((id) => byId.get(id) ?? []);
    return cards.length ? [{ bundle, cards }] : [];
  });
  const templateStatus = new Map(
    matching.map((template) => {
      const names = [
        template.name,
        template.spec.name,
        t(template.name),
        t(template.spec.name),
      ].map(nameKey);
      const media = template.spec.mediaType === "mixed" ? mediaFilter : template.spec.mediaType;
      const builtIn = existingCollections.find(
        (item) =>
          item.builtIn &&
          item.id &&
          names.some((name) => [nameKey(item.name), nameKey(t(item.name))].includes(name)) &&
          ((media !== "movie" && media !== "show") || matchesTemplateMedia(item.mediaType, media)),
      );
      return [
        template.id,
        {
          added: existingCollections.some(
            (item) =>
              !item.builtIn &&
              (item.templateId === template.id || names.includes(nameKey(item.name))),
          ),
          builtIn,
        },
      ] as const;
    }),
  );
  const builtInOffer = (templateId: string) => {
    const builtIn = templateStatus.get(templateId)?.builtIn;
    return builtIn?.id ? (
      <div className="space-y-1 text-xs text-fg-muted">
        <p>{t("Similar to the built-in row {name}", { name: t(builtIn.name) })}</p>
        <Link
          className="inline-flex min-h-6 items-center font-medium text-primary underline max-md:min-h-10"
          to={addToPageHref(builtIn.id, placement)}
        >
          {t("Use built-in row")}
        </Link>
      </div>
    ) : null;
  };

  const scopedBundle = (preview: CollectionTemplateBundlePreview) => {
    const items = preview.items.filter((item) =>
      mediaTemplates.some((template) => template.id === item.templateId),
    );
    const willCreate = items.filter((item) => item.action === "create").length;
    return { ...preview, items, willCreate, willSkip: items.length - willCreate };
  };

  const addTemplates = async (ids: string[]) => {
    let created = 0;
    let skipped = 0;
    const pending = new Set(ids);
    if (!viewerContext) {
      for (const bundle of bundles) {
        const selection = bundle.templateIds.filter((id) => pending.has(id));
        if (!selection.length) continue;
        const result = await api.applyTemplateBundle(bundle.id, selection);
        recordCreated(result.created);
        created += result.createdCount;
        skipped += result.skippedCount;
        selection.forEach((id) => pending.delete(id));
      }
    }
    if (pending.size) {
      const existing = await api.collections();
      for (const id of pending) {
        const template = allById.get(id);
        if (!template) continue;
        const name = t(template.spec.name || template.name);
        if (
          existing.some((item) => item.templateId === id || nameKey(item.name) === nameKey(name))
        ) {
          skipped++;
          continue;
        }
        const saved = await api.createCollection(
          normalizeSpec({
            ...template.spec,
            name,
            description: t(template.spec.description ?? template.description),
            templateId: id,
            browseInApps: viewerContext ? false : template.spec.browseInApps,
          }),
        );
        existing.push(saved);
        recordCreated([saved]);
        created++;
      }
    }
    return { created, skipped };
  };

  const notifyCreated = (created: number, skipped: number) => {
    toast.success(
      tn(
        created,
        "Created {count} collection ({skipped} already present).",
        "Created {count} collections ({skipped} already present).",
        { skipped },
      ),
    );
  };

  const applyChecked = async () => {
    if (busy) return;
    const selection = checked.filter((id) => byId.has(id));
    if (!selection.length) return;
    setBusy(true);
    setSuccess([]);
    try {
      const result = await addTemplates(selection);
      notifyCreated(result.created, result.skipped);
      setChecked((previous) => previous.filter((id) => !selection.includes(id)));
      setBundlePreview(null);
    } catch (error) {
      toast.error(t("That didn't work"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  };

  const browseBundle = async (id: string) => {
    if (busy) return;
    setBusy(true);
    try {
      const preview = scopedBundle(await api.previewTemplateBundle(id));
      setBundlePreview(preview);
      setSelectedTemplates(
        preview.items.filter((item) => item.action === "create").map((item) => item.templateId),
      );
    } catch (error) {
      toast.error(t("That didn't work"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  };
  const selectable =
    bundlePreview?.items
      .filter(({ action }) => action === "create")
      .map(({ templateId }) => templateId) ?? [];
  const selectedIds = selectable.filter((id) => selectedTemplates.includes(id));
  const allSelected = selectable.length > 0 && selectedIds.length === selectable.length;

  const applyBundle = async () => {
    if (busy || !bundlePreview || !selectedIds.length) return;
    setBusy(true);
    setSuccess([]);
    try {
      if (viewerContext) {
        const result = await addTemplates(selectedIds);
        notifyCreated(result.created, result.skipped);
      } else {
        const result = await api.applyTemplateBundle(bundlePreview.bundle.id, selectedIds);
        recordCreated(result.created);
        notifyCreated(result.createdCount, result.skippedCount);
      }
      setChecked((previous) => previous.filter((id) => !selectedIds.includes(id)));
      setBundlePreview(null);
    } catch (error) {
      toast.error(t("That didn't work"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  };

  const selection = {
    checked,
    busy,
    added: (id: string) => templateStatus.get(id)?.added ?? false,
    builtInOffer,
    toggle: (id: string) =>
      setChecked((previous) =>
        previous.includes(id) ? previous.filter((value) => value !== id) : [...previous, id],
      ),
  };
  const checkedCount = checked.filter((id) => byId.has(id)).length;

  return (
    <Workspace
      title={t("Templates")}
      leading={
        <Link
          to={galleryParams.size ? `/collections?${galleryParams}` : "/collections"}
          className="inline-flex items-center gap-1 rounded text-sm font-medium text-fg-muted hover:text-fg focus-visible:outline-2 focus-visible:outline-ring max-md:min-h-10"
        >
          <ChevronLeft className="size-4 rtl:rotate-180" aria-hidden /> {t("Collections")}
        </Link>
      }
    >
      <div ref={scroller} className="app-scroll min-h-0 flex-1 lg:overflow-y-auto">
        <div className="z-20 border-b border-border bg-surface px-4 py-3 sm:px-6 lg:sticky lg:top-0">
          <div className="mx-auto flex max-w-7xl flex-wrap items-center gap-2">
            <div className="relative min-w-0 flex-1 basis-full sm:basis-40 sm:max-w-sm">
              <Search
                className="pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                type="search"
                value={query}
                onChange={(event) => setQuery(event.currentTarget.value)}
                placeholder={t("Find a template…")}
                aria-label={t("Find a template…")}
                className="ps-9"
              />
            </div>
            <Segmented
              size="sm"
              ariaLabel={t("Media type")}
              value={mediaFilter}
              onChange={(next) => {
                if (busy) return;
                setBundlePreview(null);
                setSelectedTemplates([]);
                setMediaFilter(next);
                if (
                  category !== "all" &&
                  !templates.some(
                    (tmpl) =>
                      tmpl.category === category && matchesTemplateMedia(tmpl.spec.mediaType, next),
                  )
                ) {
                  setCategory("all");
                }
              }}
              options={[
                { value: "all", label: t("All") },
                { value: "movie", label: t("Movies") },
                { value: "show", label: t("TV shows") },
              ]}
            />
            {checkedCount > 0 && (
              <Button size="sm" disabled={busy} onClick={() => void applyChecked()}>
                {t("Add selected templates")} <Badge variant="secondary">{checkedCount}</Badge>
              </Button>
            )}
            <ToolbarPicker
              ariaLabel={t("Template category")}
              className="max-w-full"
              value={activeCategory}
              onChange={setCategory}
              maxHeight={680}
              options={[
                {
                  value: "all",
                  label: t("All categories"),
                  meta: (
                    <span className="text-xs tabular-nums text-fg-subtle">
                      {mediaTemplates.length}
                    </span>
                  ),
                },
                ...categories.map((value) => ({
                  value,
                  label: t(value),
                  meta: (
                    <span className="text-xs tabular-nums text-fg-subtle">
                      {categoryCounts.get(value) ?? 0}
                    </span>
                  ),
                })),
              ]}
            />
          </div>
          {successIds.length > 0 && (
            <div
              role="status"
              className="mx-auto mt-3 flex max-w-7xl flex-wrap items-center gap-x-3 gap-y-1 rounded-md border border-success/30 bg-success/10 px-3 py-2 text-sm"
            >
              <span className="inline-flex items-center gap-2">
                <Check size={16} className="text-success" aria-hidden />
                {tn(successIds.length, "{count} collection added", "{count} collections added")}
              </span>
              <Link
                className="font-medium text-primary underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                to={
                  successIds.length === 1
                    ? addToPageHref(successIds[0]!, placement)
                    : addCollectionsToPageHref(successIds, placement)
                }
              >
                {t("Put on a page…")}
              </Link>
            </div>
          )}
        </div>
        <main className="mx-auto max-w-7xl space-y-8 p-4 sm:p-6">
          {catalogue.error ? (
            <ErrorPanel error={catalogue.error} onRetry={() => void catalogue.reload()} />
          ) : !catalogue.data || resolvingContext ? (
            <div className="grid place-items-center py-16">
              <Spinner label={t("Loading")} />
            </div>
          ) : !matching.length ? (
            <EmptyState
              icon={<LayoutTemplate />}
              title={t("No templates match")}
              action={
                needle ? (
                  <Button onClick={() => setDescribePrompt(query.trim())}>
                    {t("Describe it instead")}
                  </Button>
                ) : undefined
              }
              className="py-16"
            />
          ) : (
            <>
              {visibleBundles.length > 0 && (
                <section aria-labelledby="template-bundles" className="space-y-3">
                  <h2 id="template-bundles" className="text-lg font-semibold text-fg">
                    {t("Bundles")}
                  </h2>
                  <ul className="flex gap-3 overflow-x-auto p-1 pb-3">
                    {visibleBundles.map(({ bundle, cards }) => (
                      <li key={bundle.id} className="w-52 shrink-0">
                        <button
                          type="button"
                          className="flex h-full w-full items-center gap-3 rounded-lg border border-border bg-surface p-2 text-start hover:border-primary focus-visible:outline-2 focus-visible:outline-ring"
                          onClick={() => {
                            const section = document.getElementById(`template-bundle-${bundle.id}`);
                            section?.focus({ preventScroll: true });
                            section?.scrollIntoView({ block: "start" });
                          }}
                        >
                          <div className="w-16 shrink-0" aria-hidden>
                            <TemplateArtwork template={cards[0]!} className="aspect-square" />
                          </div>
                          <span className="min-w-0">
                            <span className="block text-sm font-medium text-fg">
                              {t(bundle.name)}
                            </span>
                            <span className="text-xs text-fg-muted">
                              {tn(cards.length, "{count} template", "{count} templates")}
                            </span>
                          </span>
                        </button>
                      </li>
                    ))}
                  </ul>
                </section>
              )}
              {more.size > 0 && (
                <section className="space-y-5">
                  {[...more].map(([group, cards]) => (
                    <section key={group} className="space-y-3">
                      <h2 className="text-lg font-semibold text-fg">{t(group)}</h2>
                      <TemplateGrid
                        templates={cards}
                        onSelect={setSelectedId}
                        selection={selection}
                      />
                    </section>
                  ))}
                </section>
              )}
              {visibleBundles.map(({ bundle, cards }) => {
                return (
                  <section
                    key={bundle.id}
                    id={`template-bundle-${bundle.id}`}
                    tabIndex={-1}
                    aria-label={t(bundle.name)}
                    className="scroll-mt-44 space-y-4 border-b border-border pb-6 focus-visible:outline-2 focus-visible:outline-ring"
                  >
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <h2 className="text-lg font-semibold text-fg">{t(bundle.name)}</h2>
                          <Badge variant="secondary">
                            {tn(cards.length, "{count} template", "{count} templates")}
                          </Badge>
                        </div>
                        <p
                          className="max-w-2xl text-sm text-fg-muted"
                          title={t(bundle.description)}
                        >
                          {mediaFilter === "all"
                            ? t(bundle.description)
                            : new Intl.ListFormat(locale).format(
                                cards.slice(0, 3).map((template) => t(template.name)),
                              )}
                        </p>
                      </div>
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={busy}
                        onClick={() => void browseBundle(bundle.id)}
                      >
                        {t("Preview bundle")}
                      </Button>
                    </div>
                    <TemplateGrid
                      templates={cards}
                      onSelect={setSelectedId}
                      selection={selection}
                    />
                  </section>
                );
              })}
            </>
          )}
        </main>
      </div>
      {active && (
        <Drawer
          open={Boolean(bundlePreview)}
          title={bundlePreview ? t(bundlePreview.bundle.name) : t("Preview bundle")}
          onClose={() => {
            if (!busy) setBundlePreview(null);
          }}
          size="md"
          footer={
            <div className="flex w-full flex-wrap items-center justify-between gap-2">
              <Button variant="ghost" disabled={busy} onClick={() => setBundlePreview(null)}>
                {t("Cancel")}
              </Button>
              <Button disabled={busy || !selectedIds.length} onClick={() => void applyBundle()}>
                {busy ? t("Adding…") : t("Add selected templates")}
              </Button>
            </div>
          }
        >
          {bundlePreview ? (
            <div className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p role="status" className="text-sm font-medium">
                  {bundleSummary({ ...bundlePreview, willCreate: selectedIds.length })}
                </p>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy || !selectable.length}
                  onClick={() => setSelectedTemplates(allSelected ? [] : selectable)}
                >
                  {allSelected ? t("Deselect all") : t("Select all")}
                </Button>
              </div>
              {mediaFilter !== "all" ? (
                <p className="text-sm text-fg-muted">
                  {mediaFilter === "show"
                    ? t("Showing TV templates in this bundle")
                    : t("Showing movie templates in this bundle")}
                </p>
              ) : null}
              <ul className="space-y-1.5">
                {bundlePreview.items.map((item) => {
                  const existing = item.action === "skip_existing";
                  const selected = selectedIds.includes(item.templateId);
                  return (
                    <li
                      key={item.templateId}
                      className="rounded-lg border border-border px-3 py-2 text-sm"
                    >
                      <label className="flex items-center gap-2 max-md:min-h-10">
                        <input
                          type="checkbox"
                          className="accent-primary"
                          disabled={busy || existing}
                          checked={selected}
                          onChange={(event) => {
                            const checked = event.currentTarget.checked;
                            setSelectedTemplates((previous) =>
                              checked
                                ? [...previous, item.templateId]
                                : previous.filter((id) => id !== item.templateId),
                            );
                          }}
                        />
                        <span className="min-w-0 flex-1">{t(item.name)}</span>
                        <span className="shrink-0 text-xs text-fg-muted" aria-hidden>
                          {existing ? t("Added") : selected ? t("Will create") : t("Skipped")}
                        </span>
                      </label>
                      {builtInOffer(item.templateId)}
                    </li>
                  );
                })}
              </ul>
            </div>
          ) : null}
        </Drawer>
      )}
      {active && (
        <Drawer
          open={Boolean(selected)}
          title={t("Collection preview")}
          onClose={() => setSelectedId(null)}
          size="2xl"
          bodyClassName="overflow-y-auto p-0"
        >
          {selected && (
            <CollectionDetail
              key={selected.id}
              spec={normalizeSpec({
                ...selected.spec,
                name: t(selected.name),
                description: t(selected.description),
              })}
              template={selected}
              actions={
                <div className="flex flex-wrap items-center gap-3">
                  {builtInOffer(selected.id)}
                  <Button
                    size="sm"
                    aria-label={t("Use template {name}", { name: t(selected.name) })}
                    onClick={() => {
                      setSelectedId(null);
                      scrollTop.current = scroller.current?.scrollTop ?? 0;
                      abandonStart();
                      navigate(newCollectionHref({ ...templateContext, template: selected.id }), {
                        state: {
                          fromTemplates: true,
                          name: start?.name,
                          templateStart: start
                            ? {
                                ...start,
                                name: undefined,
                                draftKey: undefined,
                                addedCollection: undefined,
                              }
                            : null,
                        },
                      });
                    }}
                  >
                    <Plus size={14} /> {t("Use template")}
                  </Button>
                </div>
              }
            />
          )}
        </Drawer>
      )}
      <DescribeDialog
        open={describePrompt !== null}
        initialPrompt={describePrompt ?? undefined}
        onClose={() => setDescribePrompt(null)}
        initialName={start?.name}
        prepareSave={(spec) => ({ ...spec, browseInApps: !viewerContext })}
        onSaved={(saved) => {
          abandonStart();
          if (start?.returnTo?.startsWith("/recommendations?")) {
            const query = new URLSearchParams(origin);
            query.set("add", `collection:${saved.id}`);
            navigate(`/recommendations?${query}`);
          } else {
            navigate("/collections/templates", {
              replace: true,
              state: { ...start, name: undefined, draftKey: undefined, addedCollection: saved },
            });
          }
        }}
      />
    </Workspace>
  );
}

function TemplateGrid({
  templates,
  onSelect,
  selection,
}: {
  templates: CollectionTemplate[];
  onSelect: (id: string) => void;
  selection: {
    checked: string[];
    busy: boolean;
    toggle: (id: string) => void;
    added: (id: string) => boolean;
    builtInOffer: (id: string) => React.ReactNode;
  };
}) {
  return (
    <ul className="grid grid-cols-2 gap-3 sm:grid-cols-3 md:grid-cols-4 xl:grid-cols-6">
      {templates.map((template) => (
        <li key={template.id} className="relative min-w-0">
          <Checkbox
            className="absolute end-2 top-2 z-10 border-fg-muted bg-surface ring-2 ring-surface"
            aria-label={t("Select {name}", { name: t(template.name) })}
            checked={selection.checked.includes(template.id)}
            disabled={selection.busy}
            onChange={() => selection.toggle(template.id)}
          />
          {selection.added(template.id) && (
            <Badge
              variant="secondary"
              className="absolute start-2 top-2 z-10 gap-1 bg-surface text-success"
            >
              <Check size={12} aria-hidden /> {t("Added")}
            </Badge>
          )}
          <TemplateCard template={template} onSelect={onSelect} />
          <div className="mt-1 empty:hidden">{selection.builtInOffer(template.id)}</div>
        </li>
      ))}
    </ul>
  );
}

function TemplateCard({
  template,
  onSelect,
}: {
  template: CollectionTemplate;
  onSelect: (id: string) => void;
}) {
  const name = t(template.name);
  return (
    <button
      type="button"
      aria-label={t("Preview template {name}", { name })}
      onClick={() => onSelect(template.id)}
      className="group block w-full rounded-lg text-start focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
    >
      <div aria-hidden="true">
        <TemplateArtwork
          template={template}
          className="aspect-[4/3] transition group-hover:ring-primary/60"
        />
      </div>
      <span className="mt-2 block truncate text-sm font-medium text-fg" title={name}>
        {name}
      </span>
      <span className="block truncate text-xs text-fg-muted" title={t(template.description)}>
        {t(template.description)}
      </span>
    </button>
  );
}

function TemplateArtwork({
  template,
  className,
}: {
  template: CollectionTemplate;
  className: string;
}) {
  const card = useRef<HTMLDivElement>(null);
  const [items, setItems] = useState<TitleCard[]>([]);
  useEffect(() => {
    const node = card.current;
    if (!node) return;
    const controller = new AbortController();
    const load = () => {
      void api
        .previewCollection(previewableSpec(normalizeSpec(template.spec)), controller.signal, 6)
        .then((preview) => setItems(preview.items ?? []))
        .catch(() => {
          if (!controller.signal.aborted) setItems([]);
        });
    };
    if (typeof IntersectionObserver === "undefined") {
      load();
      return () => controller.abort();
    }
    const observer = new IntersectionObserver(
      ([entry]) => {
        if (entry?.isIntersecting) {
          observer.disconnect();
          load();
        }
      },
      { rootMargin: "250px" },
    );
    observer.observe(node);
    return () => {
      observer.disconnect();
      controller.abort();
    };
  }, [template]);

  const name = t(template.name);
  return (
    <div ref={card}>
      <ArtworkPreview
        spec={normalizeSpec({ ...template.spec, name })}
        items={items.filter((item) => item.poster || item.backdrop)}
        size="sm"
        showTitle={false}
        className={className}
      />
    </div>
  );
}
