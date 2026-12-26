import {
  Alert,
  AlertDescription,
  Button,
  Input,
  SettingsSection,
  Switch,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Download, Plus, RotateCcw } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { useClustered } from "./Cluster";
import { NumberInput, PasswordInput } from "../../components/fields";
import { Section } from "../../components/layout";
import { PagedTable } from "../../components/PagedTable";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { restoreApi, restoreErrorMessage, type RestoreState } from "../../lib/ops";
import { StartFreshDrawer } from "./StartFreshDrawer";
import { PendingRestore, RestoreReportPanel } from "./RestoreReport";
import { BackupCard, RestoreDrawer, type RestoreSource } from "./RestoreDrawer";
import { t } from "../../i18n";
import { apiFetch, API_BASE, getToken, SESSION_HEADER } from "../../lib/api";
import { formatBytes, formatDateTime } from "../../lib/format";
import { pagedTableLabels } from "../../i18n/appkit-labels";

import { base, failure, FilePick, post, saveBlob, useBusy } from "./adoption";

type Schedule = {
  intervalHours: number;
  retain: number;
  sharedDir?: string;
  /** Scheduled backups leave out Live TV library media (uploaded reels, videos, sounds, images, fonts). */
  skipOnAirMedia?: boolean;
};
type Snapshot = {
  etherVersion?: string;
  name: string;
  size: number;
  created: string;
  /** Clustered servers: the node that wrote (and, unless shared, holds) the bundle. */
  node?: string;
  nodeId?: string;
  /** In the shared backup directory every node reaches. */
  shared?: boolean;
  /** On another node's disk: download it from that node. */
  remote?: boolean;
};
type Backups = {
  snapshots: Snapshot[] | null;
  settings: Schedule;
  warning: string;
};

/** Where a clustered snapshot lives, for the Location column. */
function snapshotLocation(s: Snapshot): string {
  if (s.shared) return t("Shared folder");
  const node = s.node || s.nodeId || "";
  if (!node) return "";
  return s.remote ? node : t("{node} (this node)", { node });
}

/** Backups leave the server encrypted with a password of at least this length. */
const MIN_BACKUP_PASSWORD = 12;
/** Downloads a snapshot encrypted with password (never stored). */
async function exportBackup(name: string, password: string) {
  const res = await fetch(API_BASE + base + "/backups/export/" + encodeURIComponent(name), {
    method: "POST",
    body: JSON.stringify({ password }),
    headers: {
      [SESSION_HEADER]: getToken(),
      "X-Ether-Request": "1",
      "Content-Type": "application/json",
    },
  });
  if (!res.ok) throw await failure(res);
  saveBlob(await res.blob(), name.replace(/\.tar\.gz$/, "") + ".etherbackup");
}

