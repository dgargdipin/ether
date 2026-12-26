import { Button, Checkbox, SearchSelect } from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp, Plus, Trash2 } from "lucide-react";
import { useId } from "react";
import { ColorPicker, NativeColorPicker } from "../../../components/ColorPicker";
import { ScrubNumber } from "../../../components/studio";
import { t } from "../../../i18n";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import {
  BAR_PLATE_DEFAULT,
  DARK_LIGHT_PALETTE,
  INFO_LINE_DEFAULT,
  LIGHT_PALETTE,
  PRESTIGE_PALETTE,
  SASH_DEFAULT,
  SCORE_BAR_DEFAULT,
  SCORE_GLOW_DEFAULT,
  withLayerSection,
  type DesignLayers,
  type ScoreBand,
} from "../designLayers";
import { LayerSwitch } from "./DesignLayerControls";

/**
 * Exact controls for the ratings (info line, Rating Bar, Bar) and ribbon
 * (notch, diagonal sash) layers. Fields are declared once, as data, so the
 * hand-editing UI and imported designs always cover the same properties and a
 * renamed renderer field is a one-line change here.
 */

type Section = "info" | "notch" | "sash" | "tint" | "marks";
type Values = Record<string, unknown>;

type Field =
  | {
      kind: "number";
      key: string;
      label: string;
      min: number;
      max: number;
      fallback?: number;
      /** Shown as percent of the stored fraction. */
      percent?: boolean;
      step?: number;
      unit?: string;
      when?: (v: Values) => boolean;
    }
  | {
      kind: "enum";
      key: string;
      label: string;
      options: { value: string; label: string }[];
      when?: (v: Values) => boolean;
    }
  | { kind: "bool"; key: string; label: string; when?: (v: Values) => boolean }
  | {
      kind: "color";
      key: string;
      label: string;
      /** Named values offered beside a custom colour. */
      named?: { value: string; label: string }[];
      when?: (v: Values) => boolean;
    }
  /** Ordered subset: include and reorder; at least one stays on. */
  | { kind: "fields"; key: string; label: string; items: { value: string; label: string }[] }
  | {
      kind: "palette";
      key: string;
      label: string;
      /** Offer each band's end colour (where a score bar's gradient finishes). */
      withEnd?: (v: Values) => boolean;
      when?: (v: Values) => boolean;
    }
  | {
      kind: "group";
      key: string;
      label: string;
      fields: Field[];
      /** Absent until switched on; switching on starts from this value. */
      optional?: Values;
      when?: (v: Values) => boolean;
    };

const FRAME_STYLES = () => [
  { value: "frosted", label: t("Frosted") },
  { value: "black", label: t("Black") },
  { value: "silver", label: t("Silver") },
  { value: "gold", label: t("Gold") },
];

const minimalist = (v: Values) => v.kind === "minimalist";

function glassControls(opacity: number): Field {
  return {
    kind: "group",
    key: "glass",
    label: t("Glass"),
    when: (v) => v.style === "frosted",
    fields: [
      {
        kind: "enum",
        key: "tone",
        label: t("Tone"),
        options: [
          { value: "soft", label: t("Soft") },
          { value: "vivid", label: t("Vivid") },
          { value: "shade", label: t("Shade") },
        ],
      },
      {
        kind: "number",
        key: "opacity",
        label: t("Opacity"),
        min: 0,
        max: 100,
        percent: true,
        fallback: opacity,
      },
      {
        kind: "number",
        key: "saturation",
        label: t("Saturation"),
        min: 0,
        max: 200,
        percent: true,
        fallback: 1,
      },
    ],
  };
}

