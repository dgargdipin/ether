import {
  Button,
  Checkbox,
  Input,
  Progress,
  SearchSelect,
  Spinner,
  confirmDialog,
} from "@braedonsaunders/appkit-ui";
import { useEffect, useMemo, useRef, useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel } from "../../../components/feedback";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { apiFetch } from "../../../lib/api";
import { MediuxThumbnail, MediuxThumbnailScope } from "./MediuxThumbnail";

const endpoint = "/artwork/mediux/libraries";
const allSlots = ["poster", "backdrop", "season_poster", "title_card"] as const;

type Slot = (typeof allSlots)[number];
type Phase =
  | "previewing"
  | "ready"
  | "applying"
  | "active"
  | "adding"
  | "stopped"
  | "reverting"
  | "reverted"
  | "failed";

type Sample = {
  key: string;
  title: string;
  creator: string;
  image: { id: string };
  kind: Slot;
};

type Scope = { id: number; name: string; type: "" | "movie" | "show" };
type LibraryJob = {
  id: string;
  options: { libraryId: number; type: Scope["type"] };
  phase: Phase;
  scanned: number;
  withSets: number;
  eligible: number;
  total: number;
  done: number;
  initiallyApplied: number;
  preserved: number;
  samples: Sample[];
  creators?: string[];
  waiting: boolean;
  started: boolean;
};

type LibraryList = { enabled: boolean; libraries: Scope[]; jobs: LibraryJob[] };

const moving: Phase[] = ["previewing", "applying", "adding", "reverting"];

export function MediuxLibraryEntry({ knownCreators = [] }: { knownCreators?: readonly string[] }) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  return (
    <>
      <Button
        ref={trigger}
        size="sm"
        variant="outline"
        aria-haspopup="dialog"
        className="max-w-full"
        onClick={() => setOpen(true)}
      >
        {t("Use for a whole library…")}
      </Button>
      {open ? (
        <MediuxLibrary
          knownCreators={knownCreators}
          onClose={() => setOpen(false)}
          restoreFocus={() => trigger.current?.focus()}
        />
      ) : null}
    </>
  );
}

