import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, useLocation } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import Studio from "./Studio";
import { apiFetch, apiStream } from "../../lib/api";
import { readAgentStream } from "./LiveStage";
import { toast } from "@braedonsaunders/appkit-ui";
vi.mock(import("../../lib/api"), async (original) => ({
  ...(await original()),
  apiFetch: vi.fn(),
  apiStream: vi.fn(),
  errorMessage: String,
}));
vi.mock("../../lib/extend", () => ({ invalidateRegistry: vi.fn() }));
vi.mock("../../components/agent/agentApi", () => ({
  fetchAgentStatus: async () => ({ enabled: true }),
  fetchAgentMessages: async () => ({ messages: [] }),
  decideAgentApproval: vi.fn(),
}));
vi.mock("@braedonsaunders/appkit-ai/react", () => ({ AgentPanel: () => <div>Conversation</div> }));
vi.mock("../../components/workspace", () => ({
  Workspace: ({ children, actions }: { children: ReactNode; actions: ReactNode }) => (
    <div>
      {actions}
      {children}
    </div>
  ),
}));
vi.mock("./code/CodeMirrorPane", () => ({ default: () => <div>Starter code</div> }));
vi.mock("./CodeStudio", () => ({
  CodeStudio: ({
    preview,
    file,
    source,
    onChange,
    onFile,
    onSave,
    saving,
  }: {
    preview: ReactNode;
    file: string;
    source: string;
    onChange: (value: string) => void;
    onFile: (file: string) => void;
    onSave: () => void;
    saving: boolean;
  }) => (
    <div>
      Code editor
      <button onClick={() => onFile("manifest.json")}>Edit manifest</button>
      <button onClick={() => onFile("src/plugin.ts")}>Edit plugin</button>
      <textarea
        aria-label={file}
        value={source}
        onChange={(e) => onChange(e.currentTarget.value)}
      />
      <button disabled={saving} onClick={onSave}>
        Save draft
      </button>
      {preview}
    </div>
  ),
  Reference: () => null,
  ReferenceButton: () => null,
}));
vi.mock("./PermissionSheet", () => ({
  PermissionSheet: () => null,
  RuntimeLimitsCard: () => null,
}));
vi.mock("./StudioActions", () => ({
  StudioActions: ({ onInstall }: { onInstall: () => void }) => (
    <button onClick={onInstall}>Install draft</button>
  ),
}));
vi.mock("./LiveStage", async (importOriginal) => ({
  NativePreview: (await importOriginal<typeof import("./LiveStage")>()).NativePreview,
  readAgentStream: vi.fn(),
  momentsForTool: async () => [],
  LiveStageView: ({ moments }: { moments: { text?: string }[] }) => (
    <div>
      {moments.map((m, i) => (
        <p key={i}>{m.text}</p>
      ))}
    </div>
  ),
}));
function Location() {
  const l = useLocation();
  return (
    <output data-testid="location">
      {l.pathname}
      {l.search}
    </output>
  );
}
function mount(path = "/plugins/studio") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Studio />
      <Location />
    </MemoryRouter>,
  );
}
function send(text: string) {
  const input = screen.getByRole("textbox");
  fireEvent.change(input, { target: { value: text } });
  fireEvent.keyDown(input, { key: "Enter" });
}
const project = {
  id: "viktor",
  name: "Viktor",
  template: "list",
  files: { "src/plugin.ts": "" },
  diagnostics: [],
  updatedAt: "2026-11-03T12:00:00Z",
};
beforeEach(() => {
  sessionStorage.clear();
  vi.clearAllMocks();
  vi.mocked(apiFetch).mockResolvedValue({ projects: [] });
  vi.mocked(apiStream).mockResolvedValue(
    new Response("", { headers: { "X-Ether-Thread-Id": "thread-one" } }),
  );
});
afterEach(cleanup);
it("serializes queued followups in the existing thread", async () => {
  let finish!: () => void;
  vi.mocked(readAgentStream)
    .mockImplementationOnce(
      () =>
        new Promise<void>((r) => {
          finish = r;
        }),
    )
    .mockResolvedValue(undefined);
  mount();
  send("First request");
  await waitFor(() => expect(readAgentStream).toHaveBeenCalledTimes(1));
  send("More detail");
  expect(apiStream).toHaveBeenCalledTimes(1);
  expect(screen.getByText("Your follow-up will run after this step finishes.")).toBeInTheDocument();
  await act(async () => finish());
  await waitFor(() => expect(apiStream).toHaveBeenCalledTimes(2));
  expect(JSON.parse(vi.mocked(apiStream).mock.calls[1]![1]!.body as string)).toMatchObject({
    threadId: "thread-one",
    prompt: "More detail",
  });
  expect(await screen.findByText("Conversation")).toBeInTheDocument();
});
it("keeps stream failures visible and does not claim the draft is ready", async () => {
  vi.mocked(readAgentStream).mockImplementation(async (_r, onChunk) =>
    onChunk({ type: "error", errorText: "Model unavailable" }),
  );
  mount();
  send("Build this");
  expect(await screen.findByRole("alert")).toHaveTextContent("Model unavailable");
  expect(screen.queryByText("Your draft is ready")).toBeNull();
  expect(screen.getByRole("button", { name: "Open draft" })).toBeInTheDocument();
});
it("stop aborts the active turn and never sends queued followups", async () => {
  let finish!: () => void;
  vi.mocked(readAgentStream).mockImplementation(
    () =>
      new Promise<void>((r) => {
        finish = r;
      }),
  );
  mount();
  send("First");
  await waitFor(() => expect(readAgentStream).toHaveBeenCalledTimes(1));
  send("Second");
  fireEvent.click(screen.getByRole("button", { name: "Stop" }));
  expect(vi.mocked(apiStream).mock.calls[0]![1]!.signal!.aborted).toBe(true);
  await act(async () => finish());
  expect(apiStream).toHaveBeenCalledTimes(1);
});
it("persists an AI draft URL and uses the server install record for navigation and toast", async () => {
  sessionStorage.setItem("ether-studio-thread", "thread-one");
  vi.mocked(apiFetch).mockImplementation(async (path) => {
    if (path === "/plugins/studio/projects") return { projects: [project] };
    if (path.endsWith("install/preview"))
      return { preview: { manifest: { name: "Viktor" }, permissions: [] } };
    if (path.endsWith("/install"))
      return { plugin: { ID: "viktor-installed", Name: "Viktor Installed" } };
    return { project };
  });
  const success = vi.spyOn(toast, "success");
  mount();
  await waitFor(() => expect(screen.getByTestId("location")).toHaveTextContent("project=viktor"));
  fireEvent.click(await screen.findByRole("button", { name: "Install draft" }));
  fireEvent.click(await screen.findByRole("button", { name: /^Install$/ }));
  await waitFor(() =>
    expect(screen.getByTestId("location")).toHaveTextContent(
      "/plugins/installed?plugin=viktor-installed",
    ),
  );
  expect(success).toHaveBeenCalledWith("Viktor Installed is installed");
  success.mockRestore();
});

