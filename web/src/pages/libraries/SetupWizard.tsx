import { Badge, Button, Select, toast } from "@braedonsaunders/appkit-ui";
import { CheckCircle2, CircleAlert, CircleDashed, SkipForward } from "lucide-react";
import { useEffect, useId, useRef, useState } from "react";
import { createPortal } from "react-dom";
import ReactMarkdown from "react-markdown";
import { useNavigate } from "react-router-dom";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { useViewers, viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import { FolderGrantsPicker } from "../plugins/PermissionSheet";
import { ActionJobs } from "../plugins/drawer/ActionJobs";
import { loadPluginStaticOptions, usePluginOptions } from "../plugins/options";
import { schemaToFieldGroups, type PluginDetail } from "../plugins/types";
import { SchemaField, type FieldDef } from "../settings/SchemaForm";
import { SetupPairingPanel, useSetupPairing } from "./SetupPairing";
import { librariesApi, type PluginSetup, type SetupStep } from "./api";

function SetupCopy({ copy }: { copy: string }) {
  return (
    <div className="space-y-2 break-words text-sm text-fg-muted [&_a]:underline">
      <ReactMarkdown skipHtml allowedElements={["p", "a"]} unwrapDisallowed>
        {copy}
      </ReactMarkdown>
    </div>
  );
}

function StepIcon({ step }: { step: SetupStep }) {
  if (step.status === "ok") return <CheckCircle2 size={16} aria-hidden />;
  if (step.status === "failed") return <CircleAlert size={16} aria-hidden />;
  if (step.status === "skipped") return <SkipForward size={16} aria-hidden />;
  return <CircleDashed size={16} aria-hidden />;
}

/**
 * Guided setup drawer (spec §8): walks the plugin's declared steps,
 * saving each step's settings through the sealed plugin settings path
 * and running its test. Required steps block the plugin's libraries
 * until they pass or the owner skips them.
 */
export function SetupWizard({
  pluginId,
  initialStep,
  onStep,
  onClose,
}: {
  pluginId: string;
  initialStep?: string;
  onStep?: (key: string) => void;
  onClose: () => void;
}) {
  const { locale } = useLocale();
  const setup = useAsync(
    (signal) => librariesApi.setup(pluginId, signal, locale),
    [pluginId, locale],
  );
  const [footer, setFooter] = useState<HTMLDivElement | null>(null);
  return (
    <Drawer
      open
      onClose={onClose}
      title={t("Plugin setup")}
      size="lg"
      footer={setup.data?.steps.length ? <div ref={setFooter} className="w-full" /> : undefined}
    >
      {setup.loading && !setup.data ? <LoadingRows /> : null}
      {setup.error ? <ErrorPanel error={setup.error} onRetry={() => void setup.reload()} /> : null}
      {setup.data ? (
        <SetupSteps
          key={pluginId}
          data={setup.data}
          initialStep={initialStep}
          onStep={onStep}
          reload={() => void setup.reload()}
          onClose={onClose}
          footer={footer}
        />
      ) : null}
    </Drawer>
  );
}

function SetupSteps({
  data,
  initialStep,
  onStep,
  reload,
  onClose,
  footer,
}: {
  data: PluginSetup;
  initialStep?: string;
  onStep?: (key: string) => void;
  reload: () => void;
  onClose: () => void;
  footer: HTMLDivElement | null;
}) {
  const stepLabelId = useId();
  const navigate = useNavigate();
  const firstOpen = data.steps.findIndex((s) => s.status !== "ok" && s.status !== "skipped");
  const savedStep = data.steps.findIndex((s) => s.key === initialStep);
  const [active, setActive] = useState(savedStep >= 0 ? savedStep : Math.max(firstOpen, 0));
  const [values, setValues] = useState<Record<string, unknown>>(data.settings);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
  const running = useRef(false);
  const pollRequest = useRef<AbortController | null>(null);
  const resumeLink = useRef(initialStep);
  const updateURL = useRef(onStep);
  updateURL.current = onStep;
  const [details, setDetails] = useState<Record<string, string>>({});
  const [actionReplies, setActionReplies] = useState<
    Record<string, { detail?: string; job?: string }>
  >({});
  const [actionErrors, setActionErrors] = useState<Record<string, string>>({});
  const [passed, setPassed] = useState<Record<string, boolean>>({});
  const [armed, setArmed] = useState<Record<string, boolean>>({});
  const [tokenSaved, setTokenSaved] = useState<Record<string, boolean>>({});
  const [foldersReady, setFoldersReady] = useState(false);
  useEffect(() => setValues(data.settings), [data.settings]);
  const step: SetupStep | undefined = data.steps[active];
  useEffect(() => {
    if (step?.key) updateURL.current?.(step.key);
    return () => pollRequest.current?.abort();
  }, [step?.key]);
  const schema = data.schema ?? {};
  const { viewers } = useViewers();
  const searchOptions = usePluginOptions(data.pluginId);
  const { locale } = useLocale();
  const pairing = useSetupPairing(
    data.pluginId,
    step?.pairing ? step.key : undefined,
    locale,
    (key, detail) => {
      setPassed((prev) => ({ ...prev, [key]: true }));
      setDetails((prev) => ({ ...prev, [key]: detail ?? "" }));
      reload();
    },
  );
  const { data: options } = useAsync(
    (signal) => loadPluginStaticOptions(data.pluginId, schema, locale, signal),
    [data.pluginId, data.schema, locale],
  );
  const fields = new Map<string, FieldDef>();
  function collect(field: FieldDef) {
    fields.set(field.key, field);
    if (field.kind === "group") field.fields.forEach(collect);
  }
  for (const group of schemaToFieldGroups(schema, values, options ?? {}, viewers)) {
    group.fields.forEach(collect);
  }
  const stepFields = step?.fields ?? [];
  const stepDetail = step ? (details[step.key] ?? step.detail) : "";
  const actionReply = step ? actionReplies[step.key] : undefined;
  const complete = !!step && (passed[step.key] ?? step.status === "ok");
  const pairingActive = "session" in pairing.state && !complete;
  const ready =
    !!step &&
    (complete ||
      ((!step.action || !!actionReply) &&
        (!step.grant || foldersReady) &&
        (!step.appToken || tokenSaved[step.key])));
  const polling =
    !!step?.waitFor &&
    ready &&
    !complete &&
    step.status !== "skipped" &&
    (!stepFields.length || armed[step.key]);

  function select(index: number) {
    pairing.cancel();
    setFieldErrors({});
    setFoldersReady(false);
    setActive(index);
  }

  async function run(work: () => Promise<void>) {
    if (running.current) return;
    running.current = true;
    setBusy(true);
    try {
      await work();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      running.current = false;
      setBusy(false);
    }
  }

  async function saveFields() {
    if (!step || !stepFields.length) return true;
    const picked: Record<string, unknown> = {};
    for (const key of stepFields) if (key in values) picked[key] = values[key];
    const saved = await librariesApi.saveSetupSettings(data.pluginId, step.key, {
      ...data.settings,
      ...picked,
    });
    setFieldErrors(saved.fieldErrors ?? {});
    return !Object.keys(saved.fieldErrors ?? {}).length;
  }

  async function check(signal?: AbortSignal) {
    if (!step) return;
    const result = await librariesApi.testSetupStep(data.pluginId, step.key, signal);
    if (signal?.aborted) return;
    setFieldErrors(result.fields ?? {});
    setDetails((prev) => ({
      ...prev,
      [step.key]: result.detail ?? (result.ok ? t("That worked") : t("That did not work yet")),
    }));
    setPassed((prev) => ({ ...prev, [step.key]: result.ok }));
    if (result.ok || !signal) reload();
    if (result.ok && !step.test && active < data.steps.length - 1) select(active + 1);
  }

  useInterval(
    () => {
      if (running.current || pollRequest.current) return;
      const controller = new AbortController();
      pollRequest.current = controller;
      void check(controller.signal)
        .catch(() => {})
        .finally(() => {
          if (pollRequest.current === controller) pollRequest.current = null;
        });
    },
    polling ? 4000 : null,
  );

  const resumedCheck = useRef(check);
  resumedCheck.current = check;
  useEffect(() => {
    if (!step?.link || resumeLink.current !== step.key || !ready || complete) return;
    const controller = new AbortController();
    pollRequest.current = controller;
    void resumedCheck
      .current(controller.signal)
      .catch(() => {})
      .finally(() => {
        if (!controller.signal.aborted) resumeLink.current = undefined;
        if (pollRequest.current === controller) pollRequest.current = null;
      });
    return () => controller.abort();
  }, [step?.key, step?.link, ready, complete]);

  if (!data.steps.length) {
    return <p className="text-sm text-fg-muted">{t("This plugin needs no setup.")}</p>;
  }

  const finished = data.steps.every((s) => s.status === "ok" || s.status === "skipped");

  const skip = () =>
    run(async () => {
      if (!step) return;
      pollRequest.current?.abort();
      pairing.cancel();
      await librariesApi.skipSetupStep(data.pluginId, step.key);
      reload();
      if (active < data.steps.length - 1) select(active + 1);
    });

  const continueStep = () => (active < data.steps.length - 1 ? select(active + 1) : onClose());
  const skipButton = (
    <Button variant="ghost" disabled={busy} onClick={() => void skip()}>
      {step?.skipLabel || t("Skip for now")}
    </Button>
  );
  const doneButton =
    active === data.steps.length - 1 && data.blockers.length === 0 ? (
      <Button variant="outline" onClick={onClose}>
        {t("Done")}
      </Button>
    ) : null;

  return (
    <div className="flex flex-col gap-4">
      {data.intro ? <SetupCopy copy={data.intro} /> : null}
      <ol aria-label={t("Setup progress")} className="flex flex-col gap-1.5">
        {data.steps.map((s, i) => (
          <li key={s.key}>
            <button
              type="button"
              className="flex w-full items-center gap-2 rounded-lg border border-transparent px-3 py-2 text-start text-sm font-medium hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 aria-[current=step]:border-border aria-[current=step]:bg-surface-hover"
              aria-current={i === active ? "step" : undefined}
              disabled={busy}
              onClick={() => {
                if (i !== active) select(i);
              }}
            >
              <span className="inline-flex shrink-0 text-fg-muted">
                <StepIcon step={s} />
              </span>
              <span id={`${stepLabelId}-${i}`} className="min-w-0 break-words">
                {s.title || s.label}
              </span>
              {s.required && !s.optional ? (
                <Badge variant="secondary" className="shrink-0">
                  {t("Required")}
                </Badge>
              ) : s.optional ? (
                <Badge variant="outline" className="shrink-0">
                  {t("Optional")}
                </Badge>
              ) : null}
            </button>
          </li>
        ))}
      </ol>
      {step ? (
        <section aria-labelledby={`${stepLabelId}-${active}`} className="flex flex-col gap-3">
          {step.body ? (
            <SetupCopy copy={step.body} />
          ) : step.hint ? (
            <p className="text-sm text-fg-muted">{step.hint}</p>
          ) : null}
          {stepFields.length ? (
            <fieldset
              disabled={!!step.pairing && (busy || pairingActive || complete)}
              className="divide-y divide-border rounded-xl border border-border bg-surface"
            >
              {stepFields.map((key) => {
                const field: FieldDef = fields.get(key) ?? { key, label: key, kind: "text" };
                return (
                  <SchemaField
                    key={key}
                    def={{
                      ...field,
                      help: step.fieldHelp?.[key] ?? field.help,
                      environmentLock: data.settingLocks?.[key],
                    }}
                    path={`settings.${key}`}
                    errors={fieldErrors}
                    searchOptions={searchOptions}
                    formValues={values}
                    value={values[key]}
                    error={fieldErrors[key]}
                    onChange={(v) => {
                      setValues((prev) => ({ ...prev, [key]: v }));
                      setArmed((prev) => ({ ...prev, [step.key]: false }));
                    }}
                  />
                );
              })}
            </fieldset>
          ) : null}
          {step.grant === "folders" ? (
            <SetupFolders key={step.key} plugin={data.pluginId} onReady={setFoldersReady} />
          ) : null}
          {step.appToken ? (
            <SetupAppToken
              key={step.key}
              plugin={data.pluginId}
              adapter={step.appToken}
              viewers={viewers}
              onCreated={() => setTokenSaved((prev) => ({ ...prev, [step.key]: true }))}
            />
          ) : null}
          {step.pairing ? (
            <SetupPairingPanel state={pairing.state} complete={complete} locale={locale} />
          ) : null}
          {actionReply?.detail ? (
            <p role="status" className="whitespace-pre-wrap text-sm">
              {actionReply.detail}
            </p>
          ) : null}
          {actionReply?.job ? <ActionJobs id={data.pluginId} path={actionReply.job} /> : null}
          {actionErrors[step.key] ? (
            <p role="alert" className="whitespace-pre-wrap text-sm text-danger">
              {actionErrors[step.key]}
            </p>
          ) : null}
          {stepDetail && stepDetail !== actionReply?.detail ? (
            <p role="status" className="whitespace-pre-wrap text-sm">
              {stepDetail}
            </p>
          ) : null}
          {finished && data.closing ? <SetupCopy copy={data.closing} /> : null}
        </section>
      ) : null}
      {step?.pairing && footer
        ? createPortal(
            <div className="flex flex-wrap items-center justify-between gap-2">
              {skipButton}
              <div className="ms-auto flex flex-wrap justify-end gap-2">
                {doneButton}
                {complete || pairingActive ? (
                  <Button disabled={busy || !complete} onClick={continueStep}>
                    {step.continueLabel || t("Continue")}
                  </Button>
                ) : (
                  <Button disabled={busy} onClick={() => void run(() => pairing.start(saveFields))}>
                    {pairing.state.status === "expired"
                      ? t("Get a new code")
                      : pairing.state.status === "failed" || pairing.state.status === "start-failed"
                        ? t("Try again")
                        : t("Get a pairing code")}
                  </Button>
                )}
              </div>
            </div>,
            footer,
          )
        : null}
      {step && !step.pairing && footer
        ? createPortal(
            <div className="flex flex-wrap gap-2">
              {step.action ? (
                <Button
                  variant={ready ? "outline" : undefined}
                  disabled={busy}
                  onClick={() =>
                    void run(async () => {
                      pollRequest.current?.abort();
                      if (!(await saveFields())) return;
                      setActionErrors((prev) => ({ ...prev, [step.key]: "" }));
                      let result: Awaited<ReturnType<typeof librariesApi.runSetupAction>>;
                      try {
                        result = await librariesApi.runSetupAction(data.pluginId, step.key, locale);
                      } catch (error) {
                        setActionErrors((prev) => ({ ...prev, [step.key]: errorMessage(error) }));
                        return;
                      }
                      setActionReplies((prev) => ({ ...prev, [step.key]: result }));
                      if (!step.test && !step.grant && !step.appToken)
                        setPassed((prev) => ({ ...prev, [step.key]: true }));
                      reload();
                    })
                  }
                >
                  {step.actionLabel || t("Run")}
                </Button>
              ) : null}
              {step.link ? (
                <Button
                  variant="outline"
                  disabled={busy}
                  onClick={() =>
                    void run(async () => {
                      if (await saveFields()) navigate(step.link!);
                    })
                  }
                >
                  {step.linkLabel || t("Open")}
                </Button>
              ) : null}
              {complete ? (
                <Button disabled={busy} onClick={continueStep}>
                  {step.continueLabel || t("Continue")}
                </Button>
              ) : null}
              {(!complete || step.test || stepFields.length > 0) &&
              (!step.action || step.test || step.grant || step.appToken) ? (
                <Button
                  disabled={busy || !ready}
                  onClick={() =>
                    void run(async () => {
                      pollRequest.current?.abort();
                      if (!(await saveFields())) return;
                      setArmed((prev) => ({ ...prev, [step.key]: true }));
                      await check();
                    })
                  }
                >
                  {step.test
                    ? step.testLabel ||
                      (step.waitFor || step.link ? t("Check again") : t("Save and test"))
                    : step.continueLabel || t("Save and continue")}
                </Button>
              ) : null}
              {skipButton}
              {doneButton}
            </div>,
            footer,
          )
        : null}
    </div>
  );
}

function SetupFolders({ plugin, onReady }: { plugin: string; onReady: (ready: boolean) => void }) {
  const endpoint = `/plugins/${encodeURIComponent(plugin)}`;
  const load = (signal?: AbortSignal) => apiFetch<PluginDetail>(endpoint, { signal });
  const folders = useAsync(load, [plugin]);
  const [saving, setSaving] = useState(false);
  const [draft, setDraft] = useState<string[]>();
  const value = folders.data?.permissions.grants.folders ?? [];
  useEffect(
    () => onReady(value.length > 0 && !saving && !draft),
    [draft, onReady, saving, value.length],
  );

  async function save() {
    if (!draft || saving) return;
    setSaving(true);
    try {
      const current = await load();
      await apiFetch(`${endpoint}/grants`, {
        method: "PUT",
        body: JSON.stringify({ ...current.permissions.grants, folders: draft }),
      });
      await folders.reload();
      setDraft(undefined);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSaving(false);
    }
  }
  if (folders.error)
    return <ErrorPanel error={folders.error} onRetry={() => void folders.reload()} />;
  if (!folders.data) return <LoadingRows />;
  return (
    <fieldset className="min-w-0 space-y-2" disabled={saving}>
      <FolderGrantsPicker value={draft ?? value} onChange={setDraft} />
      {draft ? (
        <Button size="sm" variant="outline" onClick={() => void save()}>
          {t("Save")}
        </Button>
      ) : null}
    </fieldset>
  );
}

interface AppConnection {
  url: string;
  token?: string;
  username?: string;
  password?: string;
}

function SetupAppToken({
  plugin,
  adapter,
  viewers,
  onCreated,
}: {
  plugin: string;
  adapter: string;
  viewers: ReturnType<typeof useViewers>["viewers"];
  onCreated: () => void;
}) {
  const [viewer, setViewer] = useState("");
  const [created, setCreated] = useState<AppConnection>();
  const [busy, setBusy] = useState(false);
  async function create() {
    setBusy(true);
    try {
      const surface = encodeURIComponent(`plugin:${plugin}:${adapter}`);
      const result = await apiFetch<AppConnection>(`/viewers/${viewer}/apps/${surface}`, {
        method: "POST",
      });
      setCreated(result);
      onCreated();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }
  const entries: [string, string | undefined][] = [
    [t("Server address"), created?.url],
    [t("Access token"), created?.token],
    [t("Username"), created?.username],
    [t("Password"), created?.password],
  ];
  return (
    <div className="space-y-2 rounded-xl border border-border p-3">
      {created ? (
        entries.map(([label, value]) =>
          value ? (
            <div className="flex items-center justify-between gap-2" key={label}>
              <div className="min-w-0">
                <p className="text-xs text-fg-muted">{label}</p>
                <p className="break-all text-sm">{value}</p>
              </div>
              <CopyButton value={value} label={label} />
            </div>
          ) : null,
        )
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          <Select
            sheetTitle={t("Choose a viewer")}
            className="w-auto max-w-full"
            aria-label={t("Choose a viewer")}
            value={viewer}
            onChange={(event) => setViewer(event.target.value)}
            disabled={busy}
          >
            <option value="">{t("Choose a viewer")}</option>
            {viewers?.map((person) => (
              <option key={person.id} value={person.id}>
                {viewerName(person)}
              </option>
            ))}
          </Select>
          <Button size="sm" disabled={busy || !viewer} onClick={() => void create()}>
            {t("Create app sign-in")}
          </Button>
        </div>
      )}
    </div>
  );
}
