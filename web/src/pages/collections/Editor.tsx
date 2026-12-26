import { SaveBar } from "../../components/SaveBar";
import { CollectionItemDrawer } from "./CollectionItemDrawer";
import type { TitleCard } from "../../lib/contract";
import { ContentScopePicker, scopeForType } from "./ContentScope";
import {
  collectionPreviewError,
  collectionStatus,
  previewCount,
  previewCountHelp,
  previewScores,
} from "./collectionStatus";
import { SubtabNav } from "../../components/layout";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  EmptyState,
  Input,
  Spinner,
  SearchSelect,
  toast,
  cn,
} from "@braedonsaunders/appkit-ui";
import {
  Copy,
  Eye,
  History,
  LayoutTemplate,
  Plus,
  ListPlus,
  PencilRuler,
  Redo2,
  RefreshCw,
  Save,
  SearchX,
  Sparkles,
  Trash2,
  Undo2,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useLocation, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Artwork } from "../../components/Artwork";
import { ErrorPanel, PosterSkeletons } from "../../components/feedback";
import { useViewers } from "../../components/pickers";
import { Segmented } from "../../components/fields";
import { PosterGrid, Shelf } from "../../components/Poster";
import {
  addToPageHref,
  recommendationContext,
  designerAddCollectionHref,
  pageFitsCollection,
} from "../../lib/recommendations";
import { api, ApiError, errorMessage, isAbort } from "../../lib/api";
import { usePageTitle } from "../../lib/document-title";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import type { CollectionPreview, CollectionSpec, Source } from "../../lib/contract";
import { canonicalRating } from "../../lib/contentRatings";
import { relativeTime } from "../../lib/format";
import {
  clearDraft,
  draftKey,
  loadDraft,
  saveDraft,
  useHistory,
  type StoredDraft,
} from "../../lib/history";
import { useAsync, useDebouncedValue, useMediaQuery } from "../../lib/hooks";
import {
  blankSpec,
  describeRule,
  excludesUnrated,
  isRuleComplete,
  isSourceComplete,
  normalizeSpec,
  previewableSpec,
  specProblems,
} from "../../lib/rules";
import { confirmCollectionDeletion } from "./bulk";
import { BuildPanel } from "./BuildPanel";
import { WatchOrderEditor } from "./WatchOrderEditor";
import { DescribeDialog } from "./DescribeDialog";
import { isBlankCollectionSpec, newCollectionHref, studioBackLink } from "./links";
import { ArtworkPanel, ArtworkPreview, SchedulePanel, UsedOnPanel } from "./SettingsPanels";
import { automaticUseLabel, useCollectionUsage, usedOnSummary } from "./UsedOn";

type Tab = "build" | "artwork" | "used";

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

/** "Refresh daily": one phrase per cadence so it reads naturally once translated. */
function refreshBadge(refresh: CollectionSpec["refresh"]): string {
  switch (refresh) {
    case "live":
      return t("Always up to date");
    case "hourly":
      return t("Refresh hourly");
    case "daily":
      return t("Refresh daily");
    case "weekly":
      return t("Refresh weekly");
    default:
      return t("Refresh");
  }
}

function isTextTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null;
  if (!el) return false;
  return (
    el.isContentEditable ||
    el.tagName === "TEXTAREA" ||
    (el.tagName === "INPUT" &&
      !["checkbox", "radio", "range", "color", "button"].includes((el as HTMLInputElement).type))
  );
}

