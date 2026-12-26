import { Button, Input, Select } from "@braedonsaunders/appkit-ui";
import { ListFilter, Plus, Sparkles, Undo2, X } from "lucide-react";
import { useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { t } from "../../../i18n";
import { CatalogSearch } from "./CatalogSearch";
import { CatalogToolbarTooltip } from "./CatalogToolbarTooltip";
import { useCatalogToolbarFit } from "./useCatalogToolbarFit";
import { catalogValueLabel } from "./catalogValueLabel";
import { api, apiFetch } from "../../../lib/api";
import { useAsync, useDebouncedValue } from "../../../lib/hooks";
import { useUrlSearchDraft } from "../../../lib/useUrlSearchDraft";
import type { NavigateOptions } from "react-router-dom";
import { compileQuery, emptyQuery, readQuery, type Chip, type QueryState } from "./catalogQuery";

type Field = {
  key: string;
  label: string;
  category: string;
  kind?: "number" | "date" | "person";
  values?: string[];
  facet?: "genre" | "language" | "country" | "contentRating" | "studio" | "decade" | "tag";
};
const fields = (): Field[] => [
  {
    key: "gate",
    label: t("New-release gate"),
    category: t("Availability"),
    values: ["admitted", "held", "unknown"],
  },
  {
    key: "playable",
    label: t("Playable now"),
    category: t("Availability"),
    values: ["yes", "unknown"],
  },
  {
    key: "cached",
    label: t("Cached on debrid"),
    category: t("Availability"),
    values: ["yes", "unknown"],
  },
  {
    key: "quality",
    label: t("Quality"),
    category: t("Availability"),
    values: ["4k", "hdr", "dv", "atmos"],
  },
  { key: "title", label: t("Title"), category: t("Essentials") },
  { key: "type", label: t("Type"), category: t("Essentials"), values: ["movie", "show"] },
  { key: "tag", label: t("Tags"), category: t("People & stories"), facet: "tag" },
  {
    key: "anime",
    label: t("Anime keyword"),
    category: t("Origin & classification"),
    values: ["true"],
  },
  { key: "kids", label: t("Kids genre"), category: t("Origin & classification"), values: ["true"] },
  { key: "genre", label: t("Genre"), category: t("Essentials"), facet: "genre" },
  { key: "decade", label: t("Decade"), category: t("Essentials"), facet: "decade", kind: "number" },
  { key: "year", label: t("Year"), category: t("Dates"), kind: "number" },
  { key: "dateAdded", label: t("Date added"), category: t("Dates"), kind: "date" },
  { key: "released", label: t("Release / air date"), category: t("Dates"), kind: "date" },
  { key: "rating", label: t("TMDB rating"), category: t("Ratings & runtime"), kind: "number" },
  { key: "votes", label: t("TMDB votes"), category: t("Ratings & runtime"), kind: "number" },
  { key: "popularity", label: t("Popularity"), category: t("Ratings & runtime"), kind: "number" },
  {
    key: "runtime",
    label: t("Runtime (minutes)"),
    category: t("Ratings & runtime"),
    kind: "number",
  },
  {
    key: "language",
    label: t("Original language"),
    category: t("Origin & classification"),
    facet: "language",
  },
  { key: "country", label: t("Country"), category: t("Origin & classification"), facet: "country" },
  {
    key: "certification",
    label: t("Certification"),
    category: t("Origin & classification"),
    facet: "contentRating",
  },
  { key: "studio", label: t("Studio / network"), category: t("People & stories"), facet: "studio" },
  { key: "keyword", label: t("Keyword"), category: t("People & stories") },
  { key: "cast", label: t("Actor"), category: t("People & stories"), kind: "person" },
  { key: "director", label: t("Director"), category: t("People & stories"), kind: "person" },
  { key: "writer", label: t("Writer"), category: t("People & stories"), kind: "person" },
  { key: "composer", label: t("Composer"), category: t("People & stories"), kind: "person" },
  {
    key: "collection",
    label: t("Collection / franchise"),
    category: t("People & stories"),
    kind: "number",
  },
  {
    key: "watched",
    label: t("Watch status"),
    category: t("Viewer activity"),
    values: ["unwatched", "watched"],
  },
  { key: "rated", label: t("Rated"), category: t("Viewer activity"), values: ["true", "false"] },
  {
    key: "watchlist",
    label: t("On watchlist"),
    category: t("Viewer activity"),
    values: ["true", "false"],
  },
  { key: "etherAdded", label: t("Added to Ether"), category: t("Dates"), kind: "date" },
  {
    key: "progress",
    label: t("In progress"),
    category: t("Viewer activity"),
    values: ["true", "false"],
  },
  {
    key: "status",
    label: t("Show status"),
    category: t("Essentials"),
    values: ["Returning Series", "Ended", "Canceled", "In Production"],
  },
  { key: "seasons", label: t("Seasons"), category: t("Ratings & runtime"), kind: "number" },
  { key: "episodes", label: t("Episodes"), category: t("Ratings & runtime"), kind: "number" },
];
export function CatalogFilterBar({
  unified = false,
  compactMobile = false,
  adaptiveToolbar = false,
  hideFilterButton = false,
  pickerOpen,
  onPickerOpenChange,
  params,
  onChange,
  viewers,
  collection = false,
  leading,
  actions,
  aiEnabled = false,
  aiBusy = false,
  onAISearch,
}: {
  params: URLSearchParams;
  onChange: (params: URLSearchParams, options?: NavigateOptions) => void;
  viewers: { id: number; title?: string; username?: string }[];
  collection?: boolean;
  leading?: ReactNode;
  actions?: ReactNode;
  unified?: boolean;
  compactMobile?: boolean;
  adaptiveToolbar?: boolean;
  hideFilterButton?: boolean;
  pickerOpen?: boolean;
  onPickerOpenChange?: (open: boolean) => void;
  aiEnabled?: boolean;
  aiBusy?: boolean;
  onAISearch?: (query: string) => void;
}) {
  const toolbar = useCatalogToolbarFit(adaptiveToolbar);
  const latestParams = useRef(params);
  useLayoutEffect(() => {
    latestParams.current = params;
  }, [params]);
  const publish = (next: URLSearchParams, options?: NavigateOptions) => {
    latestParams.current = next;
    onChange(next, options);
  };
  const urlQuery = params.get("q") ?? "";
  const [query, setQuery] = useUrlSearchDraft(urlQuery, (text, options) => {
    const next = new URLSearchParams(latestParams.current);
    next.delete("page");
    if (text) next.set("q", text);
    else next.delete("q");
    publish(next, options);
  });
  const raw = params.get("filters");
  const state = readQuery(raw);
  const [undo, setUndo] = useState<string | null>(null);
  const [internalPicker, setInternalPicker] = useState(false);
  const picker = pickerOpen ?? internalPicker;
  const setPicker = (next: boolean) => {
    if (onPickerOpenChange) onPickerOpenChange(next);
    else setInternalPicker(next);
  };
  const [pickerSearch, setPickerSearch] = useState("");
  const [editing, setEditing] = useState<number | null>(null);
  const [draft, setDraft] = useState<Chip>({ field: "genre", op: "is", value: "" });
  const definitions = fields();
  const field = definitions.find((f) => f.key === draft.field)!;
  const search = useDebouncedValue(draft.label || draft.value, 250);
  const suggestions = useAsync(
    async (signal) => {
      if (editing === null) return [];
      if (field.kind === "person")
        return search.length >= 2
          ? (await api.lookup("person", search, undefined, signal)).map((v) => ({
              key: String(v.id),
              title: v.name,
            }))
          : [];
      if (field.key === "keyword")
        return search.length >= 2
          ? (await api.lookup("keyword", search, undefined, signal)).map((v) => ({
              key: String(v.id),
              title: v.name,
            }))
          : [];
      if (field.key === "collection")
        return search.length >= 2
          ? (await api.lookup("collection", search, undefined, signal)).map((v) => ({
              key: String(v.id),
              title: v.name,
            }))
          : [];
      if (field.facet) {
        const p = new URLSearchParams({
          type: params.get("type") || "",
          facet: field.facet,
          deferred: "1",
        });
        for (let attempt = 0; attempt < 20; attempt++) {
          const response = await apiFetch<{
            values: { key: string; title: string; count?: number }[];
            pending: boolean;
          }>(`/catalog/facets?${p}`, { method: "POST", signal });
          if (!response.pending) return response.values || [];
          await new Promise<void>((resolve, reject) => {
            const stop = () => {
              clearTimeout(timer);
              reject(new DOMException("Aborted", "AbortError"));
            };
            const timer = setTimeout(() => {
              signal?.removeEventListener("abort", stop);
              resolve();
            }, 500);
            signal?.addEventListener("abort", stop, { once: true });
          });
        }
        return [];
      }
      return [];
    },
    [
      editing,
      field.key,
      field.kind === "person" || ["keyword", "collection"].includes(field.key) ? search : "",
      params.get("type"),
    ],
  );
  function commit(update: QueryState | ((current: QueryState) => QueryState)) {
    const current = readQuery(latestParams.current.get("filters"));
    const next = typeof update === "function" ? update(current) : update;
    setUndo(latestParams.current.toString());
    const p = new URLSearchParams(latestParams.current);
    if (next.chips.length) p.set("filters", JSON.stringify(next));
    else p.delete("filters");
    p.delete("page");
    publish(p);
  }
  function edit(index: number, chip?: Chip) {
    setEditing(index);
    setDraft(chip || { field: "genre", op: "is", value: "" });
    setPicker(false);
  }
  function add() {
    if (!draft.value.trim()) return;
    commit((current) => {
      const chips = [...current.chips];
      chips[editing ?? chips.length] = { ...draft, value: draft.value.trim() };
      return { ...current, chips };
    });
    setEditing(null);
  }
  const valid =
    Boolean(draft.value.trim()) &&
    (!(field.kind === "number") ||
      (Number.isFinite(Number(draft.value)) && Number(draft.value) >= 0));
  const legacy = ["genre", "decade", "waiting"].filter((k) => params.get(k));
  const hasActivity = state.chips.some((c) =>
    ["watched", "progress", "rated", "watchlist"].includes(c.field),
  );
  return (
    <section
      className={
        unified
          ? `catalog-query catalog-query-unified${compactMobile ? " catalog-query-compact" : ""}`
          : "catalog-query"
      }
      aria-label={t("Catalog filters")}
      onKeyDown={(e) => {
        if (e.key === "Escape") {
          setEditing(null);
          setPicker(false);
        }
      }}
    >
      <div
        ref={toolbar}
        className={`catalog-query-search${adaptiveToolbar ? " catalog-list-toolbar" : ""}`}
      >
        {leading}
        <CatalogSearch
          label={t("Find a title")}
          placeholder={
            aiEnabled
              ? unified
                ? t("Search")
                : t("Search titles or describe what you want…")
              : t("Search catalog…")
          }
          value={query}
          onChange={setQuery}
          onClear={() => {
            const previous = new URLSearchParams(latestParams.current);
            previous.set("q", query);
            setUndo(previous.toString());
            setQuery("");
          }}
          onSubmit={
            aiEnabled
              ? () => {
                  if (query.trim()) onAISearch?.(query);
                }
              : undefined
          }
          action={
            aiEnabled ? (
              <CatalogToolbarTooltip label={t("Search with AI")}>
                <Button
                  size="icon"
                  type="button"
                  variant="ghost"
                  className="catalog-search-action catalog-ai-search-action"
                  aria-label={t("Search with AI")}
                  disabled={aiBusy || !query.trim()}
                  onClick={() => onAISearch?.(query)}
                >
                  <Sparkles size={15} className={aiBusy ? "animate-pulse" : ""} aria-hidden />
                </Button>
              </CatalogToolbarTooltip>
            ) : null
          }
        />
        <div className="catalog-query-controls">
          {!collection && !hideFilterButton ? (
            <CatalogToolbarTooltip label={t("Filter")} className="catalog-narrow-tooltip">
              <Button
                size="sm"
                variant="outline"
                className="catalog-list-action catalog-narrow-action"
                onClick={() => {
                  setPicker(!picker);
                  setEditing(null);
                }}
                aria-label={t("Filter")}
                aria-expanded={picker}
              >
                <Plus size={14} aria-hidden />
                <ListFilter size={14} className="catalog-narrow-icon" aria-hidden />
                <span>{t("Filter")}</span>
              </Button>
            </CatalogToolbarTooltip>
          ) : null}
          {actions ? <div className="catalog-header-actions">{actions}</div> : null}
        </div>
      </div>
      {state.chips.length || legacy.length || undo !== null ? (
        <div className="catalog-query-chips">
          {state.chips.length > 1 ? (
            <Select
              sheetTitle={t("Match filters")}
              className="w-auto max-w-full"
              aria-label={t("Match filters")}
              value={state.mode}
              onChange={(e) =>
                commit((current) => ({ ...current, mode: e.target.value as "and" | "or" }))
              }
            >
              <option value="and">{t("Match all")}</option>
              <option value="or">{t("Match any")}</option>
            </Select>
          ) : null}
          {state.chips.some((c) => c.group) ? (
            <Select
              sheetTitle={t("Match within groups")}
              className="w-auto max-w-full"
              aria-label={t("Match within groups")}
              value={state.groupMode || "and"}
              onChange={(e) =>
                commit((current) => ({ ...current, groupMode: e.target.value as "and" | "or" }))
              }
            >
              <option value="and">{t("All in each group")}</option>
              <option value="or">{t("Any in each group")}</option>
            </Select>
          ) : null}
          {state.chips.map((chip, index) => (
            <div className="catalog-query-chip" key={index}>
              <button
                onClick={() => edit(index, chip)}
                aria-label={t("Edit {filter} filter", {
                  filter: definitions.find((f) => f.key === chip.field)?.label || chip.field,
                })}
              >
                {chip.group ? (
                  <span className="catalog-query-group">
                    {t("Group")} {chip.group}
                  </span>
                ) : null}
                <span>{definitions.find((f) => f.key === chip.field)?.label || chip.field}</span>
                <span className="catalog-query-op">
                  {chip.op === "min" ? "≥" : chip.op === "max" ? "≤" : "="}
                </span>
                <strong>{catalogValueLabel(chip.field, chip.label || chip.value)}</strong>
              </button>
              <button
                aria-label={t("Remove {filter} filter", {
                  filter: catalogValueLabel(chip.field, chip.label || chip.value),
                })}
                onClick={() =>
                  commit((current) => ({
                    ...current,
                    chips: current.chips.filter((_, i) => i !== index),
                  }))
                }
              >
                <X size={13} />
              </button>
            </div>
          ))}
          {legacy.map((key) => (
            <button
              key={key}
              aria-label={t("Remove {filter} filter", {
                filter: key === "waiting" ? t("Waiting for a release") : params.get(key) || "",
              })}
              className="catalog-query-chip"
              onClick={() => {
                setUndo(latestParams.current.toString());
                const p = new URLSearchParams(latestParams.current);
                p.delete(key);
                p.delete("page");
                publish(p);
              }}
            >
              {key === "waiting" ? t("Waiting for a release") : params.get(key)}
              <X size={13} />
            </button>
          ))}
          {state.chips.length || legacy.length ? (
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                setUndo(latestParams.current.toString());
                const p = new URLSearchParams(latestParams.current);
                ["filters", "q", "genre", "decade", "waiting", "page"].forEach((k) => p.delete(k));
                publish(p);
              }}
            >
              {t("Clear filters")}
            </Button>
          ) : null}
          {undo !== null ? (
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                publish(new URLSearchParams(undo));
                setUndo(null);
              }}
            >
              <Undo2 size={13} />
              {t("Undo")}
            </Button>
          ) : null}
        </div>
      ) : null}
      {picker ? (
        <div className="catalog-filter-picker">
          <Input
            autoFocus
            aria-label={t("Find a filter")}
            placeholder={t("Find a filter")}
            value={pickerSearch}
            onChange={(e) => setPickerSearch(e.target.value)}
          />
          <div className="catalog-filter-categories">
            {[...new Set(definitions.map((f) => f.category))].map((category) => (
              <section key={category}>
                <h4>{category}</h4>
                {definitions
                  .filter(
                    (f) =>
                      f.category === category &&
                      f.label.toLowerCase().includes(pickerSearch.toLowerCase()),
                  )
                  .map((f) => (
                    <button
                      key={f.key}
                      onClick={() =>
                        edit(state.chips.length, {
                          field: f.key,
                          op: "is",
                          value: f.values?.[0] || "",
                        })
                      }
                    >
                      {f.label}
                      <Plus size={12} />
                    </button>
                  ))}
              </section>
            ))}
          </div>
        </div>
      ) : null}
      {editing !== null ? (
        <form
          className="catalog-chip-editor"
          onSubmit={(e) => {
            e.preventDefault();
            if (valid) add();
          }}
        >
          <label>
            {t("Field")}
            <Select
              sheetTitle={t("Field")}
              aria-label={t("Field")}
              value={draft.field}
              onChange={(e) =>
                setDraft({ ...draft, field: e.target.value, value: "", label: undefined })
              }
            >
              {definitions.map((f) => (
                <option key={f.key} value={f.key}>
                  {f.label}
                </option>
              ))}
            </Select>
          </label>
          <label>
            {t("Operator")}
            <Select
              sheetTitle={t("Operator")}
              aria-label={t("Operator")}
              value={draft.op}
              onChange={(e) => setDraft({ ...draft, op: e.target.value })}
            >
              <option value="is">{t("is")}</option>
              {field.kind === "number" || field.kind === "date" ? (
                <>
                  <option value="min">{t("at least / after")}</option>
                  <option value="max">{t("at most / before")}</option>
                </>
              ) : null}
            </Select>
          </label>
          <label className="catalog-chip-value">
            {t("Value")}
            {field.values ? (
              <Select
                sheetTitle={t("Value")}
                aria-label={t("Value")}
                value={draft.value}
                onChange={(e) => setDraft({ ...draft, value: e.target.value })}
              >
                {field.values.map((v) => (
                  <option key={v} value={v}>
                    {catalogValueLabel(field.key, v)}
                  </option>
                ))}
              </Select>
            ) : (
              <Input
                autoFocus
                type={
                  field.kind === "date"
                    ? "date"
                    : field.kind === "number" && field.key !== "collection"
                      ? "number"
                      : "text"
                }
                min={0}
                step="any"
                value={draft.label || draft.value}
                onChange={(e) => setDraft({ ...draft, value: e.target.value, label: undefined })}
              />
            )}
          </label>
          <label>
            {t("Group")}
            <Select
              sheetTitle={t("Group")}
              aria-label={t("Group")}
              value={draft.group || 0}
              onChange={(e) => setDraft({ ...draft, group: Number(e.target.value) })}
            >
              {[0, 1, 2, 3].map((n) => (
                <option key={n} value={n}>
                  {n || t("Default")}
                </option>
              ))}
            </Select>
          </label>
          <Button size="sm" disabled={!valid}>
            {t("Apply")}
          </Button>
          <Button size="sm" variant="ghost" type="button" onClick={() => setEditing(null)}>
            {t("Cancel")}
          </Button>
          {suggestions.data?.length ? (
            <div className="catalog-value-suggestions">
              {suggestions.data
                .filter((item) => item.title.toLowerCase().includes(search.toLowerCase()))
                .slice(0, 16)
                .map((item, index) => {
                  const value = String(item.key);
                  return (
                    <button
                      type="button"
                      key={index}
                      onClick={() =>
                        setDraft({
                          ...draft,
                          value:
                            field.facet || field.kind === "person" || field.key === "collection"
                              ? value
                              : item.title,
                          label: item.title,
                        })
                      }
                    >
                      {item.title}
                      {"count" in item ? <small>{String(item.count)}</small> : null}
                    </button>
                  );
                })}
            </div>
          ) : null}
        </form>
      ) : null}
      {hasActivity ? (
        <label className="catalog-viewer-filter">
          {t("Viewer")}
          <Select
            sheetTitle={t("Viewer")}
            className="w-auto max-w-full"
            aria-label={t("Viewer")}
            value={params.get("viewer") || ""}
            onChange={(e) => {
              const p = new URLSearchParams(latestParams.current);
              p.set("viewer", e.target.value);
              p.delete("page");
              publish(p);
            }}
          >
            <option value="">{t("Choose a viewer")}</option>
            {viewers.map((v) => (
              <option key={v.id} value={v.id}>
                {v.title || v.username}
              </option>
            ))}
          </Select>
        </label>
      ) : null}
    </section>
  );
}
export { compileQuery, readQuery, emptyQuery };