function infoFields(): Field[] {
  return [
    {
      kind: "enum",
      key: "kind",
      label: t("Layout"),
      options: [
        { value: "minimalist", label: t("Minimalist") },
        { value: "clean", label: t("Clean") },
        { value: "ratingBar", label: t("Rating Bar") },
        { value: "bar", label: t("Bar") },
      ],
    },
    {
      kind: "fields",
      key: "fields",
      label: t("Shows"),
      items: [
        { value: "genre", label: t("Genre") },
        { value: "year", label: t("Year") },
        { value: "rating", label: t("Rating") },
      ],
    },
    {
      kind: "enum",
      key: "scoreAs",
      label: t("Score shows as"),
      options: [
        { value: "number", label: t("Number") },
        { value: "color", label: t("Coloured separator") },
      ],
      when: minimalist,
    },
    {
      kind: "enum",
      key: "separator",
      label: t("Separator"),
      options: [
        { value: "pip", label: t("Pip") },
        { value: "bullet", label: t("Bullet") },
      ],
      when: minimalist,
    },
    {
      kind: "enum",
      key: "scoreMark",
      label: t("Score mark"),
      options: [
        { value: "star", label: t("Star") },
        { value: "pip", label: t("Pip") },
        { value: "bullet", label: t("Bullet") },
        { value: "pipStar", label: t("Pip + star") },
        { value: "bulletStar", label: t("Bullet + star") },
      ],
      when: minimalist,
    },
    { kind: "bool", key: "outOf10", label: t("Show out of 10") },
    { kind: "number", key: "size", label: t("Size"), min: 1, max: 50, percent: true, step: 0.1 },
    {
      kind: "number",
      key: "y",
      label: t("Top"),
      min: 0,
      max: 100,
      percent: true,
      step: 0.1,
      when: minimalist,
    },
    {
      kind: "number",
      key: "y",
      label: t("Label Y"),
      min: 0,
      max: 100,
      percent: true,
      step: 0.1,
      when: (v) => v.kind === "clean" || v.kind === "ratingBar",
    },
    { kind: "bool", key: "center", label: t("Centre the line"), when: minimalist },
    {
      kind: "number",
      key: "x",
      label: t("Right margin"),
      min: 0,
      max: 100,
      percent: true,
      step: 0.1,
      when: (v) => minimalist(v) && !v.center,
    },
    { kind: "color", key: "color", label: t("Text colour"), when: (v) => v.kind !== "bar" },
    {
      kind: "color",
      key: "color",
      label: t("Text colour"),
      when: (v) => v.kind === "bar",
      named: [{ value: "", label: t("Automatic") }],
    },
    {
      kind: "palette",
      key: "palette",
      label: t("Score colours"),
      withEnd: (v) => v.kind === "ratingBar",
    },
    {
      kind: "group",
      key: "bar",
      label: t("Score bar"),
      optional: { ...SCORE_BAR_DEFAULT },
      when: (v) => v.kind === "ratingBar",
      fields: [
        { kind: "bool", key: "edge", label: t("Edge to edge") },
        {
          kind: "number",
          key: "bottom",
          label: t("Bottom"),
          min: 0,
          max: 50,
          percent: true,
          step: 0.1,
        },
        {
          kind: "group",
          key: "glow",
          label: t("Glow"),
          optional: { ...SCORE_GLOW_DEFAULT },
          fields: [
            { kind: "number", key: "threshold", label: t("From score"), min: 0, max: 100, step: 1 },
            {
              kind: "number",
              key: "blur",
              label: t("Blur"),
              min: 0,
              max: 50,
              step: 0.5,
              unit: "px",
            },
            { kind: "number", key: "alpha", label: t("Strength"), min: 0, max: 255, step: 1 },
            {
              kind: "color",
              key: "color",
              label: t("Glow colour"),
              named: [
                { value: "", label: t("White") },
                { value: "match", label: t("Match score") },
              ],
            },
          ],
        },
      ],
    },
    {
      kind: "group",
      key: "plate",
      label: t("Plate"),
      when: (v) => v.kind === "bar",
      fields: [
        { kind: "enum", key: "style", label: t("Style"), options: FRAME_STYLES() },
        {
          kind: "number",
          key: "height",
          label: t("Height"),
          min: 4,
          max: 20,
          percent: true,
          step: 0.1,
        },
        {
          kind: "number",
          key: "bottom",
          label: t("Bottom"),
          min: 0,
          max: 10,
          percent: true,
          step: 0.1,
        },
        glassControls(BAR_PLATE_DEFAULT.glass!.opacity),
      ],
    },
  ];
}

