import { SaveBar } from "../../components/SaveBar";
import type { AgentMessage } from "@braedonsaunders/appkit-ai/react";
import { Badge, Button, Dialog, cn, toast } from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useRef, useState } from "react";
import { ArrowLeft, LayoutTemplate, Library, Sparkles } from "lucide-react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { Segmented } from "../../components/fields";
import { ActionMenu } from "../../components/ActionMenu";
import { Workspace } from "../../components/workspace";
import {
  decideAgentApproval,
  fetchAgentMessages,
  fetchAgentStatus,
} from "../../components/agent/agentApi";
import EtherAgentPanel from "../../components/agent/EtherAgentPanel";
import { approvalRequestLabels } from "../../components/agent/approvalLabels";
import { apiFetch, apiStream, errorMessage } from "../../lib/api";
import { useMediaQuery } from "../../lib/hooks";
import { usePageTitle } from "../../lib/document-title";
import { PluginView } from "../../viewspec/PluginView";
import { formatDateTime } from "../../lib/format";
import { invalidateRegistry } from "../../lib/extend";
import { PermissionSheet, RuntimeLimitsCard } from "./PermissionSheet";
import { StudioActions } from "./StudioActions";
import { CodeStudio, ReferenceButton } from "./CodeStudio";
import { CodeHome } from "./CodeHome";
import { DraftsMenu } from "./DraftsMenu";
import { StudioClose, StudioNotice } from "./StudioDismiss";
import { Composer } from "./Composer";
import { LiveStageView, NativePreview, momentsForTool, readAgentStream } from "./LiveStage";
import type { Moment } from "./Stage";
import type { InstallPreview } from "./types";
import { t } from "../../i18n";
import type { StudioProject, StudioProjectSummary, StudioCompileResult } from "./studio-types";

/**
 * Studio on the real agent: the approved home, a live stage that draws each
 * agent step with real results, then the editor for refinements and install.
 */
