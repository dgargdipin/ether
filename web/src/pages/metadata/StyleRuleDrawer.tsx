import { Button, Input, SearchSelect, Switch } from "@braedonsaunders/appkit-ui";
import { Trash2 } from "lucide-react";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import {
  CLIENT_OPTIONS,
  availableBuiltinPresets,
  clientLabel,
  type ArtworkMode,
  type QualityStyle,
  type RatingLayout,
  type RibbonShape,
  type StudioPreset,
  type StyleOverride,
  type StyleRule,
} from "./model";
import { makeStudioId } from "./studio/elements";

export function ruleDisplayName(rule: StyleRule): string {
  if (rule.name?.trim()) return rule.name.trim();
  const parts: string[] = [];
  if (rule.library?.trim()) parts.push(rule.library.trim());
  if (rule.client?.trim()) parts.push(clientLabel(rule.client));
  return parts.length ? parts.join(" · ") : t("Custom rule");
}

export function ruleSummary(rule: StyleRule, customPresets: readonly StudioPreset[]): string {
  const parts: string[] = [];
  if (rule.preset) {
    const id = rule.preset.toLowerCase();
    const preset = [...customPresets, ...availableBuiltinPresets(customPresets)].find(
      (preset) => preset.id.toLowerCase() === id,
    );
    parts.push(preset ? preset.name : rule.preset);
  }
  const ov = rule.override;
  if (ov?.landscape === true) parts.push(t("16:9 cards"));
  if (ov?.ratings === false) parts.push(t("No ratings"));
  if (ov?.ratingLayout && ov.ratingLayout !== "off" && !rule.preset) parts.push(ov.ratingLayout);
  if (ov?.ribbonShape === "off") parts.push(t("No ribbons"));
  if (ov?.qualityStyle === "off") parts.push(t("No quality mark"));
  if (ov?.enabled === false) parts.push(t("Overlays off"));
  return parts.length ? parts.join(" · ") : t("Inherits default look");
}

function emptyRule(): StyleRule {
  return {
    id: makeStudioId("rule"),
    name: "",
    library: "",
    client: "",
    preset: "",
    override: {},
  };
}