function notchFields(): Field[] {
  return [
    { kind: "enum", key: "style", label: t("Style"), options: FRAME_STYLES() },
    {
      kind: "enum",
      key: "position",
      label: t("Position"),
      options: [
        { value: "center", label: t("Centre") },
        { value: "left", label: t("Left") },
        { value: "right", label: t("Right") },
        { value: "edgeLeft", label: t("Left edge") },
        { value: "edgeRight", label: t("Right edge") },
      ],
    },
    { kind: "number", key: "width", label: t("W"), min: 50, max: 200, percent: true, step: 1 },
    { kind: "number", key: "height", label: t("H"), min: 50, max: 200, percent: true, step: 1 },
    {
      kind: "number",
      key: "font",
      label: t("Text"),
      min: 10,
      max: 100,
      percent: true,
      step: 1,
      fallback: 0.43,
    },
    {
      kind: "number",
      key: "pad",
      label: t("Padding"),
      min: 50,
      max: 150,
      percent: true,
      step: 1,
      fallback: 1,
    },
    {
      kind: "number",
      key: "offsetX",
      label: t("X"),
      min: -5,
      max: 25,
      percent: true,
      step: 0.1,
      when: (v) => v.position === "left" || v.position === "right",
    },
    { kind: "number", key: "offsetY", label: t("Y"), min: -2, max: 95, percent: true, step: 0.1 },
    {
      kind: "number",
      key: "opacity",
      label: t("Opacity"),
      min: 1,
      max: 100,
      percent: true,
      fallback: 0.92,
      when: (v) => v.style !== "frosted",
    },
    glassControls(0.75),
    {
      kind: "color",
      key: "textColor",
      label: t("Text colour"),
      named: [{ value: "", label: t("Automatic") }],
    },
  ];
}

function sashFields(): Field[] {
  return [
    {
      kind: "enum",
      key: "side",
      label: t("Corner"),
      options: [
        { value: "right", label: t("Right") },
        { value: "left", label: t("Left") },
      ],
    },
    {
      kind: "number",
      key: "length",
      label: t("Length"),
      min: 80,
      max: 150,
      percent: true,
      step: 0.5,
    },
    {
      kind: "number",
      key: "thickness",
      label: t("Thickness"),
      min: 6,
      max: 20,
      percent: true,
      step: 0.1,
    },
    {
      kind: "enum",
      key: "fill",
      label: t("Colour"),
      options: [
        { value: "tone", label: t("By ribbon type") },
        { value: "poster", label: t("From poster") },
        { value: "custom", label: t("Custom") },
      ],
    },
    {
      kind: "group",
      key: "colors",
      label: t("Band colours"),
      when: (v) => v.fill === "custom",
      fields: [
        { kind: "color", key: "hi", label: t("Middle") },
        { kind: "color", key: "lo", label: t("Edges") },
        { kind: "color", key: "border", label: t("Border") },
      ],
    },
    { kind: "color", key: "textColor", label: t("Text colour") },
    { kind: "bool", key: "muted", label: t("Muted") },
    { kind: "bool", key: "vivid", label: t("Vivid"), when: (v) => v.fill === "poster" },
  ];
}

/** Starting values when an owner turns a section on by hand. */
export const SECTION_DEFAULTS: Record<Section, Values> = {
  info: INFO_LINE_DEFAULT,
  notch: {
    width: 1,
    height: 1,
    font: 0.43,
    style: "frosted",
    position: "center",
    offsetX: 0,
    offsetY: 0,
    pad: 1,
    glass: { tone: "soft", opacity: 0.75 },
    opacity: 0.92,
  },
  sash: SASH_DEFAULT,
  tint: { source: "auto", region: "bands", style: "shade", saturation: 1, lightness: 1 },
  marks: { style: "tier", side: "left", x: 0.05, y: 0.9, size: 0.04, gap: 0.01 },
};

