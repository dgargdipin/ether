import {
  PluginFailureDetails,
  pluginFailureSentence,
  type PluginFailure,
} from "../../../components/PluginFailure";
import { useEffect, useState } from "react";
import { Badge, Button } from "@braedonsaunders/appkit-ui";
import { AlertTriangle, RefreshCw } from "lucide-react";
import { apiFetch } from "../../../lib/api";
import { relativeTime } from "../../../lib/format";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";

export interface ActionJob {
  path: string;
  label?: string;
  kind?: string;
  state: string;
  code?: string;
  resumesAfterUpdate?: boolean;
  progress?: string;
  outcome?: string;
  error?: string;
  failure?: PluginFailure;
  started?: string;
  finished?: string;
}

export function ActionJobs({ id, path }: { id: string; path?: string }) {
  const { locale } = useLocale();
  const [jobs, setJobs] = useState<ActionJob[]>([]);
  const [error, setError] = useState("");
  useEffect(() => {
    let live = true;
    let timer: ReturnType<typeof setTimeout>;
    setJobs([]);
    async function load() {
      try {
        const next = await apiFetch<ActionJob[]>(
          `/plugins/${encodeURIComponent(id)}/jobs?locale=${encodeURIComponent(locale)}`,
        );
        if (live) {
          setJobs(path ? next.filter((job) => job.path === path) : next);
          setError("");
        }
      } catch (e) {
        if (live) setError(String(e));
      }
      if (live) timer = setTimeout(load, 2000);
    }
    void load();
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [id, locale, path]);
  if (!jobs.length && !error) return null;
  return (
    <div className="space-y-3 rounded-xl border border-border bg-surface p-4">
      <h3 className="text-sm font-medium">{t("Background jobs")}</h3>
      {error ? (
        <p role="alert" className="text-xs text-danger">
          {error}
        </p>
      ) : null}
      <div className="space-y-3">
        {jobs.map((job) => {
          const stoppedForUpdate = job.code === "stopped_for_plugin_update";
          const isRunning = !stoppedForUpdate && job.state === "running";
          const isQueued = !stoppedForUpdate && job.state === "queued";
          const isGuard = job.code === "delete_guard";
          const isCanceled = job.state === "canceled" || job.state === "cancelled";
          const isDone = job.state === "done";
          const timestamp = job.finished || job.started;
          return (
            <div
              key={`${job.path}|${job.started ?? ""}`}
              className="flex flex-wrap items-start justify-between gap-3 rounded-lg border border-border/60 bg-surface-muted/30 px-3 py-2.5 text-sm"
            >
              <div className="min-w-0 flex-1 space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="font-medium text-fg" title={job.path}>
                    {job.label ||
                      job.path
                        .replace(/^\/ether\/(job\/)?/, "")
                        .replace(/[-_/]+/g, " ")
                        .replace(/^\p{L}/u, (letter) => letter.toUpperCase()) ||
                      t("Action")}
                  </span>
                  {stoppedForUpdate ? (
                    <Badge variant="outline">{t("Stopped")}</Badge>
                  ) : isRunning ? (
                    <Badge variant="secondary" className="gap-1">
                      <RefreshCw size={11} className="animate-spin" aria-hidden />
                      {t("Running")}
                    </Badge>
                  ) : isQueued ? (
                    <Badge variant="outline">{t("Queued")}</Badge>
                  ) : isGuard ? (
                    <Badge variant="outline" className="gap-1 border-warning/50 text-warning">
                      <AlertTriangle size={11} aria-hidden />
                      {t("Paused · Needs choice")}
                    </Badge>
                  ) : isDone ? (
                    <Badge variant="secondary">{t("Completed")}</Badge>
                  ) : isCanceled ? (
                    <Badge variant="outline">{t("Cancelled")}</Badge>
                  ) : (
                    <Badge variant="destructive">{t("Failed")}</Badge>
                  )}
                  {timestamp ? (
                    <span className="text-xs text-fg-muted">{relativeTime(timestamp)}</span>
                  ) : null}
                </div>
                {job.progress ? (
                  <p className="text-xs text-fg-muted" role="status">
                    {job.progress}
                  </p>
                ) : null}
                {job.outcome ? <p className="text-xs text-fg-muted">{job.outcome}</p> : null}
                {stoppedForUpdate ? (
                  <p className="text-xs text-fg-muted">
                    {job.resumesAfterUpdate
                      ? t("Stopped · resumes after the update")
                      : t("Stopped for plugin update")}
                  </p>
                ) : job.failure ? (
                  <>
                    <p className="text-xs text-danger">{pluginFailureSentence(job.failure)}</p>
                    <PluginFailureDetails failure={job.failure} />
                  </>
                ) : job.error ? (
                  <p className={isGuard ? "text-xs text-warning" : "text-xs text-danger"}>
                    {job.error}
                  </p>
                ) : null}
              </div>
              {isRunning || isQueued ? (
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    void apiFetch(`/plugins/${encodeURIComponent(id)}/jobs/cancel`, {
                      method: "POST",
                      body: JSON.stringify({ path: job.path }),
                    }).catch((e) => setError(String(e)));
                  }}
                >
                  {t("Cancel")}
                </Button>
              ) : null}
            </div>
          );
        })}
      </div>
    </div>
  );
}
