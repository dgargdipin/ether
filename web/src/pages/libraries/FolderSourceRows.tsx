import { Button, Popover, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { Ellipsis, Folder, FolderOpen, Link2, RefreshCw, Trash2 } from "lucide-react";
import { createContext, useContext, useState, type ReactNode } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { MenuItem } from "../plugins/MenuItem";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatNumber, parseTime, relativeTime } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import {
  BreakablePath,
  FolderSourceBrowserBody,
  FolderSourceBrowserFooter,
  useFolderSourceBrowser,
} from "./FolderSourceBrowser";
import { LocalNeedsLookDrawer } from "./LocalFoldersLibrary";
import { LibrarySourceRow } from "./LibrarySourceRow";
import { localFoldersApi, plainOfflineReason, type LocalFolderRoot } from "./localFoldersApi";

function folderScanLabel(root: LocalFolderRoot): string | null {
  const progress = root.progress;
  if (progress?.phase === "walking") return t("Looking for files…");
  if (progress?.phase === "matching" || progress?.phase === "probing") {
    if (progress.total > 0) {
      const counts = {
        done: formatNumber(progress.done, 0),
        total: formatNumber(progress.total, 0),
      };
      return progress.phase === "matching"
        ? t("Matching titles · {done} / {total} folders", counts)
        : t("Checking file details · {done} / {total}", counts);
    }
    return progress.phase === "matching" ? t("Matching titles…") : t("Checking file details…");
  }
  const finished = parseTime(root.lastScanFinished);
  const started = parseTime(root.lastScanStarted);
  if (root.progress === undefined && started && (!finished || started > finished)) {
    return t("Scanning…");
  }
  return finished ? t("Last scan {time}", { time: relativeTime(finished) }) : null;
}

function FolderRootEditDrawer({
  root,
  mode,
  busy,
  onClearLink,
  onSave,
  onClose,
}: {
  root: LocalFolderRoot;
  mode: "change" | "links";
  busy: boolean;
  onClearLink: () => void;
  onSave: (path: string) => Promise<void>;
  onClose: () => void;
}) {
  const browser = useFolderSourceBrowser({
    initialPath: mode === "links" ? root.linkMount : root.path,
    onClose,
    onSave,
  });

  return (
    <Drawer
      open
      size="lg"
      onClose={onClose}
      title={mode === "links" ? t("Link folder…") : t("Change folder")}
      footer={
        <FolderSourceBrowserFooter
          browser={browser}
          submitLabel={t("Save folder")}
          onCancel={onClose}
          leading={
            mode === "links" && root.linkMount ? (
              <Button
                size="sm"
                variant="ghost"
                disabled={busy || browser.saving}
                onClick={onClearLink}
              >
                {t("Clear link folder")}
              </Button>
            ) : undefined
          }
        />
      }
    >
      <FolderSourceBrowserBody browser={browser} />
    </Drawer>
  );
}

const OpenFolderMenu = createContext<number | null>(null);

function FolderActionsMenu({ root, children }: { root: LocalFolderRoot; children: ReactNode }) {
  // The popover keeps its last children while animating out. Context still
  // updates so a closing menu immediately stops accepting input.
  const open = useContext(OpenFolderMenu) === root.id;
  return (
    <div role="menu" aria-label={root.path} aria-hidden={!open} inert={!open}>
      {children}
    </div>
  );
}

