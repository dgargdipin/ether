import { Button, Input, Popover, cn } from "@braedonsaunders/appkit-ui";
import { Check, ChevronDown, LayoutGrid, Pencil, Plus, Trash2, X } from "lucide-react";
import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { consoleImage, consoleImageNeedsFetch } from "../../../lib/api";
import type { TitleCard } from "../../../lib/contract";
import {
  applyPresetById,
  availableBuiltinPresets,
  detectPresetId,
  normalizeOverlays,
  previewURL,
  type Overlays,
  type StudioPreset,
} from "../model";

export type PresetsPopoverProps = {
  settings: Overlays;
  customPresets: StudioPreset[];
  title: TitleCard | null;
  user: number | null;
  lang: string;
  nonce: number;
  scopeLibrary?: string;
  scopeClient?: string;
  disabled?: boolean;
  savingPresets?: boolean;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  hideTrigger?: boolean;
  onApplyPreset: (presetId: string) => void;
  onSaveCustomPreset: (name: string) => Promise<void> | void;
  onRenameCustomPreset: (id: string, name: string) => Promise<void> | void;
  onDeleteCustomPreset: (id: string) => Promise<void> | void;
};

function PresetPlaceholderThumb({ id }: { id: string }) {
  const palette =
    id === "tinted_sash"
      ? "from-[#523d58] via-[#283148] to-[#181e2c]"
      : id === "scorebar_notch"
        ? "from-[#27534a] via-[#1d3532] to-[#101e1c]"
        : id === "clean_sash"
          ? "from-[#324964] via-[#1b2838] to-[#0e1620]"
          : id === "original_min"
            ? "from-[#475569] via-[#1e293b] to-[#0f172a]"
            : id === "spotlight_solid"
              ? "from-[#2d584d] via-[#1f3b33] to-[#101e19]"
              : id === "clean_posters"
                ? "from-[#4b6770] via-[#253b42] to-[#101b20]"
                : "from-[#49636b] via-[#243740] to-[#111b22]";

  const hasNotch = id === "frosted_notch" || id === "scorebar_notch";
  const hasSash = id === "tinted_sash" || id === "clean_sash";
  const hasScoreBar = id === "scorebar_notch";
  const hasFooter = id !== "clean_posters";

  return (
    <div
      aria-hidden="true"
      className={cn("relative h-full w-full overflow-hidden bg-gradient-to-b", palette)}
    >
      <span className="absolute left-1/2 top-3 h-5 w-5 -translate-x-1/2 rounded-full bg-white/15 blur-[2px]" />
      {hasNotch ? (
        <span className="absolute left-1/2 top-0 h-1.5 w-6 -translate-x-1/2 rounded-b-sm bg-white/35" />
      ) : null}
      {hasSash ? (
        <span className="absolute -left-3 top-2 h-2 w-10 -rotate-45 bg-[#d4a574]/85" />
      ) : null}
      {id === "original_min" ? (
        <span className="absolute right-1 top-0 h-3 w-2.5 rounded-b-[2px] bg-white/30" />
      ) : null}
      {hasScoreBar ? (
        <span className="absolute inset-x-1.5 bottom-1.5 h-2 rounded-sm bg-gradient-to-r from-[#eab308] via-[#eab308]/75 to-white/20" />
      ) : hasFooter ? (
        <span
          className={cn(
            "absolute inset-x-1.5 bottom-1.5 h-2 rounded-sm",
            id === "spotlight_solid" ? "bg-[#d4a574]/85" : "bg-white/25",
          )}
        />
      ) : null}
    </div>
  );
}

