import { Button, SearchSelect, Switch } from "@braedonsaunders/appkit-ui";
import { RotateCcw } from "lucide-react";
import { useId } from "react";
import { ColorPicker } from "../../../components/ColorPicker";
import { ScrubNumber } from "../../../components/studio";
import { t } from "../../../i18n";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import { apiFetch } from "../../../lib/api";
import { useAsync } from "../../../lib/hooks";
import {
  ART_FRAME_DEFAULT,
  BORDER_LAYER_DEFAULT,
  BOTTOM_SHADE_DEFAULT,
  LOGO_BOX_DEFAULT,
  TITLE_TEXT_DEFAULT,
  TITLE_TEXT_LIMITS,
  TOP_SHADE_DEFAULT,
  withLayerSection,
  type ArtFrame,
  type BorderLayer,
  type DesignFont,
  type DesignLayers,
  type LogoBox,
  type Shade,
  type TitleText,
} from "../designLayers";

const BORDER_SWATCHES = ["#ffffff", "#000000", "#d4a574", "#38bdf8", "#dc2626", "#f5c451"];

/**
 * Inspector controls for the exact layer model. Each section starts on
 * "Automatic" (absent) and the owner opts in, so existing designs keep their
 * look until someone edits them. Imported PostersPlus designs land here too.
 */

const pct = (v: number) => Math.round(v * 1000) / 10;
const frac = (v: number) => Math.round(v * 10) / 1000;
const TITLE_ONLY_FONTS: DesignFont[] = [
  { id: "bebasneue", label: "Bebas Neue", licence: "OFL-1.1" },
  { id: "anton", label: "Anton", licence: "OFL-1.1" },
];

/** A labelled switch. appkit's Switch renders its own <label>, so never wrap it in one. */
export function LayerSwitch({
  label,
  checked,
  disabled,
  strong,
  onChange,
}: {
  label: string;
  checked: boolean;
  disabled?: boolean;
  strong?: boolean;
  onChange: (on: boolean) => void;
}) {
  const id = useId();
  return (
    <div className="col-span-full flex items-center justify-between gap-3">
      <label
        htmlFor={id}
        className={`cursor-pointer text-xs text-fg${strong ? " font-medium" : ""}`}
      >
        {label}
      </label>
      <Switch
        id={id}
        aria-label={label}
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.currentTarget.checked)}
      />
    </div>
  );
}

const ToggleHeader = (props: Omit<Parameters<typeof LayerSwitch>[0], "strong">) => (
  <LayerSwitch strong {...props} />
);

function Segmented<T extends string>({
  label,
  value,
  options,
  disabled,
  onChange,
}: {
  label: string;
  value: T;
  options: { value: T; label: string }[];
  disabled?: boolean;
  onChange: (v: T) => void;
}) {
  return (
    <div className="space-y-1">
      <p className="text-[11px] text-fg-muted">{label}</p>
      <div className="metadata-view-switch w-full" role="group" aria-label={label}>
        {options.map((o) => (
          <button
            key={o.value}
            type="button"
            className="flex-1 justify-center"
            aria-pressed={value === o.value}
            disabled={disabled}
            onClick={() => onChange(o.value)}
          >
            {o.label}
          </button>
        ))}
      </div>
    </div>
  );
}

/** Label font for every text the builtin layers draw. */
export function LayerFontControl({
  layers,
  disabled,
  onChange,
}: {
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
}) {
  return (
    <DesignFontPicker
      label={t("Label font")}
      value={layers?.font ?? ""}
      automatic
      disabled={disabled}
      onChange={(font) => onChange(withLayerSection(layers, "font", font || undefined))}
    />
  );
}

