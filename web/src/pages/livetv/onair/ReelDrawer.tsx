import { useAppOptional } from "../../../app-context";
import { LinkImport } from "./LinkImport";
import { friendlyMediaError } from "./mediaErrors";
import { Badge, Button, Input, Popover, Select, Switch } from "@braedonsaunders/appkit-ui";
import { MoreHorizontal, Play, UploadCloud } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { MoreOptions } from "../../../components/ConfigSection";
import { SettingsRow } from "../../../components/SettingsRow";
import { DragHandle, SortableList } from "../../../components/Sortable";
import { Segmented } from "../../../components/fields";
import { useUnsavedGuard } from "../../../components/SaveBar";
import { Artwork } from "../../../components/Artwork";
import { errorMessage } from "../../../lib/api";
import { t, tn } from "../../../i18n";
import { PreviewPlayer } from "../../playback/PrerollDrawer";
import { tv, type ChannelSummary } from "../model";
import { onair, type Reel, type ReelClip } from "./model";
const blank = (): Reel => ({
  id: "",
  name: "",
  order: "shuffle",
  repeatHours: 1,
  loudnessMatch: true,
  trimSilence: false,
  clips: [],
  channelIds: [],
});
const runtime = (ms: number) => {
  const seconds = Math.round(ms / 1000);
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
};

function inClipOrder(order: ReelClip[], clips: ReelClip[]): ReelClip[] {
  const remaining = new Map(clips.map((clip) => [clip.id, clip]));
  const replacements = new Map(
    clips.filter((clip) => clip.replaces).map((clip) => [clip.replaces, clip.id]),
  );
  const ordered: ReelClip[] = [];
  const orderedIds = new Set(order.map((clip) => clip.id));
  for (const clip of order) {
    if (
      clip.replacing &&
      replacements.get(clip.replacing) === clip.id &&
      orderedIds.has(clip.replacing)
    )
      continue;
    const id = replacements.get(clip.id) ?? clip.id;
    const fresh = remaining.get(id);
    if (fresh) {
      ordered.push(fresh);
      remaining.delete(id);
    }
  }
  return [...ordered, ...remaining.values()];
}

function clipRenames(saved: Reel, draft: Reel): Map<string, string> {
  const names = new Map(saved.clips.map((clip) => [clip.id, clip.name]));
  return new Map(
    draft.clips
      .filter((clip) => names.has(clip.id) && names.get(clip.id) !== clip.name)
      .map((clip) => [clip.id, clip.name]),
  );
}

function rebaseDraft(saved: Reel, draft: Reel, fresh: Reel): Reel {
  const keep = <K extends keyof Reel>(key: K): Reel[K] =>
    draft[key] !== saved[key] ? draft[key] : fresh[key];
  const renamed = clipRenames(saved, draft);
  const orderChanged =
    saved.clips.length !== draft.clips.length ||
    draft.clips.some((clip, index) => clip.id !== saved.clips[index]?.id);
  const clips = orderChanged ? inClipOrder(draft.clips, fresh.clips) : fresh.clips;
  return {
    ...fresh,
    name: keep("name"),
    order: keep("order"),
    repeatHours: keep("repeatHours"),
    loudnessMatch: keep("loudnessMatch"),
    trimSilence: keep("trimSilence"),
    clips: clips.map((clip) => ({
      ...clip,
      name: renamed.get(clip.id) ?? renamed.get(clip.replaces ?? "") ?? clip.name,
    })),
  };
}

type Editor = { draft: Reel; saved: Reel };
type DrawerSession = {
  write: number;
  requested: number;
  received: number;
  busy: boolean;
  creating?: Promise<Reel>;
};