export default function Studio() {
  const [params, setParams] = useSearchParams();
  const mode: StudioMode = params.get("view") === "code" ? "code" : "ai";
  const opened = params.get("project") ?? undefined;
  const [phase, setPhase] = useState<"home" | "stage" | "editor">(() =>
    opened || (mode === "ai" && sessionStorage.getItem("ether-studio-thread")) ? "editor" : "home",
  );
  const [creating, setCreating] = useState(false);
  const setMode = (next: StudioMode, project?: string) => {
    const q = new URLSearchParams(params);
    if (next === "code") q.set("view", "code");
    else q.delete("view");
    if (project) q.set("project", project);
    setParams(q, { replace: true });
  };
  /** Code-first: start a draft straight from a starter template, no agent. */
  const startFromTemplate = async (template: string, name: string) => {
    setCreating(true);
    setStageErrorHidden(false);
    try {
      const r = await apiFetch<{ project: StudioProject }>("/plugins/studio/projects", {
        method: "POST",
        body: JSON.stringify({ template, name }),
      });
      sessionStorage.removeItem("ether-studio-thread");
      builtProject.current = r.project.id;
      setMode("code", r.project.id);
      setPhase("editor");
    } catch (e) {
      setStageError(errorMessage(e));
    } finally {
      setCreating(false);
    }
  };
  const [prompt, setPrompt] = useState("");
  const [moments, setMoments] = useState<Moment[]>([]);
  const [narration, setNarration] = useState("");
  const [stageError, setStageError] = useState("");
  const [stageErrorHidden, setStageErrorHidden] = useState(false);
  const abort = useRef<AbortController | null>(null);
  const queued = useRef<string[]>([]);
  const builtProject = useRef<string | undefined>(undefined);
  const [working, setWorking] = useState(false);
  const [queuedCount, setQueuedCount] = useState(0);
  const [queueNoticeHidden, setQueueNoticeHidden] = useState(false);

  useEffect(() => () => abort.current?.abort(), []);

  const build = async (text: string) => {
    const ask = text.trim();
    if (!ask) return;
    setPrompt("");
    if (abort.current) {
      queued.current.push(ask);
      setQueuedCount(queued.current.length);
      setQueueNoticeHidden(false);
      return;
    }
    setWorking(true);
    setStageError("");
    setStageErrorHidden(false);
    setNarration("");
    setMoments([{ kind: "intent", text: ask, tool: "studio" }]);
    setPhase("stage");
    if (phase === "home") sessionStorage.removeItem("ether-studio-thread");
    const ctl = new AbortController();
    abort.current = ctl;
    try {
      let next: string | undefined = ask;
      while (next && !ctl.signal.aborted) {
        const calls = new Map<string, { name: string; input: Record<string, unknown> }>();
        let said = "";
        let streamError = "";
        let paused = false;
        const res = await apiStream("/agent/turn", {
          method: "POST",
          signal: ctl.signal,
          body: JSON.stringify({
            threadId: sessionStorage.getItem("ether-studio-thread") || undefined,
            prompt: next,
            context: { route: "/plugins/studio" },
          }),
        });
        if (ctl.signal.aborted) return;
        const id = res.headers.get("X-Ether-Thread-Id");
        if (id) sessionStorage.setItem("ether-studio-thread", id);
        const pending: Promise<void>[] = [];
        await readAgentStream(res, (c) => {
          if (c.type === "text-delta" && c.delta) {
            said += c.delta;
            setNarration(said.split(/(?<=[.!?])\s/)[0] ?? said);
          } else if (c.type === "tool-input-available" && c.toolCallId && c.toolName) {
            calls.set(c.toolCallId, { name: c.toolName, input: c.input ?? {} });
          } else if (c.type === "tool-output-available" && c.toolCallId) {
            const call = calls.get(c.toolCallId);
            if (call?.name === "studio_project_create" || call?.name === "studio_project_save") {
              const draft = c.output?.project as { id?: string } | undefined;
              if (draft?.id) {
                builtProject.current = draft.id;
                setParams(
                  (previous) => {
                    const q = new URLSearchParams(previous);
                    q.set("project", draft.id!);
                    return q;
                  },
                  { replace: true },
                );
              }
            }
            if (call)
              pending.push(
                momentsForTool(call.name, call.input, c.output).then((m) =>
                  setMoments((all) => [...all, ...m]),
                ),
              );
          } else if (c.type === "data-system-notice") {
            paused = true;
          } else if (c.type === "error" && c.errorText) {
            streamError = c.errorText;
            setStageError(c.errorText);
          }
        });
        await Promise.all(pending);
        if (ctl.signal.aborted) return;
        if (streamError) {
          // Keep the failed stage and its error visible; never announce success.
          return;
        }
        if (!paused) {
          const summary = said.trim().split(/(?<=[.!?])\s/)[0];
          setMoments((all) => [
            ...all,
            { kind: "done", text: summary || t("Your draft is ready") },
          ]);
        }
        next = queued.current.shift();
        setQueuedCount(queued.current.length);
        const followup = next;
        if (followup)
          setMoments((all) => [...all, { kind: "intent", text: followup, tool: "studio" }]);
      }
      if (!ctl.signal.aborted) setPhase("editor");
    } catch (e) {
      if (!ctl.signal.aborted) setStageError(errorMessage(e));
    } finally {
      abort.current = null;
      setWorking(false);
      // Preserve queued text for retry if the stream failed or was stopped.
      if (queued.current.length) setPrompt(queued.current.join("\n\n"));
      queued.current = [];
      setQueuedCount(0);
    }
  };

  const returnHome = () => {
    builtProject.current = undefined;
    sessionStorage.removeItem("ether-studio-thread");
    setMoments([]);
    setStageError("");
    setStageErrorHidden(false);
    setParams(
      (previous) => {
        const q = new URLSearchParams(previous);
        q.delete("project");
        return q;
      },
      { replace: true },
    );
    setPhase("home");
  };
  const openDraft = (id: string) => {
    builtProject.current = id;
    sessionStorage.removeItem("ether-studio-thread");
    setMode(mode, id);
    setPhase("editor");
  };
  if (phase === "editor")
    return (
      <LiveWorkspace
        key={opened ?? "agent"}
        mode={mode}
        onMode={(m) => setMode(m)}
        initialProject={opened ?? builtProject.current}
        onOpenDraft={openDraft}
        onProject={(id) => {
          if (params.get("project") === id) return;
          const q = new URLSearchParams(params);
          q.set("project", id);
          setParams(q, { replace: true });
        }}
        onNew={returnHome}
      />
    );
  if (mode === "code" && phase === "home")
    return (
      <CodeHome
        leading={<BackToPlugins />}
        modeSwitch={<ModeSwitch mode={mode} onMode={(m) => setMode(m)} />}
        onOpenProject={openDraft}
      />
    );
  return (
    <Workspace
      leading={<BackToPlugins />}
      title={t("Studio")}
      actions={
        phase === "stage" ? (
          <>
            {stageError ? (
              <Button size="sm" variant="outline" onClick={() => setPhase("editor")}>
                {t("Open draft")}
              </Button>
            ) : null}
            <StudioClose
              label={t("Close build")}
              onClick={() => {
                abort.current?.abort();
                returnHome();
              }}
            />
          </>
        ) : undefined
      }
    >
      <div className="flex min-h-0 flex-1 flex-col">
        <div className="app-scroll min-h-0 flex-1 lg:overflow-y-auto">
          {phase === "stage" ? (
            <>
              <LiveStageView moments={moments} narration={narration} />
              {stageError && !stageErrorHidden ? (
                <StudioNotice
                  className="mx-auto max-w-4xl px-6"
                  onDismiss={() => setStageErrorHidden(true)}
                >
                  {stageError}
                </StudioNotice>
              ) : null}
            </>
          ) : (
            <LiveHome
              mode={mode}
              busy={creating}
              onMode={(m) => setMode(m)}
              onPick={(starter) =>
                mode === "code"
                  ? void startFromTemplate(starter.template, starter.title())
                  : void build(starter.prompt())
              }
            />
          )}
          {phase === "home" && stageError && !stageErrorHidden ? (
            <StudioNotice
              className="mx-auto max-w-3xl px-4"
              onDismiss={() => setStageErrorHidden(true)}
            >
              {stageError}
            </StudioNotice>
          ) : null}
        </div>
        {queuedCount > 0 && !queueNoticeHidden ? (
          <StudioNotice status className="px-4 py-1.5" onDismiss={() => setQueueNoticeHidden(true)}>
            {t("Your follow-up will run after this step finishes.")}
          </StudioNotice>
        ) : null}
        {mode === "code" && phase === "home" ? null : (
          <Composer
            value={prompt}
            onChange={setPrompt}
            onSend={(text) => void build(text)}
            working={working}
            onStop={() => {
              abort.current?.abort();
              setPhase("editor");
            }}
            placeholder={
              phase === "stage"
                ? t("Building. You can add to it as it goes")
                : t("Describe the plugin you want")
            }
          />
        )}
      </div>
    </Workspace>
  );
}