function PresetPreviewThumb({ id, url }: { id: string; url: string | null }) {
  const needsFetch = consoleImageNeedsFetch(url);
  const [blobUrl, setBlobUrl] = useState<string | null>(null);
  const [loadedUrl, setLoadedUrl] = useState<string | null>(null);
  const [failedUrl, setFailedUrl] = useState<string | null>(null);

  useEffect(() => {
    if (!needsFetch || !url) {
      setBlobUrl(null);
      return;
    }
    let objectUrl: string | null = null;
    const ctl = new AbortController();
    consoleImage(url, ctl.signal)
      .then(async (response) => {
        const blob = await response.blob();
        if (ctl.signal.aborted) return;
        objectUrl = URL.createObjectURL(blob);
        setBlobUrl(objectUrl);
      })
      .catch(() => {
        if (!ctl.signal.aborted) setFailedUrl(url);
      });
    return () => {
      ctl.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
      setBlobUrl(null);
    };
  }, [needsFetch, url]);

  const resolvedSrc = needsFetch ? blobUrl : url;
  const failed =
    Boolean(url) && (failedUrl === url || (resolvedSrc !== null && failedUrl === resolvedSrc));
  const ready = Boolean(resolvedSrc) && !failed && loadedUrl === resolvedSrc;
  const imgRef = useCallback(
    (img: HTMLImageElement | null) => {
      if (img && resolvedSrc && img.complete && img.naturalWidth > 0) setLoadedUrl(resolvedSrc);
    },
    [resolvedSrc],
  );

  return (
    <div className="relative h-full w-full">
      <PresetPlaceholderThumb id={id} />
      {resolvedSrc && !failed ? (
        <img
          ref={imgRef}
          src={resolvedSrc}
          alt=""
          aria-hidden="true"
          loading="eager"
          decoding="async"
          draggable={false}
          onLoad={() => setLoadedUrl(resolvedSrc)}
          onError={() => setFailedUrl(url ?? resolvedSrc)}
          className={cn(
            "absolute inset-0 block h-full w-full select-none object-cover transition-opacity duration-200",
            ready ? "opacity-100" : "opacity-0",
          )}
        />
      ) : null}
    </div>
  );
}

