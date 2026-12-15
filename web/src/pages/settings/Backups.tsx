import {
  Alert,
  AlertDescription,
  Button,
  Input,
  PagedTable,
  SettingsSection,
  Switch,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Download, Plus, RotateCcw } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { useClustered } from "./Cluster";
import { NumberInput, PasswordInput } from "../../components/fields";
import { Section } from "../../components/layout";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { restoreApi, type RestoreState } from "../../lib/ops";
import { PendingRestore, RestoreReportPanel } from "./RestoreReport";
import { RestoreDrawer, type RestoreSource } from "./RestoreDrawer";
import { getLocale, t } from "../../i18n";
import { apiFetch, API_BASE, getToken, SESSION_HEADER } from "../../lib/api";
import { formatBytes } from "../../lib/format";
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
  // The guided restore: what the drawer restores, and this server's restore state.
  const [restoring, setRestoring] = useState<RestoreSource | null>(null);
  const [restore, setRestore] = useState<RestoreState | null>(null);
  // Held in memory only: never saved, and gone when the page closes.
  const [password, setPassword] = useState("");
  const passwordOK = password.length >= MIN_BACKUP_PASSWORD;
  const passwordInput = useRef<HTMLInputElement>(null);
  const [passwordPrompt, setPasswordPrompt] = useState(false);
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

  const undoRestoredAt = restore?.oneClick && restore.undoable ? restore.undoRestoredAt : undefined;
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
                  ref={passwordInput}
                  aria-invalid={passwordPrompt && !passwordOK}
                  aria-describedby={
                    passwordPrompt && !passwordOK ? "backup-password-prompt" : undefined
                  }
                  autoComplete="new-password"
                  spellCheck={false}
                  value={password}
                  onChange={(e) => setPassword(e.currentTarget.value)}
                />
              </SettingsRow>
              {passwordPrompt && !passwordOK ? (
                <div className="px-5 py-4">
                  <Alert variant="warning" role="alert" id="backup-password-prompt">
                    <AlertDescription>
                      {t("Enter a backup password to download")}
                      {". "}
                      {t(
                        "Downloads are encrypted with it and restoring one asks for it again. At least {min} characters; Ether does not keep it.",
                        { min: MIN_BACKUP_PASSWORD },
                      )}
                    </AlertDescription>
                  </Alert>
                </div>
              ) : null}
              {data ? (
                <PagedTable
                  rows={data.snapshots ?? []}
                  rowKey={(s) => s.name}
                  pageSize={10}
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
                      search: (s) => s.name,
                      sortValue: (s) => s.created,
                      cell: (s) => new Date(s.created).toLocaleString(getLocale()),
                    },
                    {
                      key: "size",
                      header: t("Size"),
                      align: "right",
                      sortValue: (s) => s.size,
                      cell: (s) => <span className="tabular-nums">{formatBytes(s.size)}</span>,
                    },
                    ...((data.snapshots ?? []).some((s) => snapshotLocation(s))
                      ? [
                          {
                            key: "location",
                            header: t("Location"),
                            search: snapshotLocation,
                            sortValue: snapshotLocation,
                            cell: (s: Snapshot) => (
                              <span className="text-fg-muted">{snapshotLocation(s) || "—"}</span>
                            ),
                          },
                        ]
                      : []),
                    {
                      key: "download",
                      header: "",
                      align: "right",
                      cell: (s) => (
                        <div className="flex flex-col items-end gap-1">
                          <div className="flex flex-wrap justify-end gap-2">
                            <Button
                              variant="outline"
                              size="sm"
                              disabled={busy || s.remote || restoring !== null}
                              aria-label={t("Restore {name}", { name: s.name })}
                              onClick={() => setRestoring({ kind: "snapshot", name: s.name })}
                            >
                              <RotateCcw size={14} /> {t("Restore")}
                            </Button>
                            <Button
                              variant="outline"
                              size="sm"
                              disabled={busy || s.remote}
                              aria-label={t("Download {name}", { name: s.name })}
                              onClick={() => {
                                if (!passwordOK) {
                                  setPasswordPrompt(true);
                                  passwordInput.current?.focus();
                                  passwordInput.current?.scrollIntoView?.({ block: "center" });
                                  return;
                                }
                                void run(() => exportBackup(s.name, password));
                              }}
                            >
                              <Download size={14} /> {t("Download")}
                            </Button>
                          </div>
                          {s.remote ? (
                            <p className="max-w-xs text-xs text-fg-muted">
                              {s.node
                                ? t("Stored on {node}: download it from that node's admin page", {
                                    node: s.node,
                                  })
                                : t(
                                    "Stored on another node: download it from that node's admin page",
                                  )}
                            </p>
                          ) : null}
                        </div>
                      ),
                    },
                  ]}
                />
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
          </>
        )}
      </div>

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