const FIELDS: Record<Section, () => Field[]> = {
  info: infoFields,
  notch: notchFields,
  sash: sashFields,
  tint: () => [
    {
      kind: "color",
      key: "source",
      label: t("Colour"),
      named: [{ value: "auto", label: t("From poster") }],
    },
    {
      kind: "enum",
      key: "region",
      label: t("Region"),
      when: (v) => v.source === "auto",
      options: [
        { value: "bands", label: t("Shade bands") },
        { value: "whole", label: t("Whole poster") },
      ],
    },
    {
      kind: "enum",
      key: "style",
      label: t("Style"),
      options: [
        { value: "shade", label: t("Shade") },
        { value: "muted", label: t("Muted") },
        { value: "exact", label: t("Exact") },
      ],
    },
    { kind: "bool", key: "flat", label: t("Single colour") },
    {
      kind: "number",
      key: "saturation",
      label: t("Saturation"),
      min: 5,
      max: 200,
      percent: true,
      when: (v) => v.style === "shade",
    },
    {
      kind: "number",
      key: "lightness",
      label: t("Lightness"),
      min: 30,
      max: 200,
      percent: true,
      when: (v) => v.style === "shade",
    },
  ],
  marks: () => [
    {
      kind: "enum",
      key: "style",
      label: t("Style"),
      options: [
        { value: "tier", label: t("Tier bar") },
        { value: "tiles", label: t("Tiles") },
      ],
    },
    {
      kind: "enum",
      key: "side",
      label: t("Side"),
      options: [
        { value: "left", label: t("Left") },
        { value: "right", label: t("Right") },
      ],
    },
    { kind: "number", key: "x", label: t("X"), min: 0, max: 100, percent: true, step: 0.1 },
    { kind: "number", key: "y", label: t("Y"), min: 0, max: 100, percent: true, step: 0.1 },
    { kind: "number", key: "size", label: t("Size"), min: 0.2, max: 40, percent: true, step: 0.1 },
    {
      kind: "number",
      key: "gap",
      label: t("Gap"),
      min: 0,
      max: 20,
      percent: true,
      step: 0.1,
      when: (v) => v.style === "tiles",
    },
  ],
};

function sectionTitle(section: Section): string {
  return {
    info: t("Exact info line"),
    notch: t("Exact notch"),
    sash: t("Diagonal sash"),
    tint: t("Poster tint"),
    marks: t("Exact quality marks"),
  }[section];
}