export function FolderSourceRows({
  libraryId,
  sources,
  onChanged,
  children,
  inSourcesTab = false,
}: {
  libraryId: number;
  sources: string[];
  onChanged?: () => void;
  children?: ReactNode;
  inSourcesTab?: boolean;
}) {
  const folderIDs = sources.filter((id) => id.startsWith("folder:")).join(",");
  const roots = useAsync(
    (signal) => (folderIDs ? localFoldersApi.listRoots(libraryId, signal) : Promise.resolve([])),
    [libraryId, folderIDs],
  );
  const [drawer, setDrawer] = useState<{
    root: LocalFolderRoot;
    mode: "change" | "links" | "unmatched";
  } | null>(null);
  const [menuRoot, setMenuRoot] = useState<number | null>(null);
  const [busy, setBusy] = useState<number | null>(null);
  const scanning = (root: LocalFolderRoot) =>
    Boolean(root.progress) ||
    (root.progress === undefined &&
      (parseTime(root.lastScanStarted)?.getTime() ?? 0) >
        (parseTime(root.lastScanFinished)?.getTime() ?? 0));
  useInterval(roots.reloadIfIdle, roots.data?.some(scanning) ? 1500 : null);
  const mutate = async (root: LocalFolderRoot, action: () => Promise<unknown>) => {
    setBusy(root.id);
    try {
      await action();
      await roots.reload();
      onChanged?.();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(null);
    }
  };
  const canRemove = !inSourcesTab || sources.length > 1;
  const remove = async (root: LocalFolderRoot) => {
    if (!canRemove) return;
    const confirmed = await confirmDialog({
      title: t("Remove folder"),
      message: t("Stop using “{path}” in this library?", { path: root.path }),
      confirmLabel: t("Remove folder"),
      cancelLabel: t("Cancel"),
      tone: "danger",
    });
    if (confirmed) await mutate(root, () => localFoldersApi.removeRoot(root.id));
  };
  return (
    <OpenFolderMenu.Provider value={menuRoot}>
      {roots.error ? <ErrorPanel error={roots.error} onRetry={() => void roots.reload()} /> : null}
      <ul
        aria-label={t("Library sources")}
        className={inSourcesTab ? "space-y-2" : "divide-y divide-border"}
      >
        {children}
        {roots.data?.map((root) => {
          const isScanning = scanning(root);
          const folderManager = inSourcesTab ? root.folderManager : undefined;
          const showScanProgress = isScanning && !folderManager;
          const scanLabel = folderManager
            ? t("Kept up to date by {name}", { name: folderManager })
            : folderScanLabel(root);
          const offlineReason = root.online ? undefined : plainOfflineReason(root.offlineReason);
          const changeFolder = () => setDrawer({ root, mode: "change" });
          const separator = inSourcesTab ? <span aria-hidden>·</span> : null;
          const status = (
            <span
              className={`flex flex-wrap items-baseline ${inSourcesTab ? "gap-x-2" : "gap-x-3"}`}
            >
              <span title={offlineReason}>
                {!root.online
                  ? t("Offline")
                  : showScanProgress
                    ? (scanLabel ?? t("Scanning…"))
                    : t("Online")}
              </span>
              {root.online && !showScanProgress && scanLabel ? (
                <span className="inline-flex gap-x-2">
                  {separator}
                  {scanLabel}
                </span>
              ) : null}
              {root.needsLookCount > 0 ? (
                <span className="inline-flex gap-x-2">
                  {separator}
                  <button
                    type="button"
                    className={`text-link hover:underline ${inSourcesTab ? "relative z-20" : ""}`}
                    onClick={() => setDrawer({ root, mode: "unmatched" })}
                  >
                    {tn(
                      root.needsLookCount,
                      "{count} file not matched",
                      "{count} files not matched",
                      {
                        count: formatNumber(root.needsLookCount, 0),
                      },
                    )}
                  </button>
                </span>
              ) : null}
              {root.unreadableCount > 0 ? (
                <span className="inline-flex gap-x-2">
                  {separator}
                  {tn(root.unreadableCount, "{count} unreadable file", "{count} unreadable files", {
                    count: formatNumber(root.unreadableCount, 0),
                  })}
                </span>
              ) : null}
            </span>
          );
          const linkMount = root.linkMount ? (
            <BreakablePath path={t("Links can point to {path}", { path: root.linkMount })} />
          ) : null;
          const skipped = root.skippedLinks;
          const target = skipped?.target;
          const allowDisabled = busy === root.id || isScanning || !root.online;
          const allowLinks = () => {
            if (!target || allowDisabled) return;
            setMenuRoot(null);
            void mutate(root, () => localFoldersApi.setLinkMount(root.id, target));
          };
          const brokenCount = skipped?.brokenCount ?? 0;
          const targetCount = skipped?.targetCount ?? skipped?.count ?? 0;
          const skippedLine =
            skipped && skipped.count > 0 ? (
              <span className="block text-sm text-fg-muted">
                {!target || targetCount < skipped.count ? (
                  <>
                    {tn(skipped.count, "{count} link was skipped", "{count} links were skipped", {
                      count: formatNumber(skipped.count, 0),
                    })}
                    {target ? " · " : null}
                  </>
                ) : null}
                {target ? (
                  <BreakablePath
                    path={
                      root.linkMount
                        ? tn(
                            targetCount,
                            "{count} linked file points to {path}, outside the allowed folder.",
                            "{count} linked files point to {path}, outside the allowed folder.",
                            { count: formatNumber(targetCount, 0), path: target },
                          )
                        : tn(
                            targetCount,
                            "{count} file is a link to {path}",
                            "{count} files are links to {path}",
                            { count: formatNumber(targetCount, 0), path: target },
                          )
                    }
                  />
                ) : null}
                {target ? (
                  <>
                    {" "}
                    <button
                      type="button"
                      className="relative z-20 text-link underline disabled:opacity-50"
                      disabled={allowDisabled}
                      onClick={allowLinks}
                    >
                      {t("Allow links there")}
                    </button>
                  </>
                ) : null}
                {brokenCount > 0 ? (
                  <span className="block">
                    {t("Links to missing files ({count})", {
                      count: formatNumber(brokenCount, 0),
                    })}
                  </span>
                ) : null}
              </span>
            ) : null;
          const actions = (
            <Popover
              open={menuRoot === root.id}
              onOpenChange={(open) => setMenuRoot(open ? root.id : null)}
              align="end"
              className="w-52 p-1"
              trigger={
                <Button
                  size="sm"
                  variant="ghost"
                  aria-label={t("More actions")}
                  aria-haspopup="menu"
                  aria-expanded={menuRoot === root.id}
                  onClick={() => setMenuRoot(menuRoot === root.id ? null : root.id)}
                >
                  <Ellipsis size={18} />
                </Button>
              }
            >
              <FolderActionsMenu root={root}>
                <MenuItem
                  icon={<RefreshCw size={14} />}
                  label={isScanning ? t("Scanning…") : t("Rescan")}
                  disabled={busy === root.id || isScanning}
                  onClick={() => {
                    setMenuRoot(null);
                    void mutate(root, () => localFoldersApi.rescanRoot(root.id));
                  }}
                />
                <MenuItem
                  icon={<FolderOpen size={14} />}
                  label={t("Change folder")}
                  onClick={() => {
                    setMenuRoot(null);
                    changeFolder();
                  }}
                />
                <MenuItem
                  icon={<Link2 size={14} />}
                  label={t("Link folder…")}
                  onClick={() => {
                    setMenuRoot(null);
                    setDrawer({ root, mode: "links" });
                  }}
                />
                {target ? (
                  <MenuItem
                    icon={<Link2 size={14} />}
                    label={t("Allow links there")}
                    disabled={allowDisabled}
                    onClick={allowLinks}
                  />
                ) : null}
                <MenuItem
                  icon={<Trash2 size={14} />}
                  label={t("Remove")}
                  danger
                  disabled={busy === root.id || !canRemove}
                  onClick={() => {
                    setMenuRoot(null);
                    void remove(root);
                  }}
                />
              </FolderActionsMenu>
            </Popover>
          );
          return inSourcesTab ? (
            <li key={root.id}>
              <LibrarySourceRow
                icon={<Folder size={18} />}
                title={<BreakablePath path={root.path} />}
                description={
                  <>
                    {status}
                    {linkMount}
                    {skippedLine}
                  </>
                }
                hint={offlineReason}
                muted={!root.online}
                onClick={changeFolder}
                actions={actions}
              />
            </li>
          ) : (
            <li key={root.id} className="flex items-center justify-between gap-3 px-5 py-3">
              <div className="flex min-w-0 flex-1 items-start gap-3">
                <Folder size={18} className="mt-0.5 shrink-0" aria-hidden />
                <div className="min-w-0 space-y-0.5">
                  <p className="font-medium">
                    <BreakablePath path={root.path} />
                  </p>
                  <div className="text-sm text-fg-muted">{status}</div>
                  {linkMount ? <p className="text-sm text-fg-muted">{linkMount}</p> : null}
                  {skippedLine}
                </div>
              </div>
              {actions}
            </li>
          );
        })}
      </ul>
      {drawer ? (
        drawer.mode === "unmatched" ? (
          <LocalNeedsLookDrawer
            libraryId={libraryId}
            rootId={drawer.root.id}
            roots={[drawer.root]}
            onClose={() => setDrawer(null)}
            onResolved={async () => {
              await roots.reload();
            }}
          />
        ) : (
          <FolderRootEditDrawer
            root={drawer.root}
            mode={drawer.mode}
            busy={busy === drawer.root.id}
            onClose={() => setDrawer(null)}
            onClearLink={() =>
              void mutate(drawer.root, async () => {
                await localFoldersApi.setLinkMount(drawer.root.id, "");
                setDrawer(null);
              })
            }
            onSave={async (path) => {
              if (drawer.mode === "links") await localFoldersApi.setLinkMount(drawer.root.id, path);
              else await localFoldersApi.editRoot(drawer.root.id, path);
              await roots.reload();
              onChanged?.();
            }}
          />
        )
      ) : null}
    </OpenFolderMenu.Provider>
  );
}
