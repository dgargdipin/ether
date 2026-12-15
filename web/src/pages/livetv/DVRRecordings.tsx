import {
  Badge,
  Button,
  Checkbox,
  Spinner,
  Tooltip,
  confirmDialog,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  CalendarClock,
  ChevronDown,
  ChevronRight,
  Circle,
  HardDrive,
  ListChecks,
  Shield,
} from "lucide-react";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { SubtabNav } from "../../components/layout";
import { ErrorPanel } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes, formatNumber } from "../../lib/format";
import { useAsync, useInterval, type AsyncState } from "../../lib/hooks";
import { dayClock, type ChannelSummary } from "./model";
import {
  dvr,
  recordingLabel,
  type Airing,
  type DVRStatus,
  type Job,
  type Recording,
  type Rule,
} from "./dvr";
import { DVRRuleDrawer } from "./DVRRuleDrawer";

function kindLabel(kind: Rule["kind"]) {
  switch (kind) {
    case "series":
      return t("Series");
    case "movie":
      return t("Movie");
    case "keyword":
      return t("Keyword");
  }
}

function Empty({ children }: { children: ReactNode }) {
  return <p className="px-4 py-5 text-sm text-fg-muted">{children}</p>;
}

function Row({
  title,
  detail,
  checked,
  onActivate,
}: {
  title: string;
  detail: ReactNode;
  checked?: boolean;
  onActivate: () => void;
}) {
  return (
    <li className="flex items-center hover:bg-surface-hover">
      {checked !== undefined && (
        <Checkbox
          className="ms-4 shrink-0"
          aria-label={t("Select {title}", { title })}
          checked={checked}
          onChange={onActivate}
        />
      )}
      <button
        type="button"
        className="flex min-w-0 flex-1 items-center gap-4 px-4 py-3 text-start focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50"
        onClick={onActivate}
        aria-pressed={checked}
        aria-haspopup={checked === undefined ? "dialog" : undefined}
      >
        <span className="min-w-0 flex-1">
          <span className="block text-sm font-medium break-words">{title}</span>
          <span className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-fg-muted">
            {detail}
          </span>
        </span>
        {checked === undefined && (
          <ChevronRight size={16} className="shrink-0 text-fg-muted rtl:rotate-180" aria-hidden />
        )}
      </button>
    </li>
  );
}

function name(p: Airing) {
  return p.showTitle || p.title;
}

function programmeDetails(p: Airing, channelName?: string) {
  return (
    <>
      {p.season && p.episode ? (
        <span>{t("S{season} E{episode}", { season: p.season, episode: p.episode })}</span>
      ) : null}
      {(p.episodeTitle || (p.showTitle && p.title !== p.showTitle)) && (
        <span className="break-words">{p.episodeTitle || p.title}</span>
      )}
      <span>{dayClock(p.start)}</span>
      {(p.channelName || channelName) && <span>{p.channelName || channelName}</span>}
    </>
  );
}

function jobDetails(job: Job) {
  return (
    <Badge
      variant={
        job.status === "recording"
          ? "destructive"
          : job.status === "conflict"
            ? "warning"
            : "secondary"
      }
    >
      {recordingLabel(job.status)}
    </Badge>
  );
}

function recordingDetails(rec: Recording) {
  return (
    <>
      <span>{formatBytes(rec.sizeBytes)}</span>
      {rec.status === "partial" && <Badge variant="warning">{t("Partial recording")}</Badge>}
      {rec.status === "recording" && <Badge variant="destructive">{t("Recording")}</Badge>}
    </>
  );
}

function canDeleteRecording(rec: Recording) {
  return !rec.protect && rec.status !== "recording";
}