it("offers saved drafts from Code home and reopens the chosen URL", async () => {
  const other = { ...project, id: "priya", name: "Priya", updatedAt: "2026-11-04T12:00:00Z" };
  vi.mocked(apiFetch).mockImplementation(async (path) => {
    if (path.endsWith("/templates")) return { templates: [] };
    if (path === "/plugins/studio/projects") return { projects: [other, project] };
    return { project: path.endsWith("/priya") ? other : project };
  });
  mount("/plugins/studio?view=code");
  fireEvent.click(await screen.findByRole("button", { name: "Drafts" }));
  fireEvent.click(await screen.findByRole("button", { name: /^Viktor/ }));
  await waitFor(() =>
    expect(screen.getByTestId("location")).toHaveTextContent("view=code&project=viktor"),
  );
  expect(await screen.findByText("Code editor")).toBeInTheDocument();
  expect(apiFetch).not.toHaveBeenCalledWith("/plugins/studio/projects/priya");
});

it("discards the current draft only after confirmation and returns to the starter editor", async () => {
  let projects = [project];
  vi.mocked(apiFetch).mockImplementation(async (path, init) => {
    if (path.endsWith("/templates")) return { templates: [] };
    if (path === "/plugins/studio/projects") return { projects };
    if (init?.method === "DELETE") {
      projects = [];
      return { deleted: true };
    }
    return { project };
  });
  mount("/plugins/studio?view=code&project=viktor");
  fireEvent.click(await screen.findByRole("button", { name: "Drafts" }));
  const remove = await screen.findByRole("button", { name: "Discard Viktor?" });
  expect(screen.getByRole("button", { name: /^Viktor/ })).toHaveAttribute("aria-current", "true");
  expect(screen.queryByRole("button", { name: "Discard all drafts" })).toBeNull();

  fireEvent.click(remove);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(apiFetch).not.toHaveBeenCalledWith("/plugins/studio/projects/viktor", {
    method: "DELETE",
  });

  fireEvent.click(remove);
  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  await waitFor(() => expect(screen.getByTestId("location")).toHaveTextContent(/view=code$/));
  expect(screen.queryByRole("button", { name: "Drafts" })).toBeNull();
  expect(screen.getByRole("button", { name: "Save and run" })).toBeInTheDocument();
});

it("keeps failed discards available to retry after a bulk discard", async () => {
  const other = { ...project, id: "priya", name: "Priya" };
  vi.mocked(apiFetch).mockImplementation(async (path, init) => {
    if (path.endsWith("/templates")) return { templates: [] };
    if (path === "/plugins/studio/projects") return { projects: [other, project] };
    if (init?.method === "DELETE" && path.endsWith("/priya")) throw new Error("Discard failed");
    return { deleted: true };
  });
  mount("/plugins/studio?view=code");
  fireEvent.click(await screen.findByRole("button", { name: "Drafts" }));
  fireEvent.click(await screen.findByRole("button", { name: "Discard all drafts" }));
  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: /^Viktor/ })).toBeNull());
  expect(screen.getByRole("button", { name: "Discard Priya?" })).toBeEnabled();
  expect(screen.queryByRole("button", { name: "Discard all drafts" })).toBeNull();
});

