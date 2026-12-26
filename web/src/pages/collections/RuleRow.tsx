import { Button, Input, SearchSelect, Slider, cn } from "@braedonsaunders/appkit-ui";
import { AlertCircle, Trash2 } from "lucide-react";
import { useEffect, useRef, type ReactNode } from "react";
import { Segmented, NumberInput } from "../../components/fields";
import { TagPicker } from "../../components/TagPicker";
import {
  FacetPicker,
  FacetSelect,
  LookupPicker,
  TitleListPicker,
  type Picked,
} from "../../components/pickers";
import { localized, t } from "../../i18n";
import { NOT_RATED } from "../../lib/contentRatings";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import type { Rule, RuleField, RuleOp } from "../../lib/contract";
import {
  FIELDS,
  WITHIN_UNITS,
  describeRule,
  matchesUnrated,
  fieldMeta,
  isRuleComplete,
  opLabel,
  parseWithin,
  pickedTitlesOf,
  valueFor,
  withField,
  withOp,
  type FieldMeta,
} from "../../lib/rules";

type LibraryChoice = { value: string; label: string };

const FIELD_OPTIONS = localized(() =>
  FIELDS.map((f) => ({
    value: f.field,
    label: f.label,
    hint: f.hint,
    group: f.group,
  })),
);

/** One condition: field, operator and a value editor that fits the field. */
export function RuleRow({
  rule,
  onChange,
  onRemove,
  mediaType,
  region,
  kidContext,
  personRoles,
  index,
  kind,
  allowedFields,
  metaFor,
  inline,
  openValue,
  facetLibraryId,
  facetFields,
  libraryChoices,
  collectionTitleRefs,
}: {
  facetLibraryId?: number;
  facetFields?: Record<string, string>;
  libraryChoices?: LibraryChoice[];
  collectionTitleRefs?: boolean;
  allowedFields?: RuleField[];
  /** Visibility rules add operators (is not set) and facet-backed studio/keyword. */
  metaFor?: (field: RuleField) => FieldMeta | undefined;
  /** Field, operator and value on one line, read as a sentence. */
  inline?: boolean;
  /** Open the value picker once, when this condition was just added. */
  openValue?: boolean;
  rule: Rule;
  onChange: (r: Rule) => void;
  onRemove: () => void;
  mediaType: string;
  region: string;
  kidContext?: boolean;
  personRoles?: { value: string; label: string }[];
  index: number;
  kind: "include" | "exclude";
}) {
  const meta = metaFor?.(rule.field) ?? fieldMeta(rule.field);
  const complete = isRuleComplete(rule);
  const n = index + 1;
  const label = kind === "exclude" ? t("Exclusion {n}", { n }) : t("Rule {n}", { n });
  const stackValue = !inline || meta?.kind === "title";
  const selectedOp: RuleOp =
    meta?.kind === "title"
      ? rule.op === "notIn" || rule.op === "isNot"
        ? "notIn"
        : "in"
      : rule.op;
  const operatorOptions =
    meta && !meta.ops.includes(selectedOp) ? [...meta.ops, selectedOp] : (meta?.ops ?? []);
  const fieldOptions = allowedFields
    ? allowedFields.flatMap((f) => {
        const m = metaFor?.(f) ?? fieldMeta(f);
        return m
          ? [
              {
                value: m.field,
                label: m.label,
                hint: collectionTitleRefs && f === "title" ? t("Search titles") : m.hint,
                group: m.group,
              },
            ]
          : [];
      })
    : FIELD_OPTIONS;
  return (
    <div
      className={cn(
        "rounded-lg border bg-surface p-3",
        complete ? "border-border" : "border-warning/40",
      )}
      role="group"
      aria-label={label}
    >
      <div className={cn("flex flex-wrap items-center gap-2", inline && "items-center")}>
        <div className={inline ? "w-full sm:w-36 sm:shrink-0" : "w-full sm:w-48"}>
          <SearchSelect
            value={rule.field}
            onChange={(v) => {
              if (!v) return;
              const field = v as RuleField;
              const custom = metaFor?.(field);
              if (!custom) onChange(withField(rule, field));
              else
                onChange({
                  field,
                  op: custom.defaultOp,
                  value: valueFor(custom, custom.defaultOp),
                });
            }}
            options={fieldOptions}
            ariaLabel={t("{label} field", { label })}
            searchable
            {...searchSelectLabels()}
          />
        </div>
        {meta && meta.kind !== "text" ? (
          <div className={inline ? "w-full sm:w-32 sm:shrink-0" : "w-full sm:w-40"}>
            <SearchSelect
              value={selectedOp}
              onChange={(v) => v && onChange(withOp(rule, v as RuleOp))}
              options={operatorOptions.map((op) => ({ value: op, label: opLabel(op, meta.kind) }))}
              ariaLabel={t("{label} condition", { label })}
              searchable={false}
              {...searchSelectLabels()}
            />
          </div>
        ) : null}
        {!stackValue && meta ? (
          <OpenOnMount
            active={openValue}
            className="w-full min-w-0 sm:w-auto sm:min-w-40 sm:flex-1"
          >
            <ValueEditor
              facetLibraryId={facetLibraryId}
              facetFields={facetFields}
              libraryChoices={libraryChoices}
              collectionTitleRefs={collectionTitleRefs}
              rule={rule}
              meta={meta}
              onChange={onChange}
              mediaType={mediaType}
              region={region}
              kidContext={kidContext}
              personRoles={personRoles}
              label={label}
            />
          </OpenOnMount>
        ) : null}
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="ml-auto size-9 shrink-0 text-fg-muted hover:text-danger"
          onClick={onRemove}
          aria-label={
            kind === "exclude" ? t("Remove exclusion {n}", { n }) : t("Remove rule {n}", { n })
          }
        >
          <Trash2 size={15} />
        </Button>
      </div>
      {stackValue ? (
        <OpenOnMount active={openValue} className="mt-2">
          {meta ? (
            <ValueEditor
              facetLibraryId={facetLibraryId}
              facetFields={facetFields}
              libraryChoices={libraryChoices}
              collectionTitleRefs={collectionTitleRefs}
              rule={rule}
              meta={meta}
              onChange={onChange}
              mediaType={mediaType}
              region={region}
              kidContext={kidContext}
              personRoles={personRoles}
              label={label}
            />
          ) : (
            <RawValue rule={rule} onChange={onChange} label={label} />
          )}
        </OpenOnMount>
      ) : null}
      {rule.field === "contentRating" && complete ? (
        <p className="mt-2 text-xs text-fg-muted">
          {matchesUnrated(rule) === (kind === "exclude")
            ? t("This rule leaves out unrated titles.")
            : t("This rule allows unrated titles.")}
        </p>
      ) : null}
      {inline && complete ? null : (
        <p
          className={cn(
            "mt-2 flex items-center gap-1.5 text-xs",
            complete ? "text-fg-muted" : "text-warning",
          )}
        >
          {complete ? null : <AlertCircle size={12} aria-hidden />}
          {complete
            ? describeRule(rule)
            : t("Pick a value to apply this rule. It's left out of the preview until then.")}
        </p>
      )}
    </div>
  );
}

