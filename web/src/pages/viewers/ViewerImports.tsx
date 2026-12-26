import {
  Alert,
  AlertDescription,
  Button,
  SearchSelect,
  Select,
  SettingsSection,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Download } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { ErrorPanel } from "../../components/feedback";
import { PasswordInput } from "../../components/fields";
import { Section } from "../../components/layout";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t, tn } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { apiBlob, apiFetch, API_BASE, errorMessage, getToken, SESSION_HEADER } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { listPlexServers } from "../../lib/plex-servers";
import { base, failure, FilePick, post, saveBlob, useBusy } from "../settings/adoption";

// Both tools always act on the viewer whose profile is open.
export function ViewerImports({ viewer, username }: { viewer: number; username: string }) {
  return (
    <div className="space-y-6">
      <PlexImport key={`plex-${viewer}`} viewer={viewer} username={username} />
      <CsvTools key={`csv-${viewer}`} viewer={viewer} />
    </div>
  );
}

type Plan = {
  id: string;
  imported: boolean;
  items: { title: string; key: number; views: number; rating: number; offsetMs: number }[];
  lists: {
    name: string;
    kind: string;
    keys: number[];
    unmatched?: number;
    clear?: boolean;
  }[];
  warnings: string[];
};
type PreviewStatus = {
  id: string;
  status: "running" | "done" | "error" | "cancelled";
  progress?: { scanned?: number };
  error?: string;
  plan?: Plan;
};
async function download(path: string, name: string) {
  saveBlob(await apiBlob(API_BASE + base + path), name);
}

async function upload(
  path: string,
  file: File,
  contentType: string,
  headers: Record<string, string> = {},
) {
  const res = await fetch(API_BASE + base + path, {
    method: "POST",
    body: file,
    headers: {
      ...headers,
      [SESSION_HEADER]: getToken(),
      "X-Ether-Request": "1",
      "Content-Type": contentType,
    },
  });
  if (!res.ok) throw await failure(res);
  return (await res.json()) as unknown;
}

/** Step two of every import: what will change, and the explicit import action. */
function ImportReview({
  id,
  plan,
  busy,
  onImport,
}: {
  id: string;
  plan: Plan;
  busy: boolean;
  onImport: () => void;
}) {
  const listNotices = plan.lists.flatMap(({ name, unmatched, clear }) => {
    if (unmatched)
      return [
        t("{name} was skipped ({count} titles without a match).", { name, count: unmatched }),
      ];
    if (clear && !plan.imported) return [t("Import will remove all titles from {name}.", { name })];
    return [];
  });
  const warnings = [...listNotices, ...plan.warnings];
  const listCount = plan.lists.filter((list) => !list.unmatched).length;
  return (
    <Section
      id={id}
      title={plan.imported ? t("Imported") : t("Review import")}
      description={`${tn(plan.items.length, "{count} watch record", "{count} watch records")} · ${tn(
        listCount,
        "{count} playlist or collection",
        "{count} playlists and collections",
      )}`}
      footer={
        <Button size="sm" disabled={busy || plan.imported} onClick={onImport}>
          {plan.imported ? t("Import complete") : t("Import reviewed records")}
        </Button>
      }
    >
      {warnings.length > 0 ? (
        <ul className="list-disc space-y-1 pl-5 text-sm text-warning md:max-h-52 md:overflow-auto">
          {warnings.map((w, i) => (
            <li key={i}>{w}</li>
          ))}
        </ul>
      ) : null}
      {plan.items.length ? (
        <ul className="space-y-0.5 text-sm md:max-h-64 md:overflow-auto">
          {plan.items.map((it, i) => (
            <li key={i}>
              {it.title} · {tn(it.views, "{count} watch", "{count} watches")} ·{" "}
              {t("rating {rating}", { rating: it.rating || "—" })}
              {it.offsetMs > 0
                ? ` · ${t("resume at {minutes} min", { minutes: Math.floor(it.offsetMs / 60000) })}`
                : ""}
            </li>
          ))}
        </ul>
      ) : (
        <p className="text-sm text-fg-muted">{t("Nothing matched.")}</p>
      )}
    </Section>
  );
}