function DeleteRecordingButton({
  recording,
  busy,
  onDelete,
}: {
  recording: Recording;
  busy: boolean;
  onDelete: () => void;
}) {
  const descriptionId = useId();
  const button = (
    <Button variant="ghost" disabled={busy || !canDeleteRecording(recording)} onClick={onDelete}>
      {t("Delete")}
    </Button>
  );
  if (!recording.protect) return button;

  const hint = t("Remove protection to delete");
  return (
    <Tooltip
      content={hint}
      className="left-auto right-0 w-max max-w-48 translate-x-0 whitespace-normal"
    >
      <span
        tabIndex={0}
        aria-describedby={descriptionId}
        className="inline-flex rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        {button}
        <span id={descriptionId} className="sr-only">
          {hint}
        </span>
      </span>
    </Tooltip>
  );
}

export function DVRRecordings({
  channels,
  openSettings,
  toolbarActions,
  status,
  search,
  editing,
  onEdit,
}: {
  channels: ChannelSummary[];
  openSettings: () => void;
  toolbarActions: ReactNode;
  status: AsyncState<DVRStatus | undefined>;
  search: string;
  editing: Rule | undefined;
  onEdit: (rule?: Rule) => void;
}) {
  if (status.error)
    return (
      <div className="space-y-3 p-4">
        <Button size="sm" variant="outline" onClick={openSettings}>
          {t("Live TV settings")}
        </Button>
        <ErrorPanel error={status.error} onRetry={() => void status.reload()} />
      </div>
    );
  if (!status.data)
    return (
      <div className="p-4">
        <Spinner label={t("Loading recordings")} />
      </div>
    );
  if (!status.data.available)
    return (
      <div className="space-y-3 p-4">
        <p className="text-sm text-fg-muted">{t("Recording is unavailable.")}</p>
        <Button onClick={openSettings}>{t("Live TV settings")}</Button>
      </div>
    );
  return (
    <RecordingLists
      status={status.data}
      toolbarActions={toolbarActions}
      channels={channels}
      search={search}
      editing={editing}
      onEdit={onEdit}
    />
  );
}