type StudioMode = "ai" | "code";

/** Project types whose data shows in Ether's own surfaces, including saved legacy drafts. */
const NATIVE_PREVIEW = new Set(["channels", "video_source", "addon", "content_kind"]);

/** Chat and Code are two views of the same Studio and the same draft. */
function ModeSwitch({ mode, onMode }: { mode: StudioMode; onMode: (m: StudioMode) => void }) {
  return (
    <Segmented
      size="sm"
      // h-7 options + 1px padding + 1px border: 32px, a small Button's height.
      className="p-px"
      ariaLabel={t("Studio view")}
      value={mode}
      onChange={(v) => onMode(v as StudioMode)}
      options={[
        { value: "ai", label: t("Describe") },
        { value: "code", label: t("Code") },
      ]}
    />
  );
}

const STARTERS = [
  {
    template: "content_kind",
    icon: Library,
    title: () => t("A new library"),
    description: () =>
      t(
        "Your own library of books, audio, photos or anything else, beside Movies and TV Shows in every app.",
      ),
    prompt: () =>
      t("Build a library of field recordings, grouped into albums of tracks, from my source"),
  },
  {
    template: "list",
    icon: LayoutTemplate,
    title: () => t("Home rows"),
    description: () => t("A row or collection on Home built from an outside list."),
    prompt: () => t("Make a Home row from an external list of films"),
  },
];

/** The approved Studio home: one question, ideas, and the native starters. */
function LiveHome({
  mode,
  busy,
  onMode,
  onPick,
}: {
  mode: StudioMode;
  busy: boolean;
  onMode: (m: StudioMode) => void;
  onPick: (starter: (typeof STARTERS)[number]) => void;
}) {
  return (
    <div className="mx-auto max-w-3xl space-y-9 px-4 pb-10 pt-[min(10vh,5rem)]">
      <div className="space-y-4 text-center">
        <span className="mx-auto flex size-12 items-center justify-center rounded-2xl bg-primary/10 text-primary">
          <Sparkles size={24} aria-hidden />
        </span>
        <h2 className="text-2xl font-semibold tracking-tight text-fg">
          {t("What should Ether do?")}
        </h2>
        <p className="text-sm text-fg-muted">
          {mode === "code"
            ? t(
                "Pick a starting point. You get the code, live data and a preview; nothing changes until you install.",
              )
            : t("It builds here, tested on your server. Nothing changes until you install.")}
        </p>
        <div className="flex justify-center">
          <ModeSwitch mode={mode} onMode={onMode} />
        </div>
      </div>
      <section aria-label={t("Start from")} className="grid gap-3 sm:grid-cols-2">
        {STARTERS.map((c) => (
          <button
            key={c.template}
            type="button"
            disabled={busy}
            onClick={() => onPick(c)}
            className="group flex flex-col items-start gap-3 rounded-xl border border-border bg-surface p-4 text-left transition hover:border-primary/40 hover:shadow-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
          >
            <span className="flex size-10 items-center justify-center rounded-lg bg-primary/10 text-primary transition group-hover:scale-105">
              <c.icon size={20} aria-hidden />
            </span>
            <span>
              <span className="block text-sm font-semibold text-fg">{c.title()}</span>
              <span className="mt-0.5 block text-sm text-fg-muted">{c.description()}</span>
            </span>
          </button>
        ))}
      </section>
    </div>
  );
}