function MediuxLibrary({
  knownCreators,
  onClose,
  restoreFocus,
}: {
  knownCreators: readonly string[];
  onClose: () => void;
  restoreFocus: () => void;
}) {
  const { locale } = useLocale();
  const [open, setOpen] = useState(true);
  const [state, setState] = useState<LibraryList>();
  const [languageCodes, setLanguageCodes] = useState<string[]>([]);
  const [scope, setScope] = useState("show");
  const [creators, setCreators] = useState("");
  const [creatorFocus, setCreatorFocus] = useState(false);
  const [language, setLanguage] = useState("");
  const [slots, setSlots] = useState<Slot[]>([...allSlots]);
  const [ignored, setIgnored] = useState("");
  const [excluded, setExcluded] = useState<string[]>([]);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>();
  const [reload, setReload] = useState(0);
  const scopeOptions = [
    { value: "movie", label: t("All movies") },
    { value: "show", label: t("All shows") },
    ...(state?.libraries ?? []).map((lib) => ({ value: String(lib.id), label: lib.name })),
  ];

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    async function refresh() {
      let delay = 15000;
      try {
        const response = await apiFetch<LibraryList>(endpoint, { signal: controller.signal });
        if (!controller.signal.aborted) {
          setState(response);
          if (response.jobs.some(({ phase }) => moving.includes(phase))) delay = 2000;
        }
      } catch (err) {
        if (!controller.signal.aborted) setError(err);
      } finally {
        if (!controller.signal.aborted) timer = window.setTimeout(refresh, delay);
      }
    }
    void refresh();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [reload]);

  const enabled = state?.enabled;
  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    void apiFetch<{ languages: string[] }>(`${endpoint}/languages`, { signal: controller.signal })
      .then(({ languages }) => {
        if (!controller.signal.aborted) setLanguageCodes(languages);
      })
      .catch(() => {});
    return () => controller.abort();
  }, [enabled]);

  const languages = useMemo(() => {
    const names = new Intl.DisplayNames([locale], { type: "language" });
    return languageCodes
      .filter((code) => code !== "xx" && /^[a-z]{2,3}$/.test(code))
      .map((code) => ({ value: code, label: names.of(code) ?? code }))
      .sort((a, b) => a.label.localeCompare(b.label, locale));
  }, [languageCodes, locale]);
  const scopeJobs =
    state?.jobs.filter(
      ({ options }) => (options.libraryId ? String(options.libraryId) : options.type) === scope,
    ) ?? [];
  const job =
    scopeJobs.find((entry) => entry.started && entry.phase !== "reverted") ?? scopeJobs[0];
  const review = job?.phase === "ready" && job.id !== ignored;
  const showForm =
    enabled &&
    (!job ||
      job.id === ignored ||
      ((job.phase === "stopped" || job.phase === "failed") && !job.started));
  const canRestore = job?.started && ["active", "stopped", "failed"].includes(job.phase);
  const moviesOnly =
    scope === "movie" ||
    state?.libraries.some((lib) => String(lib.id) === scope && lib.type === "movie");
  const visibleSlots = moviesOnly ? allSlots.slice(0, 2) : allSlots;
  const selectedSlots = slots.filter((slot) => visibleSlots.includes(slot));
  const slotLabels = {
    poster: t("Posters"),
    backdrop: t("Backdrops"),
    season_poster: t("Season posters"),
    title_card: t("Episode cards"),
  };
  const lastCreator = creators.split(",").at(-1)?.trim().toLowerCase() ?? "";
  const selectedCreators = creators.split(",").map((name) => name.trim().toLowerCase());
  const suggestions =
    creatorFocus && lastCreator
      ? [
          ...new Set([
            ...knownCreators,
            ...(state?.jobs.flatMap((entry) => entry.creators ?? []) ?? []),
          ]),
        ]
          .filter(
            (name) =>
              name.toLowerCase().startsWith(lastCreator) &&
              !selectedCreators.includes(name.toLowerCase()),
          )
          .sort((a, b) => a.localeCompare(b, locale))
          .slice(0, 6)
      : [];

  async function submit(action?: "apply" | "stop" | "revert") {
    if (
      action === "revert" &&
      !(await confirmDialog({
        title: t("Put back the old artwork?"),
        message: t("Artwork you changed yourself since applying MediUX will stay as it is."),
        confirmLabel: t("Put back the old artwork"),
      }))
    )
      return;

    setError(undefined);
    setPending(true);
    try {
      const updated = await apiFetch<LibraryJob>(
        action && job ? `${endpoint}/${job.id}` : endpoint,
        {
          method: "POST",
          body: JSON.stringify(
            action
              ? { action, excluded }
              : {
                  libraryId: Number(scope) || 0,
                  type: scope === "movie" || scope === "show" ? scope : "",
                  creators: creators
                    .split(",")
                    .map((creator) => creator.trim())
                    .filter(Boolean),
                  language,
                  slots: selectedSlots,
                },
          ),
        },
      );
      if (!action) {
        setIgnored("");
        setExcluded([]);
      }
      setState(
        (old) =>
          old && {
            ...old,
            jobs: [updated, ...old.jobs.filter(({ id }) => id !== updated.id)],
          },
      );
      setReload((n) => n + 1);
    } catch (err) {
      setError(err);
    } finally {
      setPending(false);
    }
  }

  const close = () => setOpen(false);
  const applyCount = Math.max((job?.eligible ?? 0) - excluded.length, 0);
  const footer = (
    <div className="flex w-full flex-wrap items-center justify-end gap-2">
      {showForm ? (
        <>
          <Button variant="ghost" onClick={close}>
            {t("Cancel")}
          </Button>
          <Button disabled={pending || !selectedSlots.length} onClick={() => void submit()}>
            {t("Preview")}
          </Button>
        </>
      ) : review ? (
        <>
          <Button variant="ghost" disabled={pending} onClick={() => setIgnored(job.id)}>
            {t("Back")}
          </Button>
          <Button
            disabled={!enabled || pending || applyCount === 0}
            onClick={() => void submit("apply")}
          >
            {t("Apply to {count} titles", { count: applyCount })}
          </Button>
        </>
      ) : (
        <>
          {job?.phase === "reverted" ? (
            <Button variant="ghost" onClick={() => setIgnored(job.id)}>
              {t("Back")}
            </Button>
          ) : null}
          {canRestore ? (
            <Button variant="outline" disabled={pending} onClick={() => void submit("revert")}>
              {t("Put back the old artwork")}
            </Button>
          ) : null}
          {job && ["previewing", "applying", "active", "adding"].includes(job.phase) ? (
            <Button variant="outline" disabled={pending} onClick={() => void submit("stop")}>
              {t("Stop")}
            </Button>
          ) : (
            <Button variant="ghost" onClick={close}>
              {t("Close")}
            </Button>
          )}
        </>
      )}
    </div>
  );

  return (
    <Drawer
      open={open}
      onClose={close}
      onExitComplete={() => {
        onClose();
        restoreFocus();
      }}
      size="xl"
      title={t("MediUX for a whole library")}
      footer={footer}
    >
      <section className="space-y-5">
        {error ? (
          <ErrorPanel
            error={error}
            onRetry={() => {
              setError(undefined);
              setReload((i) => i + 1);
            }}
          />
        ) : null}
        {!state && !error ? <Spinner size={20} label={t("Loading…")} /> : null}
        {state && !enabled ? <p>{t("MediUX is turned off in Integrations.")}</p> : null}
        {state ? (
          <div className="space-y-1.5">
            <div className="text-sm font-medium">{t("Library")}</div>
            <SearchSelect
              ariaLabel={t("Library")}
              value={scope}
              options={scopeOptions}
              onChange={(value) => {
                setScope(value);
                setExcluded([]);
                setIgnored("");
              }}
              disabled={pending}
            />
          </div>
        ) : null}

        {showForm ? (
          <div className="space-y-4">
            <div
              className="space-y-1.5"
              onBlur={(event) => {
                if (!event.currentTarget.contains(event.relatedTarget)) setCreatorFocus(false);
              }}
            >
              <label htmlFor="mediux-creators" className="text-sm font-medium">
                {t("Favourite creators, in order")}
              </label>
              <Input
                id="mediux-creators"
                value={creators}
                maxLength={1000}
                onFocus={() => setCreatorFocus(true)}
                onChange={(event) => setCreators(event.target.value)}
                aria-describedby="mediux-creators-help"
              />
              <p id="mediux-creators-help" className="text-sm text-fg-muted">
                {t("Separate usernames with commas.")}
              </p>
              {suggestions.length ? (
                <ul className="flex flex-wrap gap-1.5">
                  {suggestions.map((creator) => (
                    <li key={creator}>
                      <Button
                        size="sm"
                        variant="outline"
                        onClick={() => {
                          const prefix = creators.split(",").slice(0, -1).join(",");
                          setCreators(prefix ? `${prefix}, ${creator}, ` : `${creator}, `);
                          document.getElementById("mediux-creators")?.focus();
                        }}
                      >
                        @{creator}
                      </Button>
                    </li>
                  ))}
                </ul>
              ) : null}
            </div>
            <div className="space-y-1.5">
              <div className="text-sm font-medium">{t("Preferred language")}</div>
              <SearchSelect
                ariaLabel={t("Preferred language")}
                value={language}
                onChange={setLanguage}
                options={[
                  { value: "", label: t("Any language") },
                  { value: "xx", label: t("Textless") },
                  ...languages,
                ]}
              />
            </div>
            <fieldset className="flex flex-wrap gap-x-5 gap-y-2 text-sm">
              <legend className="mb-2 font-medium">{t("Artwork")}</legend>
              {visibleSlots.map((slot) => (
                <label key={slot} className="flex cursor-pointer items-center gap-2">
                  <Checkbox
                    checked={slots.includes(slot)}
                    onChange={(event) => {
                      const checked = event.target.checked;
                      setSlots((current) =>
                        checked ? [...current, slot] : current.filter((value) => value !== slot),
                      );
                    }}
                  />
                  {slotLabels[slot]}
                </label>
              ))}
            </fieldset>
          </div>
        ) : null}

        {review ? (
          <div className="space-y-4">
            <p className="text-sm text-fg-muted">
              {t("{count} titles have no MediUX set and stay as they are.", {
                count: job.scanned - job.withSets,
              })}
            </p>
            <MediuxThumbnailScope>
              <ul className="grid grid-cols-2 gap-3 sm:grid-cols-3">
                {job.samples.map((sample) => {
                  const included = !excluded.includes(sample.key);
                  const src = `/ether/api${endpoint}/${job.id}/images/${encodeURIComponent(sample.key)}`;
                  return (
                    <li
                      key={sample.key}
                      className={`min-w-0 rounded-lg border border-border bg-surface p-2 ${included ? "" : "opacity-60"}`}
                    >
                      <MediuxThumbnail
                        identity={sample.image.id}
                        src={src}
                        placeholderSrc={`${src}?size=placeholder`}
                        alt=""
                        compact
                        className={`w-full overflow-hidden rounded bg-bg-subtle ${sample.kind === "poster" || sample.kind === "season_poster" ? "aspect-[2/3]" : "aspect-video"}`}
                      />
                      <label className="mt-2 flex cursor-pointer items-start gap-2">
                        <Checkbox
                          checked={included}
                          onChange={(event) => {
                            const checked = event.target.checked;
                            setExcluded((current) =>
                              checked
                                ? current.filter((key) => key !== sample.key)
                                : [...current, sample.key],
                            );
                          }}
                        />
                        <span className="min-w-0">
                          <span className="block text-sm font-medium">{sample.title}</span>
                          <span className="block break-all text-xs text-fg-muted">
                            @{sample.creator}
                          </span>
                        </span>
                      </label>
                    </li>
                  );
                })}
              </ul>
            </MediuxThumbnailScope>
          </div>
        ) : null}

        {job && !review ? (
          <div role="status" className="space-y-2">
            {job.waiting ? <p>{t("Waiting to retry…")}</p> : null}
            {job.phase === "previewing" ? (
              <Spinner size={18} label={t("Preparing preview…")} />
            ) : null}
            {job.phase === "applying" ? (
              <>
                <Progress
                  value={job.total ? Math.min(100, (job.done / job.total) * 100) : 0}
                  aria-label={t("Applying…")}
                />
                <p>
                  {t("{done} of {total} done", {
                    done: Math.min(job.done, job.total),
                    total: job.total,
                  })}
                </p>
              </>
            ) : null}
            {job.phase === "active" ? (
              <p>{t("New titles will get artwork once when added.")}</p>
            ) : null}
            {job.phase === "adding" ? <Spinner size={18} label={t("Applying…")} /> : null}
            {job.phase === "stopped" && job.started ? (
              <p>
                {t("Stopped. {applied} of {total} titles have the new artwork.", {
                  applied: job.initiallyApplied,
                  total: job.total,
                })}
              </p>
            ) : null}
            {job.phase === "reverting" ? (
              <Spinner size={18} label={t("Restoring artwork…")} />
            ) : null}
            {job.phase === "reverted" && job.id !== ignored ? (
              <>
                <p>{t("Everything is back as it was.")}</p>
                {job.preserved > 0 ? (
                  <p>
                    {t("{count} titles you changed yourself since then were left alone.", {
                      count: job.preserved,
                    })}
                  </p>
                ) : null}
              </>
            ) : null}
            {job.phase === "failed" ? <p>{t("Failed")}</p> : null}
          </div>
        ) : null}
      </section>
    </Drawer>
  );
}
