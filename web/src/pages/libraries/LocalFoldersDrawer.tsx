import { Button, Input, toast } from "@braedonsaunders/appkit-ui";
import {
  AlertTriangle,
  ArrowLeft,
  ArrowUp,
  ChevronRight,
  Folder,
  FolderOpen,
  Plus,
  RefreshCw,
  X,
} from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { MutationError } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { errorMessage, isAbort } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { librariesApi, type Library } from "./api";
import {
  folderBaseName,
  localFoldersApi,
  type LocalPreviewCounts,
  type ServerFolderListing,
} from "./localFoldersApi";

type FolderPreviewState =
  | { status: "loading" }
  | { status: "ok"; counts: LocalPreviewCounts }
  | { status: "unavailable"; reason: string }
  | { status: "error"; reason: string };

export function formatPreviewCounts(counts: LocalPreviewCounts): string {
  return [
    tn(counts.movies, "{count} movie", "{count} movies", {
      count: formatNumber(counts.movies, 0),
    }),
    tn(counts.shows, "{count} show", "{count} shows", {
      count: formatNumber(counts.shows, 0),
    }),
    tn(counts.needsLook, "{count} needs a look", "{count} need a look", {
      count: formatNumber(counts.needsLook, 0),
    }),
    tn(counts.personal, "{count} home video", "{count} home videos", {
      count: formatNumber(counts.personal, 0),
    }),
  ].join(" · ");
}

function ServerFolderBrowser({
  listing,
  busy,
  error,
  onBrowse,
  pathDraft,
  onPathDraft,
}: {
  listing: ServerFolderListing | null;
  busy: boolean;
  error: unknown;
  onBrowse: (path: string) => void;
  pathDraft: string;
  onPathDraft: (next: string) => void;
}) {
  return (
    <div className="space-y-4">
      <form
        className="flex items-center gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          const target = pathDraft.trim();
          if (target) onBrowse(target);
        }}
      >
        <Button
          type="button"
          size="sm"
          variant="ghost"
          aria-label={t("Up")}
          title={t("Up")}
          disabled={busy || !listing || !listing.parent || listing.parent === listing.path}
          onClick={() => {
            if (listing?.parent) onBrowse(listing.parent);
          }}
        >
          <ArrowUp size={16} />
        </Button>
        <div className="min-w-0 flex-1">
          <Input
            value={pathDraft}
            onChange={(e) => onPathDraft(e.target.value)}
            placeholder={t("/mnt/media or \\\\nas\\share")}
            aria-label={t("Go to folder path")}
          />
        </div>
        <Button type="submit" size="sm" variant="outline" disabled={busy || !pathDraft.trim()}>
          {t("Go")}
        </Button>
      </form>

      {error ? <MutationError error={error} /> : null}

      {listing ? (
        listing.folders.length === 0 ? (
          <p className="py-4 text-center text-sm text-fg-muted">
            {t("No subfolders in this folder.")}
          </p>
        ) : (
          <ul
            aria-label={t("Subfolders")}
            className="max-h-96 divide-y divide-border overflow-auto rounded-xl border border-border bg-surface"
          >
            {listing.folders.map((entry) => (
              <li key={entry.path}>
                <button
                  type="button"
                  disabled={busy}
                  className="flex w-full items-center gap-3 px-4 py-3 text-left text-sm text-fg hover:bg-surface-hover disabled:opacity-50"
                  onClick={() => onBrowse(entry.path)}
                >
                  <Folder size={18} className="shrink-0 text-fg-muted" aria-hidden />
                  <span className="min-w-0 flex-1 break-words">{entry.name}</span>
                  <ChevronRight size={16} className="shrink-0 text-fg-subtle" aria-hidden />
                </button>
              </li>
            ))}
          </ul>
        )
      ) : null}
    </div>
  );
}

/**
 * Create a native Local folders library: name + one or more folders (picked via
 * the server folder browser or typed directly) + live preview counts before saving.
 */