function FieldControl({
  field,
  values,
  disabled,
  onChange,
}: {
  field: Field;
  values: Values;
  disabled?: boolean;
  onChange: (values: Values) => void;
}) {
  const id = useId();
  if ("when" in field && field.when && !field.when(values)) return null;
  const set = (v: unknown) => onChange({ ...values, [field.key]: v });
  const value = values[field.key];
  switch (field.kind) {
    case "number": {
      const n = typeof value === "number" ? value : (field.fallback ?? 0);
      const shown = field.percent ? Math.round(n * 1000) / 10 : n;
      return (
        <ScrubNumber
          label={field.label}
          value={shown}
          min={field.min}
          max={field.max}
          step={field.step ?? 1}
          unit={field.percent ? "%" : field.unit}
          disabled={disabled}
          onChange={(v) => set(field.percent ? Math.round(v * 10) / 1000 : v)}
        />
      );
    }
    case "enum":
      return (
        <div className="col-span-full space-y-1">
          <label htmlFor={id} className="block text-[11px] text-fg-muted">
            {field.label}
          </label>
          <SearchSelect
            id={id}
            ariaLabel={field.label}
            value={typeof value === "string" ? value : ""}
            disabled={disabled}
            options={field.options}
            onChange={set}
            {...searchSelectLabels()}
          />
        </div>
      );
    case "bool":
      return (
        <LayerSwitch
          label={field.label}
          checked={Boolean(value)}
          disabled={disabled}
          onChange={(on) => set(on || undefined)}
        />
      );
    case "color": {
      const current = typeof value === "string" ? value : "";
      const named = field.named?.find((n) => n.value === current);
      return (
        <div className="col-span-full space-y-1">
          <p className="text-[11px] text-fg-muted">{field.label}</p>
          <div className="flex flex-wrap items-center gap-1.5">
            {field.named ? (
              <div className="metadata-view-switch" role="group" aria-label={field.label}>
                {field.named.map((n) => (
                  <button
                    key={n.value || "default"}
                    type="button"
                    aria-pressed={current === n.value}
                    disabled={disabled}
                    onClick={() => set(n.value)}
                  >
                    {n.label}
                  </button>
                ))}
                <button
                  type="button"
                  aria-pressed={!named}
                  disabled={disabled}
                  onClick={() => set(named ? "#ffffff" : current)}
                >
                  {t("Custom")}
                </button>
              </div>
            ) : null}
            {!named ? (
              <ColorPicker
                label={current || t("Custom")}
                value={current || "#ffffff"}
                onChange={set}
                disabled={disabled}
              />
            ) : null}
          </div>
        </div>
      );
    }
    case "fields": {
      const chosen = Array.isArray(value)
        ? (value as string[]).filter((v) => field.items.some((i) => i.value === v))
        : field.items.map((i) => i.value);
      const rows = [
        ...chosen,
        ...field.items.map((i) => i.value).filter((v) => !chosen.includes(v)),
      ];
      const move = (from: number, to: number) => {
        const next = [...chosen];
        const [item] = next.splice(from, 1);
        next.splice(to, 0, item!);
        set(next);
      };
      return (
        <div className="col-span-full space-y-1">
          <p className="text-[11px] text-fg-muted">{field.label}</p>
          <ol className="space-y-1" aria-label={field.label}>
            {rows.map((v) => {
              const label = field.items.find((x) => x.value === v)?.label ?? v;
              const i = chosen.indexOf(v);
              const on = i >= 0;
              return (
                <li
                  key={v}
                  className="flex h-8 items-center gap-1.5 rounded-md border border-border bg-bg-subtle px-2 text-xs text-fg"
                >
                  <Checkbox
                    aria-label={t("Show {item}", { item: label })}
                    checked={on}
                    disabled={disabled || (on && chosen.length === 1)}
                    onChange={(e) =>
                      set(e.currentTarget.checked ? [...chosen, v] : chosen.filter((x) => x !== v))
                    }
                  />
                  <span className={`flex-1${on ? "" : " text-fg-subtle"}`}>{label}</span>
                  {on ? (
                    <>
                      <button
                        type="button"
                        className="rounded p-0.5 text-fg-muted hover:text-fg disabled:opacity-30"
                        disabled={disabled || i === 0}
                        aria-label={t("Move {item} earlier", { item: label })}
                        onClick={() => move(i, i - 1)}
                      >
                        <ArrowUp size={12} />
                      </button>
                      <button
                        type="button"
                        className="rounded p-0.5 text-fg-muted hover:text-fg disabled:opacity-30"
                        disabled={disabled || i === chosen.length - 1}
                        aria-label={t("Move {item} later", { item: label })}
                        onClick={() => move(i, i + 1)}
                      >
                        <ArrowDown size={12} />
                      </button>
                    </>
                  ) : null}
                </li>
              );
            })}
          </ol>
        </div>
      );
    }
    case "palette": {
      const bands = Array.isArray(value) ? (value as ScoreBand[]) : [];
      const withEnd = field.withEnd?.(values) ?? false;
      const presets = [
        { id: "prestige", label: t("Prestige"), bands: PRESTIGE_PALETTE },
        { id: "light", label: t("Light"), bands: LIGHT_PALETTE },
        { id: "darkLight", label: t("Dark and light"), bands: DARK_LIGHT_PALETTE },
      ];
      const preset = presets.find((p) => JSON.stringify(p.bands) === JSON.stringify(bands));
      const setBand = (i: number, patch: Partial<ScoreBand>) =>
        set(
          bands.map((b, j) => (j === i ? { ...b, ...patch } : b)).sort((x, y) => x.from - y.from),
        );
      return (
        <div className="col-span-full space-y-1.5">
          <p className="text-[11px] text-fg-muted">{field.label}</p>
          <div className="grid grid-cols-3 gap-1.5" role="group" aria-label={field.label}>
            {presets.map((p) => (
              <button
                key={p.id}
                type="button"
                aria-pressed={preset?.id === p.id}
                disabled={disabled}
                onClick={() => set(structuredClone(p.bands))}
                className="flex min-w-0 flex-col items-center gap-1 rounded-md border border-border bg-surface px-1.5 py-1.5 text-[11px] text-fg-muted hover:bg-surface-hover aria-pressed:border-primary aria-pressed:text-fg"
              >
                <span className="flex h-2 w-full overflow-hidden rounded-full" aria-hidden="true">
                  {p.bands.map((b) => (
                    <span key={b.from} className="flex-1" style={{ background: b.color }} />
                  ))}
                </span>
                <span className="w-full truncate text-center">{p.label}</span>
              </button>
            ))}
          </div>
          {preset ? null : <p className="text-[11px] text-fg-subtle">{t("Custom")}</p>}
          {bands.map((band, i) => (
            <div key={i} className="flex items-center gap-1.5">
              <div className="w-24 shrink-0">
                <ScrubNumber
                  label={t("From")}
                  ariaLabel={t("Score where this colour starts")}
                  value={band.from}
                  min={0}
                  max={100}
                  step={1}
                  disabled={disabled || i === 0}
                  onChange={(from) => setBand(i, { from: Math.round(from) })}
                />
              </div>
              <NativeColorPicker
                className="flex-1 font-mono"
                label={band.color}
                ariaLabel={t("Colour from score {score}", { score: String(band.from) })}
                value={band.color}
                disabled={disabled}
                onChange={(color) => setBand(i, { color })}
              />
              {withEnd ? (
                <NativeColorPicker
                  className="shrink-0"
                  label={t("to")}
                  ariaLabel={t("Bar end colour from score {score}", {
                    score: String(band.from),
                  })}
                  value={band.end ?? band.color}
                  disabled={disabled}
                  onChange={(end) => setBand(i, { end })}
                />
              ) : null}
              <button
                type="button"
                className="rounded p-1 text-fg-muted hover:text-fg disabled:opacity-30"
                aria-label={t("Remove colour from score {score}", { score: String(band.from) })}
                disabled={disabled || bands.length === 1}
                onClick={() => set(bands.filter((_, j) => j !== i))}
              >
                <Trash2 size={12} />
              </button>
            </div>
          ))}
          <Button
            size="sm"
            variant="outline"
            className="h-7 px-2 text-xs"
            disabled={disabled || bands.length >= 12}
            onClick={() => {
              const top = bands.at(-1)?.from ?? 0;
              if (top >= 100) return;
              set([...bands, { from: Math.min(100, top + 10), color: "#ffffff" }]);
            }}
          >
            <Plus size={12} aria-hidden="true" /> {t("Add colour")}
          </Button>
        </div>
      );
    }
    case "group": {
      const present = Boolean(value && typeof value === "object");
      const inner = (present ? value : {}) as Values;
      const open = present || !field.optional;
      return (
        <fieldset className="col-span-full space-y-2 rounded-md border border-border/70 p-2">
          <legend className="px-1 text-[11px] text-fg-muted">{field.label}</legend>
          {field.optional ? (
            <LayerSwitch
              label={t("Use {item}", { item: field.label })}
              checked={present}
              disabled={disabled}
              onChange={(on) => set(on ? structuredClone(field.optional) : undefined)}
            />
          ) : null}
          {open ? (
            <div className="grid grid-cols-2 gap-2">
              {field.fields.map((f) => (
                <FieldControl
                  key={`${f.key}-${f.label}`}
                  field={f}
                  values={inner}
                  disabled={disabled}
                  onChange={(next) => set(next)}
                />
              ))}
            </div>
          ) : null}
        </fieldset>
      );
    }
  }
}