export function PresetsPopover({
  settings,
  customPresets,
  title,
  user,
  lang,
  nonce,
  scopeLibrary,
  scopeClient,
  disabled = false,
  savingPresets = false,
  open: controlledOpen,
  onOpenChange,
  hideTrigger = false,
  onApplyPreset,
  onSaveCustomPreset,
  onRenameCustomPreset,
  onDeleteCustomPreset,
}: PresetsPopoverProps) {
  const { locale } = useLocale();
  const [internalOpen, setInternalOpen] = useState(false);
  const isOpen = controlledOpen ?? internalOpen;
  const setOpen = (next: boolean) => {
    setInternalOpen(next);
    onOpenChange?.(next);
    if (!next) {
      setCreating(false);
      setNewName("");
      setRenamingId(null);
      setRenameDraft("");
    }
  };

  const [creating, setCreating] = useState(false);
  const [newName, setNewName] = useState("");
  const [renamingId, setRenamingId] = useState<string | null>(null);
  const [renameDraft, setRenameDraft] = useState("");

  const builtinPresets = useMemo(
    () => availableBuiltinPresets(customPresets),
    [customPresets, locale],
  );
  const allPresets = useMemo(
    () => [...customPresets, ...builtinPresets],
    [customPresets, builtinPresets],
  );
  const activeId = useMemo(
    () => detectPresetId(settings, allPresets),
    [settings, allPresets, locale],
  );

  const ratingSourcesKey = useMemo(
    () => (settings.ratingSources ? settings.ratingSources.join(",") : ""),
    [settings.ratingSources],
  );
  const titleKey = title?.key ?? "";

  const previewItems = useMemo(() => {
    if (!isOpen) return { custom: [], builtin: [] };
    const ratingSources = ratingSourcesKey ? ratingSourcesKey.split(",") : null;
    const base = normalizeOverlays({ ratingSources });
    const scopeOpts = {
      library: scopeLibrary || undefined,
      client: scopeClient || undefined,
    };
    const build = (list: readonly StudioPreset[]) =>
      list.map((preset) => ({
        preset,
        url: titleKey
          ? previewURL(
              applyPresetById(base, preset.id, allPresets),
              titleKey,
              user,
              lang,
              nonce,
              scopeOpts,
            )
          : null,
      }));
    return {
      custom: build(customPresets),
      builtin: build(builtinPresets),
    };
  }, [
    isOpen,
    customPresets,
    builtinPresets,
    allPresets,
    titleKey,
    user,
    lang,
    nonce,
    scopeLibrary,
    scopeClient,
    ratingSourcesKey,
    locale,
  ]);

  const handleCreateSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const trimmed = newName.trim();
    if (!trimmed || savingPresets) return;
    await onSaveCustomPreset(trimmed);
    setNewName("");
    setCreating(false);
  };

  const handleRenameSubmit = async (e: FormEvent, id: string) => {
    e.preventDefault();
    const trimmed = renameDraft.trim();
    if (!trimmed || savingPresets) return;
    await onRenameCustomPreset(id, trimmed);
    setRenamingId(null);
    setRenameDraft("");
  };

  const trigger = hideTrigger ? (
    <span className="pointer-events-none block h-0 w-0" aria-hidden="true" />
  ) : (
    <Button
      size="sm"
      variant={isOpen ? "secondary" : "outline"}
      className="h-8 shrink-0 gap-1.5 px-2.5 text-xs"
      disabled={disabled}
      aria-haspopup="dialog"
      aria-expanded={isOpen}
      onClick={() => setOpen(!isOpen)}
    >
      <LayoutGrid size={14} className="shrink-0" aria-hidden="true" />
      <span>{t("Presets")}</span>
      <ChevronDown size={12} className="shrink-0 text-fg-subtle" aria-hidden="true" />
    </Button>
  );

  const renderPresetCard = (preset: StudioPreset, url: string | null, isCustom: boolean) => {
    const active = activeId === preset.id;
    const isRenaming = renamingId === preset.id;

    return (
      <div
        key={preset.id}
        className={cn(
          "group relative flex flex-col gap-1 rounded-lg border p-1.5 transition-all",
          active
            ? "border-primary bg-primary/10 text-fg shadow-sm"
            : "border-border/70 bg-surface/70 text-fg-muted hover:border-border-strong hover:bg-surface hover:text-fg",
        )}
      >
        <button
          type="button"
          disabled={disabled}
          title={preset.description || preset.name}
          aria-pressed={active}
          onClick={() => {
            onApplyPreset(preset.id);
            setOpen(false);
          }}
          className={cn(
            "flex flex-col items-center gap-1 text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary rounded-md",
            disabled ? "cursor-not-allowed opacity-55" : "cursor-pointer",
          )}
        >
          <div
            className={cn(
              "relative aspect-[2/3] w-full overflow-hidden rounded-md bg-black/40 transition-transform",
              active
                ? "ring-2 ring-primary ring-offset-1 ring-offset-bg"
                : "ring-1 ring-white/10 group-hover:scale-[1.02]",
            )}
          >
            <PresetPreviewThumb id={preset.id} url={url} />
            {active ? (
              <span
                aria-hidden="true"
                className="absolute right-1 top-1 flex h-4 w-4 items-center justify-center rounded-full bg-primary text-primary-fg shadow"
              >
                <Check size={10} strokeWidth={3} />
              </span>
            ) : null}
          </div>
          {!isRenaming ? (
            <span
              className={cn(
                "w-full truncate text-center text-[11px] leading-tight",
                active ? "font-semibold text-fg" : "font-medium",
              )}
            >
              {preset.name}
            </span>
          ) : null}
        </button>

        {isCustom && !isRenaming ? (
          <div className="flex items-center justify-center gap-1 pt-0.5">
            <button
              type="button"
              disabled={disabled || savingPresets}
              aria-label={t("Rename {name}", { name: preset.name })}
              title={t("Rename")}
              onClick={(e) => {
                e.stopPropagation();
                setRenamingId(preset.id);
                setRenameDraft(preset.name);
              }}
              className="inline-flex h-6 w-6 items-center justify-center rounded text-fg-muted transition-colors hover:bg-surface-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary"
            >
              <Pencil size={11} />
            </button>
            <button
              type="button"
              disabled={disabled || savingPresets}
              aria-label={t("Delete {name}", { name: preset.name })}
              title={t("Delete")}
              onClick={(e) => {
                e.stopPropagation();
                void onDeleteCustomPreset(preset.id);
              }}
              className="inline-flex h-6 w-6 items-center justify-center rounded text-fg-muted transition-colors hover:bg-danger/10 hover:text-danger focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary"
            >
              <Trash2 size={11} />
            </button>
          </div>
        ) : null}

        {isCustom && isRenaming ? (
          <form
            onSubmit={(e) => void handleRenameSubmit(e, preset.id)}
            className="flex items-center gap-1 pt-0.5"
            onClick={(e) => e.stopPropagation()}
          >
            <Input
              autoFocus
              value={renameDraft}
              maxLength={80}
              aria-label={t("Preset name")}
              className="h-6 min-w-0 flex-1 px-1.5 text-[11px]"
              onChange={(e) => setRenameDraft(e.currentTarget.value)}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  e.stopPropagation();
                  setRenamingId(null);
                  setRenameDraft("");
                }
              }}
            />
            <button
              type="submit"
              disabled={!renameDraft.trim() || savingPresets}
              aria-label={t("Save")}
              className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded bg-primary text-primary-fg disabled:opacity-50"
            >
              <Check size={11} />
            </button>
            <button
              type="button"
              aria-label={t("Cancel")}
              onClick={() => {
                setRenamingId(null);
                setRenameDraft("");
              }}
              className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded text-fg-muted hover:bg-surface-hover hover:text-fg"
            >
              <X size={11} />
            </button>
          </form>
        ) : null}
      </div>
    );
  };

  return (
    <Popover
      open={isOpen}
      onOpenChange={setOpen}
      align={hideTrigger ? "end" : "start"}
      className="z-[80] w-[430px] max-w-[calc(100vw-2rem)] p-3"
      trigger={trigger}
    >
      <div role="region" aria-label={t("Presets")} className="space-y-3">
        <div className="flex items-center justify-between gap-2">
          <span className="text-xs font-semibold text-fg">{t("Presets")}</span>
          {!creating ? (
            <Button
              size="sm"
              variant="outline"
              className="h-7 gap-1 px-2 text-xs"
              disabled={disabled || savingPresets || customPresets.length >= 32}
              onClick={() => setCreating(true)}
            >
              <Plus size={12} aria-hidden="true" />
              {t("Save as preset")}
            </Button>
          ) : null}
        </div>

        {creating ? (
          <form onSubmit={(e) => void handleCreateSubmit(e)} className="flex items-center gap-1.5">
            <Input
              autoFocus
              value={newName}
              maxLength={80}
              placeholder={t("Preset name")}
              aria-label={t("Preset name")}
              className="h-8 flex-1 text-xs"
              onChange={(e) => setNewName(e.currentTarget.value)}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  e.stopPropagation();
                  setCreating(false);
                  setNewName("");
                }
              }}
            />
            <Button
              type="submit"
              size="sm"
              className="h-8 px-2.5 text-xs"
              disabled={!newName.trim() || savingPresets}
            >
              {t("Save")}
            </Button>
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="h-8 px-2 text-xs"
              onClick={() => {
                setCreating(false);
                setNewName("");
              }}
            >
              {t("Cancel")}
            </Button>
          </form>
        ) : null}

        <div className="app-scroll max-h-[min(62vh,440px)] space-y-3 overflow-y-auto pr-0.5">
          {previewItems.custom.length > 0 ? (
            <div className="space-y-1.5">
              <div className="text-[10px] font-semibold uppercase tracking-wider text-fg-subtle">
                {t("Your presets")}
              </div>
              <div className="grid grid-cols-3 gap-2 sm:grid-cols-4">
                {previewItems.custom.map(({ preset, url }) => renderPresetCard(preset, url, true))}
              </div>
            </div>
          ) : null}

          <div className="space-y-1.5">
            {previewItems.custom.length > 0 ? (
              <div className="text-[10px] font-semibold uppercase tracking-wider text-fg-subtle">
                {t("Built-in")}
              </div>
            ) : null}
            <div className="grid grid-cols-3 gap-2 sm:grid-cols-4">
              {previewItems.builtin.map(({ preset, url }) => renderPresetCard(preset, url, false))}
            </div>
          </div>
        </div>
      </div>
    </Popover>
  );
}