export function LocalFoldersDrawer({
  onBack,
  onClose,
  onCreated,
}: {
  onBack?: () => void;
  onClose: () => void;
  onCreated: (lib: Library) => void;
}) {
  const [name, setName] = useState("");
  const [folders, setFolders] = useState<string[]>([]);
  const [typedPath, setTypedPath] = useState("");
  const [saving, setSaving] = useState(false);

  // Server folder browser state inside the drawer
  const [browsing, setBrowsing] = useState(false);
  const [browseBusy, setBrowseBusy] = useState(false);
  const [browseError, setBrowseError] = useState<unknown>(null);
  const [listing, setListing] = useState<ServerFolderListing | null>(null);
  const [browsePathDraft, setBrowsePathDraft] = useState("");

  // Per-folder preview cache & in-flight request controllers
  const [previews, setPreviews] = useState<Record<string, FolderPreviewState>>({});
  const inflightRef = useRef<Map<string, AbortController>>(new Map());
  const requestedRef = useRef<Set<string>>(new Set());

  const loadFolder = async (path: string) => {
    setBrowseBusy(true);
    setBrowseError(null);
    try {
      const res = await localFoldersApi.folders(path);
      setListing(res);
      setBrowsePathDraft(res.path);
    } catch (e) {
      setBrowseError(e);
    } finally {
      setBrowseBusy(false);
    }
  };

  const openBrowser = () => {
    const seed = typedPath.trim() || folders[folders.length - 1] || "";
    setBrowsing(true);
    setBrowsePathDraft(seed);
    void loadFolder(seed);
  };

  const addFolderPath = (raw: string) => {
    const clean = raw.trim();
    if (!clean) return;
    setFolders((prev) => (prev.includes(clean) ? prev : [...prev, clean]));
    if (!name.trim()) {
      const suggested = folderBaseName(clean);
      if (suggested) setName(suggested);
    }
  };

  const removeFolderPath = (target: string) => {
    const ctl = inflightRef.current.get(target);
    if (ctl) {
      ctl.abort();
      inflightRef.current.delete(target);
    }
    requestedRef.current.delete(target);
    setPreviews((prev) => {
      if (!(target in prev)) return prev;
      const next = { ...prev };
      delete next[target];
      return next;
    });
    setFolders((prev) => prev.filter((p) => p !== target));
  };

  // Run preview for any newly added folder without aborting sibling requests
  useEffect(() => {
    const missing = folders.filter((p) => !requestedRef.current.has(p));
    if (missing.length === 0) return;

    setPreviews((prev) => {
      const next = { ...prev };
      for (const p of missing) next[p] = { status: "loading" };
      return next;
    });

    for (const p of missing) {
      requestedRef.current.add(p);
      const ctl = new AbortController();
      inflightRef.current.set(p, ctl);
      localFoldersApi
        .preview(p, ctl.signal)
        .then((counts) => {
          if (ctl.signal.aborted) return;
          inflightRef.current.delete(p);
          setPreviews((prev) => ({ ...prev, [p]: { status: "ok", counts } }));
        })
        .catch((e) => {
          if (ctl.signal.aborted || isAbort(e)) return;
          inflightRef.current.delete(p);
          const msg = errorMessage(e);
          const unavailable = msg.toLowerCase().includes("not available yet");
          setPreviews((prev) => ({
            ...prev,
            [p]: { status: unavailable ? "unavailable" : "error", reason: msg },
          }));
        });
    }
  }, [folders]);

  useEffect(() => {
    const inflight = inflightRef.current;
    return () => {
      for (const ctl of inflight.values()) ctl.abort();
      inflight.clear();
    };
  }, []);

  const previewSummary = useMemo(() => {
    let loading = false;
    let hasOk = false;
    let unavailableMsg = "";
    const totals: LocalPreviewCounts = {
      movies: 0,
      shows: 0,
      needsLook: 0,
      personal: 0,
      unreadable: 0,
      sampled: 0,
      capped: false,
    };
    const unreadableFolders: { path: string; reason: string }[] = [];

    for (const p of folders) {
      const st = previews[p];
      if (!st || st.status === "loading") {
        loading = true;
        continue;
      }
      if (st.status === "ok") {
        hasOk = true;
        totals.movies += st.counts.movies;
        totals.shows += st.counts.shows;
        totals.needsLook += st.counts.needsLook;
        totals.personal += st.counts.personal;
        totals.unreadable += st.counts.unreadable;
        totals.sampled += st.counts.sampled;
        if (st.counts.capped) totals.capped = true;
      } else if (st.status === "unavailable") {
        unavailableMsg = st.reason;
      } else {
        unreadableFolders.push({ path: p, reason: st.reason });
      }
    }
    return { loading, hasOk, totals, unreadableFolders, unavailableMsg };
  }, [folders, previews]);

  const save = async () => {
    const trimmedName = name.trim();
    if (!trimmedName || folders.length === 0) return;
    setSaving(true);
    try {
      const created = await localFoldersApi.createLibrary(trimmedName);
      for (const path of folders) {
        const root = await localFoldersApi.createRoot(created.id, path);
        void localFoldersApi.rescanRoot(root.id).catch(() => {});
      }
      const hydrated = await librariesApi.get(created.id).catch(() => created);
      toast.success(t("Library created"));
      onCreated(hydrated);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  if (browsing) {
    const chosenPath = listing?.path || browsePathDraft.trim();
    return (
      <Drawer
        open
        onClose={onClose}
        title={t("Choose folder")}
        size="lg"
        footer={
          <div className="flex items-center justify-between gap-3">
            <Button
              variant="ghost"
              size="sm"
              disabled={browseBusy}
              onClick={() => setBrowsing(false)}
            >
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
            <div className="flex gap-2">
              <Button variant="ghost" disabled={browseBusy} onClick={onClose}>
                {t("Cancel")}
              </Button>
              <Button
                disabled={browseBusy || !chosenPath}
                onClick={() => {
                  addFolderPath(chosenPath);
                  setBrowsing(false);
                }}
              >
                {t("Choose this folder")}
              </Button>
            </div>
          </div>
        }
      >
        <ServerFolderBrowser
          listing={listing}
          busy={browseBusy}
          error={browseError}
          onBrowse={(p) => void loadFolder(p)}
          pathDraft={browsePathDraft}
          onPathDraft={setBrowsePathDraft}
        />
      </Drawer>
    );
  }

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library")}
      size="lg"
      footer={
        <div className="flex items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" disabled={saving} onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span />
          )}
          <div className="flex gap-2">
            <Button variant="ghost" disabled={saving} onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={saving || !name.trim() || folders.length === 0}
              onClick={() => void save()}
            >
              {t("Create library")}
            </Button>
          </div>
        </div>
      }
    >
      <div className="flex flex-col gap-5">
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("Home media")}
            aria-label={t("Library name")}
          />
        </label>

        <div className="library-field">
          <span>{t("Folders")}</span>
          <div className="space-y-3">
            {folders.length > 0 ? (
              <ul
                aria-label={t("Selected folders")}
                className="divide-y divide-border rounded-xl border border-border bg-surface"
              >
                {folders.map((path) => {
                  const st = previews[path];
                  const folderErr = st?.status === "error" ? st.reason : "";
                  return (
                    <li key={path} className="flex items-start gap-3 px-3.5 py-2.5 text-sm">
                      <Folder size={17} className="mt-0.5 shrink-0 text-fg-muted" aria-hidden />
                      <div className="min-w-0 flex-1">
                        <p className="break-all font-medium text-fg">{path}</p>
                        {folderErr ? (
                          <p className="mt-0.5 text-xs text-danger">{folderErr}</p>
                        ) : null}
                      </div>
                      <button
                        type="button"
                        aria-label={t("Remove {path}", { path })}
                        disabled={saving}
                        onClick={() => removeFolderPath(path)}
                        className="rounded-md p-1 text-fg-subtle hover:bg-surface-hover hover:text-fg"
                      >
                        <X size={15} />
                      </button>
                    </li>
                  );
                })}
              </ul>
            ) : null}

            <div className="flex flex-wrap items-center gap-2">
              <div className="min-w-48 flex-1">
                <Input
                  value={typedPath}
                  disabled={saving}
                  onChange={(e) => setTypedPath(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" && typedPath.trim()) {
                      e.preventDefault();
                      addFolderPath(typedPath);
                      setTypedPath("");
                    }
                  }}
                  placeholder={t("/mnt/media or \\\\nas\\share")}
                  aria-label={t("Folder path")}
                />
              </div>
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={saving || !typedPath.trim()}
                onClick={() => {
                  addFolderPath(typedPath);
                  setTypedPath("");
                }}
              >
                <Plus size={14} /> {t("Add")}
              </Button>
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={saving}
                onClick={openBrowser}
              >
                <FolderOpen size={14} /> {t("Browse folders")}
              </Button>
            </div>
          </div>
        </div>

        {folders.length > 0 ? (
          <div
            role="status"
            aria-label={t("Folder preview")}
            className="space-y-1.5 rounded-xl border border-border bg-bg-subtle px-4 py-3 text-sm"
          >
            {previewSummary.loading ? (
              <p className="flex items-center gap-2 text-fg-muted">
                <RefreshCw size={14} className="animate-spin" aria-hidden />
                <span>{t("Checking folders…")}</span>
              </p>
            ) : null}
            {previewSummary.hasOk ? (
              <p className="font-medium text-fg">{formatPreviewCounts(previewSummary.totals)}</p>
            ) : null}
            {previewSummary.totals.unreadable > 0 ? (
              <p className="flex items-center gap-1.5 text-xs text-warning">
                <AlertTriangle size={13} className="shrink-0" aria-hidden />
                <span>
                  {tn(
                    previewSummary.totals.unreadable,
                    "{count} file could not be read",
                    "{count} files could not be read",
                    { count: formatNumber(previewSummary.totals.unreadable, 0) },
                  )}
                </span>
              </p>
            ) : null}
            {previewSummary.unreadableFolders.map((f) => (
              <p key={f.path} className="flex items-center gap-1.5 text-xs text-danger">
                <AlertTriangle size={13} className="shrink-0" aria-hidden />
                <span>{t("Can't read {path}: {reason}", { path: f.path, reason: f.reason })}</span>
              </p>
            ))}
            {previewSummary.totals.capped ? (
              <p className="text-xs text-fg-muted">
                {t("Preview checked the first {count} files.", {
                  count: formatNumber(previewSummary.totals.sampled, 0),
                })}
              </p>
            ) : null}
            {!previewSummary.loading && !previewSummary.hasOk && previewSummary.unavailableMsg ? (
              <p className="text-xs text-fg-muted">{previewSummary.unavailableMsg}</p>
            ) : null}
          </div>
        ) : null}
      </div>
    </Drawer>
  );
}