export function ReelDrawer({
  open,
  reelId = "new",
  onClose,
  onSaved,
}: {
  open: boolean;
  reelId?: string;
  onClose: () => void;
  onSaved?: (reel: Reel) => void;
}) {
  const [{ draft, saved }, renderEditor] = useState<Editor>(() => ({
    draft: blank(),
    saved: blank(),
  }));
  const editor = useRef<Editor>({ draft, saved });
  const session = useRef<DrawerSession | null>(null);
  const [menu, setMenu] = useState<string | null>(null);
  const [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  const videoEncode = useAppOptional()?.boot.capabilities?.["video-encode"] !== false;
  const [preview, setPreview] = useState<string | null>(null),
    [rename, setRename] = useState<string | null>(null);
  const [channels, setChannels] = useState<ChannelSummary[]>([]);
  const upload = useRef<HTMLInputElement>(null),
    replace = useRef<string | null>(null);
  const pendingPreview = useRef<string | null>(null);
  const localPreviews = useRef(new Map<string, string>());
  const dirty = JSON.stringify(draft) !== JSON.stringify(saved);
  useUnsavedGuard(open && dirty);

  function setEditor(next: Editor) {
    editor.current = next;
    renderEditor(next);
  }

  function setDraft(update: (draft: Reel) => Reel) {
    setEditor({ ...editor.current, draft: update(editor.current.draft) });
  }

  function acceptClips(clips: ReelClip[]) {
    const { saved, draft } = editor.current;
    const fresh = { ...saved, clips };
    setEditor({ saved: fresh, draft: rebaseDraft(saved, draft, fresh) });
    const ids = new Set(clips.map((clip) => clip.id));
    for (const [id, url] of localPreviews.current) {
      if (!ids.has(id)) {
        URL.revokeObjectURL(url);
        localPreviews.current.delete(id);
      }
    }
    setPreview((id) => (id && ids.has(id) ? id : null));
    const pending = clips.find((clip) => clip.id === pendingPreview.current);
    if (pending?.status === "ready" && pending.cached) {
      setPreview(pending.id);
      pendingPreview.current = null;
    } else if (!pending || pending.status === "error") {
      pendingPreview.current = null;
    }
  }

  async function refreshClips(active: DrawerSession, id: string, imported = false) {
    if (session.current !== active || !id) return;
    if (imported) active.write++;
    const write = active.write;
    const request = ++active.requested;
    try {
      const result = await onair.reel(id);
      if (session.current !== active || request <= active.received) return;
      if (write !== active.write) {
        if (imported) await refreshClips(active, id, true);
        return;
      }
      active.received = request;
      acceptClips(result.clips);
    } catch (e) {
      if (session.current === active && write === active.write && request > active.received) {
        if (imported) throw e;
        setError(errorMessage(e));
      }
    }
  }

  useEffect(() => {
    if (!open) return;
    const active: DrawerSession = { write: 0, requested: 0, received: 0, busy: false };
    session.current = active;
    setError("");
    setBusy(false);
    setPreview(null);
    setRename(null);
    setMenu(null);
    replace.current = null;
    pendingPreview.current = null;
    const initial = blank();
    setEditor({ draft: initial, saved: initial });
    if (reelId !== "new") {
      void onair
        .reel(reelId)
        .then((r) => {
          if (session.current === active) {
            const { saved, draft } = editor.current;
            setEditor({ saved: r, draft: rebaseDraft(saved, draft, r) });
          }
        })
        .catch((e) => {
          if (session.current === active) setError(errorMessage(e));
        });
    }
    void tv
      .channelSummaries()
      .then((channels) => {
        if (session.current === active) setChannels(channels);
      })
      .catch(() => {});
    return () => {
      session.current = null;
      for (const url of localPreviews.current.values()) URL.revokeObjectURL(url);
      localPreviews.current.clear();
    };
  }, [open, reelId]);

  const converting = draft.clips.some(
    (c) => c.status === "converting" || c.status === "queued" || c.status === "downloading",
  );
  const id = draft.id;
  useEffect(() => {
    const active = session.current;
    if (!open || !converting || !id || !active) return;
    const timer = setInterval(() => void refreshClips(active, id), 500);
    return () => clearInterval(timer);
  }, [open, converting, id]);

  async function persistReel(active: DrawerSession, submitted: Reel, draftAtSubmit = submitted) {
    const before = editor.current.saved;
    const names = clipRenames(before, submitted);
    const write = active.write;
    const read = active.received;
    const result = await onair.saveReel(submitted, names);
    if (session.current !== active) return result;
    const latest = editor.current;
    const submittedDraft = rebaseDraft(before, submitted, latest.saved);
    // Keep the actual submitted values as the comparison for changes made during save.
    const acknowledged = { ...draftAtSubmit, clips: submittedDraft.clips };
    let fresh = result;
    if (write !== active.write || read !== active.received) {
      const confirmed = new Map(result.clips.map((clip) => [clip.id, clip]));
      const clips = latest.saved.clips.map((clip) => ({
        ...clip,
        name: names.has(clip.id) ? (confirmed.get(clip.id)?.name ?? clip.name) : clip.name,
      }));
      fresh = { ...result, clips: inClipOrder(result.clips, clips) };
    }
    active.write++;
    setEditor({ saved: fresh, draft: rebaseDraft(acknowledged, latest.draft, fresh) });
    return fresh;
  }

  async function ensureReel(active: DrawerSession) {
    const draft = editor.current.draft;
    if (draft.id) return draft.id;
    if (reelId !== "new") throw new Error(t("Loading…"));
    active.creating ??= persistReel(
      active,
      { ...draft, name: draft.name.trim() || t("New reel") },
      draft,
    );
    try {
      return (await active.creating).id;
    } finally {
      active.creating = undefined;
    }
  }

  async function save() {
    const active = session.current;
    if (!active || active.busy) return;
    active.busy = true;
    setBusy(true);
    setError("");
    try {
      if (active.creating) await active.creating;
      if (session.current !== active) return;
      const result = await persistReel(active, editor.current.draft);
      if (session.current !== active) return;
      onSaved?.(result);
      if (!onSaved && JSON.stringify(editor.current.draft) === JSON.stringify(editor.current.saved))
        onClose();
    } catch (e) {
      if (session.current === active) setError(errorMessage(e));
    } finally {
      active.busy = false;
      if (session.current === active) setBusy(false);
    }
  }

  async function add(files: File[]) {
    const replacing = replace.current;
    replace.current = null;
    const active = session.current;
    if (!active || active.busy || !files.length) return;
    setError("");
    setBusy(true);
    active.busy = true;
    try {
      if (files.some((f) => !/\.(mp4|mov|mkv|webm)$/i.test(f.name)))
        throw new Error(t("Choose MP4, MOV, MKV or WebM videos."));
      if (files.some((f) => f.size > 500 * 1024 * 1024))
        throw new Error(t("Each video must be 500 MB or smaller."));
      const id = await ensureReel(active);
      for (const [index, file] of files.entries()) {
        if (session.current !== active) return;
        const clip = await onair.uploadClip(id, file, index === 0 ? replacing : null);
        if (session.current !== active) return;
        if (clip.status !== "error") localPreviews.current.set(clip.id, URL.createObjectURL(file));
        active.write++;
        const clips = editor.current.saved.clips;
        if (!clips.some((c) => c.id === clip.id)) acceptClips([...clips, clip]);
      }
    } catch (e) {
      if (session.current === active) {
        setError(errorMessage(e));
        if (replacing && editor.current.draft.id)
          void refreshClips(active, editor.current.draft.id);
      }
    } finally {
      active.busy = false;
      if (session.current === active) {
        setBusy(false);
        if (upload.current) upload.current.value = "";
      }
    }
  }

  async function removeClip(clipId: string) {
    const active = session.current;
    const id = editor.current.draft.id;
    if (!active || !id) return;
    setError("");
    try {
      await onair.deleteClip(id, clipId);
      if (session.current !== active) return;
      active.write++;
      acceptClips(editor.current.saved.clips.filter((clip) => clip.id !== clipId));
    } catch (e) {
      if (session.current === active) setError(errorMessage(e));
    }
  }

  async function togglePreview(c: ReelClip) {
    if (preview === c.id) {
      setPreview(null);
      pendingPreview.current = null;
      return;
    }
    if (localPreviews.current.has(c.id)) {
      pendingPreview.current = null;
      setPreview(c.id);
      return;
    }
    const active = session.current;
    if (!active || !draft.id) return;
    pendingPreview.current = c.id;
    const previous = editor.current.saved.clips.find((clip) => clip.id === c.id);
    setError("");
    try {
      const next = await onair.resolveClip(draft.id, c.id);
      if (session.current !== active) return;
      const clips = editor.current.saved.clips;
      const latest = clips.find((clip) => clip.id === c.id);
      if (!latest || (latest.status === "ready" && latest.cached && !previous?.cached)) return;
      active.write++;
      acceptClips(
        clips.map((clip) =>
          clip.id === c.id
            ? {
                ...clip,
                status: next.status,
                cached: next.cached,
                progress: next.progress,
                durationMs: next.durationMs,
                error: next.error,
                attribution: next.attribution ?? clip.attribution,
                preview: next.preview ?? clip.preview,
                thumbnail: next.thumbnail ?? clip.thumbnail,
              }
            : clip,
        ),
      );
    } catch (e) {
      if (session.current === active && pendingPreview.current === c.id) {
        pendingPreview.current = null;
        setError(errorMessage(e));
      }
    }
  }
  const clip = draft.clips.find((c) => c.id === preview);
  const canRenderPreview = Boolean(
    clip && (!clip.link || clip.cached || localPreviews.current.has(clip.id)),
  );
  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={draft.name || t("New reel")}
      documentTitle={draft.name || t("New reel")}
      size="lg"
      footer={
        <div className="flex w-full flex-wrap items-center gap-2">
          {dirty ? <Badge variant="warning">{t("Unsaved changes")}</Badge> : null}
          <div className="ml-auto flex gap-2">
            <Button variant="outline" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={
                busy ||
                !draft.name.trim() ||
                [...clipRenames(saved, draft).values()].some((name) => !name.trim())
              }
              onClick={() => void save()}
            >
              {t("Save reel")}
            </Button>
          </div>
        </div>
      }
    >
      <div className="space-y-5">
        <Input
          aria-label={t("Reel name")}
          placeholder={t("Name this reel")}
          value={draft.name}
          onChange={(e) => setDraft((draft) => ({ ...draft, name: e.currentTarget.value }))}
        />
        {videoEncode && (
          <>
            <input
              ref={upload}
              type="file"
              accept=".mp4,.mov,.mkv,.webm"
              multiple
              hidden
              onChange={(e) => void add(Array.from(e.currentTarget.files || []))}
            />
            <div
              onDragOver={(e) => e.preventDefault()}
              onDrop={(e) => {
                e.preventDefault();
                replace.current = null;
                void add(Array.from(e.dataTransfer.files));
              }}
              className="flex flex-col items-center gap-3 rounded-xl border border-dashed border-border-strong bg-bg-subtle p-6 text-center"
            >
              <UploadCloud size={28} className="text-primary" />
              <p className="text-sm font-medium text-fg">
                {t("Drop videos here, or choose files")}
              </p>
              <p className="text-xs text-fg-muted">
                {t("MP4, MOV, MKV, WebM · up to 3 min and 500 MB each")}
              </p>
              <Button
                variant="outline"
                disabled={busy}
                onClick={() => {
                  replace.current = null;
                  upload.current?.click();
                }}
              >
                {busy ? t("Uploading…") : t("Choose files")}
              </Button>
            </div>
            <LinkImport
              reelId={draft.id || undefined}
              ensureReel={async () => {
                const active = session.current;
                if (active) return ensureReel(active);
                throw new Error(t("Loading…"));
              }}
              onImported={async () => {
                const active = session.current;
                if (active) await refreshClips(active, editor.current.draft.id, true);
              }}
            />
          </>
        )}
        {error ? (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        ) : null}
        {clip && canRenderPreview ? (
          <PreviewPlayer
            preroll={{
              name: clip.name,
              video: {
                state: "ready",
                durationMs: clip.durationMs,
                width: 1920,
                height: 1080,
                thumbUrl: clip.thumbnail || "",
                previewUrl:
                  localPreviews.current.get(clip.id) ||
                  clip.preview ||
                  onair.clipPreview(draft.id, clip.id),
                problem: "",
                source: "upload",
              },
            }}
          />
        ) : null}
        {!draft.clips.length ? (
          <p className="py-4 text-center text-sm text-fg-muted">{t("No clips yet")}</p>
        ) : (
          <>
            <SortableList
              items={draft.clips}
              getId={(c) => c.id}
              onReorder={(clips) => setDraft((draft) => ({ ...draft, clips }))}
              className="divide-y divide-border rounded-xl border border-border bg-surface"
              renderItem={(c, handle) => (
                <div className="flex items-center gap-2 p-3">
                  <DragHandle handle={handle} label={t("Move {name}", { name: c.name })} />
                  <button
                    type="button"
                    disabled={
                      (!videoEncode && c.link && !c.cached) ||
                      (c.status !== "ready" && !(c.link && c.status === "error"))
                    }
                    onClick={() => void togglePreview(c)}
                    aria-label={t("Preview {name}", { name: c.name })}
                    className="relative h-12 w-20 shrink-0 overflow-hidden rounded-lg bg-bg-subtle"
                  >
                    <Artwork src={c.thumbnail} title={c.name} alt="" className="size-full" />
                    <Play
                      size={16}
                      className="absolute left-1/2 top-1/2 -translate-x-1/2 -translate-y-1/2 text-fg"
                    />
                  </button>
                  <div className="min-w-0 flex-1">
                    {rename === c.id ? (
                      <Input
                        aria-label={t("Clip name")}
                        autoFocus
                        value={c.name}
                        maxLength={255}
                        onChange={(e) => {
                          const name = e.currentTarget.value;
                          setDraft((draft) => ({
                            ...draft,
                            clips: draft.clips.map((clip) =>
                              clip.id === c.id ? { ...clip, name } : clip,
                            ),
                          }));
                        }}
                        onBlur={() => setRename(null)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter") setRename(null);
                        }}
                      />
                    ) : (
                      <div className="flex flex-wrap items-center gap-1.5">
                        <p className="truncate text-sm font-medium text-fg">{c.name}</p>
                        {c.replacing ? <Badge variant="outline">{t("Replacement")}</Badge> : null}
                        {c.link ? <Badge variant="outline">{t("Link")}</Badge> : null}
                        {c.link && c.cached ? <Badge variant="success">{t("Cached")}</Badge> : null}
                      </div>
                    )}
                    <p className="text-xs text-fg-muted">
                      {c.status === "queued"
                        ? t("Queued…")
                        : c.status === "downloading"
                          ? c.progress && c.progress > 0
                            ? t("Downloading {progress}%", { progress: Math.round(c.progress) })
                            : t("Importing…")
                          : c.status === "converting"
                            ? t("Converting {progress}%", { progress: Math.round(c.progress || 0) })
                            : c.status === "error"
                              ? c.link
                                ? t("Resolution failed")
                                : t("Conversion failed")
                              : c.link && !c.cached
                                ? t("Resolves when aired")
                                : t("Ready")}
                    </p>
                    {c.source ? (
                      <a
                        className="block truncate text-xs text-primary"
                        href={c.source}
                        target="_blank"
                        rel="noreferrer"
                      >
                        {t("Source")}
                      </a>
                    ) : null}
                    {c.attribution ? (
                      <p className="text-xs text-fg-muted">{c.attribution}</p>
                    ) : null}
                    {c.error ? (
                      <p className="text-xs text-danger">{friendlyMediaError(c.error)}</p>
                    ) : null}
                    {c.status === "converting" || c.status === "downloading" ? (
                      <progress
                        className="mt-1 h-1 w-full accent-primary"
                        value={c.progress || 0}
                        max={100}
                        aria-label={t("Conversion progress")}
                      />
                    ) : null}
                  </div>
                  {(c.status === "queued" || c.status === "downloading") && !c.link ? (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="text-danger"
                      onClick={() => void removeClip(c.id)}
                    >
                      {t("Cancel")}
                    </Button>
                  ) : (
                    <span className="text-xs tabular-nums text-fg-muted">
                      {c.durationMs > 0 ? runtime(c.durationMs) : "—"}
                    </span>
                  )}
                  <Popover
                    open={menu === c.id}
                    onOpenChange={(v) => setMenu(v ? c.id : null)}
                    trigger={
                      <Button
                        variant="ghost"
                        size="sm"
                        aria-label={t("Clip actions for {name}", { name: c.name })}
                        onClick={() => setMenu(menu === c.id ? null : c.id)}
                      >
                        <MoreHorizontal size={16} />
                      </Button>
                    }
                  >
                    <div className="grid gap-1 p-1">
                      <Button
                        variant="ghost"
                        onClick={() => {
                          setRename(c.id);
                          setMenu(null);
                        }}
                      >
                        {t("Rename")}
                      </Button>
                      {videoEncode && (
                        <Button
                          variant="ghost"
                          disabled={
                            busy ||
                            draft.clips.some(
                              (clip) => clip.replacing === c.id && clip.status === "converting",
                            )
                          }
                          onClick={() => {
                            replace.current = c.id;
                            setMenu(null);
                            upload.current?.click();
                          }}
                        >
                          {t("Replace file")}
                        </Button>
                      )}
                      <Button
                        variant="ghost"
                        className="text-danger"
                        onClick={() => {
                          setMenu(null);
                          void removeClip(c.id);
                        }}
                      >
                        {t("Remove")}
                      </Button>
                    </div>
                  </Popover>
                </div>
              )}
            />
            <p className="text-right text-xs tabular-nums text-fg-muted">
              {tn(
                draft.clips.length,
                "{count} clip · {duration} total",
                "{count} clips · {duration} total",
                { duration: runtime(draft.clips.reduce((n, c) => n + c.durationMs, 0)) },
              )}
            </p>
          </>
        )}
        <SettingsRow
          setting="livetv-reel-order"
          title={t("Order")}
          control={
            <Segmented
              ariaLabel={t("Order")}
              value={draft.order}
              onChange={(order) => setDraft((draft) => ({ ...draft, order }))}
              options={[
                { value: "shuffle", label: t("Shuffle") },
                { value: "sequence", label: t("In order") },
              ]}
            />
          }
        />
        <SettingsRow
          setting="livetv-reel-repeat-window"
          title={t("Don't repeat a clip within")}
          control={
            <Select
              aria-label={t("Repeat window")}
              value={String(draft.repeatHours)}
              onChange={(e) =>
                setDraft((draft) => ({ ...draft, repeatHours: Number(e.currentTarget.value) }))
              }
            >
              {[1, 2, 6, 12, 24].map((h) => (
                <option key={h} value={h}>
                  {tn(h, "{count} hour", "{count} hours")}
                </option>
              ))}
            </Select>
          }
        />
        <MoreOptions label={t("More options")}>
          <div className="px-4">
            <SettingsRow
              setting="livetv-reel-loudness-match"
              title={t("Loudness match")}
              control={
                <Switch
                  aria-label={t("Loudness match")}
                  checked={draft.loudnessMatch}
                  onChange={(e) =>
                    setDraft((draft) => ({ ...draft, loudnessMatch: e.currentTarget.checked }))
                  }
                />
              }
            />
            <SettingsRow
              setting="livetv-reel-trim-silence"
              title={t("Trim silence")}
              control={
                <Switch
                  aria-label={t("Trim silence")}
                  checked={draft.trimSilence}
                  onChange={(e) =>
                    setDraft((draft) => ({ ...draft, trimSilence: e.currentTarget.checked }))
                  }
                />
              }
            />
          </div>
        </MoreOptions>
        <div className="flex flex-wrap items-center gap-2 text-sm text-fg-muted">
          <span>{t("Used on")}</span>
          {draft.channelIds.length ? (
            draft.channelIds.map((id) => (
              <a
                key={id}
                href={`?channel=${encodeURIComponent(id)}`}
                className="text-primary hover:underline"
              >
                {channels.find((c) => c.id === id)?.name || id}
              </a>
            ))
          ) : (
            <span>{t("No channels yet")}</span>
          )}
        </div>
      </div>
    </Drawer>
  );
}