export default function CollectionEditor() {
  const { id } = useParams();
  const { locale } = useLocale();
  const [search, setSearch] = useSearchParams();
  const location = useLocation();
  const navigate = useNavigate();
  const templateId = search.get("template");
  const pluginSource = search.get("pluginSource");
  const pluginName = search.get("name") ?? "";
  const incoming = (location.state as { spec?: CollectionSpec; name?: string } | null)?.spec;
  const [summary, setSummary] = useState(location.state?.described === true);
  const fromTemplates = location.state?.fromTemplates === true;
  const returnParams = new URLSearchParams(search.get("returnTo")?.split("?")[1]);
  const originPage = returnParams.get("page") ?? search.get("page");
  const originEditing = returnParams.get("editing") ?? search.get("editing");
  const originLibrary = search.get("fromLibrary");
  const homeSlot =
    !id &&
    returnParams.get("page") === "home" &&
    returnParams.has("before") &&
    returnParams.get("add") === "collection:";
  const browseByDefault = !originEditing;
  const [browseChoice, setBrowseChoice] = useState(false);
  const templateName = (location.state as { name?: string } | null)?.name;
  const [buildChosen, setBuildChosen] = useState(false);
  const [sortChosen, setSortChosen] = useState(false);
  const [newDraftId] = useState(() => search.get("draft") ?? `new-${Date.now().toString(36)}`);

  // Keep the draft id in the URL so a reload of a new collection restores it.
  useEffect(() => {
    if (!id && !search.get("draft")) {
      const next = new URLSearchParams(search);
      next.set("draft", newDraftId);
      setSearch(next, { replace: true, state: location.state });
    }
  }, [id, search, setSearch, newDraftId, location.state]);

  const source = useAsync(async () => {
    if (id) return normalizeSpec(await api.collection(id));
    if (incoming)
      return normalizeSpec({ ...incoming, id: undefined, browseInApps: browseByDefault });
    if (templateId) {
      const tpl = (await api.templates()).find((x) => x.id === templateId);
      if (!tpl) throw new ApiError(404, "not_found", t("That template no longer exists."));
      return normalizeSpec({
        ...tpl.spec,
        name: templateName?.trim() || t(tpl.spec.name),
        description: t(tpl.spec.description ?? tpl.description),
        id: undefined,
        browseInApps: browseByDefault,
        templateId: tpl.id,
      });
    }
    const page =
      originPage || originLibrary
        ? (await api.pages().catch(() => [])).find((page) =>
            originPage ? page.key === originPage : String(page.library) === originLibrary,
          )
        : undefined;
    const initialMedia = page?.mediaType ?? (originPage === "tv" ? "show" : "movie");
    if (pluginSource?.startsWith("plugin:")) {
      return {
        ...blankSpec(initialMedia),
        browseInApps: browseByDefault,
        name: pluginName,
        sources: [{ kind: pluginSource } as Source],
      };
    }
    return { ...blankSpec(initialMedia), browseInApps: browseByDefault };
  }, [
    id,
    templateId,
    pluginSource,
    pluginName,
    incoming,
    templateName,
    originPage,
    originLibrary,
    browseByDefault,
  ]);

  const config = useAsync(() => api.getConfig(), []);
  const region = config.data?.catalog.region || "US";

  const history = useHistory<CollectionSpec>(blankSpec());
  const spec = history.value;
  const loadedMatches = !id || source.data?.id === id;
  usePageTitle(loadedMatches && spec.name.trim() ? [t("Collections"), spec.name.trim()] : null);
  const [baseline, setBaseline] = useState<CollectionSpec | null>(null);
  const [restored, setRestored] = useState<StoredDraft<CollectionSpec> | null>(null);
  const [savedLocallyAt, setSavedLocallyAt] = useState<string | null>(null);
  const [hydration, setHydration] = useState<{ rev: number; key: string }>({ rev: 0, key: "" });
  const [userEdited, setUserEdited] = useState(false);
  const dKey = draftKey("collection", id ?? newDraftId);

  // Initialise from the server copy (or template), restoring a newer local draft.
  useEffect(() => {
    if (!source.data) return;
    const base = source.data;
    const stored = loadDraft<CollectionSpec>(dKey);
    // Discard any blank placeholder draft that could never represent a real edit
    // of a saved collection (or an untouched new draft).
    const staleBlank =
      stored !== null &&
      isBlankCollectionSpec(stored.value) &&
      (!id || !isBlankCollectionSpec(base));
    if (staleBlank) clearDraft(dKey);
    const active =
      stored && !staleBlank && !same(stored.value, base) ? normalizeSpec(stored.value) : base;
    setBaseline(base);
    setUserEdited(false);
    history.reset(active);
    setRestored(active === base ? null : stored);
    setSavedLocallyAt(null);
    setHydration((prev) => ({
      rev: prev.rev + 1,
      key: JSON.stringify(previewableSpec(active)),
    }));
  }, [source.data, dKey, id]);

  const ready = baseline !== null;
  const usage = useCollectionUsage(id);
  const studioOrigin = studioBackLink(search) ?? search.get("returnTo");
  const usedOrigin = new URLSearchParams(studioOrigin?.split("?")[1]);
  const originUsePage = usedOrigin.get("page");
  const originUseRow = usedOrigin.get("row");
  const originUseName = usedOrigin.get("usedPageName");
  const originIsDraft = usedOrigin.has("draftRow") || !id;
  const originUse =
    originUsePage &&
    originUseName &&
    !usage.data?.some((use) => use.page === originUsePage && use.rowId === originUseRow)
      ? {
          name: originUseName,
          href: studioOrigin!,
          draft: originIsDraft,
        }
      : undefined;
  const dirty = ready && !same(spec, baseline);
  const isNew = !id;

  // Autosave the working copy locally — only after hydration and a real user edit,
  // so initial blank state can never overwrite a collection's draft or save an
  // untouched new draft.
  const draftCandidate = useMemo(
    () => ({ dKey, rev: hydration.rev, userEdited, spec }),
    [dKey, hydration.rev, userEdited, spec],
  );
  const debouncedDraft = useDebouncedValue(draftCandidate, 600);
  useEffect(() => {
    if (
      !ready ||
      !userEdited ||
      debouncedDraft.dKey !== dKey ||
      debouncedDraft.rev !== hydration.rev ||
      !debouncedDraft.userEdited
    ) {
      return;
    }
    if (
      !same(debouncedDraft.spec, baseline) &&
      !(isNew && isBlankCollectionSpec(debouncedDraft.spec))
    ) {
      saveDraft(dKey, debouncedDraft.spec, baseline?.updatedAt);
      setSavedLocallyAt(new Date().toISOString());
    } else {
      clearDraft(dKey);
      setSavedLocallyAt(null);
    }
  }, [debouncedDraft, baseline, dKey, hydration.rev, isNew, ready, userEdited]);

  const update = useCallback(
    (patch: Partial<CollectionSpec>, key?: string) => {
      setUserEdited(true);
      if ("browseInApps" in patch) setBrowseChoice(true);
      history.set({ ...history.value, ...patch }, key);
    },
    [history],
  );

  const choosingStart =
    isNew &&
    !templateId &&
    !incoming &&
    !pluginSource &&
    !buildChosen &&
    isBlankCollectionSpec({ ...spec, name: "", browseInApps: true, contentScope: undefined });
  const focusWork = useRef<"rules" | "titles" | null>(null);
  useEffect(() => {
    if (choosingStart || !focusWork.current) return;
    const picking = focusWork.current === "titles";
    const section = document.getElementById(picking ? "sources-section" : "rules-section");
    section?.scrollIntoView?.({ block: "start" });
    section
      ?.querySelector<HTMLElement>(picking ? "input[aria-label]" : "button[aria-expanded]")
      ?.focus({ preventScroll: true });
    focusWork.current = null;
  }, [choosingStart]);
  const incompleteSource = !spec.sources.some(isSourceComplete);
  const emptyPicked = incompleteSource && spec.sources.some((s) => s.kind === "titles");
  const missingPerson = spec.sources.some((s) => s.kind === "tmdbPerson" && !isSourceComplete(s));
  const acclaimPreview = [
    "ether-row:acclaimed-unseen",
    "ether-row:genre-showcase",
    "ether-row:top-rated-in-genre",
  ].includes(spec.sources[0]?.kind ?? "");
  const acclaimEmptyReason =
    acclaimPreview && !spec.rules.length && !spec.exclude.length
      ? t("There are no unwatched titles with high enough ratings for this row.")
      : undefined;
  const hidePreview = choosingStart || incompleteSource;
  const usagePages = [
    ...new Set([...(usage.data ?? []).map((use) => use.pageName), ...(usage.pickedOn ?? [])]),
  ];
  const pages = new Intl.ListFormat(locale, { style: "long", type: "conjunction" }).format(
    usagePages,
  );

  // ---- Live preview ---------------------------------------------------------
  // i18n: memo holds no copy (the server preview request key)
  const previewKey = useMemo(() => JSON.stringify(previewableSpec(spec)), [spec]);
  const taggedPreviewKey = `${dKey}\n${hydration.rev}\n${previewKey}`;
  const debouncedTaggedPreview = useDebouncedValue(taggedPreviewKey, 450);
  const previewPrefix = `${dKey}\n${hydration.rev}\n`;
  const activePreviewKey = debouncedTaggedPreview.startsWith(previewPrefix)
    ? debouncedTaggedPreview.slice(previewPrefix.length)
    : hydration.key;
  const [selectedItem, setSelectedItem] = useState<TitleCard | null>(null);
  const [preview, setPreview] = useState<CollectionPreview | null>(null);
  const [previewError, setPreviewError] = useState<unknown>(null);
  const acclaimPreviewNote =
    acclaimPreview && preview?.items.length ? (
      <p className="text-sm text-fg-muted">
        {t("This row changes based on what each viewer watches.")}
      </p>
    ) : null;
  const [resolvedRequest, setResolvedRequest] = useState("");
  const [previewNonce, setPreviewNonce] = useState(0);
  const activeRequest = JSON.stringify([previewPrefix, activePreviewKey, previewNonce]);
  const previewCurrent = activePreviewKey === previewKey && resolvedRequest === activeRequest;
  const previewLoading = !hidePreview && !previewCurrent;
  useEffect(() => {
    if (!ready || !activePreviewKey || hidePreview) {
      setPreview(null);
      setPreviewError(null);
      setResolvedRequest("");
      return;
    }
    const ctl = new AbortController();
    api
      .previewCollection(JSON.parse(activePreviewKey) as CollectionSpec, ctl.signal)
      .then((p) => {
        if (ctl.signal.aborted) return;
        setPreview(p);
        setPreviewError(null);
      })
      .catch((e) => {
        if (!isAbort(e) && !ctl.signal.aborted) setPreviewError(e);
      })
      .finally(() => {
        if (!ctl.signal.aborted) setResolvedRequest(activeRequest);
      });
    return () => ctl.abort();
  }, [activePreviewKey, activeRequest, ready, hidePreview]);

  // ---- Persistence ------------------------------------------------------------
  const [saving, setSaving] = useState(false);
  const [problems, setProblems] = useState<string[]>([]);
  const [rebuilding, setRebuilding] = useState(false);
  const describePrompt = search.get("describe");
  const [describeOpen, setDescribeOpen] = useState(Boolean(describePrompt));
  const [tab, setTab] = useState<Tab>(() => {
    const section = search.get("section");
    return section === "artwork" || section === "used" ? section : "build";
  });
  const wide = useMediaQuery("(min-width: 1024px) and (min-height: 513px)");
  const savedId = location.state?.savedCollection as string | undefined;
  const origin = studioBackLink(search) ?? search.get("returnTo");
  const originParams = new URLSearchParams(origin?.split("?")[1]);
  const placementPage =
    (location.state?.placementPage as string | undefined) ??
    originParams.get("page") ??
    search.get("page") ??
    recommendationContext()?.page ??
    "home";
  const placementViewer =
    (location.state?.placementViewer as string | undefined) ??
    originParams.get("editing") ??
    search.get("editing") ??
    (origin || search.has("page") ? "" : String(recommendationContext()?.viewer ?? ""));
  const placementPosition =
    (location.state?.placementPosition as string | undefined) ??
    originParams.get("position") ??
    undefined;
  const [viewerOverride, setViewerOverride] = useState<string | null>(null);
  const viewerId = viewerOverride ?? placementViewer;
  const { viewers } = useViewers();
  const placementPages = useAsync(
    () => (savedId || (summary && placementPage !== "home") ? api.pages() : Promise.resolve([])),
    [savedId, summary, placementPage],
  );
  const destination = placementPages.data?.find(
    (page) => page.key === placementPage && pageFitsCollection(page, spec),
  );
  const placementKey = destination?.key ?? "home";
  const placementName = destination?.name ?? t("Home");
  const placementHref = (collectionId: string) => {
    const href = designerAddCollectionHref(placementKey, collectionId);
    const context = new URLSearchParams();
    if (viewerId) context.set("editing", viewerId);
    if (placementPosition && placementKey === placementPage)
      context.set("position", placementPosition);
    return context.size ? `${href}&${context}` : href;
  };
  const privatePlacement = Boolean(
    viewerId && location.state?.defaultPublished && spec.browseInApps && !browseChoice,
  );
  const placeSaved = async (collectionId: string, choosePage = false) => {
    if (saving) return;
    if (privatePlacement) {
      setSaving(true);
      try {
        await api.updateCollection(collectionId, { ...spec, browseInApps: false });
      } catch (error) {
        toast.error(t("Couldn't save"), { description: errorMessage(error) });
        return;
      } finally {
        setSaving(false);
      }
    }
    navigate(
      choosePage
        ? addToPageHref(collectionId, {
            viewer: viewerId,
            page: placementPage,
            position: placementPosition,
          })
        : placementHref(collectionId),
    );
  };
  const [pane, setPane] = useState<"edit" | "preview">("edit");

  const save = useCallback(
    async (addToPage = false) => {
      if (saving) return;
      const next =
        (addToPage || homeSlot) && viewerId && !id && !browseChoice
          ? { ...spec, browseInApps: false }
          : spec;
      const found = specProblems(next);
      setProblems(found);
      if (found.length) {
        toast.error(t("Not saved yet"), { description: found[0] });
        return;
      }
      setSaving(true);
      try {
        const saved = normalizeSpec(
          id ? await api.updateCollection(id, next) : await api.createCollection(next),
        );
        clearDraft(dKey);
        setRestored(null);
        setSavedLocallyAt(null);
        setUserEdited(false);
        setBaseline(saved);
        history.reset(saved);
        setHydration((prev) => ({
          rev: prev.rev + 1,
          key: JSON.stringify(previewableSpec(saved)),
        }));
        toast.success(t("Collection saved"));
        if (homeSlot && saved.id) {
          const back = new URLSearchParams(returnParams);
          back.set("add", `collection:${saved.id}`);
          navigate(`/recommendations?${back}`, { replace: true });
        } else if (addToPage && saved.id)
          navigate(
            summary
              ? placementHref(saved.id)
              : addToPageHref(saved.id, {
                  viewer: viewerId,
                  page: placementPage,
                  position: placementPosition,
                }),
            { replace: true },
          );
        else if (fromTemplates)
          navigate("/collections/templates", {
            replace: true,
            state: { ...location.state?.templateStart, addedCollection: saved },
          });
        else if (!id && saved.id) {
          const returnTo = search.get("returnTo");
          const backParams = new URLSearchParams(returnTo?.split("?")[1]);
          const hasAddReturn = backParams.has("add");
          backParams.delete("add");
          const back =
            hasAddReturn && returnTo?.startsWith("/recommendations?")
              ? `?${new URLSearchParams({ back: `/recommendations?${backParams}` })}`
              : "";
          navigate(`/collections/${encodeURIComponent(saved.id)}${back}`, {
            replace: true,
            state: {
              savedCollection: saved.id,
              described: summary,
              defaultPublished: saved.browseInApps && !browseChoice,
              placementPage,
              placementViewer: viewerId,
              placementPosition,
            },
          });
        }
        // "Edit collection" from a Recommendations row: back to that row.
        else if (studioBackLink(search)) navigate(studioBackLink(search)!);
        else if (saved.id)
          navigate(location.pathname + location.search, {
            replace: true,
            state: {
              savedCollection: saved.id,
              described: summary,
              placementPage,
              placementViewer: viewerId,
              placementPosition,
            },
          });
      } catch (e) {
        toast.error(t("Couldn't save"), { description: errorMessage(e) });
      } finally {
        setSaving(false);
      }
    },
    [
      summary,
      homeSlot,
      returnParams,
      spec,
      id,
      dKey,
      history,
      navigate,
      search,
      saving,
      browseChoice,
      placementPage,
      placementKey,
      viewerId,
      placementPosition,
      location.pathname,
      location.search,
      location.state,
      fromTemplates,
    ],
  );

  const rebuild = async () => {
    if (!id) return;
    setRebuilding(true);
    const progress = toast.loading(t("Rebuilding…"));
    try {
      const r = await api.rebuildCollection(id);
      setBaseline((b) => (b ? { ...b, itemCount: r.itemCount, lastBuiltAt: r.lastBuiltAt } : b));
      history.reset({ ...spec, itemCount: r.itemCount, lastBuiltAt: r.lastBuiltAt });
      toast.success(t("Rebuilt"), {
        id: progress,
        description: spec.updates
          ? collectionStatus(spec)
          : tn(r.itemCount, "{count} title.", "{count} titles."),
      });
    } catch (e) {
      toast.error(t("Rebuild failed"), { id: progress, description: errorMessage(e) });
    } finally {
      setRebuilding(false);
    }
  };

  const remove = async () => {
    if (!id) return;
    try {
      if (!(await confirmCollectionDeletion([spec]))) return;
      await api.deleteCollection(id);
      clearDraft(dKey);
      toast.success(t("Collection deleted"));
      navigate("/collections");
    } catch (e) {
      toast.error(t("Couldn't delete"), { description: errorMessage(e) });
    }
  };

  const resetBuiltIn = async () => {
    if (!id) return;
    try {
      const saved = await api.resetEtherCollection(id);
      clearDraft(dKey);
      source.setData(saved);
      toast.success(t("Ether’s default restored"));
    } catch (error) {
      toast.error(errorMessage(error));
    }
  };

  const duplicate = () =>
    navigate(newCollectionHref(), {
      state: {
        spec: {
          ...spec,
          id: undefined,
          addonSync: undefined,
          builtIn: false,
          name: t("{name} (copy)", { name: spec.name }),
          browseInApps: true,
        },
      },
    });

  const discardLocal = () => {
    if (!baseline) return;
    clearDraft(dKey);
    setProblems([]);
    setRestored(null);
    setSavedLocallyAt(null);
    setUserEdited(false);
    history.reset(baseline);
    setHydration((prev) => ({
      rev: prev.rev + 1,
      key: JSON.stringify(previewableSpec(baseline)),
    }));
  };

  // Keyboard: undo/redo outside text fields and save a new untouched draft.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const mod = e.metaKey || e.ctrlKey;
      if (!mod) return;
      const k = e.key.toLowerCase();
      if (
        k === "s" &&
        !dirty &&
        isNew &&
        !saving &&
        !document.querySelector('[aria-modal="true"]')
      ) {
        e.preventDefault();
        void save();
        return;
      }
      if (isTextTarget(e.target)) return;
      if (k === "z" && !e.shiftKey) {
        e.preventDefault();
        setUserEdited(true);
        history.undo();
      } else if ((k === "z" && e.shiftKey) || k === "y") {
        e.preventDefault();
        setUserEdited(true);
        history.redo();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [dirty, history, isNew, save, saving]);

  if (source.error) {
    return (
      <div className="app-scroll min-h-0 flex-1 overflow-y-auto p-6">
        <ErrorPanel error={source.error} onRetry={() => void source.reload()} />
      </div>
    );
  }
  if (!ready)
    return (
      <div className="grid flex-1 place-items-center">
        <Spinner size={22} label={t("Loading collection")} />
      </div>
    );

  const applyRules = (draft: CollectionSpec) => {
    setBuildChosen(true);
    setSummary(true);
    update({
      sources: draft.sources,
      rules: draft.rules,
      exclude: draft.exclude,
      match: draft.match,
      sort: draft.sort,
      sortDesc: draft.sortDesc,
      mediaType: draft.mediaType,
      contentScope: draft.contentScope ?? scopeForType(draft.mediaType),
      name: draft.name,
      description: spec.description || draft.description,
    });
  };
  const returnSaveLabel = fromTemplates
    ? homeSlot
      ? t("Save & back to Home Screens")
      : t("Save & back to Templates")
    : undefined;
  const showEdit = !summary && (wide || pane === "edit");
  const showPreview = wide || pane === "preview";

  return (
    <section
      aria-label={t("Collection Studio")}
      className="app-scroll flex min-h-0 flex-1 flex-col max-lg:overflow-y-auto [@media(max-height:32rem)]:overflow-y-auto"
    >
      <header className="shrink-0 border-b border-border bg-surface px-3 py-3 sm:px-6">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
          <span className="flex flex-wrap gap-1.5">
            {spec.updates ? (
              <span className="text-xs text-fg-muted">{collectionStatus(spec)}</span>
            ) : null}
          </span>
          <span className="ml-auto text-xs text-fg-subtle" aria-live="polite">
            {savedLocallyAt && dirty ? (
              <>
                <History size={11} className="mr-1 inline" />
                {t("Unsaved changes kept on this device · {when}", {
                  when: relativeTime(savedLocallyAt),
                })}
              </>
            ) : null}
          </span>
        </div>
        <div className="mt-2 flex flex-wrap items-center gap-2">
          <label className="min-w-0 flex-1 basis-full text-sm font-medium sm:min-w-64 sm:basis-0">
            {t("Name")}
            <Input
              value={spec.name}
              onChange={(e) => update({ name: e.currentTarget.value }, "name")}
              placeholder={t("Name your collection")}
              aria-label={t("Collection name")}
              className="mt-1 h-11 w-full text-xl font-semibold"
            />
          </label>
          <label className="min-w-0 flex-1 basis-full text-sm font-medium sm:basis-0">
            {t("Sort as")}
            <Input
              value={spec.sortTitle ?? ""}
              onChange={(e) => update({ sortTitle: e.currentTarget.value }, "sortTitle")}
              placeholder={spec.name}
              className="mt-1 h-11 w-full"
            />
          </label>
          <div className="flex flex-wrap items-center gap-1.5">
            {summary ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setPane("edit");
                  setTab("build");
                  setSummary(false);
                }}
              >
                {t("Fine-tune")}
              </Button>
            ) : (
              <>
                <Button
                  variant="ghost"
                  size="icon"
                  className="size-9"
                  onClick={() => {
                    setUserEdited(true);
                    history.undo();
                  }}
                  disabled={!history.canUndo}
                  aria-label={t("Undo")}
                  title={t("Undo (⌘Z)")}
                >
                  <Undo2 size={16} />
                </Button>
                <Button
                  variant="ghost"
                  size="icon"
                  className="size-9"
                  onClick={() => {
                    setUserEdited(true);
                    history.redo();
                  }}
                  disabled={!history.canRedo}
                  aria-label={t("Redo")}
                  title={t("Redo (⇧⌘Z)")}
                >
                  <Redo2 size={16} />
                </Button>
                {!choosingStart && !spec.watchOrder && (
                  <Button variant="ghost" size="sm" onClick={() => setDescribeOpen(true)}>
                    <Sparkles size={15} /> {t("Describe it")}
                  </Button>
                )}
                <ActionMenu
                  label={t("Collection actions")}
                  variant="outline"
                  size="icon"
                  className="size-9"
                  items={[
                    { key: "dup", label: t("Duplicate"), icon: Copy, onSelect: duplicate },
                    {
                      key: "rebuild",
                      label: t("Rebuild now"),
                      icon: RefreshCw,
                      onSelect: () => void rebuild(),
                      disabled: isNew || dirty || rebuilding,
                    },
                    {
                      key: "discard",
                      label: t("Discard unsaved changes"),
                      icon: Undo2,
                      onSelect: discardLocal,
                      disabled: !dirty,
                    },
                    { key: "sep", separator: true },
                    ...(spec.builtIn && id?.startsWith("ether-row-")
                      ? [
                          {
                            key: "reset-built-in",
                            icon: Undo2,
                            label: t("Reset to Ether’s default"),
                            onSelect: () => void resetBuiltIn(),
                          },
                        ]
                      : [
                          {
                            key: "delete",
                            label: t("Delete"),
                            icon: Trash2,
                            onSelect: () => void remove(),
                            danger: true,
                            disabled: isNew || spec.builtIn,
                          },
                        ]),
                  ]}
                />
              </>
            )}
            {isNew && !dirty ? (
              <Button size="sm" className="h-9" onClick={() => void save()} disabled={saving}>
                <Save size={15} /> {saving ? t("Saving…") : (returnSaveLabel ?? t("Save"))}
              </Button>
            ) : null}
            {summary && (!savedId || dirty) && (
              <Button
                variant="outline"
                size="sm"
                className="h-9"
                disabled={saving}
                onClick={() => void save(true)}
              >
                <Plus size={15} /> {t("Put on {page}", { page: placementName })}
              </Button>
            )}
          </div>
        </div>
        {usagePages.length > 1 && (
          <p className="mt-2 text-sm text-fg-muted">
            {t("Used on {pages}. Changes apply to all of them.", { pages })}
          </p>
        )}
      </header>
      {savedId === id && savedId && !dirty && (
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border bg-surface px-3 py-3 sm:px-6">
          <div className="flex flex-wrap items-center gap-2">
            <Button
              onClick={() => void placeSaved(savedId)}
              disabled={saving || (placementPage !== "home" && placementPages.loading)}
            >
              <Plus size={15} /> {t("Put on {page}", { page: placementName })}
            </Button>
            <div className="min-w-0 flex-1 sm:min-w-44 sm:flex-none">
              <SearchSelect
                value={viewerId || "everyone"}
                onChange={(value) => setViewerOverride(value === "everyone" ? "" : value)}
                ariaLabel={t("Who sees this row?")}
                options={[
                  { value: "everyone", label: t("Everyone") },
                  ...(viewers ?? []).map((viewer) => ({
                    value: String(viewer.id),
                    label: t("Just for {viewer}", { viewer: viewer.title || viewer.username }),
                  })),
                ]}
              />
            </div>
          </div>
          <Button disabled={saving} onClick={() => void placeSaved(savedId, true)}>
            {t("Choose another page")}
          </Button>
          {privatePlacement ? (
            <p className="w-full text-sm text-fg-muted">
              {t("This also turns off showing the collection in everyone’s Collections tab.")}
            </p>
          ) : null}
        </div>
      )}
      {choosingStart && tab === "build" && (
        <div className="mx-auto w-full max-w-3xl space-y-5 p-4 sm:px-6 sm:py-10">
          <ContentScopePicker spec={spec} onChange={update} />
          <div className="grid gap-3 sm:grid-cols-2">
            <Button
              variant="default"
              aria-labelledby="start-describe-label"
              aria-describedby="start-describe-description"
              className="h-auto min-h-16 flex-col gap-1 whitespace-normal py-3"
              onClick={() => setDescribeOpen(true)}
            >
              <span id="start-describe-label" className="flex items-center gap-2">
                <Sparkles size={17} /> {t("Describe it")}
              </span>
              <span id="start-describe-description" className="text-xs font-normal">
                {t("Tell Ether what you want to watch.")}
              </span>
            </Button>
            <Button
              variant="outline"
              aria-labelledby="start-template-label"
              aria-describedby="start-template-description"
              className="h-auto min-h-16 flex-col gap-1 whitespace-normal py-3"
              onClick={() => {
                if (dirty) saveDraft(dKey, spec, baseline?.updatedAt);
                navigate("/collections/templates", {
                  state: {
                    name: spec.name,
                    draftKey: dKey,
                    returnTo: search.get("returnTo"),
                    fromLibrary: originLibrary,
                    page: search.get("page") ?? undefined,
                    editing: search.get("editing") ?? undefined,
                    mediaType: spec.mediaType,
                  },
                });
              }}
            >
              <span id="start-template-label" className="flex items-center gap-2">
                <LayoutTemplate size={17} /> {t("Start from a template")}
              </span>
              <span id="start-template-description" className="text-xs font-normal">
                {t("Pick a ready-made list and make it your own.")}
              </span>
            </Button>
            <Button
              variant="outline"
              aria-labelledby="start-titles-label"
              aria-describedby="start-titles-description"
              className="h-auto min-h-16 flex-col gap-1 whitespace-normal py-3"
              onClick={() => {
                focusWork.current = "titles";
                setBuildChosen(true);
                update({ sources: [{ kind: "titles", keys: [] }], sort: "source", limit: 0 });
              }}
            >
              <span id="start-titles-label" className="flex items-center gap-2">
                <ListPlus size={17} /> {t("Hand-pick titles")}
              </span>
              <span id="start-titles-description" className="text-xs font-normal">
                {t("Search for and add each title yourself.")}
              </span>
            </Button>
            <Button
              variant="outline"
              aria-labelledby="start-rules-label"
              aria-describedby="start-rules-description"
              className="h-auto min-h-16 flex-col gap-1 whitespace-normal py-3"
              onClick={() => {
                focusWork.current = "rules";
                setBuildChosen(true);
              }}
            >
              <span id="start-rules-label" className="flex items-center gap-2">
                <PencilRuler size={17} /> {t("Build with rules")}
              </span>
              <span id="start-rules-description" className="text-xs font-normal">
                {t("Choose which titles to include or leave out.")}
              </span>
            </Button>
            <Button
              variant="outline"
              className="h-auto min-h-16 gap-2 py-3"
              onClick={() => {
                setBuildChosen(true);
                update({
                  watchOrder: true,
                  mediaType: "mixed",
                  contentScope: ["movie", "show"],
                  sources: [{ kind: "titles", keys: [] }],
                  sort: "source",
                  sortDesc: false,
                  limit: 0,
                });
              }}
            >
              <ListPlus size={17} /> {t("Watch order")}
            </Button>
          </div>
        </div>
      )}

      {restored || problems.length ? (
        <div className="shrink-0 space-y-2 border-b border-border bg-surface px-3 py-2 sm:px-6">
          {restored ? (
            <Alert variant="info">
              <AlertDescription className="flex flex-wrap items-center justify-between gap-2">
                <span>
                  {t("Restored unsaved changes from {when}.", {
                    when: relativeTime(restored.savedAt),
                  })}
                </span>
                <Button variant="ghost" size="sm" onClick={discardLocal}>
                  {t("Discard them")}
                </Button>
              </AlertDescription>
            </Alert>
          ) : null}
          {problems.length ? (
            <Alert variant="warning">
              <AlertTitle>{t("Before you save")}</AlertTitle>
              <AlertDescription>
                <ul className="list-disc pl-5">
                  {problems.map((p) => (
                    <li key={p}>{p}</li>
                  ))}
                </ul>
              </AlertDescription>
            </Alert>
          ) : null}
        </div>
      ) : null}

      {!spec.watchOrder && !summary && !wide && !choosingStart ? (
        <div className="shrink-0 border-b border-border bg-surface px-3 py-2">
          <Segmented
            ariaLabel={t("Show")}
            value={pane}
            onChange={setPane}
            className="w-full [&>button]:flex-1"
            options={[
              { value: "edit", label: t("Edit"), icon: <PencilRuler size={14} /> },
              {
                value: "preview",
                label: t("Preview"),
                icon: <Eye size={14} />,
              },
            ]}
          />
        </div>
      ) : null}

      <div className="flex min-h-0 flex-1 max-lg:flex-none [@media(max-height:32rem)]:flex-none">
        {(spec.watchOrder || showEdit) && (!choosingStart || tab !== "build") ? (
          <aside
            className={cn(
              "app-scroll bg-surface lg:min-h-0 lg:overflow-y-auto [@media(max-height:32rem)]:overflow-visible",
              wide && !spec.watchOrder ? "w-1/3 shrink-0 border-r border-border" : "w-full",
            )}
            aria-label={t("Collection editor")}
          >
            <div className="z-10 border-b border-border bg-surface px-3 sm:px-5 lg:sticky lg:top-0 [@media(max-height:32rem)]:static">
              <SubtabNav
                ariaLabel={t("Editor sections")}
                active={tab}
                onSelect={(k) => setTab(k as Tab)}
                tabs={[
                  { key: "build", label: t("What’s in it") },
                  { key: "artwork", label: t("Look") },
                  { key: "used", label: t("Where it shows") },
                ]}
              />
              {tab === "build" && !choosingStart && !spec.watchOrder && (
                <nav
                  aria-label={t("Jump to a section")}
                  className="flex flex-wrap gap-x-3 gap-y-1 py-2 text-xs font-medium"
                >
                  {(
                    [
                      ["sources-section", t("Sources")],
                      ["rules-section", t("Rules")],
                      ["sort-section", t("Sort and limit")],
                    ] as const
                  ).map(([target, label]) => (
                    <button
                      key={target}
                      type="button"
                      className="text-primary hover:underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                      onClick={() =>
                        document.getElementById(target)?.scrollIntoView({ block: "start" })
                      }
                    >
                      {label}
                    </button>
                  ))}
                </nav>
              )}
            </div>
            <div className="min-w-0 p-3 sm:p-5">
              {tab === "build" && spec.watchOrder ? (
                <WatchOrderEditor
                  keys={spec.sources[0]?.kind === "titles" ? (spec.sources[0].keys ?? []) : []}
                  onChange={(keys) => update({ sources: [{ kind: "titles", keys }] })}
                />
              ) : tab === "build" && !choosingStart ? (
                <div className="space-y-6">
                  <BuildPanel
                    spec={spec}
                    update={update}
                    region={region}
                    kidContext={["G", "PG"].includes(
                      canonicalRating(
                        viewers?.find((viewer) => String(viewer.id) === viewerId)?.ageLimit ?? "",
                      ),
                    )}
                    defaultPickedOrder={
                      isNew &&
                      !sortChosen &&
                      spec.sort === blankSpec().sort &&
                      !templateId &&
                      !incoming
                    }
                    onChooseSort={() => setSortChosen(true)}
                    popularityRange={previewCurrent ? preview?.popularityRange : undefined}
                    previewTotal={preview?.matchedTotal ?? preview?.total}
                    previewCurrent={previewCurrent && !previewError}
                  />
                  <SchedulePanel spec={spec} update={update} />
                </div>
              ) : null}
              {tab === "artwork" ? (
                <ArtworkPanel spec={spec} update={update} preview={preview?.items ?? []} />
              ) : null}
              {tab === "used" ? (
                <UsedOnPanel
                  spec={spec}
                  update={update}
                  usage={usage}
                  originUse={originUse}
                  action={
                    !spec.id ? (
                      <Button disabled={saving} onClick={() => void save(true)}>
                        <Plus size={15} /> {t("Save and add to a page…")}
                      </Button>
                    ) : undefined
                  }
                />
              ) : null}
            </div>
          </aside>
        ) : null}

        {summary ? (
          <section
            className="app-scroll min-w-0 flex-1 bg-bg-subtle lg:min-h-0 lg:overflow-y-auto [@media(max-height:32rem)]:overflow-visible"
            aria-label={t("Preview")}
          >
            <div className="mx-auto max-w-6xl space-y-5 p-4 sm:p-6">
              <DescribeSummary spec={spec} locale={locale} />
              {acclaimPreviewNote}
              {previewCurrent && previewError ? (
                <ErrorPanel
                  error={collectionPreviewError(previewError)}
                  onRetry={() => setPreviewNonce((n) => n + 1)}
                />
              ) : previewLoading ? (
                <PosterSkeletons count={6} />
              ) : preview?.items.length ? (
                <Shelf
                  items={preview.items}
                  ariaLabel={t("Collection posters")}
                  onSelect={setSelectedItem}
                />
              ) : !preview?.warnings?.length ? (
                <EmptyState
                  icon={<SearchX />}
                  title={t("No titles match")}
                  description={acclaimEmptyReason}
                />
              ) : null}
              {previewCurrent &&
                !previewError &&
                preview?.warnings?.map((warning) => (
                  <Alert key={warning} variant="warning">
                    <AlertDescription>{t(warning)}</AlertDescription>
                  </Alert>
                ))}
            </div>
          </section>
        ) : !spec.watchOrder && showPreview && (!choosingStart || tab !== "build") ? (
          <section
            className="app-scroll min-w-0 flex-1 bg-bg-subtle lg:min-h-0 lg:overflow-y-auto [@media(max-height:32rem)]:overflow-visible"
            aria-label={t("Live preview")}
          >
            <div className="mx-auto max-w-6xl space-y-5 p-4 sm:p-6">
              <div className="flex flex-wrap items-start gap-4 rounded-xl border border-border bg-surface p-4">
                {!dirty && spec.id ? (
                  <Artwork
                    src={api.artworkUrl(
                      spec.id,
                      300,
                      [spec.updatedAt, spec.lastBuiltAt].filter(Boolean).join("-"),
                    )}
                    alt={t("{name} collection poster", { name: spec.name })}
                    title={spec.name}
                    className="aspect-[2/3] w-20 shrink-0 rounded-md sm:w-24"
                  />
                ) : (
                  <ArtworkPreview
                    spec={spec}
                    items={emptyPicked ? [] : (preview?.items ?? [])}
                    size="sm"
                    className="w-20 shrink-0 sm:w-24"
                  />
                )}
                <div className="min-w-0 flex-1">
                  <p className="text-xs font-medium uppercase tracking-wider text-fg-subtle">
                    {t("How it appears")}
                  </p>
                  <p className="mt-1 truncate text-lg font-semibold text-fg">
                    {spec.name.trim() || t("Untitled collection")}
                  </p>
                  {spec.description ? (
                    <p className="line-clamp-2 text-sm text-fg-muted">{spec.description}</p>
                  ) : null}
                  <div className="mt-2 flex flex-wrap gap-1.5">
                    {spec.browseInApps ? (
                      <Badge variant="default">{t("Show in Collections")}</Badge>
                    ) : null}
                    {spec.id || originUse ? (
                      <Badge variant="secondary">
                        {(!usage.data?.length && !originUse && automaticUseLabel(usage.pickedOn)) ||
                          t("Used on: {pages}", {
                            pages: usedOnSummary(usage.data, originUse, usage.pickedOn),
                          })}
                      </Badge>
                    ) : null}
                    <Badge variant="secondary">{refreshBadge(spec.refresh)}</Badge>
                    {spec.rotate ? (
                      <Badge variant="info">
                        {spec.rotate.every === "weekly"
                          ? t("Rotates {size} weekly", { size: spec.rotate.size })
                          : t("Rotates {size} daily", { size: spec.rotate.size })}
                      </Badge>
                    ) : null}
                  </div>
                </div>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-2">
                <h2 className="flex items-center gap-2 text-sm font-semibold text-fg">
                  {t("Preview")}
                </h2>
                <span
                  className="text-xs text-fg-muted"
                  role="status"
                  title={
                    previewCurrent && preview && !hidePreview && !previewError
                      ? previewCountHelp()
                      : undefined
                  }
                >
                  {!hidePreview &&
                    (previewLoading
                      ? t("Updating preview")
                      : previewCurrent && preview && !previewError && previewCount(preview))}
                </span>
              </div>
              {missingPerson && !incompleteSource && (
                <Alert variant="info">
                  <AlertDescription>{t("Pick a person")}</AlertDescription>
                </Alert>
              )}
              {!hidePreview && acclaimPreviewNote}
              {!hidePreview &&
                previewCurrent &&
                !previewError &&
                preview?.warnings?.map((w) => (
                  <Alert key={w} variant="warning">
                    <AlertDescription>{t(w)}</AlertDescription>
                  </Alert>
                ))}
              {emptyPicked ? (
                <EmptyState icon={<SearchX />} title={t("Add titles to see them here")} />
              ) : incompleteSource ? (
                <EmptyState
                  icon={<SearchX />}
                  title={
                    missingPerson
                      ? t("Pick a person")
                      : t("Finish or remove the incomplete source.")
                  }
                />
              ) : previewCurrent && previewError ? (
                <ErrorPanel
                  error={collectionPreviewError(previewError)}
                  onRetry={() => setPreviewNonce((n) => n + 1)}
                />
              ) : !preview ? (
                <PosterSkeletons count={18} />
              ) : preview.items.length === 0 && !previewLoading ? (
                preview.warnings?.length ? null : (
                  <EmptyState
                    icon={<SearchX />}
                    title={t("No titles match")}
                    description={
                      acclaimEmptyReason ??
                      t("Loosen a rule, switch “all” to “any”, or add another source.")
                    }
                  />
                )
              ) : (
                <div
                  className={cn("relative transition-opacity", previewLoading && "opacity-35")}
                  aria-hidden={previewLoading || undefined}
                >
                  <PosterGrid
                    items={preview.items}
                    onSelect={setSelectedItem}
                    caption={(item) => previewScores(item, spec)}
                  />
                </div>
              )}
            </div>
          </section>
        ) : null}
      </div>

      <SaveBar
        dirty={dirty}
        saving={saving}
        onSave={save}
        onDiscard={discardLocal}
        saveLabel={returnSaveLabel}
        reserveSpace
      />
      {selectedItem ? (
        <CollectionItemDrawer
          key={selectedItem.key}
          item={selectedItem}
          onClose={() => setSelectedItem(null)}
          onLibraryChange={() => setPreviewNonce((nonce) => nonce + 1)}
        />
      ) : null}
      <DescribeDialog
        open={describeOpen}
        nameField={{ value: spec.name, onChange: (name) => update({ name }, "name") }}
        initialMedia={
          spec.mediaType.startsWith("plugin:")
            ? "mixed"
            : (spec.mediaType as "movie" | "show" | "mixed")
        }
        initialScope={spec.contentScope}
        initialPrompt={describePrompt ?? undefined}
        onClose={() => {
          setDescribeOpen(false);
          if (describePrompt) {
            const next = new URLSearchParams(search);
            next.delete("describe");
            setSearch(next, { replace: true, state: location.state });
          }
        }}
        prepareSave={(draft) => ({ ...draft, browseInApps: browseByDefault })}
        onSaved={(saved) => {
          if ((homeSlot || describePrompt) && origin?.startsWith("/recommendations?")) {
            const query = new URLSearchParams(origin.split("?")[1]);
            query.set("add", `collection:${saved.id}`);
            clearDraft(dKey);
            navigate(`/recommendations?${query}`, { replace: true });
            return;
          }
          if (isNew) clearDraft(dKey);
          navigate(`/collections/${encodeURIComponent(saved.id!)}`, {
            replace: isNew,
            state: {
              savedCollection: saved.id,
              described: true,
              placementPage,
              placementViewer: viewerId,
              placementPosition,
            },
          });
        }}
        secondary={
          isNew ? undefined : { label: t("Replace rules in this collection"), onApply: applyRules }
        }
      />
    </section>
  );
}