function OpenOnMount({
  active,
  className,
  children,
}: {
  active?: boolean;
  className?: string;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!active) return;
    // Delay past StrictMode's setup/cleanup pair so the picker is opened once.
    const id = window.setTimeout(() => {
      const target = ref.current?.querySelector<HTMLElement>("button, [role='combobox'], input");
      if (!target || target.getAttribute("aria-expanded") === "true") return;
      target.click();
      if (target instanceof HTMLInputElement) target.focus();
    }, 0);
    return () => window.clearTimeout(id);
  }, [active]);
  return (
    <div ref={ref} className={className}>
      {children}
    </div>
  );
}

function lookupRefs(rule: Rule): { id: number; name: string; role?: string }[] {
  const values = Array.isArray(rule.value) ? rule.value : [rule.value];
  const labels = rule.label?.split(", ") ?? [];
  return values.flatMap((value, index) => {
    if (value == null || value === "") return [];
    const ref =
      typeof value === "object"
        ? (value as { id?: number; name?: string; label?: string; role?: string })
        : undefined;
    const id = Number(ref ? ref.id : value);
    const fallbackName = typeof value === "string" && !id ? value : undefined;
    const name =
      ref?.name ||
      ref?.label ||
      (labels.length === values.length ? labels[index] : undefined) ||
      fallbackName;
    if (id > 0) return [{ id, name: name || `#${id}`, role: ref?.role }];
    return name ? [{ id: -(index + 1), name, role: ref?.role }] : [];
  });
}