it("opens the draft created by this conversation even when another draft is newer", async () => {
  vi.mocked(readAgentStream).mockImplementation(async (_r, onChunk) => {
    onChunk({
      type: "tool-input-available",
      toolCallId: "create",
      toolName: "studio_project_create",
    });
    onChunk({ type: "tool-output-available", toolCallId: "create", output: { project } });
  });
  vi.mocked(apiFetch).mockImplementation(async (path) => {
    if (path === "/plugins/studio/projects")
      return {
        projects: [{ ...project, id: "someone-else", updatedAt: "2026-11-04T12:00:00Z" }, project],
      };
    return { project };
  });
  mount();
  send("Create my draft");
  await waitFor(() => expect(screen.getByTestId("location")).toHaveTextContent("project=viktor"));
  expect(apiFetch).not.toHaveBeenCalledWith("/plugins/studio/projects/someone-else");
});

const manifest = (name: string, liveSearch: boolean) =>
  JSON.stringify({
    name,
    ether: {
      contributes: { mediaKinds: [{ key: "test", browse: { liveSearch, browseAll: true } }] },
    },
  });

function mockLiveSearchProject() {
  const savedProject = {
    ...project,
    template: "content_kind",
    files: { ...project.files, "manifest.json": manifest("Saved name", false) } as Record<
      string,
      string
    >,
  };
  const writes: Record<string, string>[] = [];
  vi.mocked(apiFetch).mockImplementation(async (path, init) => {
    if (path === "/plugins/studio/projects") return { projects: [savedProject] };
    if (path === "/plugins/studio/projects/viktor/files" && init?.method === "PUT") {
      const { files } = JSON.parse(String(init.body)) as { files: Record<string, string> };
      writes.push(files);
      savedProject.files = { ...savedProject.files, ...files };
    }
    return { project: { ...savedProject } };
  });
  return writes;
}

it("keeps unsaved files and carries a Live search toggle into the next editor save", async () => {
  const writes = mockLiveSearchProject();
  mount("/plugins/studio?project=viktor&view=code");
  await screen.findByText("Code editor");
  fireEvent.change(screen.getByRole("textbox", { name: "src/plugin.ts" }), {
    target: { value: "unsaved plugin code" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Edit manifest" }));
  fireEvent.change(screen.getByRole("textbox", { name: "manifest.json" }), {
    target: { value: manifest("Unsaved name", false) },
  });

  fireEvent.click(await screen.findByRole("switch", { name: "Live search" }));
  await waitFor(() =>
    expect(
      JSON.parse(
        (screen.getByRole("textbox", { name: "manifest.json" }) as HTMLTextAreaElement).value,
      ),
    ).toEqual(JSON.parse(manifest("Unsaved name", true))),
  );
  expect(writes).toHaveLength(1);
  expect(Object.keys(writes[0]!)).toEqual(["manifest.json"]);
  expect(JSON.parse(writes[0]!["manifest.json"]!)).toEqual(
    JSON.parse(manifest("Saved name", true)),
  );

  fireEvent.click(screen.getByRole("button", { name: "Save draft" }));
  await waitFor(() => expect(writes).toHaveLength(2));
  expect(writes[1]!["src/plugin.ts"]).toBe("unsaved plugin code");
  expect(JSON.parse(writes[1]!["manifest.json"]!)).toEqual(
    JSON.parse(manifest("Unsaved name", true)),
  );
});

it("saves the Live search switch while preserving an invalid manifest draft", async () => {
  const writes = mockLiveSearchProject();
  const errorToast = vi.spyOn(toast, "error");
  try {
    mount("/plugins/studio?project=viktor&view=code");
    const liveSearch = await screen.findByRole("switch", { name: "Live search" });
    fireEvent.click(screen.getByRole("button", { name: "Edit manifest" }));
    const draft = screen.getByRole("textbox", { name: "manifest.json" });
    fireEvent.change(draft, { target: { value: '{"name":' } });

    expect(liveSearch).not.toBeChecked();
    fireEvent.click(liveSearch);

    await waitFor(() => expect(writes).toHaveLength(1));
    expect(JSON.parse(writes[0]!["manifest.json"]!)).toEqual(
      JSON.parse(manifest("Saved name", true)),
    );
    const savedSwitch = await screen.findByRole("switch", { name: "Live search", checked: true });
    expect(savedSwitch).toBeEnabled();
    expect(draft).toHaveValue('{"name":');
    expect(screen.queryByRole("alert")).toBeNull();
    expect(errorToast).not.toHaveBeenCalled();
  } finally {
    errorToast.mockRestore();
  }
});