export function Backups() {
  const clustered = useClustered();
  const [data, setData] = useState<Backups | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  // Snapshot detail drawer (Restore & Download in footer) and the guided restore drawer.
  const [selectedSnapshot, setSelectedSnapshot] = useState<Snapshot | null>(null);
  const lastSnapshot = useRef<Snapshot | null>(null);
  if (selectedSnapshot) lastSnapshot.current = selectedSnapshot;
  const activeSnapshot = selectedSnapshot ?? lastSnapshot.current;
  const [restoring, setRestoring] = useState<RestoreSource | null>(null);
  const [startingFresh, setStartingFresh] = useState(false);
  const [restore, setRestore] = useState<RestoreState | null>(null);
  // Held in memory only: never saved, and gone when the page closes.
  const [password, setPassword] = useState("");
  const passwordOK = password.length >= MIN_BACKUP_PASSWORD;
  const drawerPasswordInput = useRef<HTMLInputElement>(null);
  const [passwordPrompt, setPasswordPrompt] = useState(false);
  const [exportError, setExportError] = useState<unknown>(null);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const { busy, run } = useBusy();
  const { draft, setDraft, dirty, reset } = useDraft<Schedule>(data?.settings);

  const load = useCallback(async () => {
    try {
      setData(await apiFetch<Backups>(base + "/backups/"));
      setLoadError(null);
    } catch (e) {
      setLoadError(e);
    }
    // The restore report is an extra: a failure leaves the page usable.
    restoreApi.state().then(setRestore, () => setRestore(null));
  }, []);
  useEffect(() => {
    void load();
  }, [load]);

  const openSnapshot = (s: Snapshot) => {
    setPasswordPrompt(false);
    setExportError(null);
    setSelectedSnapshot(s);
  };

  const closeSnapshot = () => {
    setSelectedSnapshot(null);
    setPasswordPrompt(false);
    setExportError(null);
  };

  const downloadSnapshot = async (s: Snapshot) => {
    if (!passwordOK) {
      setPasswordPrompt(true);
      drawerPasswordInput.current?.focus();
      drawerPasswordInput.current?.scrollIntoView?.({ block: "center" });
      return;
    }
    setExportError(null);
    try {
      await run(async () => {
        try {
          await exportBackup(s.name, password);
        } catch (e) {
          setExportError(e);
          throw new Error(restoreErrorMessage(e));
        }
      });
    } catch {
      // Handled via setExportError and toast.
    }
  };

  const saveSchedule = async () => {
    if (!draft) return;
    setSaving(true);
    setSaveError(null);
    try {
      await post("/backups/settings", {
        intervalHours: draft.intervalHours,
        retain: draft.retain,
        skipOnAirMedia: !!draft.skipOnAirMedia,
        ...(clustered ? { sharedDir: (draft.sharedDir ?? "").trim() } : {}),
      });
      toast.success(t("Settings saved"), { description: t("Automatic backups") });
      await load();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  const undoRestoredAt =
    (restore?.oneClick || restore?.freshUndo) && restore.undoable
      ? restore.undoRestoredAt
      : undefined;
  return (
    <>
      <div className="space-y-6">
        {loadError && !data ? (
          <ErrorPanel error={loadError} onRetry={() => void load()} />
        ) : (
          <>
            {restore?.report ? (
              <RestoreReportPanel
                report={restore.report}
                onUndo={
                  undoRestoredAt
                    ? () => setRestoring({ kind: "undo", restoredAt: undoRestoredAt })
                    : undefined
                }
                onDismissed={() => setRestore({ ...restore, report: null, undoable: false })}
              />
            ) : null}
            {restore?.pending ? <PendingRestore onCancelled={() => void load()} /> : null}
            {restore?.pendingUnreadable ? (
              <Alert variant="warning" role="alert">
                <AlertDescription>
                  {t("Ether couldn't read the saved restore request.")}
                </AlertDescription>
              </Alert>
            ) : null}
            <SettingsSection title={t("Automatic backups")}>
              {draft ? (
                <>
                  <SettingsRow
                    setting="back-up-every"
                    title={<label htmlFor="backup-interval">{t("Back up every")}</label>}
                    description={t("0 turns automatic backups off.")}
                    control={
                      <span className="flex items-center gap-2">
                        <NumberInput
                          id="backup-interval"
                          aria-label={t("Back up every")}
                          className="w-24"
                          min={0}
                          max={8760}
                          step={1}
                          value={draft.intervalHours}
                          onChange={(n) => setDraft({ ...draft, intervalHours: n })}
                        />
                        <span className="text-sm text-fg-muted">{t("hours")}</span>
                      </span>
                    }
                  />
                  <SettingsRow
                    setting="snapshots-to-keep"
                    title={<label htmlFor="backup-retain">{t("Snapshots to keep")}</label>}
                    control={
                      <NumberInput
                        id="backup-retain"
                        aria-label={t("Snapshots to keep")}
                        className="w-24"
                        min={1}
                        max={365}
                        step={1}
                        value={draft.retain}
                        onChange={(n) => setDraft({ ...draft, retain: n })}
                      />
                    }
                  />
                  <SettingsRow
                    setting="leave-out-live-tv-media"
                    title={t("Leave out Live TV media")}
                    description={t(
                      "Automatic backups skip this media. Manual snapshots include it.",
                    )}
                    control={
                      <Switch
                        aria-label={t("Leave out Live TV media")}
                        checked={!!draft.skipOnAirMedia}
                        onChange={(e) =>
                          setDraft({ ...draft, skipOnAirMedia: e.currentTarget.checked })
                        }
                      />
                    }
                  />
                  {clustered ? (
                    <SettingsRow
                      setting="shared-backup-folder"
                      stacked
                      title={<label htmlFor="backup-shared-dir">{t("Shared backup folder")}</label>}
                      description={t(
                        "A folder every node reaches at the same path, such as a network share. Leave empty to keep each backup on the node that made it.",
                      )}
                    >
                      <Input
                        id="backup-shared-dir"
                        placeholder="/mnt/backups/ether"
                        value={draft.sharedDir ?? ""}
                        onChange={(e) => setDraft({ ...draft, sharedDir: e.currentTarget.value })}
                      />
                    </SettingsRow>
                  ) : null}
                </>
              ) : (
                <div className="px-5 py-4">
                  <LoadingRows rows={2} />
                </div>
              )}
            </SettingsSection>

            <Section
              title={t("Snapshots")}
              bodyClassName="divide-y divide-border [&_div:has(>table)]:rounded-none [&_div:has(>table)]:border-0 [&_div:has(>table)]:shadow-none [&_div:has(>table)+div]:px-5 [&_div:has(>table)+div]:pb-4 [&_tr>:first-child]:pl-5 [&_tr>:last-child]:pr-5"
              actions={
                <Button
                  size="sm"
                  disabled={busy}
                  onClick={() => void run(() => post("/backups/").then(load))}
                >
                  <Plus size={14} /> {busy ? t("Working…") : t("Create snapshot")}
                </Button>
              }
            >
              {data?.warning ? (
                <div className="px-5 py-4">
                  <Alert variant="warning" role="status">
                    <AlertDescription>{data.warning}</AlertDescription>
                  </Alert>
                </div>
              ) : null}
              <SettingsRow
                setting="backup-password"
                stacked
                title={<label htmlFor="backup-password">{t("Backup password")}</label>}
                description={t(
                  "Downloads are encrypted with it and restoring one asks for it again. At least {min} characters; Ether does not keep it.",
                  { min: MIN_BACKUP_PASSWORD },
                )}
              >
                <PasswordInput
                  id="backup-password"
                  autoComplete="new-password"
                  spellCheck={false}
                  value={password}
                  onChange={(e) => setPassword(e.currentTarget.value)}
                />
              </SettingsRow>
              {data ? (
                <div className="max-md:p-3">
                  <PagedTable
                    rows={data.snapshots ?? []}
                    rowKey={(s) => s.name}
                    pageSize={10}
                    onRowClick={openSnapshot}
                    empty={
                      <p className="px-5 py-4 text-sm text-fg-muted">
                        {t(
                          "No snapshots available here. If you saved a backup elsewhere, choose it below.",
                        )}
                      </p>
                    }
                    defaultSort={{ key: "created", dir: "desc" }}
                    labels={pagedTableLabels({ searchLabel: t("Search backups") })}
                    columns={[
                      {
                        key: "created",
                        header: t("Created"),
                        mobileRole: "primary",
                        search: (s) => [s.name, s.etherVersion].filter(Boolean).join(" "),
                        sortValue: (s) => s.created,
                        cell: (s) => (
                          <button
                            type="button"
                            className="rounded text-left font-medium text-fg hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
                            onClick={(e) => {
                              e.stopPropagation();
                              openSnapshot(s);
                            }}
                          >
                            {formatDateTime(s.created)}
                            {s.etherVersion
                              ? ` · ${t("Ether {version}", { version: s.etherVersion })}`
                              : null}
                          </button>
                        ),
                      },
                      {
                        key: "size",
                        header: t("Size"),
                        mobileRole: "badge",
                        align: "right",
                        sortValue: (s) => s.size,
                        cell: (s) => <span className="tabular-nums">{formatBytes(s.size)}</span>,
                      },
                      ...((data.snapshots ?? []).some((s) => snapshotLocation(s))
                        ? [
                            {
                              key: "location",
                              header: t("Location"),
                              mobileRole: "meta" as const,
                              search: snapshotLocation,
                              sortValue: snapshotLocation,
                              cell: (s: Snapshot) => (
                                <span className="text-fg-muted">{snapshotLocation(s) || "—"}</span>
                              ),
                            },
                          ]
                        : []),
                    ]}
                  />
                </div>
              ) : (
                <div className="px-5 py-4">
                  <LoadingRows rows={3} />
                </div>
              )}
            </Section>

            <Section
              title={t("Restore a backup")}
              description={
                restore?.oneClick === false && !clustered
                  ? t("Check a backup before restoring it into a separate Ether installation.")
                  : restore?.oneClick === false
                    ? t(
                        "Restore a backup you downloaded from Ether. Ether checks it first; on a cluster it then guides you through replacing the shared database.",
                      )
                    : t(
                        "Restore a backup you downloaded from Ether, or pick a snapshot above. Ether checks it first, keeps your current data so you can undo, and restarts by itself.",
                      )
              }
            >
              <FilePick
                label={t("Choose backup file")}
                accept=".etherbackup,.tar.gz,.gz"
                disabled={busy || restoring !== null}
                onFile={(file) => setRestoring({ kind: "upload", file, password })}
              />
            </Section>
            <Section
              title={t("Start fresh")}
              description={t(
                "Set up Ether again while keeping your viewers and their watch progress.",
              )}
            >
              <Button
                variant="outline"
                disabled={
                  busy || restoring !== null || !!restore?.pending || !!restore?.pendingUnreadable
                }
                onClick={() => setStartingFresh(true)}
              >
                {t("Start fresh")}
              </Button>
            </Section>
          </>
        )}
      </div>

      <StartFreshDrawer open={startingFresh} onClose={() => setStartingFresh(false)} />

      <Drawer
        open={selectedSnapshot !== null}
        onClose={closeSnapshot}
        title={t("Snapshot")}
        size="md"
        footer={
          activeSnapshot ? (
            <div className="flex w-full flex-wrap justify-end gap-2">
              <Button
                variant="outline"
                disabled={busy || activeSnapshot.remote}
                onClick={() => void downloadSnapshot(activeSnapshot)}
              >
                <Download size={14} /> {t("Download")}
              </Button>
              <Button
                disabled={busy || activeSnapshot.remote || restoring !== null}
                onClick={() => {
                  const snap = activeSnapshot;
                  closeSnapshot();
                  setRestoring({
                    kind: "snapshot",
                    name: snap.name,
                    created: snap.created,
                    size: snap.size,
                  });
                }}
              >
                <RotateCcw size={14} /> {t("Restore")}
              </Button>
            </div>
          ) : null
        }
      >
        {activeSnapshot ? (
          <div className="space-y-5">
            <BackupCard
              title={activeSnapshot.name}
              created={activeSnapshot.created}
              etherVersion={activeSnapshot.etherVersion}
              size={activeSnapshot.size}
              location={snapshotLocation(activeSnapshot) || undefined}
            />
            {activeSnapshot.remote ? (
              <Alert variant="info">
                <AlertDescription>
                  {activeSnapshot.node
                    ? t("Stored on {node}: download it from that node's admin page", {
                        node: activeSnapshot.node,
                      })
                    : t("Stored on another node: download it from that node's admin page")}
                </AlertDescription>
              </Alert>
            ) : (
              <div className="space-y-2">
                <label htmlFor="snapshot-backup-password" className="text-sm font-medium text-fg">
                  {t("Backup password")}
                </label>
                <PasswordInput
                  id="snapshot-backup-password"
                  ref={drawerPasswordInput}
                  aria-invalid={passwordPrompt && !passwordOK ? true : undefined}
                  aria-describedby={
                    passwordPrompt && !passwordOK
                      ? "snapshot-backup-password-prompt"
                      : "snapshot-backup-password-help"
                  }
                  autoComplete="new-password"
                  spellCheck={false}
                  value={password}
                  onChange={(e) => setPassword(e.currentTarget.value)}
                />
                <p id="snapshot-backup-password-help" className="text-xs text-fg-muted">
                  {t(
                    "Downloads are encrypted with it and restoring one asks for it again. At least {min} characters; Ether does not keep it.",
                    { min: MIN_BACKUP_PASSWORD },
                  )}
                </p>
                {passwordPrompt && !passwordOK ? (
                  <Alert variant="warning" role="alert" id="snapshot-backup-password-prompt">
                    <AlertDescription>
                      {t("Enter a backup password to download")}
                      {". "}
                      {t(
                        "Downloads are encrypted with it and restoring one asks for it again. At least {min} characters; Ether does not keep it.",
                        { min: MIN_BACKUP_PASSWORD },
                      )}
                    </AlertDescription>
                  </Alert>
                ) : null}
                {exportError ? (
                  <Alert variant="destructive" role="alert">
                    <AlertDescription>{restoreErrorMessage(exportError)}</AlertDescription>
                  </Alert>
                ) : null}
              </div>
            )}
          </div>
        ) : null}
      </Drawer>

      <RestoreDrawer
        source={restoring}
        oneClick={restore?.oneClick !== false}
        standalonePostgres={restore?.oneClick === false && !clustered}
        onClose={() => {
          setRestoring(null);
          void load();
        }}
      />
      <SaveBar
        dirty={dirty}
        saving={saving}
        error={saveError}
        onSave={saveSchedule}
        onDiscard={() => {
          reset();
          setSaveError(null);
        }}
      />
    </>
  );
}
