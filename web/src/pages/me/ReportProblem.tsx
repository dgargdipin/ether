import { Badge, Button, Label, Select, Textarea, toast } from "@braedonsaunders/appkit-ui";
import { Drawer } from "../../components/Drawer";
import { ChevronRight, Flag } from "lucide-react";
import { useState } from "react";
import { t } from "../../i18n";
import { formatDateTime, isPlainObject } from "../../lib/format";
import { reportReasonLabel, reportReasons } from "../../lib/report-reasons";

type Play = {
  playId: string;
  title: string;
  started: number;
  releaseName?: string;
  reported: boolean;
};

function isReportablePlay(value: unknown): value is Play {
  return (
    isPlainObject(value) &&
    typeof value.playId === "string" &&
    value.playId.length > 0 &&
    typeof value.title === "string" &&
    typeof value.started === "number" &&
    Number.isFinite(new Date(value.started * 1000).getTime()) &&
    typeof value.reported === "boolean" &&
    (value.releaseName === undefined || typeof value.releaseName === "string")
  );
}

export function ReportProblem({ token, asRow = false }: { token: string; asRow?: boolean }) {
  const [open, setOpen] = useState(false);
  const [plays, setPlays] = useState<Play[] | null>(null);
  const [error, setError] = useState("");
  const [play, setPlay] = useState<Play | null>(null);
  const [reason, setReason] = useState("");
  const [note, setNote] = useState("");
  const [sending, setSending] = useState(false);
  const url = "/ether/api/me/reports";
  const auth = { Authorization: `Bearer ${token}` };

  async function load() {
    setOpen(true);
    setPlays(null);
    setError("");
    try {
      const response = await fetch(url, { headers: auth });
      if (!response.ok) throw new Error();
      const data: unknown = await response.json();
      if (
        !isPlainObject(data) ||
        !Array.isArray(data.plays) ||
        !data.plays.every(isReportablePlay)
      ) {
        throw new Error("Invalid recent plays response");
      }
      setPlays(data.plays);
    } catch {
      setError(t("Couldn't load your recent plays."));
    }
  }

  async function send() {
    if (!play || !reason || sending) return;
    setSending(true);
    setError("");
    try {
      const response = await fetch(url, {
        method: "POST",
        headers: { ...auth, "Content-Type": "application/json", "X-Ether-Request": "1" },
        body: JSON.stringify({ playId: play.playId, reason, note }),
      });
      if (!response.ok) {
        if (response.status === 409) setError(t("You already reported this copy."));
        else if (response.status === 429)
          setError(t("You've sent ten reports today. Try again tomorrow."));
        else if (response.status === 404) setError(t("That play isn't in your recent history."));
        else setError(t("Your report couldn't be sent. Try again."));
        return;
      }
      toast.success(t("Report sent"));
      setOpen(false);
    } catch {
      setError(t("Your report couldn't be sent. Try again."));
    } finally {
      setSending(false);
    }
  }

  function openReport() {
    setPlay(null);
    void load();
  }

  return (
    <>
      {asRow ? (
        <button
          type="button"
          aria-label={t("Report a problem")}
          className="flex w-full min-w-0 items-center justify-between gap-4 px-5 py-4 text-left transition-colors hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-primary"
          onClick={openReport}
        >
          <span className="flex min-w-0 items-center gap-3">
            <Flag size={16} aria-hidden="true" className="shrink-0 text-fg-muted" />
            <span className="min-w-0">
              <span className="block text-sm font-medium text-fg">{t("Report a problem")}</span>
              <span className="block text-sm text-fg-muted">
                {t("Let the server owner know about a playback problem.")}
              </span>
            </span>
          </span>
          <ChevronRight size={16} aria-hidden="true" className="shrink-0 text-fg-subtle" />
        </button>
      ) : (
        <Button variant="outline" onClick={openReport}>
          <Flag size={16} /> {t("Report a problem")}
        </Button>
      )}
      <Drawer
        open={open}
        size="md"
        title={t("Report a problem")}
        onClose={() => {
          if (!sending) setOpen(false);
        }}
        footer={
          play ? (
            <>
              <Button
                variant="outline"
                disabled={sending}
                onClick={() => {
                  setPlay(null);
                  setError("");
                }}
              >
                {t("Back")}
              </Button>
              <Button disabled={sending || !reason} onClick={() => void send()}>
                {t("Send report")}
              </Button>
            </>
          ) : undefined
        }
      >
        <div className="space-y-4">
          {play ? (
            <>
              <div>
                <h3 className="font-semibold">{play.title}</h3>
                {play.releaseName ? (
                  <p className="break-words text-sm text-fg-muted">{play.releaseName}</p>
                ) : null}
              </div>
              <div className="space-y-1">
                <Label htmlFor="release-report-reason">{t("Reason")}</Label>
                <Select
                  id="release-report-reason"
                  value={reason}
                  onChange={(event) => setReason(event.target.value)}
                >
                  <option value="" disabled>
                    {t("Choose a reason")}
                  </option>
                  {reportReasons.map((option) => (
                    <option key={option} value={option}>
                      {reportReasonLabel(option)}
                    </option>
                  ))}
                </Select>
              </div>
              <div className="space-y-1">
                <Label htmlFor="release-report-note">{t("Note (optional)")}</Label>
                <Textarea
                  id="release-report-note"
                  value={note}
                  maxLength={280}
                  rows={3}
                  onChange={(event) => setNote(event.target.value)}
                />
              </div>
            </>
          ) : plays?.length ? (
            <ul className="divide-y divide-border">
              {plays.map((recent) => (
                <li key={recent.playId} className="flex items-center justify-between gap-3 py-3">
                  <div className="min-w-0">
                    <p className="font-medium">{recent.title}</p>
                    <p className="break-words text-xs text-fg-muted">
                      {formatDateTime(new Date(recent.started * 1000))}
                      {recent.releaseName ? ` · ${recent.releaseName}` : ""}
                    </p>
                  </div>
                  {recent.reported ? (
                    <Badge variant="secondary">{t("Reported")}</Badge>
                  ) : (
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => {
                        setPlay(recent);
                        setReason("");
                        setNote("");
                      }}
                    >
                      {t("Report")}
                    </Button>
                  )}
                </li>
              ))}
            </ul>
          ) : !error ? (
            <p className="text-sm text-fg-muted">{plays ? t("No recent plays") : t("Loading…")}</p>
          ) : null}
          {error ? (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          ) : null}
        </div>
      </Drawer>
    </>
  );
}