function DesignFontPicker({
  label,
  value,
  automatic,
  allowTitleFonts,
  disabled,
  onChange,
}: {
  label: string;
  value: string;
  automatic?: boolean;
  allowTitleFonts?: boolean;
  disabled?: boolean;
  onChange: (font: string) => void;
}) {
  const id = useId();
  const fonts = useAsync(
    async (signal) =>
      (await apiFetch<{ fonts?: DesignFont[] | null }>("/discovery/overlays/fonts", { signal }))
        .fonts ?? [],
    [],
  );
  const choices = (fonts.data ?? []).filter(
    (font) => allowTitleFonts || !TITLE_ONLY_FONTS.some((titleFont) => titleFont.id === font.id),
  );
  if (allowTitleFonts) {
    choices.push(
      ...TITLE_ONLY_FONTS.filter((font) => !choices.some((choice) => choice.id === font.id)),
    );
  }
  const options = [
    ...(automatic ? [{ value: "", label: t("Automatic") }] : []),
    ...choices.map((f) => ({
      value: f.id,
      label: f.label,
      hint: f.licence || undefined,
    })),
  ];
  if (value && !options.some((o) => o.value === value))
    options.push({ value, label: value, hint: fonts.loading ? undefined : t("Not installed") });
  return (
    <div className="space-y-1">
      <label htmlFor={id} className="block text-[11px] text-fg-muted">
        {label}
      </label>
      <SearchSelect
        id={id}
        ariaLabel={label}
        triggerClassName="h-8 min-h-0"
        value={value}
        disabled={disabled}
        options={options}
        onChange={onChange}
        {...searchSelectLabels()}
      />
    </div>
  );
}

export function TitleTextControls({
  layers,
  disabled,
  onChange,
}: {
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
}) {
  const enabled = layers?.titleText !== undefined;
  const title = { ...TITLE_TEXT_DEFAULT, ...layers?.titleText };
  const sectionLabel = t("Title when a logo is unavailable");
  const set = (patch: TitleText) =>
    onChange(withLayerSection(layers, "titleText", { ...title, ...patch }));
  const fractions = [
    { key: "size", label: t("Size") },
    { key: "lineHeight", label: t("Line height") },
    { key: "bottom", label: t("Bottom") },
    { key: "shadow", label: t("Shadow offset") },
  ] as const;
  return (
    <fieldset aria-label={sectionLabel} className="min-w-0 space-y-2.5">
      <ToggleHeader
        label={sectionLabel}
        checked={enabled}
        disabled={disabled}
        onChange={(on) =>
          onChange(withLayerSection(layers, "titleText", on ? TITLE_TEXT_DEFAULT : undefined))
        }
      />
      {enabled ? (
        <>
          <DesignFontPicker
            label={t("Font")}
            value={title.font}
            allowTitleFonts
            disabled={disabled}
            onChange={(font) => set({ font })}
          />
          <LayerSwitch
            label={t("Uppercase")}
            checked={title.uppercase}
            disabled={disabled}
            onChange={(uppercase) => set({ uppercase })}
          />
          <div className="grid grid-cols-2 gap-2">
            <ScrubNumber
              label={t("Max lines")}
              value={title.maxLines}
              min={TITLE_TEXT_LIMITS.maxLines[0]}
              max={TITLE_TEXT_LIMITS.maxLines[1]}
              disabled={disabled}
              onChange={(maxLines) => set({ maxLines: Math.round(maxLines) })}
            />
            {fractions.map(({ key, label }) => (
              <ScrubNumber
                key={key}
                label={label}
                value={title[key] * 100}
                min={pct(TITLE_TEXT_LIMITS[key][0])}
                max={pct(TITLE_TEXT_LIMITS[key][1])}
                step={0.01}
                unit="%"
                disabled={disabled}
                onChange={(v) => set({ [key]: Math.round(v * 100) / 10000 })}
              />
            ))}
          </div>
        </>
      ) : null}
    </fieldset>
  );
}

