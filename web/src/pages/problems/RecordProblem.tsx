import { Button, Input, SearchSelect } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { Field } from "../../components/fields";
import { getLocale, localized, t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import {
  api,
  ApiError,
  errorMessage,
  type SupportCapture,
  type SupportDevice,
  type SupportFinish,
} from "../../lib/api";

import {
  recordingCoverageText,
  recordingIdentityText,
  recordingRedactionText,
  supportEvidenceText,
  supportOutcomeText,
} from "./supportEvidence";

type ProblemCategory = "playback" | "picture" | "subtitles" | "library" | "other";

const CATEGORIES = localized((): { value: ProblemCategory; label: string }[] => [
  { value: "playback", label: t("Playback") },
  { value: "picture", label: t("Picture") },
  { value: "subtitles", label: t("Subtitles") },
  { value: "library", label: t("Library") },
  { value: "other", label: t("Other") },
]);

/**
 * Record a problem: the owner picks a device, reproduces the problem, and
 * Ether keeps what the device and the server did meanwhile. A finished
 * recording becomes an owner-recorded problem in the list.
 */
export function RecordProblem({
  open,
  onClose,
  onOpenProblem,
  onRecorded,
}: {
  open: boolean;
  onClose: () => void;
  /** A finished recording became a problem. */
  onRecorded?: () => void;
  /** Opens the problem a finished recording became; absent when the list is out of reach. */
  onOpenProblem?: (id: string) => void;
}) {
  const [devices, setDevices] = useState<SupportDevice[]>([]);
  const [deviceId, setDeviceId] = useState("");
  const [category, setCategory] = useState<ProblemCategory>("playback");
  const [note, setNote] = useState("");
  const [capture, setCapture] = useState<SupportCapture | null>(null);
  const [flags, setFlags] = useState<SupportFinish>({
    includeTitles: true,
    includeUsernames: false,
    includeAddresses: false,
  });
  const [downloaded, setDownloaded] = useState(false);
  const [busy, setBusy] = useState(false);
  const [reproduced, setReproduced] = useState(false);
  const [error, setError] = useState("");
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    if (!open) return;
    let stop = false;
    void api
      .supportDevices()
      .then((r) => {
        if (!stop) setDevices(r.devices ?? []);
      })
      .catch((e) => {
        if (!stop) setError(errorMessage(e));
      });
    return () => {
      stop = true;
    };
  }, [open]);

  const recording = capture?.state === "recording";
  const finished = capture?.state === "finished";
  const sealed = (capture?.preview?.files?.length ?? 0) > 0;
  const refreshId =
    open && (recording || (capture?.autoFinished && !sealed)) ? capture?.id : undefined;

  const showError = (e: unknown) => {
    if (e instanceof ApiError && (e.code === "recording_unavailable" || e.status === 404)) {
      setCapture(null);
      setDownloaded(false);
      setReproduced(false);
      setError(t("This recording is no longer available. Start a new one."));
      return;
    }
    if (e instanceof ApiError && e.code === "support_failed") {
      setError(t("Ether could not complete the recording request. Try again."));
      return;
    }
    setError(errorMessage(e));
  };

  useEffect(() => {
    if (!refreshId || busy) return;
    let stop = false;
    let polling = false;
    const timer = window.setInterval(() => {
      setNow(Date.now());
      if (polling) return;
      polling = true;
      void api
        .supportGet(refreshId)
        .then((next) => {
          if (!stop) setCapture(next);
        })
        .catch((e) => {
          if (!stop) showError(e);
        })
        .finally(() => {
          polling = false;
        });
    }, 2000);
    return () => {
      stop = true;
      window.clearInterval(timer);
    };
  }, [refreshId, busy]);

  const discard = async (confirm: boolean) => {
    if (!capture) return true;
    if (confirm && !window.confirm(t("Discard this recording?"))) return false;
    setBusy(true);
    setError("");
    try {
      await api.supportDiscard(capture.id);
      return true;
    } catch (e) {
      showError(e);
      return false;
    } finally {
      setBusy(false);
    }
  };

  const close = async () => {
    if (busy) return;
    if (recording || downloaded) {
      if (!(await discard(recording))) return;
      reset();
    } else if (!capture) {
      reset();
    }
    onClose();
  };

  const reset = () => {
    setCapture(null);
    setDownloaded(false);
    setNote("");
    setReproduced(false);
    setError("");
  };

  const start = async () => {
    setBusy(true);
    setError("");
    try {
      const next = await api.supportStart({
        deviceId: deviceId || undefined,
        category,
        note,
        ...flags,
      });
      setNow(Date.now());
      setReproduced(false);
      setCapture(next);
    } catch (e) {
      showError(e);
    } finally {
      setBusy(false);
    }
  };

  const choose = async (id: string) => {
    if (!capture) return;
    setBusy(true);
    setError("");
    try {
      setCapture(await api.supportSelect(capture.id, id));
    } catch (e) {
      showError(e);
    } finally {
      setBusy(false);
    }
  };

  const changeFlags = async (next: SupportFinish) => {
    if (!capture) return;
    if (!recording) {
      setFlags(next);
      return;
    }
    setBusy(true);
    setError("");
    try {
      await api.supportFlags(capture.id, next);
      setFlags(next);
    } catch (e) {
      if (e instanceof ApiError && e.code === "not_recording") {
        // The automatic finish won the race. The next poll shows its ZIP,
        // and Finish applies the pending choices before download.
        setFlags(next);
      } else {
        showError(e);
      }
    } finally {
      setBusy(false);
    }
  };

  const finish = async () => {
    if (!capture) return;
    setBusy(true);
    setError("");
    try {
      const next = await api.supportFinish(capture.id, flags);
      setDownloaded(false);
      setCapture(next);
      if (next.problemId) onRecorded?.();
    } catch (e) {
      showError(e);
    } finally {
      setBusy(false);
    }
  };

  const download = async () => {
    if (!capture) return;
    setBusy(true);
    setError("");
    try {
      const blob = await api.supportArchive(capture.id);
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = "ether-support.zip";
      a.click();
      setDownloaded(true);
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (e) {
      showError(e);
    } finally {
      setBusy(false);
    }
  };

  const elapsed = capture
    ? Math.max(0, Math.floor((now - Date.parse(capture.startedAt)) / 1000))
    : 0;
  const canSeal = recording || (finished && (!sealed || capture.autoFinished));
  const identity = capture?.preview?.identity;
  const flagsChanged =
    !!identity &&
    (identity.titlesIncluded !== flags.includeTitles ||
      identity.usernamesIncluded !== flags.includeUsernames ||
      identity.addressesIncluded !== flags.includeAddresses);
  const discovery = capture?.discovery ?? [];
  const problemId = finished ? capture?.problemId : undefined;
  const hypotheses = (capture?.hypotheses ?? []).filter((h) => h.code !== "device_unconfirmed");

  return (
    <Drawer
      open={open}
      onClose={() => void close()}
      title={t("Record a problem")}
      documentTitle={t("Record a problem")}
      size="lg"
      footer={
        <div className="flex w-full flex-wrap items-center justify-end gap-2">
          <Button variant="ghost" size="sm" onClick={() => void close()} disabled={busy}>
            {recording ? t("Discard") : t("Close")}
          </Button>
          {finished && !downloaded && (
            <Button
              variant="ghost"
              size="sm"
              onClick={async () => {
                if (await discard(true)) reset();
              }}
              disabled={busy}
            >
              {t("Discard")}
            </Button>
          )}
          {!capture && (
            <Button size="sm" onClick={() => void start()} disabled={busy}>
              {t("Start recording")}
            </Button>
          )}
          {canSeal && (
            <Button
              size="sm"
              onClick={() => void finish()}
              disabled={busy || (recording && (elapsed < 30 || !reproduced))}
            >
              {t("Finish")}
            </Button>
          )}
          {finished && sealed && (
            <Button
              size="sm"
              variant={problemId || flagsChanged ? "outline" : "default"}
              onClick={() => void download()}
              disabled={busy || (capture.autoFinished && flagsChanged)}
            >
              {t("Download support ZIP")}
            </Button>
          )}
          {finished && problemId && onOpenProblem ? (
            <Button
              size="sm"
              onClick={async () => {
                if (downloaded && !(await discard(false))) return;
                if (downloaded) reset();
                onOpenProblem(problemId);
              }}
              disabled={busy}
            >
              {t("Open the problem")}
            </Button>
          ) : null}
        </div>
      }
    >
      <div className="space-y-4 pb-2">
        {error && <p className="text-sm text-danger">{error}</p>}
        {!capture && (
          <>
            <Field label={t("Device")} htmlFor="record-problem-device">
              <SearchSelect
                {...searchSelectLabels()}
                id="record-problem-device"
                ariaLabel={t("Device")}
                value={deviceId}
                onChange={setDeviceId}
                searchable={devices.length > 7}
                options={[
                  { value: "", label: t("I don't know which device") },
                  ...devices.map((d) => ({
                    value: d.id,
                    label:
                      [d.name, d.model, d.product, d.version].filter(Boolean).join(" · ") || d.id,
                  })),
                ]}
              />
            </Field>
            <Field label={t("Category")} htmlFor="record-problem-category">
              <SearchSelect
                {...searchSelectLabels()}
                id="record-problem-category"
                ariaLabel={t("Category")}
                value={category}
                onChange={(next) => setCategory(next as ProblemCategory)}
                options={CATEGORIES}
              />
            </Field>
            <Field
              label={t("Note")}
              htmlFor="record-problem-note"
              hint={t(
                "The note is saved as data, not instructions. Links and addresses are redacted.",
              )}
            >
              <Input
                id="record-problem-note"
                value={note}
                onChange={(e) => setNote(e.currentTarget.value)}
              />
            </Field>
          </>
        )}
        {capture && (
          <>
            <p className="text-sm text-fg-muted">
              {recording
                ? t("Recording. {seconds}s elapsed.", { seconds: String(elapsed) })
                : problemId
                  ? t("Recording finished and saved as a problem.")
                  : t("Recording finished.")}
            </p>
            {recording && (
              <div className="space-y-2 text-sm">
                <p>
                  {t("On your device, reproduce the problem now. Keep recording until it happens.")}
                </p>
                <p>{t("Recording ends automatically after 60 minutes.")}</p>
                {elapsed < 30 && <p>{t("Wait at least 30 seconds before finishing.")}</p>}
                <label className="flex items-center gap-2 max-md:min-h-10">
                  <input
                    type="checkbox"
                    checked={reproduced}
                    onChange={(e) => setReproduced(e.currentTarget.checked)}
                  />
                  {t("I have reproduced the problem")}
                </label>
              </div>
            )}
            {!capture.deviceConfirmed && canSeal && discovery.length === 0 && (
              <p className="text-sm">
                {t(
                  "No app has contacted Ether during this recording. You can still finish; the bundle will include the server's side.",
                )}
              </p>
            )}
            {!capture.deviceConfirmed && recording && discovery.length > 0 && (
              <div className="space-y-2">
                {discovery.map((d) => (
                  <Button
                    key={d.id}
                    variant="outline"
                    size="sm"
                    disabled={busy}
                    onClick={() => void choose(d.id)}
                  >
                    {[d.name, d.model, d.product, d.version].filter(Boolean).join(" · ") || d.id}
                  </Button>
                ))}
              </div>
            )}
            {!capture.deviceConfirmed && finished && (sealed || discovery.length > 0) && (
              <p className="text-sm">{t("Device not identified.")}</p>
            )}
            <div>
              <h3 className="mb-1 text-sm font-medium">{t("Evidence")}</h3>
              <ul className="space-y-1 text-sm">
                {(capture.observations ?? []).map((o, i) => (
                  <li key={`${o.at}-${o.kind}-${i}`}>
                    {o.textKey ? t(o.textKey) : t("The app made a request")}
                    {o.count ? ` ×${o.count}` : ""} {o.route ?? ""}
                    {o.beforeRecording ? ` · ${t("Before recording started")}` : ""}
                    {o.beforeRecording && o.status ? ` · ${t("Status")} ${o.status}` : ""}
                    {o.beforeRecording && o.durationMs
                      ? ` · ${t("{value} ms", { value: o.durationMs })}`
                      : ""}
                    {o.outcome ? ` · ${supportOutcomeText(o.outcome)}` : ""}
                    {o.uncorrelated ? ` · ${t("Device not identified.")}` : ""}
                  </li>
                ))}
                {(capture.observations ?? []).length === 0 && (
                  <li className="text-fg-muted">{t("No evidence yet.")}</li>
                )}
              </ul>
            </div>
            {hypotheses.length > 0 && (
              <div>
                <h3 className="mb-1 text-sm font-medium">{t("Hypotheses")}</h3>
                <ul className="space-y-1 text-sm text-fg-muted">
                  {hypotheses.map((h, i) => (
                    <li key={`${h.code}-${h.at ?? ""}-${i}`}>
                      {h.at && (
                        <time className="mr-2 font-mono tabular-nums" dateTime={h.at}>
                          {new Date(h.at).toLocaleTimeString(getLocale())}
                        </time>
                      )}
                      {supportEvidenceText(h.text)}
                    </li>
                  ))}
                </ul>
              </div>
            )}
            {canSeal && (
              <div className="space-y-2 text-sm">
                <label className="flex items-center gap-2 max-md:min-h-10">
                  <input
                    type="checkbox"
                    checked={flags.includeTitles}
                    disabled={busy}
                    onChange={(e) =>
                      void changeFlags({ ...flags, includeTitles: e.currentTarget.checked })
                    }
                  />
                  {t("Include titles and source names")}
                </label>
                <label className="flex items-center gap-2 max-md:min-h-10">
                  <input
                    type="checkbox"
                    checked={flags.includeUsernames}
                    disabled={busy}
                    onChange={(e) =>
                      void changeFlags({ ...flags, includeUsernames: e.currentTarget.checked })
                    }
                  />
                  {t("Include usernames")}
                </label>
                <label className="flex items-center gap-2 max-md:min-h-10">
                  <input
                    type="checkbox"
                    checked={flags.includeAddresses}
                    disabled={busy}
                    onChange={(e) =>
                      void changeFlags({ ...flags, includeAddresses: e.currentTarget.checked })
                    }
                  />
                  {t("Include addresses")}
                </label>
              </div>
            )}
            {finished && capture.preview && (
              <div className="space-y-2 text-sm">
                {recordingIdentityText(capture.preview.identity).map((line) => (
                  <p key={line}>{line}</p>
                ))}
                {(capture.preview.identity.usernames ?? []).length > 0 && (
                  <p>
                    {t("Usernames")}: {capture.preview.identity.usernames?.join(", ")}
                  </p>
                )}
                {(capture.preview.identity.addresses ?? []).length > 0 && (
                  <p>
                    {t("Addresses")}: {capture.preview.identity.addresses?.join(", ")}
                  </p>
                )}
                <p className="text-fg-muted">{recordingRedactionText(capture.preview.redaction)}</p>
                <ul className="text-fg-muted">
                  {capture.coverage
                    .filter((g) => g.collector !== "device")
                    .map((g, index) => (
                      <li key={`${g.collector}-${g.status}-${index}`}>
                        {recordingCoverageText(g)}
                      </li>
                    ))}
                </ul>
              </div>
            )}
          </>
        )}
      </div>
    </Drawer>
  );
}