/**
 * Drawer for adding a folder to an existing Local folders library or changing
 * an existing root's path. Supports both browsing and typing any path directly.
 */
export function FolderPickerDrawer({
  open,
  title,
  initialPath = "",
  submitLabel,
  onClose,
  onSave,
}: {
  open: boolean;
  title: string;
  initialPath?: string;
  submitLabel: string;
  onClose: () => void;
  onSave: (path: string) => Promise<void>;
}) {
  const [listing, setListing] = useState<ServerFolderListing | null>(null);
  const [pathDraft, setPathDraft] = useState(initialPath);
  const [browseBusy, setBrowseBusy] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const loadFolder = async (path: string) => {
    setBrowseBusy(true);
    setError(null);
    try {
      const res = await localFoldersApi.folders(path);
      setListing(res);
      setPathDraft(res.path);
    } catch (e) {
      setError(e);
    } finally {
      setBrowseBusy(false);
    }
  };

  useEffect(() => {
    if (!open) return;
    setPathDraft(initialPath);
    void loadFolder(initialPath);
  }, [open, initialPath]);

  const chosen = pathDraft.trim() || listing?.path || "";

  const submit = async () => {
    if (!chosen) return;
    setSaving(true);
    setError(null);
    try {
      await onSave(chosen);
      onClose();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Drawer
      open={open}
      onClose={() => {
        if (!saving) onClose();
      }}
      title={title}
      size="lg"
      footer={
        <div className="flex w-full justify-end gap-2">
          <Button variant="ghost" disabled={saving} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button disabled={saving || !chosen} onClick={() => void submit()}>
            {submitLabel}
          </Button>
        </div>
      }
    >
      <ServerFolderBrowser
        listing={listing}
        busy={browseBusy || saving}
        error={error}
        onBrowse={(p) => void loadFolder(p)}
        pathDraft={pathDraft}
        onPathDraft={setPathDraft}
      />
    </Drawer>
  );
}