/** Logo box on the logo layer: the clearlogo fits inside, centred across. */
export function LogoBoxControls({
  layers,
  disabled,
  onChange,
}: {
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
}) {
  const box = layers?.logo;
  const set = (patch: Partial<LogoBox>) =>
    onChange(withLayerSection(layers, "logo", { ...(box ?? LOGO_BOX_DEFAULT), ...patch }));
  return (
    <div className="space-y-2.5">
      <ToggleHeader
        label={t("Exact logo box")}
        checked={Boolean(box)}
        disabled={disabled}
        onChange={(on) =>
          onChange(withLayerSection(layers, "logo", on ? { ...LOGO_BOX_DEFAULT } : undefined))
        }
      />
      {box ? (
        <>
          <div className="grid grid-cols-2 gap-2">
            <ScrubNumber
              label={t("Max W")}
              ariaLabel={t("Logo maximum width")}
              value={pct(box.maxWidth)}
              min={5}
              max={150}
              step={0.5}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ maxWidth: frac(v) })}
            />
            <ScrubNumber
              label={t("Max H")}
              ariaLabel={t("Logo maximum height")}
              value={pct(box.maxHeight)}
              min={2}
              max={100}
              step={0.5}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ maxHeight: frac(v) })}
            />
            <ScrubNumber
              label={t("Bottom")}
              ariaLabel={t("Logo line from the bottom")}
              value={pct(box.bottom)}
              min={0}
              max={100}
              step={0.5}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ bottom: frac(v) })}
            />
            {box.anchor === "center" ? (
              <ScrubNumber
                label={t("Box H")}
                ariaLabel={t("Logo centring box height")}
                value={pct(box.capHeight)}
                min={2}
                max={100}
                step={0.5}
                unit="%"
                disabled={disabled}
                onChange={(v) => set({ capHeight: frac(v) })}
              />
            ) : null}
          </div>
          <Segmented<LogoBox["anchor"]>
            label={t("Logo sits")}
            value={box.anchor}
            disabled={disabled}
            options={[
              { value: "center", label: t("Centred in box") },
              { value: "bottom", label: t("On the line") },
            ]}
            onChange={(anchor) =>
              set({
                anchor,
                ...(anchor === "bottom" ? { vAlign: undefined } : {}),
              })
            }
          />
          <Segmented<NonNullable<LogoBox["colorMode"]> | "">
            label={t("Logo color")}
            value={box.colorMode ?? ""}
            disabled={disabled}
            options={[
              { value: "", label: t("Original") },
              { value: "white", label: t("White") },
              { value: "match", label: t("Match poster") },
              { value: "hex", label: t("Custom") },
            ]}
            onChange={(colorMode) =>
              set({
                colorMode: colorMode || undefined,
                colorHex: colorMode === "hex" ? box.colorHex || "#ffffff" : undefined,
              })
            }
          />
          {box.colorMode === "hex" ? (
            <div className="flex">
              <ColorPicker
                disabled={disabled}
                label={t("Logo tint")}
                value={box.colorHex || "#ffffff"}
                swatches={BORDER_SWATCHES}
                onChange={(colorHex) => set({ colorHex })}
              />
            </div>
          ) : null}
          <Segmented<NonNullable<LogoBox["hAlign"]> | "">
            label={t("Horizontal align")}
            value={box.hAlign || "center"}
            disabled={disabled}
            options={[
              { value: "left", label: t("Left") },
              { value: "center", label: t("Center") },
              { value: "right", label: t("Right") },
            ]}
            onChange={(hAlign) => set({ hAlign: hAlign === "center" ? undefined : hAlign })}
          />
          {box.anchor === "center" ? (
            <Segmented<NonNullable<LogoBox["vAlign"]> | "">
              label={t("Vertical align")}
              value={box.vAlign || "center"}
              disabled={disabled}
              options={[
                { value: "top", label: t("Top") },
                { value: "center", label: t("Center") },
                { value: "bottom", label: t("Bottom") },
              ]}
              onChange={(vAlign) => set({ vAlign: vAlign === "center" ? undefined : vAlign })}
            />
          ) : null}
          <Segmented<NonNullable<LogoBox["shadow"]> | "">
            label={t("Shadow")}
            value={box.shadow ?? ""}
            disabled={disabled}
            options={[
              { value: "", label: t("None") },
              { value: "soft", label: t("Soft") },
              { value: "strong", label: t("Strong") },
              { value: "wide", label: t("Wide") },
            ]}
            onChange={(shadow) => set({ shadow: shadow || undefined })}
          />
        </>
      ) : null}
    </div>
  );
}