export function StyleRuleDrawer({
  open,
  rule,
  libraries,
  customPresets = [],
  onClose,
  onSave,
  onDelete,
}: {
  open: boolean;
  rule: StyleRule | null;
  libraries: string[];
  customPresets?: StudioPreset[];
  onClose: () => void;
  onSave: (rule: StyleRule) => void;
  onDelete?: (id: string) => void;
}) {
  const isNew = !rule;
  const [draft, setDraft] = useState<StyleRule>(() => (rule ? structuredClone(rule) : emptyRule()));

  useEffect(() => {
    if (!open) return;
    setDraft(rule ? structuredClone(rule) : emptyRule());
  }, [open, rule]);

  const ov: StyleOverride = draft.override ?? {};
  const setOverride = (patch: Partial<StyleOverride>) => {
    const next: StyleOverride = { ...ov, ...patch };
    for (const [k, v] of Object.entries(next)) {
      if (v === undefined || v === "") {
        delete next[k as keyof StyleOverride];
      }
    }
    setDraft({ ...draft, override: next });
  };

  const libraryChoices = Array.from(
    new Set([
      ...(libraries.length ? libraries : ["Movies", "TV Shows", "Anime", "Kids"]),
      ...(draft.library ? [draft.library] : []),
    ]),
  );

  const hasScope = Boolean(draft.library?.trim() || draft.client?.trim());

  const save = () => {
    if (!hasScope) return;
    onSave({
      ...draft,
      id: draft.id || emptyRule().id,
      name: draft.name?.trim() || "",
      library: draft.library?.trim() || "",
      client: draft.client?.trim() || "",
      preset: draft.preset?.trim() || "",
      override: draft.override ?? {},
    });
    onClose();
  };

  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={isNew ? t("Add style rule") : t("Edit style rule")}
      size="md"
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          <div>
            {!isNew && onDelete ? (
              <Button
                variant="ghost"
                className="text-danger"
                onClick={() => {
                  onDelete(draft.id);
                  onClose();
                }}
              >
                <Trash2 size={14} /> {t("Delete rule")}
              </Button>
            ) : null}
          </div>
          <div className="flex gap-2">
            <Button variant="outline" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button disabled={!hasScope} onClick={save}>
              {t("Save rule")}
            </Button>
          </div>
        </div>
      }
    >
      <div className="space-y-5">
        <div className="space-y-3">
          <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">
            {t("Applies to")}
          </h3>
          <div className="space-y-1.5">
            <label htmlFor="rule-name" className="block text-sm font-medium text-fg">
              {t("Rule name")}
            </label>
            <Input
              id="rule-name"
              placeholder={t("Optional label (e.g. Kids clean posters)")}
              value={draft.name ?? ""}
              onChange={(e) => setDraft({ ...draft, name: e.currentTarget.value })}
            />
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <label htmlFor="rule-library" className="block text-sm font-medium text-fg">
                {t("Library")}
              </label>
              <SearchSelect
                id="rule-library"
                ariaLabel={t("Library")}
                className="w-full"
                value={draft.library ?? ""}
                options={[
                  { value: "", label: t("All libraries") },
                  ...libraryChoices.map((name) => ({ value: name, label: name })),
                ]}
                onChange={(library) => setDraft({ ...draft, library })}
                {...searchSelectLabels()}
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="rule-client" className="block text-sm font-medium text-fg">
                {t("Client app")}
              </label>
              <SearchSelect
                id="rule-client"
                ariaLabel={t("Client app")}
                className="w-full"
                value={draft.client ?? ""}
                options={CLIENT_OPTIONS}
                onChange={(client) => setDraft({ ...draft, client })}
                {...searchSelectLabels()}
              />
            </div>
          </div>
          {!hasScope ? (
            <p className="text-xs text-fg-muted">
              {t("Pick a library, a client app, or both to scope this rule.")}
            </p>
          ) : null}
        </div>

        <div className="space-y-3 border-t border-border pt-4">
          <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">
            {t("Style override")}
          </h3>
          <div className="space-y-1.5">
            <label htmlFor="rule-preset" className="block text-sm font-medium text-fg">
              {t("Base preset")}
            </label>
            <SearchSelect
              id="rule-preset"
              ariaLabel={t("Base preset")}
              className="w-full"
              value={draft.preset ?? ""}
              options={[
                { value: "", label: t("Inherit default design") },
                ...customPresets.map((p) => ({
                  value: p.id,
                  label: p.name,
                  hint: p.description || t("Your presets"),
                })),
                ...availableBuiltinPresets(customPresets).map((p) => ({
                  value: p.id,
                  label: p.name,
                  hint: p.description,
                })),
              ]}
              onChange={(preset) => setDraft({ ...draft, preset })}
              {...searchSelectLabels()}
            />
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <label htmlFor="rule-artwork-mode" className="block text-sm font-medium text-fg">
                {t("Artwork mode")}
              </label>
              <SearchSelect
                id="rule-artwork-mode"
                ariaLabel={t("Artwork mode")}
                className="w-full"
                value={ov.artworkMode ?? ""}
                options={[
                  { value: "", label: t("Inherit") },
                  { value: "textless", label: t("Textless + clearlogo") },
                  { value: "textless_only", label: t("Logoless") },
                  { value: "original", label: t("Original art") },
                ]}
                onChange={(v) => setOverride({ artworkMode: v as ArtworkMode })}
                {...searchSelectLabels()}
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="rule-rating-layout" className="block text-sm font-medium text-fg">
                {t("Ratings display")}
              </label>
              <SearchSelect
                id="rule-rating-layout"
                ariaLabel={t("Ratings display")}
                className="w-full"
                value={ov.ratingLayout ?? ""}
                options={[
                  { value: "", label: t("Inherit") },
                  { value: "frosted_bar", label: t("Frosted bar") },
                  { value: "info_strip", label: t("Soft info strip") },
                  { value: "score_bar", label: t("Score bar") },
                  { value: "minimalist", label: t("Minimalist") },
                  { value: "clean", label: t("Clean text") },
                  { value: "pills", label: t("Source pills") },
                  { value: "outlined_pills", label: t("Outlined pills") },
                  { value: "off", label: t("Off") },
                ]}
                onChange={(v) =>
                  setOverride({
                    ratingLayout: v as RatingLayout,
                    ratings: v === "off" ? false : v ? true : undefined,
                  })
                }
                {...searchSelectLabels()}
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="rule-ribbon-shape" className="block text-sm font-medium text-fg">
                {t("Ribbon shape")}
              </label>
              <SearchSelect
                id="rule-ribbon-shape"
                ariaLabel={t("Ribbon shape")}
                className="w-full"
                value={ov.ribbonShape ?? ""}
                options={[
                  { value: "", label: t("Inherit") },
                  { value: "notch", label: t("Top notch") },
                  { value: "sash", label: t("Corner sash") },
                  { value: "pill", label: t("Corner pill") },
                  { value: "banner", label: t("Banner") },
                  { value: "top_strip", label: t("Top strip") },
                  { value: "bottom_strip", label: t("Bottom strip") },
                  { value: "off", label: t("Off") },
                ]}
                onChange={(v) =>
                  setOverride({
                    ribbonShape: v as RibbonShape,
                    status: v === "off" ? false : v ? true : undefined,
                  })
                }
                {...searchSelectLabels()}
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="rule-quality-style" className="block text-sm font-medium text-fg">
                {t("Quality & age mark")}
              </label>
              <SearchSelect
                id="rule-quality-style"
                ariaLabel={t("Quality & age mark")}
                className="w-full"
                value={ov.qualityStyle ?? ""}
                options={[
                  { value: "", label: t("Inherit") },
                  { value: "bookmark", label: t("Corner bookmark") },
                  { value: "edge_pill", label: t("Edge pill") },
                  { value: "quality_age", label: t("Quality + age pill") },
                  { value: "icon_row", label: t("Badge row") },
                  { value: "media_badges", label: t("Media emblems") },
                  { value: "glass_stack", label: t("Glass stack") },
                  { value: "minimal_icons", label: t("Minimal icons") },
                  { value: "age_only", label: t("Age rating only") },
                  { value: "off", label: t("Off") },
                ]}
                onChange={(v) =>
                  setOverride({
                    qualityStyle: v as QualityStyle,
                    quality: v === "off" ? false : v ? true : undefined,
                  })
                }
                {...searchSelectLabels()}
              />
            </div>
          </div>

          <div className="flex items-center justify-between gap-3 pt-1">
            <div>
              <label htmlFor="rule-landscape" className="block text-sm font-medium text-fg">
                {t("Enable 16:9 landscape cards")}
              </label>
              <p className="text-xs text-fg-muted">
                {t("Style wide backdrop thumbs for Jellyfin, Emby, Vela and Silo rows.")}
              </p>
            </div>
            <Switch
              id="rule-landscape"
              aria-label={t("Enable 16:9 landscape cards")}
              checked={ov.landscape === true}
              onChange={(e) =>
                setOverride({ landscape: e.currentTarget.checked ? true : undefined })
              }
            />
          </div>
        </div>
      </div>
    </Drawer>
  );
}