function RecordingLists({
  status,
  toolbarActions,
  channels,
  search,
  editing,
  onEdit,
}: {
  status: DVRStatus;
  toolbarActions: ReactNode;
  channels: ChannelSummary[];
  search: string;
  editing: Rule | undefined;
  onEdit: (rule?: Rule) => void;
}) {
  const [params, setParams] = useSearchParams();
  const selected = params.get("tab");
  const tab = selected === "rules" || selected === "recorded" ? selected : "upcoming";
  const query = search.trim().toLocaleLowerCase();
  const searchRecordings = tab === "recorded" && !!query;
  const matches = (...fields: (string | undefined)[]) =>
    !query || fields.some((field) => field?.toLocaleLowerCase().includes(query));
  const channelName = (id?: string) => channels.find((channel) => channel.id === id)?.name;
  const matchesProgramme = (p: Airing) =>
    matches(p.title, p.showTitle, p.episodeTitle, p.channelName || channelName(p.channelId));
  const tabs = [
    { key: "upcoming", label: t("Upcoming") },
    { key: "rules", label: t("Recording rules") },
    { key: "recorded", label: t("Recorded") },
  ];
  const jobs = useAsync(dvr.jobs, []);
  const storage = useAsync(dvr.storage, []);
  const rules = useAsync(dvr.rules, []);
  const [cursor, setCursor] = useState("");
  const [previous, setPrevious] = useState<string[]>([]);
  const recordingCursor = searchRecordings ? "" : cursor;
  const recordings = useAsync(
    async (signal) => ({
      cursor: recordingCursor,
      searching: searchRecordings,
      page: searchRecordings
        ? { items: await dvr.recordingInventory(signal), next: undefined }
        : await dvr.recordings(recordingCursor, signal),
    }),
    [recordingCursor, searchRecordings],
  );
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
  const [selection, setSelection] = useState<Set<string>>();
  const [openId, setOpenId] = useState<string>();

  useEffect(() => {
    setSelection(undefined);
    setOpenId(undefined);
  }, [tab, query, recordingCursor]);

  useInterval(() => {
    if (writing.current) return;
    void jobs.reload();
    void storage.reload();
    void recordings.reload();
  }, 30_000);

  async function mutate(
    ids: string[],
    action: (id: string) => Promise<unknown>,
    refresh: (updated: Set<string>) => void | Promise<void>,
    confirmation?: { title: string; message?: string; confirmLabel: string; cancelLabel?: string },
  ) {
    if (writing.current || !ids.length) return;
    writing.current = true;
    setBusy(true);
    try {
      if (
        confirmation &&
        !(await confirmDialog({
          title: confirmation.title,
          message: confirmation.message ?? "",
          confirmLabel: confirmation.confirmLabel,
          cancelLabel: confirmation.cancelLabel,
          tone: "danger",
        }))
      )
        return;
      const updated = new Set<string>();
      let failure: unknown;
      for (const id of ids) {
        try {
          await action(id);
          updated.add(id);
        } catch (error) {
          failure ??= error;
        }
      }
      setSelection((current) => current && new Set([...current].filter((id) => !updated.has(id))));
      await refresh(updated);
      if (failure) throw failure;
    } catch (error) {
      toast.error(t("Couldn't update recordings"), { description: errorMessage(error) });
    } finally {
      writing.current = false;
      setBusy(false);
    }
  }

  const active = jobs.data?.filter((job) => job.status === "recording") ?? [];
  const activeCount = jobs.data ? active.length : status.active;
  const pending = jobs.data?.filter((job) => job.status !== "recording") ?? [];
  const next = pending.find((job) => job.status === "scheduled");
  const space = storage.data;
  const page =
    recordings.data?.cursor === recordingCursor && recordings.data.searching === searchRecordings
      ? recordings.data.page
      : undefined;
  const upcoming = [...active, ...pending].filter((job) => matchesProgramme(job.programme));
  const matchingRules = (rules.data ?? []).filter((rule) =>
    matches(rule.title, rule.keyword, channelName(rule.channelId)),
  );
  const recorded = (page?.items ?? []).filter((rec) => matchesProgramme(rec.programme));
  const error =
    storage.error || { upcoming: jobs.error, rules: rules.error, recorded: recordings.error }[tab];
  const visibleIds = { upcoming, rules: matchingRules, recorded }[tab].flatMap((item) =>
    item.id ? [item.id] : [],
  );
  const selectedIds = new Set(visibleIds.filter((id) => selection?.has(id)));
  const drawerJob = tab === "upcoming" ? upcoming.find((job) => job.id === openId) : undefined;
  const drawerRecording =
    tab === "recorded" ? recorded.find((rec) => rec.id === openId) : undefined;
  const drawerProgramme = drawerJob?.programme ?? drawerRecording?.programme;

  function rowActivation(id: string | undefined, open: () => void) {
    return {
      checked: selection && id ? selectedIds.has(id) : undefined,
      onActivate: () => {
        if (writing.current) return;
        if (!selection || !id) {
          open();
          return;
        }
        setSelection((current) => {
          const next = new Set(current);
          if (next.has(id)) next.delete(id);
          else next.add(id);
          return next;
        });
      },
    };
  }

  function cancelJobs(items: Job[], stop: boolean) {
    const single = items.length === 1;
    void mutate(
      items.map((job) => job.id),
      dvr.cancel,
      async (updated) => {
        if (openId && updated.has(openId)) setOpenId(undefined);
        await Promise.all([jobs.reload(), storage.reload(), recordings.reload()]);
      },
      {
        title: stop
          ? single
            ? t("Stop this recording?")
            : t("Stop selected recordings?")
          : single
            ? t("Cancel this recording?")
            : t("Cancel selected recordings?"),
        confirmLabel: stop
          ? single
            ? t("Stop recording")
            : t("Stop recordings")
          : single
            ? t("Cancel recording")
            : t("Cancel recordings"),
        cancelLabel: single ? t("Keep recording") : t("Keep recordings"),
      },
    );
  }

  function deleteRules(ids: string[]) {
    void mutate(
      ids,
      dvr.deleteRule,
      async (updated) => {
        if (editing?.id && updated.has(editing.id)) onEdit();
        await Promise.all([rules.reload(), jobs.reload()]);
      },
      {
        title:
          ids.length === 1
            ? t("Delete this recording rule?")
            : t("Delete selected recording rules?"),
        confirmLabel: t("Delete"),
      },
    );
  }

  function protectRecordings(items: Recording[], protect: boolean) {
    const updates = new Map<string, Recording>();
    void mutate(
      items.map((rec) => rec.id),
      async (id) => {
        updates.set(id, await dvr.protect(id, protect));
      },
      () => {
        if (!updates.size) return;
        recordings.setData((current) => {
          const result = current ?? recordings.data!;
          return {
            ...result,
            page: {
              ...result.page,
              items: result.page.items?.map((rec) => updates.get(rec.id) ?? rec) ?? [],
            },
          };
        });
      },
    );
  }

  function deleteRecordings(items: Recording[]) {
    const deletable = items.filter(canDeleteRecording);
    const single = deletable.length === 1 ? deletable[0] : undefined;
    void mutate(
      deletable.map((rec) => rec.id),
      dvr.deleteRecording,
      async (updated) => {
        if (openId && updated.has(openId)) setOpenId(undefined);
        void storage.reload();
        if (
          !searchRecordings &&
          previous.length &&
          page?.items?.length &&
          page.items.every((rec) => updated.has(rec.id))
        ) {
          setCursor(previous.at(-1)!);
          setPrevious(previous.slice(0, -1));
        } else {
          await recordings.reload();
        }
      },
      {
        title: single
          ? t("Delete {name}?", { name: name(single.programme) })
          : t("Delete selected recordings?"),
        message: single
          ? t("This deletes the recording file.")
          : t("This deletes the selected recording files."),
        confirmLabel: t("Delete"),
      },
    );
  }

  const selectionItems: ContextMenuEntry[] = [
    {
      key: "select-all",
      label: tab === "recorded" && !searchRecordings ? t("Select page") : t("Select all"),
      onSelect: () => setSelection(new Set(visibleIds)),
    },
  ];
  function addAction(
    key: string,
    label: string,
    count: number,
    onSelect: () => void,
    danger = false,
  ) {
    if (count > 0) {
      selectionItems.push({ key, label: `${label} (${formatNumber(count)})`, onSelect, danger });
    }
  }
  if (tab === "upcoming") {
    const toCancel = upcoming.filter(
      (job) => selectedIds.has(job.id) && job.status !== "recording",
    );
    const toStop = upcoming.filter((job) => selectedIds.has(job.id) && job.status === "recording");
    addAction(
      "cancel",
      t("Cancel recording"),
      toCancel.length,
      () => cancelJobs(toCancel, false),
      true,
    );
    addAction("stop", t("Stop recording"), toStop.length, () => cancelJobs(toStop, true), true);
  } else if (tab === "recorded") {
    const selectedRecordings = recorded.filter((rec) => selectedIds.has(rec.id));
    const toProtect = selectedRecordings.filter((rec) => !rec.protect);
    const toUnprotect = selectedRecordings.filter((rec) => rec.protect);
    const toDelete = selectedRecordings.filter(canDeleteRecording);
    addAction("protect", t("Protect"), toProtect.length, () => protectRecordings(toProtect, true));
    addAction("unprotect", t("Remove protection"), toUnprotect.length, () =>
      protectRecordings(toUnprotect, false),
    );
    addAction("delete", t("Delete"), toDelete.length, () => deleteRecordings(toDelete), true);
  } else {
    addAction("delete", t("Delete"), selectedIds.size, () => deleteRules([...selectedIds]), true);
  }
  selectionItems.push(
    { key: "separator", separator: true },
    { key: "clear", label: t("Clear selection"), onSelect: () => setSelection(undefined) },
  );

  return (
    <div className="mx-auto w-full max-w-[90rem] space-y-4 p-4 sm:p-6">
      <div
        role="group"
        aria-label={t("Recordings")}
        className="flex min-w-0 flex-wrap items-center gap-2 [&>div]:mb-0"
      >
        <SubtabNav
          ariaLabel={t("Recordings")}
          tabs={tabs}
          active={tab}
          onSelect={(key) => {
            if (key === tab) return;
            onEdit();
            setParams((current) => {
              const next = new URLSearchParams(current);
              if (key === "upcoming") next.delete("tab");
              else next.set("tab", key);
              return next;
            });
          }}
          className="flex-wrap"
        />
        {toolbarActions}
        {(visibleIds.length > 0 || selection) &&
          (selection ? (
            <ActionMenu
              items={selectionItems}
              variant="outline"
              size="sm"
              scrollable
              disabled={busy || (tab === "recorded" && recordings.loading)}
            >
              {tn(selectedIds.size, "{count} selected", "{count} selected")}
              <ChevronDown size={14} aria-hidden />
            </ActionMenu>
          ) : (
            <Button
              size="sm"
              variant="outline"
              disabled={busy}
              onClick={() => setSelection(new Set())}
            >
              <ListChecks size={14} aria-hidden />
              {t("Select")}
            </Button>
          ))}
      </div>
      <div className="flex flex-wrap gap-x-6 gap-y-2 border-b border-border pb-3 text-sm">
        <span className="inline-flex min-w-0 items-center gap-2">
          <Circle
            size={12}
            className={activeCount ? "shrink-0 fill-danger text-danger" : "shrink-0 text-fg-muted"}
            aria-hidden
          />
          {activeCount
            ? tn(activeCount, "Recording {count} programme", "Recording {count} programmes")
            : t("Not recording")}
        </span>
        <span className="inline-flex min-w-0 items-center gap-2">
          <CalendarClock size={15} className="shrink-0 text-fg-muted" aria-hidden />
          {next
            ? t("Next up: {name} · {time}", {
                name: name(next.programme),
                time: dayClock(next.programme.start),
              })
            : t("Nothing scheduled next")}
        </span>
        {space && (
          <span className="inline-flex min-w-0 items-center gap-2">
            <HardDrive size={15} className="shrink-0 text-fg-muted" aria-hidden />
            {space.freeKnown
              ? t("{used} used · {free} free", {
                  used: formatBytes(space.usedBytes),
                  free: formatBytes(space.freeBytes),
                })
              : t("{used} used", { used: formatBytes(space.usedBytes) })}
          </span>
        )}
      </div>
      {error ? (
        <ErrorPanel
          error={error}
          onRetry={() =>
            void Promise.all([jobs.reload(), storage.reload(), rules.reload(), recordings.reload()])
          }
        />
      ) : null}
      <section aria-label={tabs.find(({ key }) => key === tab)?.label} className="min-w-0">
        {tab === "upcoming" && (
          <>
            {!jobs.data && jobs.loading ? (
              <Empty>{t("Loading…")}</Empty>
            ) : !upcoming.length && !jobs.error ? (
              <Empty>{query ? t("No matches found") : t("No upcoming recordings.")}</Empty>
            ) : null}
            <ul className="divide-y divide-border">
              {upcoming.map((job) => (
                <Row
                  key={job.id}
                  title={name(job.programme)}
                  detail={
                    <>
                      {programmeDetails(job.programme, channelName(job.programme.channelId))}
                      {jobDetails(job)}
                    </>
                  }
                  {...rowActivation(job.id, () => setOpenId(job.id))}
                />
              ))}
            </ul>
          </>
        )}
        {tab === "rules" && (
          <>
            {!matchingRules.length && !rules.error && (
              <Empty>
                {rules.loading
                  ? t("Loading…")
                  : query
                    ? t("No matches found")
                    : t("No recording rules yet.")}
              </Empty>
            )}
            <ul className="divide-y divide-border">
              {matchingRules.map((rule) => (
                <Row
                  key={rule.id}
                  title={rule.title || rule.keyword || t("Untitled")}
                  detail={
                    <>
                      <span>{kindLabel(rule.kind)}</span>
                      {!rule.enabled && <Badge variant="secondary">{t("Paused")}</Badge>}
                    </>
                  }
                  {...rowActivation(rule.id, () => onEdit(rule))}
                />
              ))}
            </ul>
          </>
        )}
        {tab === "recorded" && (
          <>
            {!recorded.length && !recordings.error && (
              <Empty>
                {recordings.loading
                  ? t("Loading…")
                  : query
                    ? t("No matches found")
                    : t("No recordings yet.")}
              </Empty>
            )}
            <ul className="divide-y divide-border">
              {recorded.map((rec) => (
                <Row
                  key={rec.id}
                  title={name(rec.programme)}
                  detail={
                    <>
                      {programmeDetails(rec.programme, channelName(rec.programme.channelId))}
                      {recordingDetails(rec)}
                      {rec.protect && <Badge variant="secondary">{t("Protected")}</Badge>}
                    </>
                  }
                  {...rowActivation(rec.id, () => setOpenId(rec.id))}
                />
              ))}
            </ul>
            {!searchRecordings && (page?.next || previous.length > 0) && (
              <div className="flex flex-wrap justify-end gap-2 border-t border-border px-4 py-3">
                <Button
                  variant="outline"
                  size="sm"
                  disabled={!previous.length || recordings.loading || busy}
                  onClick={() => {
                    setCursor(previous.at(-1)!);
                    setPrevious(previous.slice(0, -1));
                  }}
                >
                  {t("Previous")}
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={!page?.next || recordings.loading || busy}
                  onClick={() => {
                    setPrevious([...previous, cursor]);
                    setCursor(page!.next!);
                  }}
                >
                  {t("Next")}
                </Button>
              </div>
            )}
          </>
        )}
      </section>
      {drawerProgramme && !editing && (
        <Drawer
          open
          onClose={() => {
            if (!writing.current) setOpenId(undefined);
          }}
          title={name(drawerProgramme)}
          documentTitle={name(drawerProgramme)}
          footer={
            drawerJob ? (
              <Button
                variant="outline"
                disabled={busy}
                onClick={() => cancelJobs([drawerJob], drawerJob.status === "recording")}
              >
                {drawerJob.status === "recording" ? t("Stop recording") : t("Cancel recording")}
              </Button>
            ) : drawerRecording ? (
              <>
                <Button
                  variant={drawerRecording.protect ? "secondary" : "outline"}
                  aria-pressed={Boolean(drawerRecording.protect)}
                  disabled={busy || recordings.loading}
                  onClick={() => protectRecordings([drawerRecording], !drawerRecording.protect)}
                >
                  <Shield size={14} aria-hidden />
                  {drawerRecording.protect ? t("Protected") : t("Protect")}
                </Button>
                <DeleteRecordingButton
                  recording={drawerRecording}
                  busy={busy || recordings.loading}
                  onDelete={() => deleteRecordings([drawerRecording])}
                />
              </>
            ) : undefined
          }
        >
          <div className="flex flex-wrap items-center gap-2 text-sm text-fg-muted">
            {programmeDetails(drawerProgramme, channelName(drawerProgramme.channelId))}
            {drawerJob && jobDetails(drawerJob)}
            {drawerRecording && recordingDetails(drawerRecording)}
          </div>
        </Drawer>
      )}
      {editing && (tab === "rules" || !editing.id) && (
        <DVRRuleDrawer
          key={editing.id ?? "new"}
          rule={editing}
          channels={channels}
          close={() => onEdit()}
          busy={busy}
          onDelete={editing.id ? () => deleteRules([editing.id!]) : undefined}
          saved={() => {
            onEdit();
            void Promise.all([
              rules.reload(),
              jobs.reload(),
              recordings.reload(),
              storage.reload(),
            ]);
          }}
        />
      )}
    </div>
  );
}