/** Poster zoom/shift framing and crisp edge border. */
export function PosterFramingControls({
  layers,
  disabled,
  onChange,
}: {
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
}) {
  const frame: Required<ArtFrame> = {
    zoom: layers?.frame?.zoom ?? ART_FRAME_DEFAULT.zoom,
    shiftX: layers?.frame?.shiftX ?? ART_FRAME_DEFAULT.shiftX,
    shiftY: layers?.frame?.shiftY ?? ART_FRAME_DEFAULT.shiftY,
  };
  const hasFraming = frame.zoom !== 1 || frame.shiftX !== 0 || frame.shiftY !== 0;
  const setFrame = (patch: Partial<ArtFrame>) => {
    const next = { ...frame, ...patch };
    const active = next.zoom !== 1 || next.shiftX !== 0 || next.shiftY !== 0;
    onChange(withLayerSection(layers, "frame", active ? next : undefined));
  };
  const border = layers?.border;
  const setBorder = (patch: Partial<BorderLayer>) =>
    onChange(withLayerSection(layers, "border", { ...(border ?? BORDER_LAYER_DEFAULT), ...patch }));

  return (
    <div className="space-y-3">
      <div className="space-y-1.5">
        <div className="flex items-center justify-between gap-2">
          <span className="text-[11px] font-medium text-fg-muted">{t("Artwork framing")}</span>
          {hasFraming ? (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={disabled}
              aria-label={t("Reset artwork framing")}
              className="h-6 gap-1 px-1.5 text-[11px] text-fg-muted hover:text-fg"
              onClick={() => onChange(withLayerSection(layers, "frame", undefined))}
            >
              <RotateCcw size={11} />
              {t("Reset")}
            </Button>
          ) : null}
        </div>
        <div className="grid grid-cols-3 gap-2">
          <ScrubNumber
            label={t("Zoom")}
            ariaLabel={t("Poster zoom")}
            value={Math.round(frame.zoom * 100)}
            min={100}
            max={200}
            step={1}
            unit="%"
            disabled={disabled}
            onChange={(v) => setFrame({ zoom: Math.round(v) / 100 })}
          />
          <ScrubNumber
            label={t("Shift X")}
            ariaLabel={t("Poster horizontal shift")}
            value={Math.round(frame.shiftX * 100)}
            min={-50}
            max={50}
            step={1}
            unit="%"
            disabled={disabled}
            onChange={(v) => setFrame({ shiftX: Math.round(v) / 100 })}
          />
          <ScrubNumber
            label={t("Shift Y")}
            ariaLabel={t("Poster vertical shift")}
            value={Math.round(frame.shiftY * 100)}
            min={-50}
            max={50}
            step={1}
            unit="%"
            disabled={disabled}
            onChange={(v) => setFrame({ shiftY: Math.round(v) / 100 })}
          />
        </div>
      </div>
      <ToggleHeader
        label={t("Poster border")}
        checked={Boolean(border && border.width > 0)}
        disabled={disabled}
        onChange={(on) =>
          onChange(withLayerSection(layers, "border", on ? { ...BORDER_LAYER_DEFAULT } : undefined))
        }
      />
      {border && border.width > 0 ? (
        <div className="grid grid-cols-2 gap-2">
          <ScrubNumber
            label={t("Width")}
            ariaLabel={t("Border width")}
            value={border.width}
            min={1}
            max={40}
            step={1}
            unit="px"
            disabled={disabled}
            onChange={(w) => setBorder({ width: Math.round(w) })}
          />
          <ColorPicker
            label={t("Border color")}
            value={border.color || "#ffffff"}
            swatches={BORDER_SWATCHES}
            disabled={disabled}
            onChange={(color) => setBorder({ color })}
          />
        </div>
      ) : null}
    </div>
  );
}

