import { RemovedTitlesDrawer } from "./RemovedTitlesDrawer";
import { ContentScopePicker, scopeForType } from "./ContentScope";
import {
  Button,
  Input,
  SearchSelect,
  Textarea,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { ArrowDownWideNarrow, ArrowUpNarrowWide, Filter, FilterX, ListPlus } from "lucide-react";
import { useState } from "react";
import { ActionMenu } from "../../components/ActionMenu";
import { SectionHeading } from "../../components/feedback";
import { ChipGroup, Field, NumberInput, Segmented } from "../../components/fields";
import { useAsync } from "../../lib/hooks";
import { metadataSources } from "../../lib/metadataSources";
import type { CollectionSpec, Rule, RuleField, Source } from "../../lib/contract";
import { t, tn, tx } from "../../i18n";
import { isPluginDescriptor, textOf, useRegistry } from "../../lib/extend";
import {
  FIELDS,
  fieldMeta,
  paramField,
  paramOptions,
  SORTS,
  newRule,
  putRule,
  newSourceFromDescriptor,
  sourceDescriptor,
  type CollectionSourceMeta,
  type SourceDescriptor,
} from "../../lib/rules";
import { AddonCatalogDrawer, type AddonCatalogChoice } from "./AddonCatalogDrawer";
import { canonicalRating } from "../../lib/contentRatings";
import { formatNumber } from "../../lib/format";
import { RuleRow } from "./RuleRow";
import { SourceEditor } from "./SourceEditor";

export type SpecUpdate = (patch: Partial<CollectionSpec>, coalesceKey?: string) => void;

function FieldMenu({ onPick }: { onPick: (field: RuleField) => void }) {
  const [query, setQuery] = useState("");
  const titleField = { ...fieldMeta("title")!, hint: t("Search titles") };
  const priority = ["rating", "votes", "popularity"];
  const fields = [
    ...priority.flatMap((key) => FIELDS.filter((field) => field.field === key)),
    titleField,
    ...FIELDS.filter((field) => !priority.includes(field.field)),
  ].filter((field) => field.label.toLocaleLowerCase().includes(query.trim().toLocaleLowerCase()));
  return (
    <div className="mb-3 rounded-lg border border-border p-2">
      <Input
        className="mb-2 h-8"
        aria-label={t("Search fields")}
        placeholder={t("Search fields…")}
        value={query}
        onChange={(event) => setQuery(event.currentTarget.value)}
      />
      <div
        role="menu"
        className="grid grid-cols-1 gap-1 sm:grid-cols-2 md:max-h-64 md:overflow-y-auto"
      >
        {fields.map((field) => (
          <Button
            key={field.field}
            type="button"
            variant="ghost"
            size="sm"
            role="menuitem"
            className="h-auto min-h-8 min-w-0 justify-start whitespace-normal py-1.5 text-start [overflow-wrap:anywhere]"
            onClick={() => onPick(field.field)}
          >
            {field.label}
          </Button>
        ))}
      </div>
    </div>
  );
}

function needsTMDB(kind: string) {
  return kind.startsWith("tmdb") || kind === "watchProvider";
}

export function BuildPanel({
  spec,
  update,
  region,
  defaultPickedOrder,
  onChooseSort,
  popularityRange,
  previewTotal,
  previewCurrent,
  kidContext: viewerForKids,
}: {
  spec: CollectionSpec;
  update: SpecUpdate;
  region: string;
  defaultPickedOrder?: boolean;
  onChooseSort?: () => void;
  popularityRange?: { low: number; high: number };
  previewTotal?: number;
  previewCurrent?: boolean;
  kidContext?: boolean;
}) {
  const [showRemoved, setShowRemoved] = useState(false);
  const [ruleMenu, setRuleMenu] = useState<"rules" | "exclude" | null>(null);
  const hasFamilyGenre = spec.rules.some(
    (rule) =>
      rule.field === "genre" &&
      ["in", "is"].includes(rule.op) &&
      [rule.value]
        .flat()
        .some((value) => ["family", "animation"].includes(String(value).toLowerCase())),
  );
  const hasRatingRule = [...spec.rules, ...spec.exclude].some(
    (rule) => rule.field === "contentRating",
  );
  const kidContext =
    viewerForKids ||
    hasFamilyGenre ||
    spec.templateId?.startsWith("family-") ||
    spec.rules.some(
      (rule) =>
        rule.field === "contentRating" &&
        rule.op === "lte" &&
        ["G", "PG"].includes(canonicalRating(String(rule.value))),
    );
  const [addonCatalogs, setAddonCatalogs] = useState(false);
  const upcoming = spec.releaseMode === "upcoming" || spec.releaseMode === "mixed";
  const metadata = useAsync(metadataSources, []);
  const tmdbUnavailable = metadata.data?.some(
    (source) => source.id === "tmdb" && !source.configured,
  );
  const unavailableNote = t("TMDB lists and discovery need a configured TMDB source.");
  const setRules = (key: "rules" | "exclude", rules: Rule[]) => update({ [key]: rules });
  // Source kinds come from the descriptor registry (built-ins and plugins
  // in one list); the console keeps no kind list of its own.
  const registry = useRegistry<CollectionSourceMeta>("collectionSource");
  const descriptors: SourceDescriptor[] = registry.descriptors;
  // The whole catalogue already contains every other source, so adding a
  // specific source replaces a lone "Whole catalogue".
  const etherRow = spec.sources.some((s) => s.kind.startsWith("ether-row:"));
  const loneCatalog = spec.sources.length === 1 && spec.sources[0]?.kind === "catalog";
  const pickedOnly = spec.sources.length > 0 && spec.sources.every((s) => s.kind === "titles");
  const filmography = sourceDescriptor(descriptors, "tmdbPerson");
  const addSource = (d: SourceDescriptor) => {
    const keep =
      (loneCatalog && d.id !== "catalog") || d.id.startsWith("ether-row:") || etherRow
        ? []
        : spec.sources.filter((s) => d.id !== "titles" || s.kind !== "catalog");
    update({
      sources: [...keep, newSourceFromDescriptor(d, spec.mediaType, region)],
      ...(d.id.startsWith("ether-row:")
        ? {
            sort: "source" as const,
            limit: 0,
            refresh: "live" as const,
            releaseMode: "released" as const,
          }
        : {}),
      ...(d.id === "titles" && defaultPickedOrder && (loneCatalog || pickedOnly)
        ? { sort: "source" as const }
        : {}),
      ...(d.id === "titles" && loneCatalog && spec.limit === 50 ? { limit: 0 } : {}),
      ...(d.id !== "catalog" ? { localOnly: false } : {}),
    });
  };
  // A catalog added with its add-on may reach the registry after the pick,
  // so it is added by kind; a new collection takes the catalog's media type.
  const addAddonCatalog = (c: AddonCatalogChoice) => {
    const d = sourceDescriptor(descriptors, c.kind);
    const src = d
      ? newSourceFromDescriptor(d, spec.mediaType, region)
      : ({ kind: c.kind } as unknown as Source);
    update({
      sources: [...(loneCatalog ? [] : spec.sources), src],
      localOnly: false,
      ...(loneCatalog &&
      c.mediaType &&
      !spec.contentScope?.some((scope) => scope.startsWith("library:"))
        ? { mediaType: c.mediaType, contentScope: scopeForType(c.mediaType) }
        : {}),
    });
  };
  const sourceItems: ContextMenuEntry[] = [
    ...descriptors
      .filter(
        (d) =>
          (d.id !== "catalog" || !spec.sources.some((s) => s.kind === "catalog")) &&
          !d.owner.startsWith("addon.") &&
          !(tmdbUnavailable && needsTMDB(d.id)),
      )
      .map((d) => ({
        key: d.id,
        label: isPluginDescriptor(d)
          ? t("{label} (from {owner})", { label: textOf(d.label), owner: d.group || d.owner })
          : textOf(d.label),
        onSelect: () => addSource(d),
      })),
    { key: "addon-catalog-sep", separator: true },
    {
      key: "addon-catalog",
      label: t("Stremio plugin catalog…"),
      onSelect: () => setAddonCatalogs(true),
    },
  ];
  const personRoles = paramOptions(paramField(filmography, "role"));
  const ruleHelp = (field: RuleField) => (
    <>
      {field === "person" && filmography && !tmdbUnavailable && (
        <button
          type="button"
          className="px-2 pt-1 text-left text-xs text-primary underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
          onClick={() => {
            if (!spec.sources.some((source) => source.kind === "tmdbPerson"))
              addSource(filmography);
            document.getElementById("sources-section")?.scrollIntoView({ block: "start" });
          }}
        >
          {t("Use Person’s filmography to choose a role")}
        </button>
      )}
      {field === "popularity" && (
        <div className="space-y-1 px-2 pt-1 text-xs text-fg-muted">
          <p>{t("TMDB popularity has no fixed maximum. Lower scores mean less popular titles.")}</p>
          {popularityRange && (
            <p>
              {t("Most scored titles in your catalogue are between {low} and {high}.", {
                low: formatNumber(popularityRange.low),
                high: formatNumber(popularityRange.high),
              })}
            </p>
          )}
          <p aria-live="polite">
            {previewCurrent && previewTotal != null
              ? tn(previewTotal, "{count} title", "{count} titles")
              : t("Updating preview")}
          </p>
        </div>
      )}
    </>
  );
  const ruleMatch = (key: "rules" | "exclude") => (key === "rules" ? spec.match : "any");
  const renderRule = (
    key: "rules" | "exclude",
    rule: Rule,
    index: number,
    onChange: (next: Rule) => void,
    onRemove: () => void,
    inGroup = false,
  ): React.ReactNode => {
    if (rule.field === "group" && Array.isArray(rule.value)) {
      const children = rule.value as Rule[];
      return (
        <fieldset className="space-y-2 rounded-lg border border-border p-3">
          <legend className="px-1 text-sm text-fg-muted">{t("All")}</legend>
          {children.map((child, i) => (
            <div key={i}>
              {renderRule(
                key,
                child,
                i,
                (next) => onChange({ ...rule, value: putRule(children, i, next, "all") }),
                () => {
                  const remaining = children.filter((_, j) => j !== i);
                  if (remaining.length) onChange({ ...rule, value: remaining });
                  else onRemove();
                },
                true,
              )}
            </div>
          ))}
        </fieldset>
      );
    }
    return (
      <>
        <RuleRow
          index={index}
          kind={key === "rules" ? "include" : "exclude"}
          rule={rule}
          mediaType={spec.mediaType}
          region={region}
          kidContext={kidContext}
          personRoles={personRoles}
          allowedFields={
            inGroup ? ["rating", "votes"] : ["title", ...FIELDS.map((field) => field.field)]
          }
          collectionTitleRefs
          onChange={onChange}
          onRemove={onRemove}
        />
        {ruleHelp(rule.field)}
      </>
    );
  };
  const addRule = (key: "rules" | "exclude", field: RuleField) => {
    setRuleMenu(null);
    setRules(key, putRule(spec[key], spec[key].length, newRule(field), ruleMatch(key)));
  };
  const toggleRuleMenu = (key: "rules" | "exclude", button: HTMLButtonElement) => {
    if (ruleMenu !== key) button.closest("section")?.scrollIntoView?.({ block: "start" });
    setRuleMenu(ruleMenu === key ? null : key);
  };
  const limitPresets = [25, 50, 100, 0];

  return (
    <div className="space-y-7">
      <Field label={t("Contains")}>
        <ContentScopePicker spec={spec} onChange={update} />
      </Field>
      <section id="sources-section" className="scroll-mt-28" aria-labelledby="sources-h">
        <SectionHeading
          id="sources-h"
          title={t("Sources")}
          description={
            upcoming
              ? t("Upcoming titles use Everything in your catalogue and online discovery.")
              : t("Where candidate titles come from. Several sources are combined.")
          }
          actions={
            !upcoming && !(spec.builtIn && etherRow) ? (
              <ActionMenu
                scrollable
                items={sourceItems}
                variant="outline"
                size="sm"
                label={t("Add source")}
              >
                <ListPlus size={14} /> {t("Add source")}
              </ActionMenu>
            ) : undefined
          }
        />
        {tmdbUnavailable ? <p className="mb-2 text-sm text-fg-muted">{unavailableNote}</p> : null}
        {registry.error ? (
          <p role="alert" className="mb-2 text-sm text-danger">
            {t("Source kinds could not be loaded.")}{" "}
            <Button type="button" variant="ghost" size="sm" onClick={registry.reload}>
              {t("Try again")}
            </Button>
          </p>
        ) : registry.loading ? (
          <p className="mb-2 text-sm text-fg-muted">{t("Loading source kinds…")}</p>
        ) : null}
        <div className="space-y-2">
          {spec.sources.map((s, i) => (
            <SourceEditor
              key={i}
              index={i}
              source={s}
              mediaType={
                s.kind === "titles" && spec.mediaType !== "mixed" ? spec.mediaType : undefined
              }
              pickedSort={
                spec.sort === "source" ? "" : SORTS.find((sort) => sort.value === spec.sort)?.label
              }
              onUsePickedOrder={() => {
                onChooseSort?.();
                update({ sort: "source" });
              }}
              region={region}
              removable={spec.sources.length > 1}
              descriptor={sourceDescriptor(descriptors, s.kind)}
              descriptors={descriptors}
              unavailable={tmdbUnavailable && needsTMDB(s.kind) ? unavailableNote : undefined}
              lookupPolicy={
                !upcoming && s.kind === "catalog" && spec.sources.length === 1
                  ? {
                      storedOnly: Boolean(spec.localOnly),
                      onChange: (storedOnly) => update({ localOnly: storedOnly }),
                    }
                  : undefined
              }
              onChange={(next) =>
                update({ sources: spec.sources.map((x, j) => (j === i ? next : x)) }, `source-${i}`)
              }
              onRemove={() => update({ sources: spec.sources.filter((_, j) => j !== i) })}
            />
          ))}
        </div>
        <AddonCatalogDrawer
          open={addonCatalogs}
          onClose={() => setAddonCatalogs(false)}
          onPick={addAddonCatalog}
        />
      </section>

      <section id="rules-section" className="scroll-mt-28" aria-labelledby="rules-h">
        <SectionHeading
          id="rules-h"
          title={t("Include")}
          actions={
            <Button
              variant="outline"
              size="sm"
              aria-expanded={ruleMenu === "rules"}
              onClick={(event) => toggleRuleMenu("rules", event.currentTarget)}
            >
              <Filter size={14} /> {t("Add inclusion")}
            </Button>
          }
        />
        {ruleMenu === "rules" && <FieldMenu onPick={(field) => addRule("rules", field)} />}
        {spec.rules.length > 1 ? (
          <div className="mb-3 flex flex-wrap items-center gap-2 text-sm text-fg-muted">
            {tx("Include titles that match {mode} of these rules", {
              mode: (
                <Segmented
                  ariaLabel={t("Match mode")}
                  size="sm"
                  value={spec.match}
                  onChange={(m) => update({ match: m })}
                  options={[
                    { value: "all", label: t("all") },
                    { value: "any", label: t("any") },
                  ]}
                />
              ),
            })}
          </div>
        ) : null}
        {spec.rules.length === 0 ? (
          <EmptyHint text={t("Everything from the sources is included.")} />
        ) : (
          <div className="space-y-2">
            {spec.rules.map((rule, i) => (
              <div key={i}>
                {renderRule(
                  "rules",
                  rule,
                  i,
                  (next) => setRules("rules", putRule(spec.rules, i, next, ruleMatch("rules"))),
                  () =>
                    setRules(
                      "rules",
                      spec.rules.filter((_, j) => j !== i),
                    ),
                )}
              </div>
            ))}
          </div>
        )}
        {hasFamilyGenre && !hasRatingRule && (
          <div className="mt-3 rounded-lg border border-border p-3">
            <p className="text-sm text-fg-muted">
              {t(
                "Family and animated titles can include grown-up content. Want to limit the content rating?",
              )}
            </p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="mt-2"
              onClick={() => addRule("rules", "contentRating")}
            >
              {t("Add a content rating rule")}
            </Button>
          </div>
        )}
      </section>

      <section className="scroll-mt-28" aria-labelledby="exclude-h">
        <SectionHeading
          id="exclude-h"
          title={t("Exclude")}
          actions={
            <Button
              variant="outline"
              size="sm"
              aria-expanded={ruleMenu === "exclude"}
              onClick={(event) => toggleRuleMenu("exclude", event.currentTarget)}
            >
              <FilterX size={14} /> {t("Add exclusion")}
            </Button>
          }
        />
        {ruleMenu === "exclude" && <FieldMenu onPick={(field) => addRule("exclude", field)} />}
        {spec.exclude.length === 0 ? (
          <EmptyHint text={t("Nothing excluded.")} />
        ) : (
          <div className="space-y-2">
            {spec.exclude.map((rule, i) => (
              <div key={i}>
                {renderRule(
                  "exclude",
                  rule,
                  i,
                  (next) =>
                    setRules("exclude", putRule(spec.exclude, i, next, ruleMatch("exclude"))),
                  () =>
                    setRules(
                      "exclude",
                      spec.exclude.filter((_, j) => j !== i),
                    ),
                )}
              </div>
            ))}
          </div>
        )}
      </section>

      {spec.excludeKeys?.length ? (
        <Button variant="outline" size="sm" onClick={() => setShowRemoved(true)}>
          {t("Removed titles")}
        </Button>
      ) : null}
      {showRemoved ? (
        <RemovedTitlesDrawer
          keys={spec.excludeKeys ?? []}
          onClose={() => setShowRemoved(false)}
          onRestore={(key) =>
            update({ excludeKeys: spec.excludeKeys?.filter((item) => item !== key) })
          }
        />
      ) : null}

      <section id="sort-section" aria-labelledby="sort-h" className="scroll-mt-28 space-y-4">
        <SectionHeading id="sort-h" title={t("Order and size")} />
        <div className="flex flex-wrap items-end gap-2">
          <Field label={t("Sort by")} className="min-w-0 flex-1">
            <SearchSelect
              value={spec.sort}
              onChange={(v) => {
                if (!v) return;
                onChooseSort?.();
                const sort = v as CollectionSpec["sort"];
                if (sort !== spec.sort)
                  update({
                    sort,
                    sortDesc: [
                      "rating",
                      "popularity",
                      "votes",
                      "added",
                      "released",
                      "latestEpisode",
                      "latestSeasonPremiere",
                    ].includes(sort),
                  });
              }}
              options={(etherRow
                ? [
                    {
                      value: "source",
                      label: t("Ether’s order"),
                      hint: t("Keep the order Ether gives this row."),
                    },
                    ...SORTS.filter((s) => s.value !== "source"),
                  ]
                : pickedOnly
                  ? SORTS.map((s) => (s.value === "source" ? { ...s, label: t("Your order") } : s))
                  : SORTS
              ).map((s) => ({ value: s.value, label: s.label, hint: s.hint }))}
              ariaLabel={t("Sort by")}
              searchable={false}
              placeholder={t("Select…")}
              selectLabel={t("Select")}
              closeLabel={t("Close")}
            />
          </Field>
          {spec.sort !== "random" && spec.sort !== "source" && spec.sort !== "personal" ? (
            <Segmented
              ariaLabel={t("Sort direction")}
              value={spec.sortDesc ? "desc" : "asc"}
              onChange={(d) => update({ sortDesc: d === "desc" })}
              options={[
                {
                  value: "desc",
                  label: spec.sort === "title" ? t("Z–A") : t("Highest"),
                  icon: <ArrowDownWideNarrow size={14} />,
                },
                {
                  value: "asc",
                  label: spec.sort === "title" ? t("A–Z") : t("Lowest"),
                  icon: <ArrowUpNarrowWide size={14} />,
                },
              ]}
            />
          ) : null}
        </div>
        <Field
          label={t("Limit")}
          hint={
            etherRow
              ? t("The most titles in each row. Use 0 for Ether’s default.")
              : t("The most titles the collection holds. 0 keeps every match.")
          }
        >
          <div className="flex flex-wrap items-center gap-3">
            <NumberInput
              aria-label={t("Limit")}
              value={spec.limit}
              min={0}
              step={5}
              className="w-28"
              onChange={(n) => update({ limit: Math.max(0, Math.round(n)) }, "limit")}
            />
            <ChipGroup
              ariaLabel={t("Limit presets")}
              size="sm"
              value={[spec.limit]}
              onChange={(v) => {
                const last = v[v.length - 1];
                if (last !== undefined) update({ limit: last });
              }}
              options={limitPresets.map((n) => ({
                value: n,
                label: n === 0 ? (etherRow ? t("Ether’s default") : t("No limit")) : String(n),
              }))}
            />
          </div>
        </Field>
      </section>
      <details className="rounded-lg border border-border p-3">
        <summary className="cursor-pointer text-sm font-medium max-md:flex max-md:min-h-10 max-md:items-center">
          {t("More options")}
        </summary>
        <div className="mt-4 space-y-4">
          <Field label={t("Description")} htmlFor="collection-description">
            <Textarea
              id="collection-description"
              rows={2}
              value={spec.description ?? ""}
              placeholder={t("What makes this collection special?")}
              onChange={(e) => update({ description: e.currentTarget.value }, "description")}
            />
          </Field>
          <Field
            label={t("Collection folder")}
            hint={t("Group related collections under a folder name, such as Holiday favorites.")}
            htmlFor="collection-folder"
          >
            <Input
              id="collection-folder"
              maxLength={80}
              value={spec.folder ?? ""}
              onChange={(e) => update({ folder: e.currentTarget.value }, "folder")}
            />
          </Field>
          <Field
            label={t("Release dates")}
            hint={t(
              "Upcoming shows are new series by first air date; future episodes of existing shows are not included. Dates can change.",
            )}
          >
            <Segmented
              ariaLabel={t("Release dates")}
              value={spec.releaseMode ?? "released"}
              onChange={(releaseMode) =>
                update({
                  releaseMode,
                  lookaheadDays: spec.lookaheadDays || 90,
                  ...(releaseMode !== "released"
                    ? { sources: [{ kind: "catalog" }], localOnly: false }
                    : {}),
                })
              }
              options={[
                { value: "released", label: t("Released") },
                { value: "upcoming", label: t("Upcoming") },
                { value: "mixed", label: t("Both") },
              ]}
            />
          </Field>
          {spec.releaseMode && spec.releaseMode !== "released" && (
            <Field
              label={t("Look ahead (days)")}
              htmlFor="lookahead-days"
              hint={t("1–366 days. Playback starts on the scheduled release date.")}
            >
              <NumberInput
                id="lookahead-days"
                value={spec.lookaheadDays ?? 90}
                min={1}
                max={366}
                onChange={(lookaheadDays) => update({ lookaheadDays }, "lookaheadDays")}
              />
            </Field>
          )}
        </div>
      </details>
    </div>
  );
}

function EmptyHint({ text }: { text: string }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-dashed border-border px-3 py-2.5 text-sm text-fg-muted">
      {text}
    </div>
  );
}