/** The editor: conversation for refinements, the draft's native preview, code and install. */
function LiveWorkspace({
  onNew,
  mode,
  onMode,
  initialProject,
  onProject,
  onOpenDraft,
}: {
  onNew: () => void;
  mode: StudioMode;
  onMode: (m: StudioMode) => void;
  initialProject?: string;
  onProject: (id: string) => void;
  onOpenDraft: (id: string) => void;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [messages, setMessages] = useState<AgentMessage[]>([]);
  const thread = useRef<string | undefined>(
    sessionStorage.getItem("ether-studio-thread") || undefined,
  );
  const [project, setProject] = useState<StudioProject | null>(null);
  const [drafts, setDrafts] = useState<StudioProjectSummary[]>([]);
  const [discarding, setDiscarding] = useState(false);
  const [actionBusy, setActionBusy] = useState(false);
  const [hideConversation, setHideConversation] = useState(false);
  const [hidePreview, setHidePreview] = useState(false);
  const [dismissedDiagnostics, setDismissedDiagnostics] = useState(-1);
  const active = useRef(true);
  const revision = useRef(0);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
      revision.current++;
    };
  }, []);
  usePageTitle(project?.name ? [t("Plugins"), t("Studio"), project.name] : null);
  const [file, setFile] = useState("src/plugin.ts");
  const [edits, setEdits] = useState<Record<string, string>>({});
  const source = edits[file] ?? project?.files[file] ?? "";
  const dirty = Object.keys(edits).length > 0;
  const [enabled, setEnabled] = useState(false);
  const [model, setModel] = useState("");
  const [error, setError] = useState("");
  const [epoch, setEpoch] = useState(0);
  const [saving, setSaving] = useState(false);
  const [running, setRunning] = useState(false);
  const chosen = useRef<string | undefined>(initialProject);
  const stamps = useRef<Record<string, string>>({});
  const dirtyRef = useRef(false);
  dirtyRef.current = dirty;
  const onProjectRef = useRef(onProject);
  onProjectRef.current = onProject;
  const loadProject = useCallback(async (id: string, version: number) => {
    const r = await apiFetch<{ project: StudioProject }>(
      `/plugins/studio/projects/${encodeURIComponent(id)}`,
    );
    if (version !== revision.current) return;
    setProject(r.project);
    chosen.current = id;
    onProjectRef.current(id);
    if (!dirtyRef.current) {
      setFile("src/plugin.ts");
      setEdits({});
    }
    setEpoch((e) => e + 1);
  }, []);
  const refresh = useCallback(
    async (opts?: { polling?: boolean }) => {
      if (!active.current) return false;
      const version = revision.current;
      let stillRunning = false;
      if (thread.current) {
        const r = await fetchAgentMessages(thread.current);
        if (version !== revision.current) return false;
        setMessages(r.messages);
        stillRunning = Boolean(r.running);
      }
      setRunning(stillRunning);
      const r = await apiFetch<{ projects: StudioProjectSummary[] }>("/plugins/studio/projects");
      if (version !== revision.current) return stillRunning;
      // Follow the draft the agent just created or changed; otherwise keep the
      // owner's pick. First load opens the most recently edited draft.
      const listed = r.projects;
      setDrafts(listed);
      const latest = [...listed].sort((a, b) => Date.parse(b.updatedAt) - Date.parse(a.updatedAt));
      const prevStamps = stamps.current;
      const changed = latest.find((p) => prevStamps[p.id] !== p.updatedAt);
      const first = Object.keys(prevStamps).length === 0;
      stamps.current = Object.fromEntries(listed.map((p) => [p.id, p.updatedAt]));
      const follow = !dirtyRef.current && (first ? (initialProject ?? latest[0]?.id) : changed?.id);
      const id = chosen.current || follow || latest[0]?.id;
      const unchangedWhilePolling =
        opts?.polling && stillRunning && !first && !changed && id === chosen.current;
      if (id && !unchangedWhilePolling) await loadProject(id, version);
      return stillRunning;
    },
    [loadProject],
  );
  useEffect(() => {
    if (!running || !thread.current) return;
    let active = true;
    let timer: number;
    const poll = async () => {
      const stillRunning = await refresh({ polling: true }).catch(() => undefined);
      if (active && stillRunning !== false) timer = window.setTimeout(poll, 1500);
    };
    timer = window.setTimeout(poll, 1500);
    return () => {
      active = false;
      window.clearTimeout(timer);
    };
  }, [running, refresh]);
  useEffect(() => {
    void fetchAgentStatus()
      .then((s) => {
        setEnabled(s.enabled);
        setModel(s.model || "");
      })
      .catch((e) => setError(errorMessage(e)));
    void refresh().catch((e) => setError(errorMessage(e)));
  }, [refresh]);
  const send = async (prompt: string, signal: AbortSignal) => {
    const response = await apiStream("/agent/turn", {
      method: "POST",
      signal,
      body: JSON.stringify({
        threadId: thread.current,
        prompt,
        context: {
          route: "/plugins/studio",
          record: project ? { id: project.id, type: "studio_project" } : undefined,
        },
      }),
    });
    if (!active.current) return response;
    const id = response.headers.get("X-Ether-Thread-Id");
    if (id) {
      thread.current = id;
      sessionStorage.setItem("ether-studio-thread", id);
    }
    if (!response.ok || !response.body) return response;
    const reader = response.body.getReader();
    return new Response(
      new ReadableStream<Uint8Array>({
        async pull(controller) {
          try {
            const r = await reader.read();
            if (r.done) {
              controller.close();
              void refresh().catch((e) => setError(errorMessage(e)));
            } else controller.enqueue(r.value);
          } catch (e) {
            controller.error(e);
          }
        },
        cancel(reason) {
          return reader.cancel(reason);
        },
      }),
      { status: response.status, headers: response.headers },
    );
  };
  const navigate = useNavigate();
  const [installing, setInstalling] = useState<InstallPreview | null>(null);
  const [grantViewers, setGrantViewers] = useState<number[]>([]);
  const [grantFolders, setGrantFolders] = useState<string[]>([]);
  const [grantOperatorHosts, setGrantOperatorHosts] = useState<string[]>([]);
  const [installBusy, setInstallBusy] = useState(false);
  const [installError, setInstallError] = useState("");
  const openInstall = async () => {
    if (!project || discarding || installBusy) return;
    setInstallBusy(true);
    setInstallError("");
    setGrantViewers([]);
    setGrantFolders([]);
    setGrantOperatorHosts([]);
    try {
      const r = await apiFetch<{ preview: InstallPreview }>(
        `/plugins/studio/projects/${encodeURIComponent(project.id)}/install/preview`,
        { method: "POST", body: "{}" },
      );
      setInstalling(r.preview);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setInstallBusy(false);
    }
  };
  const install = async (asCopy = false) => {
    if (!project || !installing) return;
    setInstallBusy(true);
    setInstallError("");
    try {
      const r = await apiFetch<{ plugin: { ID: string; Name: string } }>(
        `/plugins/studio/projects/${encodeURIComponent(project.id)}/install`,
        {
          method: "POST",
          body: JSON.stringify({
            grants: {
              viewers: grantViewers,
              folders: grantFolders,
              operatorHosts: installing.needsOperatorHosts ? grantOperatorHosts : undefined,
            },
            acceptAddedPermissions: true,
            asCopy,
          }),
        },
      );
      setInstalling(null);
      invalidateRegistry();
      toast.success(t("{name} is installed", { name: r.plugin.Name }));
      navigate(`/plugins/installed?plugin=${encodeURIComponent(r.plugin.ID)}&setupOffer=1`);
    } catch (e) {
      setInstallError(errorMessage(e));
    } finally {
      setInstallBusy(false);
    }
  };
  const save = async () => {
    if (!project || saving || discarding || actionBusy) return;
    setSaving(true);
    setError("");
    try {
      const r = await apiFetch<{ project: StudioProject; compile: StudioCompileResult }>(
        `/plugins/studio/projects/${encodeURIComponent(project.id)}/files`,
        { method: "PUT", body: JSON.stringify({ files: edits }) },
      );
      setProject(r.project);
      updateDraftSummary(r.project);
      setEdits({});
      setEpoch((e) => e + 1);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };
  const saveLiveSearch = async (enabled: boolean) => {
    const manifest = project?.files["manifest.json"];
    if (!project || !manifest || saving || discarding || actionBusy) return false;
    setSaving(true);
    setError("");
    try {
      const update = (text: string) => {
        const parsed = JSON.parse(text) as {
          ether?: { contributes?: { mediaKinds?: { browse?: { liveSearch?: boolean } }[] } };
        };
        for (const kind of parsed.ether?.contributes?.mediaKinds ?? []) {
          kind.browse = { ...kind.browse, liveSearch: enabled };
        }
        return JSON.stringify(parsed, null, 2) + "\n";
      };
      const r = await apiFetch<{ project: StudioProject }>(
        `/plugins/studio/projects/${encodeURIComponent(project.id)}/files`,
        { method: "PUT", body: JSON.stringify({ files: { "manifest.json": update(manifest) } }) },
      );
      setProject(r.project);
      updateDraftSummary(r.project);
      setEdits((current) => {
        const draft = current["manifest.json"];
        if (draft === undefined) return current;
        try {
          return { ...current, "manifest.json": update(draft) };
        } catch {
          // Keep incomplete manifest edits intact.
          return current;
        }
      });
      setEpoch((e) => e + 1);
      return true;
    } catch (e) {
      setError(errorMessage(e));
      return false;
    } finally {
      setSaving(false);
    }
  };
  const updateDraftSummary = ({ id, name, updatedAt }: StudioProject) => {
    setDrafts((list) =>
      list.map((draft) => (draft.id === id ? { ...draft, name, updatedAt } : draft)),
    );
  };
  return (
    <Workspace
      leading={<BackToPlugins />}
      title={t("Studio")}
      actions={
        isPhone ? (
          <>
            <ActionMenu
              variant="outline"
              size="icon"
              className="size-10"
              items={[
                ...(project
                  ? [
                      {
                        key: "switch-mode",
                        label: mode === "ai" ? t("Code") : t("Describe"),
                        onSelect: () => onMode(mode === "ai" ? "code" : "ai"),
                      },
                    ]
                  : []),
                ...(mode === "code" && project
                  ? [
                      {
                        key: "reference",
                        label: t("Reference"),
                        onSelect: () => navigate("/plugins/reference/getting-started"),
                      },
                    ]
                  : []),
                ...(mode === "ai" && hideConversation
                  ? [
                      {
                        key: "conversation",
                        label: t("Studio conversation"),
                        onSelect: () => setHideConversation(false),
                      },
                    ]
                  : []),
                ...(mode === "ai" && hidePreview
                  ? [
                      {
                        key: "preview",
                        label: t("Preview"),
                        onSelect: () => setHidePreview(false),
                      },
                    ]
                  : []),
                ...drafts
                  .filter((draft) => draft.id !== (project?.id ?? initialProject))
                  .map((draft) => ({
                    key: `draft:${draft.id}`,
                    label: draft.name,
                    disabled: saving || running || installBusy || actionBusy || !!installing,
                    onSelect: () => {
                      if (dirty && !window.confirm(t("Discard unsaved changes?"))) return;
                      onOpenDraft(draft.id);
                    },
                  })),
                {
                  key: "close-draft",
                  label: t("Close draft"),
                  disabled: saving || discarding || installBusy || actionBusy,
                  onSelect: () => {
                    if (!dirty || window.confirm(t("Discard unsaved changes?"))) onNew();
                  },
                },
              ]}
            />
            {project ? (
              <StudioActions
                project={project}
                dirty={dirty}
                disabled={saving || discarding || installBusy || actionBusy}
                onBusyChange={setActionBusy}
                onInstall={() => void openInstall()}
                onGone={onNew}
              />
            ) : (
              <ModeSwitch mode={mode} onMode={onMode} />
            )}
          </>
        ) : (
          <>
            {mode === "code" && project ? <ReferenceButton template={project.template} /> : null}
            <div className="flex flex-wrap items-center gap-2">
              <DraftsMenu
                drafts={drafts}
                current={project?.id ?? initialProject}
                disabled={saving || running || installBusy || actionBusy || !!installing}
                onOpen={(id) => {
                  if (id === (project?.id ?? initialProject)) return true;
                  if (dirty && !window.confirm(t("Discard unsaved changes?"))) return false;
                  onOpenDraft(id);
                  return true;
                }}
                onDiscarded={(ids) => {
                  if (!active.current) return;
                  revision.current++;
                  setDrafts((list) => list.filter((draft) => !ids.includes(draft.id)));
                  const current = project?.id ?? initialProject;
                  if (current && ids.includes(current)) onNew();
                }}
                onDiscarding={setDiscarding}
              />
              <ModeSwitch mode={mode} onMode={onMode} />
            </div>
            {project ? (
              <StudioActions
                project={project}
                dirty={dirty}
                disabled={saving || discarding || installBusy || actionBusy}
                onBusyChange={setActionBusy}
                onInstall={() => void openInstall()}
                onGone={onNew}
              />
            ) : null}
            {mode === "ai" && hideConversation ? (
              <Button size="sm" variant="outline" onClick={() => setHideConversation(false)}>
                {t("Studio conversation")}
              </Button>
            ) : null}
            {mode === "ai" && hidePreview ? (
              <Button size="sm" variant="outline" onClick={() => setHidePreview(false)}>
                {t("Preview")}
              </Button>
            ) : null}
            <StudioClose
              label={t("Close draft")}
              disabled={saving || discarding || installBusy || actionBusy}
              onClick={() => {
                if (!dirty || window.confirm(t("Discard unsaved changes?"))) onNew();
              }}
            />
          </>
        )
      }
    >
      {mode === "code" ? (
        <>
          {error ? (
            <StudioNotice
              className="border-b border-border px-4 py-1.5"
              onDismiss={() => setError("")}
            >
              {error}
            </StudioNotice>
          ) : null}
          <CodeStudio
            project={project}
            epoch={epoch}
            preview={
              project ? (
                <div key={`${project.id}:${epoch}`} className="space-y-4">
                  <NativePreview
                    projectId={project.id}
                    template={project.template}
                    manifest={project.files["manifest.json"]}
                    onLiveSearch={saveLiveSearch}
                    saving={saving || discarding}
                    epoch={project.updatedAt ? Date.parse(project.updatedAt) : 0}
                    empty={
                      project.template === "ranking" && !project.defaultPage ? (
                        <p className="text-sm text-fg-muted">
                          {t("Ranking steps have no visual preview. Use Try it.")}
                        </p>
                      ) : undefined
                    }
                  />
                  {project.defaultPage ? (
                    <PluginView plugin={`studio:${project.id}`} page={project.defaultPage} />
                  ) : null}
                </div>
              ) : null
            }
            file={file}
            source={source}
            edits={edits}
            dirty={dirty}
            saving={saving || discarding}
            onFile={setFile}
            onChange={(value) => {
              if (!saving && !discarding) setEdits((current) => ({ ...current, [file]: value }));
            }}
          />
        </>
      ) : (
        <div
          className={cn(
            "grid min-h-0 flex-1 grid-cols-1",
            !hideConversation &&
              !hidePreview &&
              "lg:grid-cols-[minmax(320px,0.85fr)_minmax(0,1.15fr)]",
          )}
        >
          <section
            className={cn(
              "order-2 flex min-h-[320px] flex-col border-t border-border lg:order-1 lg:min-h-[500px] lg:border-r lg:border-t-0",
              hideConversation && "hidden",
            )}
            aria-label={t("Studio conversation")}
          >
            <div className="flex items-center gap-2 border-b border-border p-3">
              <Badge>{t("Live model")}</Badge>
              <span className="text-xs text-fg-muted">{model || t("Model unavailable")}</span>
              <div className="ml-auto">
                <StudioClose onClick={() => setHideConversation(true)} />
              </div>
            </div>
            <EtherAgentPanel
              enabled={enabled}
              initialMessages={messages}
              send={send}
              suggestions={STARTERS.map((starter) => starter.prompt())}
              labels={{
                title: t("Build with Ether"),
                welcomeTitle: t("Describe your plugin"),
                welcomeDescription: t(
                  "Real model responses and saved drafts. Review source changes before applying them.",
                ),
                disabledTitle: t("Connect a model"),
              }}
              approvalRequestLabels={approvalRequestLabels()}
              onDecideApprovalRequest={async (id, decision, note) => {
                await decideAgentApproval(id, decision, note, {
                  route: "/plugins/studio",
                  record: project ? { id: project.id, type: "studio_project" } : undefined,
                });
                await refresh();
              }}
            />
          </section>
          <section
            className={cn(
              "order-1 min-h-[260px] p-5 lg:order-2 lg:min-h-[420px] lg:overflow-auto",
              hidePreview && "hidden",
            )}
            aria-label={t("Draft workspace")}
          >
            <div className="float-right ml-2">
              <StudioClose onClick={() => setHidePreview(true)} />
            </div>
            {error ? (
              <StudioNotice className="mb-4" onDismiss={() => setError("")}>
                {error}
              </StudioNotice>
            ) : null}
            {project ? (
              <>
                <h2 className="text-lg font-semibold">{project.name}</h2>
                <p className="mb-4 text-xs text-fg-muted">
                  {dirty ? t("Unsaved draft") : t("Saved on server")} ·{" "}
                  {formatDateTime(project.updatedAt)}
                </p>
                {project.diagnostics?.length && dismissedDiagnostics !== epoch ? (
                  <StudioNotice className="mb-2" onDismiss={() => setDismissedDiagnostics(epoch)}>
                    {project.diagnostics.map((d, i) => (
                      <p key={i}>
                        {d.file}:{d.line} {d.text}
                      </p>
                    ))}
                  </StudioNotice>
                ) : null}
                <div key={`${project.id}:${epoch}`} className="space-y-4">
                  <NativePreview
                    projectId={project.id}
                    template={project.template}
                    manifest={project.files["manifest.json"]}
                    onLiveSearch={saveLiveSearch}
                    saving={saving || discarding}
                    epoch={project.updatedAt ? Date.parse(project.updatedAt) : 0}
                  />
                  {project.defaultPage ? (
                    <PluginView plugin={`studio:${project.id}`} page={project.defaultPage} />
                  ) : NATIVE_PREVIEW.has(project.template) ? null : (
                    <p>
                      {t("This draft has no page preview. Switch to Code to see how it works.")}
                    </p>
                  )}
                </div>
                <p className="mt-4 text-xs text-fg-muted">
                  {t(
                    "Preview runs the saved draft in the Studio sandbox. It does not install the plugin.",
                  )}
                </p>
              </>
            ) : (
              <div className="rounded-xl border border-dashed border-border p-8">
                <h2 className="font-medium">{t("Your plugin will appear here")}</h2>
                <p className="mt-2 text-sm text-fg-muted">
                  {t(
                    "Start with a description. Approved draft changes are saved and compiled by Ether.",
                  )}
                </p>
              </div>
            )}
          </section>
        </div>
      )}
      <SaveBar
        dirty={dirty}
        saving={saving}
        disabled={discarding || actionBusy || installBusy}
        hidden={Boolean(installing)}
        onSave={save}
        onDiscard={() => setEdits({})}
        saveLabel={t("Save and run")}
        reserveSpace
      />
      {installing ? (
        <Dialog
          open
          onClose={() => setInstalling(null)}
          title={t("Install {name}", { name: installing.manifest.name })}
          footer={
            <>
              <Button variant="ghost" onClick={() => setInstalling(null)}>
                {t("Cancel")}
              </Button>
              {installing.alreadyInstalled ? (
                <Button variant="outline" disabled={installBusy} onClick={() => void install(true)}>
                  {t("Save as copy")}
                </Button>
              ) : null}
              <Button disabled={installBusy} onClick={() => void install()}>
                {installBusy
                  ? t("Installing…")
                  : installing.alreadyInstalled
                    ? t("Update {name}", { name: installing.manifest.name })
                    : t("Install")}
              </Button>
            </>
          }
        >
          <div className="space-y-4">
            <p className="text-sm text-fg-muted">
              {installing.alreadyInstalled
                ? t(
                    "Update replaces version {version} in place, so everything that uses it keeps working. Save as copy installs this version beside it under a new name.",
                    { version: installing.installedVersion ?? "" },
                  )
                : t("The saved draft becomes a real plugin on this server.")}
            </p>
            <RuntimeLimitsCard
              limits={installing.runtimeLimits}
              requested={installing.manifest.ether?.runtime?.limits}
            />
            <PermissionSheet
              permissions={installing.permissions}
              durableQuota={installing.durableQuota}
              verified={installing.verified}
              needsViewers={installing.needsViewers}
              needsFolders={installing.needsFolders}
              needsOperatorHosts={installing.needsOperatorHosts}
              viewers={grantViewers}
              onChangeViewers={setGrantViewers}
              folders={grantFolders}
              onChangeFolders={setGrantFolders}
              operatorHosts={grantOperatorHosts}
              pendingOperatorHosts={installing.pendingOperatorHosts}
              onChangeOperatorHosts={setGrantOperatorHosts}
              addedPermissions={installing.addedPermissions}
              ownDraft
            />
            {installError ? (
              <StudioNotice onDismiss={() => setInstallError("")}>{installError}</StudioNotice>
            ) : null}
          </div>
        </Dialog>
      ) : null}
    </Workspace>
  );
}

/** Studio's way back: small, on the left, an arrow and "Back". */
function BackToPlugins() {
  return (
    <Link
      to="/plugins"
      className="inline-flex items-center gap-1 rounded-md px-1.5 py-1 text-xs font-medium text-fg-muted transition-colors hover:bg-surface-hover hover:text-fg"
    >
      <ArrowLeft size={14} aria-hidden /> {t("Back")}
    </Link>
  );
}