function ShadeControls({
  label,
  shade,
  fallback,
  disabled,
  onChange,
}: {
  label: string;
  shade: Shade | undefined;
  fallback: Shade;
  disabled?: boolean;
  onChange: (shade: Shade | undefined) => void;
}) {
  const set = (patch: Partial<Shade>) => onChange({ ...(shade ?? fallback), ...patch });
  return (
    <div className="space-y-2.5">
      <ToggleHeader
        label={label}
        checked={Boolean(shade)}
        disabled={disabled}
        onChange={(on) => onChange(on ? { ...fallback } : undefined)}
      />
      {shade ? (
        <>
          <div className="grid grid-cols-2 gap-2">
            <ScrubNumber
              label={t("Matte")}
              ariaLabel={t("{shade} matte", { shade: label })}
              value={pct(shade.matte ?? 0)}
              min={0}
              max={50}
              step={1}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ matte: frac(v) })}
            />
            <ScrubNumber
              label={t("Fade")}
              ariaLabel={t("{shade} height", { shade: label })}
              value={pct(shade.height)}
              min={0}
              max={100}
              step={0.5}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ height: frac(v) })}
            />
            <ScrubNumber
              label={t("Edge")}
              ariaLabel={t("{shade} opacity at the edge", { shade: label })}
              value={Math.round(shade.opacity * 100)}
              min={0}
              max={100}
              step={1}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ opacity: v / 100 })}
            />
            <ScrubNumber
              label={t("Curve")}
              ariaLabel={t("{shade} curve", { shade: label })}
              value={shade.curve}
              min={0.2}
              max={4}
              step={0.05}
              disabled={disabled || shade.fade === "smooth"}
              onChange={(v) => set({ curve: Math.round(v * 100) / 100 })}
            />
          </div>
          <div className="grid grid-cols-2 gap-2">
            <LayerSwitch
              label={t("Smooth fade")}
              checked={shade.fade === "smooth"}
              disabled={disabled}
              onChange={(on) => set({ fade: on ? "smooth" : undefined })}
            />
            <ScrubNumber
              label={t("Frost")}
              ariaLabel={t("{shade} frost", { shade: label })}
              value={pct(shade.frost ?? 0)}
              min={0}
              max={100}
              step={1}
              unit="%"
              disabled={disabled}
              onChange={(v) => set({ frost: frac(v) })}
            />
          </div>
          <Segmented<Shade["tint"]>
            label={t("Colour")}
            value={shade.tint}
            disabled={disabled}
            options={[
              { value: "", label: t("Black") },
              { value: "poster", label: t("From poster") },
            ]}
            onChange={(tint) => set({ tint })}
          />
          <LayerSwitch
            label={t("Only with a ribbon")}
            checked={Boolean(shade.withRibbon)}
            disabled={disabled}
            onChange={(on) => set({ withRibbon: on || undefined })}
          />
          <LayerSwitch
            label={t("Black shade with ribbon")}
            checked={Boolean(shade.plainWithRibbon)}
            disabled={disabled}
            onChange={(on) => set({ plainWithRibbon: on || undefined })}
          />
        </>
      ) : null}
    </div>
  );
}

/** Shade options on the vignette layer. */
export function ShadeBandControls({
  layers,
  disabled,
  onChange,
}: {
  layers: DesignLayers | undefined;
  disabled?: boolean;
  onChange: (layers: DesignLayers | undefined) => void;
}) {
  return (
    <div className="space-y-4">
      <LayerSwitch
        label={t("Shade posters that already include their title")}
        checked={layers?.shadeOnOriginal === true}
        disabled={disabled}
        onChange={(on) => onChange(withLayerSection(layers, "shadeOnOriginal", on))}
      />
      <ShadeControls
        label={t("Top shade")}
        shade={layers?.topShade}
        fallback={TOP_SHADE_DEFAULT}
        disabled={disabled}
        onChange={(s) => onChange(withLayerSection(layers, "topShade", s))}
      />
      <ShadeControls
        label={t("Bottom shade")}
        shade={layers?.bottomShade}
        fallback={BOTTOM_SHADE_DEFAULT}
        disabled={disabled}
        onChange={(s) => onChange(withLayerSection(layers, "bottomShade", s))}
      />
    </div>
  );
}