function useImportPlan(reviewId: string) {
  const [plan, setPlan] = useState<Plan | null>(null);
  const { busy, run } = useBusy();
  useEffect(() => {
    if (plan)
      document.getElementById(reviewId)?.scrollIntoView?.({ block: "nearest", behavior: "smooth" });
  }, [plan, reviewId]);
  const review: ReactNode = plan ? (
    <ImportReview
      id={reviewId}
      plan={plan}
      busy={busy}
      onImport={() =>
        void run(async () => {
          setPlan(await post<Plan>("/migration/import", { id: plan.id }));
          toast.success(t("Import complete"));
        })
      }
    />
  ) : null;
  return { setPlan, busy, run, review };
}

function cancelJob(id: string) {
  if (!id) return;
  void post(`/migration/preview/${id}/cancel`).catch(() => {});
}

function PlexImport({ viewer, username }: { viewer: number; username: string }) {
  const servers = useAsync(listPlexServers, []);
  const [serverID, setServerID] = useState("");
  const url = (servers.data ?? []).find((s) => String(s.id) === serverID)?.url ?? "";
  const [token, setToken] = useState("");
  const [scanned, setScanned] = useState<number | null>(null);
  const [previewError, setPreviewError] = useState("");
  const { setPlan, busy, run, review } = useImportPlan("plex-import-review");
  const generation = useRef(0);
  const jobID = useRef("");
  useEffect(
    () => () => {
      generation.current += 1;
      cancelJob(jobID.current);
    },
    [],
  );
  const stopPreview = () => {
    generation.current += 1;
    const id = jobID.current;
    jobID.current = "";
    cancelJob(id);
    setScanned(null);
  };
  const edit = (fn: (v: string) => void) => (v: string) => {
    fn(v);
    setPlan(null);
    setPreviewError("");
    stopPreview();
  };
  return (
    <>
      <SettingsSection
        title={t("One-time Plex import")}
        footer={
          busy ? (
            <Button size="sm" variant="outline" onClick={stopPreview}>
              {t("Cancel preview")}
            </Button>
          ) : (
            <Button
              size="sm"
              variant="outline"
              disabled={!url || !token || !viewer}
              onClick={() =>
                void run(async () => {
                  setPreviewError("");
                  setPlan(null);
                  setScanned(0);
                  const mine = ++generation.current;
                  const started = await post<PreviewStatus>("/migration/preview", {
                    url,
                    token,
                    viewers: [
                      {
                        localUserId: viewer,
                        name: username,
                      },
                    ],
                  });
                  if (generation.current !== mine) {
                    cancelJob(started.id);
                    return;
                  }
                  jobID.current = started.id;
                  try {
                    for (;;) {
                      if (generation.current !== mine) return;
                      const st = await apiFetch<PreviewStatus>(
                        `${base}/migration/preview/${started.id}`,
                      );
                      if (generation.current !== mine) return;
                      setScanned(st.progress?.scanned ?? 0);
                      if (st.status === "done") {
                        if (!st.plan?.id) throw new Error(t("Plex preview failed"));
                        setPlan(st.plan);
                        setToken("");
                        setScanned(null);
                        jobID.current = "";
                        return;
                      }
                      if (st.status === "error") {
                        throw new Error(
                          t("The Plex preview stopped: {error}", {
                            error: st.error || t("Plex preview failed"),
                          }),
                        );
                      }
                      if (st.status === "cancelled") {
                        setScanned(null);
                        jobID.current = "";
                        return;
                      }
                      await new Promise((resolve) => setTimeout(resolve, 400));
                    }
                  } catch (e) {
                    if (generation.current !== mine) return;
                    setPreviewError(errorMessage(e));
                    setScanned(null);
                    jobID.current = "";
                    throw e;
                  }
                })
              }
            >
              {t("Preview import")}
            </Button>
          )
        }
      >
        <SettingsRow
          setting="viewer-import-plex-server"
          stacked
          title={<label htmlFor="plex-import-server">{t("Server")}</label>}
          description={
            !servers.loading && !servers.error && !servers.data?.length ? (
              <a className="text-primary hover:underline" href="/ether/services/plexservers">
                {t("Manage Plex Media Server Sync")}
              </a>
            ) : undefined
          }
        >
          {servers.error ? (
            <ErrorPanel error={servers.error} onRetry={() => void servers.reload()} />
          ) : null}
          <Select
            id="plex-import-server"
            value={serverID}
            disabled={servers.loading || !!servers.error}
            onChange={(e) => edit(setServerID)(e.currentTarget.value)}
          >
            <option value="">{t("Select a server…")}</option>
            {(servers.data ?? []).map((server) => (
              <option key={server.id} value={server.id}>
                {server.name}
              </option>
            ))}
          </Select>
        </SettingsRow>
        <SettingsRow
          setting="viewer-import-plex-token"
          stacked
          title={<label htmlFor="plex-import-token">{t("Source viewer’s Plex token")}</label>}
          description={t(
            "That viewer's access token on the source server. It's used for the preview and not stored.",
          )}
        >
          <PasswordInput
            id="plex-import-token"
            autoComplete="off"
            value={token}
            onChange={(e) => edit(setToken)(e.currentTarget.value)}
          />
        </SettingsRow>
        {scanned !== null && (
          <Alert variant="info" role="status">
            <AlertDescription>
              {t("Reading the Plex server… {count} scanned", { count: scanned })}
            </AlertDescription>
          </Alert>
        )}
        {previewError && (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{previewError}</AlertDescription>
          </Alert>
        )}
      </SettingsSection>
      {review}
    </>
  );
}