function LookupRule({
  rule,
  meta,
  region,
  label,
  multiple,
  personRoles,
  onChange,
}: {
  rule: Rule;
  meta: FieldMeta;
  region: string;
  label: string;
  multiple: boolean;
  personRoles?: { value: string; label: string }[];
  onChange: (rule: Rule) => void;
}) {
  const refs = lookupRefs(rule);
  const setRefs = (next: ReturnType<typeof lookupRefs>) => {
    const values = next.map(({ id, name, role }) => {
      if (id < 0 || role) return { ...(id > 0 ? { id } : {}), name, ...(role ? { role } : {}) };
      return id;
    });
    onChange({
      ...rule,
      value: multiple ? values : (values[0] ?? ""),
      label: next.map((ref) => ref.name).join(", ") || undefined,
    });
  };
  return (
    <div className="space-y-2">
      <LookupPicker
        kind={meta.lookup!}
        region={region}
        multiple={multiple}
        value={refs}
        ariaLabel={t("{label} search", { label })}
        onChange={(picked) =>
          setRefs(picked.map((pick: Picked) => refs.find((ref) => pick.id === ref.id) ?? pick))
        }
      />
      {rule.field === "person" &&
        personRoles?.length &&
        refs.map((ref) => (
          <div key={ref.id} className="flex flex-wrap items-center justify-between gap-2 text-sm">
            <span>{ref.name}</span>
            <div className="w-full min-w-0 sm:w-auto sm:min-w-36">
              <SearchSelect
                ariaLabel={t("Role for {name}", { name: ref.name })}
                value={ref.role ?? ""}
                options={personRoles}
                onChange={(role) =>
                  setRefs(
                    refs.map((person) => (person.id === ref.id ? { ...person, role } : person)),
                  )
                }
                searchable={false}
                {...searchSelectLabels()}
              />
            </div>
          </div>
        ))}
    </div>
  );
}