/** One exact section, off (automatic) until the owner opts in. */
export function DesignSectionControls({
  section,
  layers,
  disabled,
  onChange,
}: {
  section: Section;
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
}) {
  const values = layers?.[section] as Values | undefined;
  const title = sectionTitle(section);
  return (
    <div className="space-y-2.5">
      <LayerSwitch
        strong
        label={title}
        checked={Boolean(values)}
        disabled={disabled}
        onChange={(on) =>
          onChange(
            withLayerSection(
              layers,
              section,
              on ? structuredClone(SECTION_DEFAULTS[section]) : undefined,
            ),
          )
        }
      />
      {values ? (
        <div className="grid grid-cols-2 gap-2">
          {FIELDS[section]().map((field) => (
            <FieldControl
              key={`${field.key}-${field.label}`}
              field={field}
              values={values}
              disabled={disabled}
              onChange={(next) => onChange(withLayerSection(layers, section, next))}
            />
          ))}
        </div>
      ) : null}
    </div>
  );
}

type LayerProps = {
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
};

function Sections({ sections, ...props }: LayerProps & { sections: Section[] }) {
  return (
    <div className="space-y-4">
      {sections.map((section) => (
        <DesignSectionControls key={section} section={section} {...props} />
      ))}
    </div>
  );
}

/** Ratings layer: the exact info line. */
export function RatingsLayerControls(props: LayerProps) {
  return <Sections sections={["info"]} {...props} />;
}

/** Ribbon layer: a notch or diagonal sash. */
export function RibbonLayerControls(props: LayerProps) {
  return <Sections sections={["notch", "sash"]} {...props} />;
}