const CSV_SERVICES = [
  { value: "letterboxd", label: "Letterboxd" },
  { value: "trakt", label: "Trakt" },
];
const CSV_KINDS = localized(() => [
  { value: "history", label: t("History") },
  { value: "ratings", label: t("Ratings") },
  { value: "watchlist", label: t("Watchlist") },
]);

function CsvTools({ viewer }: { viewer: number }) {
  const [format, setFormat] = useState("letterboxd");
  const [kind, setKind] = useState("history");
  const { setPlan, busy, run, review } = useImportPlan("csv-import-review");
  const query = `viewer=${viewer}&format=${format}&kind=${kind}`;
  const edit = (fn: (v: string) => void) => (v: string) => {
    fn(v);
    setPlan(null);
  };
  return (
    <>
      <SettingsSection
        title={t("Trakt and Letterboxd files")}

        footer={
          <div className="flex flex-wrap items-center justify-end gap-2">
            <Button
              size="sm"
              variant="outline"
              disabled={busy || !viewer}
              onClick={() =>
                void run(() =>
                  download(`/migration/csv/export?${query}`, `ether-${format}-${kind}.csv`),
                )
              }
            >
              <Download size={14} /> {t("Export CSV")}
            </Button>
            <FilePick
              label={t("Preview a CSV import")}
              accept=".csv,text/csv"
              disabled={busy || !viewer}
              onFile={(file) =>
                void run(async () => {
                  setPlan(
                    (await upload(`/migration/csv/preview?${query}`, file, "text/csv")) as Plan,
                  );
                })
              }
            />
          </div>
        }
      >
        <SettingsRow
          setting="viewer-import-csv-service"
          title={t("Service")}
          control={
            <div className="w-full sm:w-48">
              <SearchSelect
                {...searchSelectLabels()}
                ariaLabel={t("CSV service")}
                value={format}
                onChange={edit(setFormat)}
                options={CSV_SERVICES}
              />
            </div>
          }
        />
        <SettingsRow
          setting="viewer-import-csv-contents"
          title={t("Contents")}
          control={
            <div className="w-full sm:w-48">
              <SearchSelect
                {...searchSelectLabels()}
                ariaLabel={t("CSV contents")}
                value={kind}
                onChange={edit(setKind)}
                options={CSV_KINDS}
              />
            </div>
          }
        />
      </SettingsSection>
      {review}
    </>
  );
}