function ValueEditor({
  facetLibraryId,
  facetFields,
  libraryChoices,
  collectionTitleRefs,
  rule,
  meta,
  onChange,
  mediaType,
  region,
  kidContext,
  personRoles,
  label,
}: {
  facetLibraryId?: number;
  facetFields?: Record<string, string>;
  libraryChoices?: LibraryChoice[];
  collectionTitleRefs?: boolean;
  rule: Rule;
  meta: FieldMeta;
  onChange: (r: Rule) => void;
  mediaType: string;
  region: string;
  kidContext?: boolean;
  personRoles?: { value: string; label: string }[];
  label: string;
}) {
  if (rule.op === "unknown" || rule.op === "known") return null;
  if (rule.field === "tag") {
    return (
      <TagPicker
        ariaLabel={t("{label} value", { label })}
        value={
          Array.isArray(rule.value)
            ? rule.value.map(String)
            : rule.value
              ? [String(rule.value)]
              : []
        }
        onChange={(value) => onChange({ ...rule, value })}
      />
    );
  }
  const multi =
    rule.op === "in" ||
    rule.op === "notIn" ||
    ((meta.kind === "facet" || meta.kind === "lookup") && Array.isArray(rule.value));
  const facetType = mediaType === "show" ? "show" : mediaType === "movie" ? "movie" : "";
  switch (meta.kind) {
    case "text":
      return (
        <Input
          value={String(rule.value ?? "")}
          minLength={rule.field === "seasonTitle" ? 1 : 3}
          maxLength={256}
          onChange={(event) => onChange({ ...rule, value: event.target.value })}
          aria-label={t("{label} value", { label })}
        />
      );
    case "library":
      return (
        <SearchSelect
          value={String(rule.value ?? "")}
          options={libraryChoices ?? []}
          onChange={(v) =>
            onChange({
              ...rule,
              value: v ? Number(v) : null,
              label: libraryChoices?.find((choice) => choice.value === v)?.label,
            })
          }
          ariaLabel={t("{label} value", { label })}
          searchable
          {...searchSelectLabels()}
        />
      );
    case "title":
      return (
        <TitleListPicker
          type={collectionTitleRefs && mediaType !== "mixed" ? mediaType : facetType}
          useItemRef={collectionTitleRefs}
          value={pickedTitlesOf(rule)}
          ariaLabel={t("{label} search", { label })}
          onChange={(picked) =>
            onChange({
              ...rule,
              op: rule.op === "notIn" || rule.op === "isNot" ? "notIn" : "in",
              value: picked.map((p) => p.key),
              labels: picked.length ? picked.map((p) => p.title) : undefined,
            })
          }
        />
      );
    case "facet":
      return multi ? (
        <FacetPicker
          libraryId={facetLibraryId}
          field={facetFields?.[rule.field]}
          type={facetType}
          facet={meta.facet!}
          kidContext={kidContext}
          value={(Array.isArray(rule.value) ? rule.value : []).map(String)}
          onChange={(v) => onChange({ ...rule, value: v })}
          ariaLabel={t("{label} values", { label })}
        />
      ) : (
        <FacetSelect
          libraryId={facetLibraryId}
          field={facetFields?.[rule.field]}
          type={facetType}
          facet={meta.facet!}
          kidContext={kidContext}
          value={String(rule.value ?? "")}
          onChange={(v) => onChange({ ...rule, value: v })}
          ariaLabel={t("{label} value", { label })}
          omit={rule.op === "gte" || rule.op === "lte" ? [NOT_RATED] : undefined}
        />
      );
    case "lookup":
      return (
        <LookupRule
          rule={rule}
          meta={meta}
          region={region}
          label={label}
          multiple={multi}
          personRoles={personRoles}
          onChange={onChange}
        />
      );
    case "bool":
      return (
        <Segmented
          ariaLabel={t("{label} value", { label })}
          size="sm"
          value={rule.value === false ? "no" : "yes"}
          onChange={(v) => onChange({ ...rule, value: v === "yes" })}
          options={[
            { value: "yes", label: t("Yes") },
            { value: "no", label: t("No") },
          ]}
        />
      );
    case "number": {
      if (rule.op === "between") {
        const [lo, hi] = Array.isArray(rule.value) ? rule.value : [0, 0];
        return (
          <div className="flex flex-wrap items-center gap-2">
            <NumberInput
              aria-label={t("{label} minimum", { label })}
              value={Number(lo)}
              min={meta.min}
              max={meta.max}
              step={meta.step}
              onChange={(n) => onChange({ ...rule, value: [n, Number(hi)] })}
            />
            <span className="text-sm text-fg-muted">{t("and")}</span>
            <NumberInput
              aria-label={t("{label} maximum", { label })}
              value={Number(hi)}
              min={meta.min}
              max={meta.max}
              step={meta.step}
              onChange={(n) => onChange({ ...rule, value: [Number(lo), n] })}
            />
            {meta.unit ? <span className="shrink-0 text-sm text-fg-muted">{meta.unit}</span> : null}
          </div>
        );
      }
      return (
        <div className="flex flex-wrap items-center gap-2">
          <NumberInput
            aria-label={t("{label} value", { label })}
            value={Number(rule.value)}
            min={meta.min}
            max={meta.max}
            step={meta.step}
            onChange={(n) => onChange({ ...rule, value: n })}
            className="max-w-40"
          />
          {meta.unit ? <span className="text-sm text-fg-muted">{meta.unit}</span> : null}
          {meta.field === "rating" ? (
            <Slider
              min={0}
              max={10}
              step={0.1}
              value={Number(rule.value)}
              aria-label={t("{label} slider", { label })}
              onChange={(e) => onChange({ ...rule, value: e.currentTarget.valueAsNumber })}
              className="min-w-28 flex-1 sm:ml-2"
            />
          ) : null}
        </div>
      );
    }
    case "date": {
      if (rule.op === "within") {
        const w = parseWithin(rule.value);
        return (
          <div className="flex flex-wrap items-center gap-2">
            <NumberInput
              aria-label={t("{label} amount", { label })}
              value={w.n}
              min={1}
              step={1}
              className="max-w-24"
              onChange={(n) =>
                onChange({ ...rule, value: `${Math.max(1, Math.round(n))}${w.unit}` })
              }
            />
            <div className="w-32">
              <SearchSelect
                value={w.unit}
                onChange={(u) => u && onChange({ ...rule, value: `${w.n}${u}` })}
                options={WITHIN_UNITS.map((u) => ({ value: u.value, label: u.label }))}
                ariaLabel={t("{label} unit", { label })}
                searchable={false}
                {...searchSelectLabels()}
              />
            </div>
          </div>
        );
      }
      if (rule.op === "between") {
        const [a, b] = Array.isArray(rule.value) ? rule.value.map(String) : ["", ""];
        return (
          <div className="flex flex-wrap items-center gap-2">
            <Input
              type="date"
              aria-label={t("{label} from", { label })}
              value={a}
              onChange={(e) => onChange({ ...rule, value: [e.currentTarget.value, b] })}
              className="w-full sm:w-44"
            />
            <span className="text-sm text-fg-muted">{t("and")}</span>
            <Input
              type="date"
              aria-label={t("{label} to", { label })}
              value={b}
              onChange={(e) => onChange({ ...rule, value: [a, e.currentTarget.value] })}
              className="w-full sm:w-44"
            />
          </div>
        );
      }
      return (
        <Input
          type="date"
          aria-label={t("{label} date", { label })}
          value={String(rule.value ?? "")}
          onChange={(e) => onChange({ ...rule, value: e.currentTarget.value })}
          className="w-full sm:w-44"
        />
      );
    }
  }
}

/** Fallback for a field this UI doesn't know (e.g. a newer server template). */
function RawValue({
  rule,
  onChange,
  label,
}: {
  rule: Rule;
  onChange: (r: Rule) => void;
  label: string;
}) {
  const text = JSON.stringify(rule.value);
  return (
    <Input
      key={text}
      defaultValue={text}
      aria-label={t("{label} raw value", { label })}
      className="font-mono text-xs"
      onBlur={(e) => {
        try {
          onChange({ ...rule, value: JSON.parse(e.currentTarget.value) });
        } catch {
          /* keep previous */
        }
      }}
    />
  );
}