function DescribeSummary({ spec, locale }: { spec: CollectionSpec; locale: string }) {
  const list = (rules: CollectionSpec["rules"], type: "conjunction" | "disjunction") =>
    new Intl.ListFormat(locale, { type }).format(rules.map((rule) => describeRule(rule, true)));
  const rules = spec.rules.filter(isRuleComplete);
  const exclusions = spec.exclude.filter(isRuleComplete);
  const required = exclusions
    .filter((rule) => rule.op === "notIn" || rule.op === "isNot")
    .map((rule) => ({ ...rule, op: rule.op === "notIn" ? ("in" as const) : ("is" as const) }));
  const blocked = exclusions.filter((rule) => rule.op !== "notIn" && rule.op !== "isNot");
  const any = spec.match === "any";
  return (
    <div className="space-y-2 rounded-xl border border-border bg-surface p-4 text-sm text-fg">
      {!rules.length && !exclusions.length && spec.description ? <p>{spec.description}</p> : null}
      {rules.length ? (
        <p>
          {t("Keep titles when {rules}.", {
            rules: list(rules, any ? "disjunction" : "conjunction"),
          })}
        </p>
      ) : null}
      {required.length ? (
        <p>{t("Keep titles when {rules}.", { rules: list(required, "conjunction") })}</p>
      ) : null}
      {blocked.length ? (
        <p>{t("Leave titles out when {rules}.", { rules: list(blocked, "disjunction") })}</p>
      ) : null}
      {excludesUnrated(spec) ? (
        <p className="text-fg-muted">{t("Unrated titles are left out")}</p>
      ) : null}
    </div>
  );
}
