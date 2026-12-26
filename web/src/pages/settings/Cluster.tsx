import { DomainPage, Section } from "../../components/layout";
import { pageGutters } from "../../components/PageHeader";
import { Workspace } from "../../components/workspace";
import { SaveBarHost } from "../../components/SaveBar";
import { ConfigSection } from "../../components/ConfigSection";
import { CLUSTER_DATABASE_UPDATES, CLUSTER_UPDATES } from "./schema";
import { HealthPanel } from "../Home";
import type { HealthItem } from "../../lib/health";
import { copyText } from "../../components/CopyButton";
import { ActionMenu } from "../../components/ActionMenu";
import { Kpi, KpiRow } from "../../components/Kpi";
import { LevelBadge } from "../../components/status";
import { ToolbarPicker, type ToolbarOption } from "../../components/ToolbarPicker";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  Select,
  cn,
  confirmDialog,
  EmptyState,
  Input,
  PagedTable,
  SettingsSection,
  Switch,
  Textarea,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  Activity,
  ArrowUpCircle,
  Copy,
  HeartPulse,
  KeyRound,
  Plus,
  Search,
  Server,
} from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Field, Segmented } from "../../components/fields";
import { ClusterRecovery } from "./ClusterRecovery";
import { ClusterSetup } from "./ClusterSetup";
import { SettingsRow } from "../../components/SettingsRow";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { localized, t, t as translateSetupMessage, tn } from "../../i18n";
import { api, ApiError, errorMessage, uuid } from "../../lib/api";
import { databaseApi } from "../../lib/database";
import { fixed, formatDateTime, formatNumber, parseTime, relativeTime } from "../../lib/format";
import { useAsync, useInterval, type AsyncState } from "../../lib/hooks";
import type {
  ClusterConsole,
  ClusterLiveTV,
  ClusterControl,
  ClusterControlRequest,
  ClusterDiagnostics,
  ClusterNode,
  ClusterSettings,
  ClusterStatus,
  CreatedJoinToken,
  JoinTokenInfo,
} from "../../lib/types";

const CLUSTER_DOCS =
  "https://github.com/braedonsaunders/ether/blob/main/docs/install.md#running-a-cluster";

/** How often the page refreshes membership and tokens while it is visible. */
export const CLUSTER_POLL_MS = 10_000;

/** A node is live within 20 s of its last heartbeat; older means the database is unreachable. */
const HEARTBEAT_STALE_MS = 20_000;
/** Clock warning threshold for older servers that only report the offset. */
const SKEW_WARN_NS = 2e9;

type NodeRolePreset = "full" | "transcode" | "delivery" | "source" | "server" | "livetv";
type RoleFilter = "all" | NodeRolePreset;
type StatusFilter = "all" | "online" | "draining" | "offline";

const FULL_SERVER_ROLES = ["server", "source", "transcode", "delivery", "background"];

function isClustered(s: ClusterStatus | null | undefined): boolean {
  return s?.mode === "postgres";
}

/**
 * Whether this server is a cluster node, read once per page; false while
 * loading and when the server doesn't report it (standalone behaviour).
 */
export function useClustered(): boolean {
  const status = useAsync((signal) => api.clusterStatus(signal).catch(() => null), []);
  return isClustered(status.data);
}

function nodeName(n: ClusterNode): string {
  return n.name || t("Unnamed node");
}

function nodeNameById(status: ClusterStatus, id?: string): string {
  if (!id) return t("Unknown");
  const match = status.nodes?.find((n) => n.id === id);
  if (match) return nodeName(match);
  if (status.self?.id === id) return nodeName(status.self);
  return t("Previous node");
}

/** A full-server node has no restricted roles or includes both server and transcode roles. */
export function isFullServerNode(n: ClusterNode): boolean {
  const roles = n.caps?.roles;
  return !roles?.length || (roles.includes("server") && roles.includes("transcode"));
}

function nodeRoleKey(roles?: string[] | null): NodeRolePreset {
  if (!roles?.length) return "full";
  if (roles.includes("server") && roles.includes("transcode")) return "full";
  if (roles.length === 1) {
    const only = roles[0];
    if (
      only === "transcode" ||
      only === "delivery" ||
      only === "source" ||
      only === "server" ||
      only === "livetv"
    ) {
      return only;
    }
  }
  if (roles.includes("server")) return "server";
  if (roles.includes("transcode")) return "transcode";
  if (roles.includes("delivery")) return "delivery";
  if (roles.includes("source")) return "source";
  return "full";
}

function rolePresetToApiRoles(preset: NodeRolePreset): string[] {
  if (preset === "full") return [...FULL_SERVER_ROLES];
  return [preset];
}

function rolePresetLabel(preset: NodeRolePreset): string {
  switch (preset) {
    case "full":
      return t("Full server");
    case "transcode":
      return t("Transcode only");
    case "delivery":
      return t("Delivery only");
    case "source":
      return t("Source only");
    case "server":
      return t("Server only");
    case "livetv":
      return t("Live TV only");
  }
}

function nodeRoleLabel(n: ClusterNode): string {
  const roles = n.caps?.roles;
  if (!roles?.length || isFullServerNode(n)) return t("Full server");
  if (roles.length === 1) return rolePresetLabel(nodeRoleKey(roles));
  return nodeRoles(n).join(" · ");
}

function hasSourceRole(n: ClusterNode): boolean {
  const roles = n.caps?.roles;
  return !roles?.length || roles.includes("source") || roles.includes("server");
}

function upgradeLease(u: ClusterStatus["upgrade"]) {
  const nodeId = u?.lease?.nodeId ?? u?.leaseHolder;
  if (!nodeId) return null;
  return {
    nodeId,
    nodeName: u?.lease?.nodeName ?? u?.leaseHolderName,
    version: u?.lease?.version ?? u?.leaseVersion,
    expiresAt: u?.lease?.expiresAt ?? u?.leaseExpiresAt,
  };
}

function isNodeBehind(status: ClusterStatus, node: ClusterNode): boolean {
  if (status.upgrade?.behindNodes?.includes(node.id)) return true;
  const latest = status.upgrade?.latestVersion;
  return Boolean(latest && node.version && node.version !== latest);
}

function formatVersionLabel(version?: string): string {
  if (!version) return t("Unknown");
  return version.startsWith("v") ? version : `v${version}`;
}

function remoteAssignmentsForNode(
  console: ClusterConsole | null | undefined,
  nodeId: string,
): ClusterConsole["assignments"] {
  return (console?.assignments ?? []).filter(
    (a) => a.encoderNodeId === nodeId && a.sourceNodeId !== nodeId,
  );
}

function remoteTranscodeCount(
  node: ClusterNode,
  cached: boolean,
  console: ClusterConsole | null | undefined,
): number {
  const fromConsole = remoteAssignmentsForNode(console, node.id).length;
  const d = node.caps?.diagnostics;
  const diagFresh = !cached && nodeStatusFresh(node) && !!d && runtimeFresh(d.sampledAt);
  const fromDiag = diagFresh && d?.remoteTranscodes ? d.remoteTranscodes : 0;
  return Math.max(fromConsole, fromDiag);
}

/** Configured roles decide applicability; capability decides encoder availability. */
export function transcodeLabel(n: ClusterNode): string {
  if (n.caps?.roles?.length && !n.caps.roles.includes("transcode")) return t("—");
  if (!n.caps?.transcode) return t("Unavailable");
  if (n.caps.videoTranscoding === "off") return t("Off");
  const hw = n.caps.hwAccel;
  return hw && hw !== "none" ? hw : t("Software");
}

function prettyEncoder(enc?: string): string {
  if (!enc || enc === "none") return "";
  switch (enc.toLowerCase()) {
    case "nvenc":
      return "NVENC";
    case "videotoolbox":
      return "VideoToolbox";
    case "vaapi":
      return "VAAPI";
    case "qsv":
      return "Quick Sync";
    case "amf":
      return "AMF";
    default:
      return enc;
  }
}

function formatGpuPrimary(n: ClusterNode): string {
  if (n.caps?.roles?.length && !n.caps.roles.includes("transcode")) return t("—");
  if (!n.caps?.transcode) return t("Unavailable");
  if (n.caps.videoTranscoding === "off") return t("Off");
  const devices = n.caps.hardwareDevices;
  if (devices?.length) {
    const dev = devices.find((d) => d.available !== false) ?? devices[0]!;
    const enc = prettyEncoder(dev.encoder ?? (dev.device ? dev.name : n.caps.hwAccel));
    const model = dev.device || (dev.encoder ? dev.name : "");
    if (enc && model && model.toLowerCase() !== enc.toLowerCase()) return `${enc} · ${model}`;
    if (model) return model;
    if (enc) return enc;
  }
  const hw = n.caps.hwAccel;
  if (hw && hw !== "none") return prettyEncoder(hw);
  return t("Software");
}

function formatCompactMemory(usedBytes?: number, totalBytes?: number): string | null {
  if (
    usedBytes === undefined ||
    totalBytes === undefined ||
    !Number.isFinite(usedBytes) ||
    !Number.isFinite(totalBytes) ||
    totalBytes <= 0
  ) {
    return null;
  }
  const gib = 1024 ** 3;
  const usedGiB = usedBytes / gib;
  const totalGiB = totalBytes / gib;
  const usedStr = fixed(usedGiB, usedGiB >= 10 ? 0 : 1);
  const totalStr = fixed(totalGiB, totalGiB >= 10 ? 0 : 1);
  return `${usedStr}/${totalStr} GB`;
}

function formatCpuMem(d?: ClusterDiagnostics | null): string | null {
  if (!d) return null;
  const parts: string[] = [];
  if (d.cpuPercent !== undefined && Number.isFinite(d.cpuPercent)) {
    parts.push(t("{percent}% CPU", { percent: Math.round(d.cpuPercent) }));
  }
  const mem = formatCompactMemory(d.memoryUsedBytes, d.memoryTotalBytes);
  if (mem) parts.push(mem);
  return parts.length > 0 ? parts.join(" · ") : null;
}

function compactRelativeTime(s: unknown, now = Date.now()): string {
  const d = s instanceof Date ? s : parseTime(s);
  if (!d) return "—";
  const secs = Math.max(0, Math.round((now - d.getTime()) / 1000));
  if (secs < 5) return t("Just now");
  if (secs < 60) return t("{count}s ago", { count: secs });
  const mins = Math.round(secs / 60);
  if (mins < 60) return t("{count}m ago", { count: mins });
  const hours = Math.round(mins / 60);
  if (hours < 24) return t("{count}h ago", { count: hours });
  const days = Math.round(hours / 24);
  return t("{count}d ago", { count: days });
}

/** Role metadata describes configured work, independently of detected hardware. */
export function nodeRoles(n: ClusterNode): string[] {
  const roles = n.caps?.roles;
  const labels: Record<string, string> = {
    server: t("Server"),
    source: t("Source"),
    transcode: t("Transcoding"),
    delivery: t("Delivery"),
    background: t("Background"),
    livetv: t("Live TV"),
  };
  if (
    !roles?.length ||
    (roles.length === 5 && new Set(roles).size === 5 && roles.every((r) => r in labels))
  )
    return [t("Full server")];
  return roles.map((r) => labels[r] ?? t("Unknown"));
}

export function nodeStatusFresh(n: ClusterNode, now = Date.now()): boolean {
  const seen = parseTime(n.lastSeen);
  return n.live && !!seen && Math.abs(now - seen.getTime()) <= HEARTBEAT_STALE_MS;
}

/** Never attach a local observation to a peer or to a replaced process boot. */
export function nodeRuntime(s: ClusterStatus, n: ClusterNode) {
  const r = s.selfRuntime;
  return r &&
    !!r.nodeId &&
    !!r.boot &&
    r.nodeId === s.self.id &&
    r.boot === s.self.incarnation &&
    r.nodeId === n.id &&
    r.boot === n.incarnation
    ? r
    : undefined;
}

// Two polling intervals, independent of membership and retained metric clocks.
export function runtimeFresh(at: string, now = Date.now()): boolean {
  const sampled = parseTime(at)?.getTime();
  return sampled !== undefined && sampled <= now && now - sampled <= 2 * CLUSTER_POLL_MS;
}

function translateClusterWarning(w: string): string {
  const m = /^nodes reach providers from different public addresses \(([^)]*)\)/.exec(w);
  if (m) {
    return t(
      "These computers reach indexers and debrid from different public addresses ({detail}). One debrid account can be limited when it is used from more than one address.",
      { detail: m[1] ?? "" },
    );
  }
  return w.charAt(0).toUpperCase() + w.slice(1);
}

/** Server warnings plus conditions this node's own health reports. */
export function clusterWarnings(s: ClusterStatus, now: Date = new Date()): string[] {
  // Server warnings are log-style sentences; capitalise them for the banner.
  const out = (s.warnings ?? []).map(translateClusterWarning);
  if (s.error)
    out.push(t("Couldn't read the cluster's nodes from the database: {error}", { error: s.error }));
  const h = s.health;
  if (h) {
    const beat = parseTime(h.lastHeartbeat);
    if (!beat || now.getTime() - beat.getTime() > HEARTBEAT_STALE_MS)
      out.push(
        beat
          ? t(
              "This node hasn't reached the database since {when}. Streams keep playing, but other nodes may treat it as offline.",
              { when: relativeTime(beat, now) },
            )
          : t("This node hasn't reached the database yet."),
      );
    else if (!h.busConnected)
      out.push(
        t(
          "This node's event connection to the database is down, so changes made on other nodes may reach it late.",
        ),
      );
    if (!h.clock && Math.abs(h.clockSkewNs ?? 0) > SKEW_WARN_NS)
      out.push(
        tn(
          Math.round(Math.abs(h.clockSkewNs) / 1e9),
          "This node's clock is {count} second off the database server's. Sync the clock (NTP) on every node.",
          "This node's clock is {count} seconds off the database server's. Sync the clock (NTP) on every node.",
        ),
      );
  }
  return out;
}

type TokenState = "used" | "expired" | "unused";

export function tokenState(token: JoinTokenInfo, now: Date = new Date()): TokenState {
  if (parseTime(token.usedAt)) return "used";
  const exp = parseTime(token.expiresAt);
  if (exp && exp.getTime() <= now.getTime()) return "expired";
  return "unused";
}

/** Live nodes first, the leader first among them, then by name. */
function sortNodes(nodes: ClusterNode[]): ClusterNode[] {
  return [...nodes].sort(
    (a, b) =>
      Number(b.live) - Number(a.live) ||
      Number(b.leader) - Number(a.leader) ||
      nodeName(a).localeCompare(nodeName(b)),
  );
}

function copyToken(text: string) {
  void copyText(text);
}

/**
 * Server › Cluster: on a standalone server, what clustering is and how to
 * start; on a cluster node, the nodes, their health and the join tokens.
 */
export function ClusterOverview() {
  const status = useAsync((signal) => api.clusterStatus(signal), []);
  const clustered = isClustered(status.data);
  const [params, setParams] = useSearchParams();
  const tab = ["nodes", "recovery", "tokens"].includes(params.get("tab") ?? "")
    ? params.get("tab")!
    : "overview";
  const setTab = (next: string) =>
    setParams((previous) => {
      const nextParams = new URLSearchParams(previous);
      nextParams.set("tab", next);
      nextParams.delete("node");
      nextParams.delete("area");
      return nextParams;
    });
  const [, tick] = useState(0);
  useInterval(() => tick((n) => n + 1), 1000);
  const [addingNode, setAddingNode] = useState(false);
  const [updatesOpen, setUpdatesOpen] = useState(false);
  const [rollingBusy, setRollingBusy] = useState(false);
  const setup = useAsync((signal) => api.clusterSetupStatus(signal), []);
  const reloadStatus = status.reload;
  const reloadSetup = setup.reload;
  const refreshSetup = useCallback(() => {
    void reloadStatus();
    void reloadSetup();
  }, [reloadStatus, reloadSetup]);
  const settings = useAsync(
    async (signal) => (clustered ? api.clusterSettings(signal) : null),
    [clustered],
  );
  const clusterConsole = useAsync(
    async (signal) => (clustered ? api.clusterConsole(signal).catch(() => null) : null),
    [clustered],
  );
  useInterval(() => {
    void status.reload();
    if (clustered) {
      void settings.reload();
      void clusterConsole.reload();
    } else void setup.reload();
  }, CLUSTER_POLL_MS);

  if (status.error && !status.data)
    return <ErrorPanel error={status.error} onRetry={() => void status.reload()} />;
  const s = status.data;
  if (!s) return <LoadingRows rows={3} />;
  if (!clustered)
    return (
      <DomainPage
        title={t("Cluster")}
        base="/cluster"
        actions={
          <Button asChild variant="outline" size="sm">
            <a href={CLUSTER_DOCS} target="_blank" rel="noreferrer">
              {t("Read the cluster guide")}
            </a>
          </Button>
        }
      >
        <Standalone
          status={s}
          available={setup.data?.available ?? false}
          canPromote={setup.data?.canPromote ?? false}
          backingUp={setup.data?.state === "backing_up"}
          onAdd={setAddingNode}
          message={setup.data?.state === "failed" ? setup.data.message : undefined}
          messageParams={setup.data?.params}
          onComplete={refreshSetup}
        />
      </DomainPage>
    );

  const cached = !!status.error || !!s.error;
  const liveNodes = (s.nodes ?? []).filter((n) => n.live && !!n.incarnation);
  const canStartRollingUpdate =
    !cached &&
    !s.deploymentManaged &&
    s.selfUpdateSupported !== false &&
    liveNodes.length > 0 &&
    !rollingBusy;

  const startRollingUpdate = async () => {
    const behind = liveNodes.filter((n) => isNodeBehind(s, n));
    const targets = behind.length > 0 ? behind : liveNodes;
    const ok = await confirmDialog({
      title: t("Start rolling update?"),
      message: t(
        "Each online node will check for updates and restart one at a time while keeping active streams playing.",
      ),
      confirmLabel: t("Start rolling update"),
    });
    if (!ok) return;
    setRollingBusy(true);
    let triggered = 0;
    try {
      for (const node of targets) {
        if (!node.incarnation) continue;
        try {
          const ctrl = await api.clusterControl(node.id, node.incarnation);
          const supported = ctrl.capabilities.some(
            (cap) => cap.key === "triggerUpdate" && cap.scope === "node" && cap.supported,
          );
          if (!supported) continue;
          await api.updateClusterControl(node.id, {
            requestId: uuid(),
            boot: node.incarnation,
            expectedVersion: ctrl.requestedVersion,
            patch: { triggerUpdate: true },
          });
          triggered++;
        } catch {
          /* continue to remaining nodes */
        }
      }
      if (triggered > 0) {
        toast.success(
          tn(
            triggered,
            "Update check started on {count} node",
            "Update check started on {count} nodes",
          ),
        );
        void status.reload();
      } else {
        toast.error(t("No nodes can start an update right now"));
      }
    } finally {
      setRollingBusy(false);
    }
  };

  const headerMenuItems: ContextMenuEntry[] = [
    {
      key: "rolling-settings",
      label: t("Rolling update settings"),
      onSelect: () => setUpdatesOpen(true),
    },
    ...(s.deploymentManaged || s.selfUpdateSupported === false
      ? []
      : [
          {
            key: "start-rolling-update",
            label: t("Start rolling update"),
            disabled: !canStartRollingUpdate,
            onSelect: () => void startRollingUpdate(),
          },
        ]),
  ];

  return (
    <Workspace
      title={t("Cluster")}
      actions={
        <div className="flex items-center gap-2">
          <Button size="sm" onClick={() => setAddingNode(true)}>
            <Plus size={14} /> {t("Add node")}
          </Button>
          <ActionMenu variant="outline" label={t("Cluster actions")} items={headerMenuItems} />
        </div>
      }
      tabs={{
        ariaLabel: t("Cluster"),
        active: tab,
        onSelect: (key) => setTab(key as typeof tab),
        tabs: [
          { key: "overview", label: t("Overview") },
          { key: "nodes", label: t("Nodes") },
          { key: "recovery", label: t("Recovery history") },
          { key: "tokens", label: t("Join tokens") },
        ],
      }}
    >
      <div
        className={cn(
          pageGutters,
          "flex min-h-0 flex-1 flex-col gap-4 py-4 sm:py-6 lg:overflow-hidden",
        )}
      >
        {tab === "overview" ? (
          <FleetOverview
            status={s}
            cached={cached}
            console={clusterConsole.data}
            onChanged={() => void status.reload()}
          />
        ) : tab === "recovery" ? (
          <ClusterRecovery status={s} />
        ) : (
          <div className="app-scroll min-w-0 space-y-4 lg:min-h-0 lg:flex-1 lg:overflow-x-hidden lg:overflow-y-auto lg:[scrollbar-gutter:stable]">
            {tab === "nodes" ? (
              <Nodes
                status={s}
                cached={cached}
                console={clusterConsole.data}
                onChanged={() => void status.reload()}
              />
            ) : (
              <JoinTokens settings={settings} />
            )}
          </div>
        )}
        {addingNode ? (
          <JoinTokenDrawer
            onClose={() => setAddingNode(false)}
            onCreated={() => void settings.reload()}
          />
        ) : null}
        {updatesOpen ? <RollingUpdatesDrawer onClose={() => setUpdatesOpen(false)} /> : null}
      </div>
    </Workspace>
  );
}

function RollingUpdatesDrawer({ onClose }: { onClose: () => void }) {
  const [footer, setFooter] = useState<HTMLDivElement | null>(null);
  return (
    <Drawer
      open
      onClose={onClose}
      title={t("Rolling update settings")}
      footer={<div ref={setFooter} className="w-full" />}
    >
      <SaveBarHost drawerFooter={{ target: footer, onClose }}>
        <div className="space-y-5">
          <ConfigSection
            plain
            configKey="updates"
            endpoint="updates"
            groups={CLUSTER_UPDATES}
            label={t("Rolling updates")}
          />
          <div className="border-t border-border pt-5">
            <ConfigSection
              plain
              configKey="database"
              endpoint="database"
              groups={CLUSTER_DATABASE_UPDATES}
              label={t("Database migrations")}
            />
          </div>
        </div>
      </SaveBarHost>
    </Drawer>
  );
}

function clockReason(reason?: string): boolean {
  return reason === "clock_skew" || reason?.startsWith("clock_check_") === true;
}

function clockHealthSummary(n: ClusterNode, diagnostics: ClusterDiagnostics): string {
  const reason = diagnostics.readinessReason ?? "";
  const clock = diagnostics.clock;
  const estimate = clock && !clock.sampleUnavailable && parseTime(clock.sampledAt);
  const offset = clock?.clockSkewNs ?? 0;
  const seconds = formatNumber(Math.abs(offset) / 1e9, 3);
  const measured =
    estimate && offset > 0
      ? t("Clock is about {seconds} s ahead of the database.", { seconds })
      : estimate && offset < 0
        ? t("Clock is about {seconds} s behind the database.", { seconds })
        : "";
  const sync =
    reason === "clock_skew" && clock
      ? [
          t("Turn on automatic time sync on {node}.", { node: nodeName(n) }),
          diagnostics.os === "windows"
            ? t("Windows: Settings → Time & language → Date & time → Sync now.")
            : diagnostics.os === "linux"
              ? t("Linux: enable systemd-timesyncd or chrony.")
              : "",
        ]
          .join(" ")
          .trim()
      : "";
  const impact =
    clock?.boundKnown || (clock?.boundNs ?? 0) > 0
      ? t(
          "This node pauses new shared playback work, stream hand-offs, and renewals. Shared streams can stop when their time runs out.",
        )
      : "";
  return [
    reason === "clock_skew" && measured ? "" : readinessReason(reason),
    measured,
    sync,
    impact,
  ]
    .filter(Boolean)
    .join(" ");
}

// Clock diagnostics travel with the database-stamped heartbeat. A node clock
// that is ahead can put its own diagnostic timestamp in the browser's future.
function clockDiagnosticFresh(d: ClusterDiagnostics | undefined): boolean {
  return d?.clock?.sampleUnavailable !== undefined && clockReason(d.readinessReason);
}

/** Mock observations are opt-in at the mock-build boundary, never peer runtime evidence. */
export function clusterNodeHealth(
  s: ClusterStatus,
  n: ClusterNode,
  cached: boolean,
  mockHealth?: NonNullable<ClusterStatus["mockConsole"]>["health"],
) {
  if (cached) return "unknown";
  const observation = mockHealth?.[n.id];
  if (
    observation?.nodeId === n.id &&
    !!n.incarnation &&
    observation.boot === n.incarnation &&
    runtimeFresh(observation.sampledAt)
  )
    return observation.level;
  const diagnostic = n.caps?.diagnostics;
  if (
    diagnostic &&
    nodeStatusFresh(n) &&
    (clockDiagnosticFresh(diagnostic) || runtimeFresh(diagnostic.sampledAt))
  )
    return !diagnostic.readyExisting
      ? "error"
      : diagnostic.readinessReason
        ? "warn"
        : diagnostic.inactive
          ? "off"
          : "ok";
  const runtime = nodeRuntime(s, n);
  return runtime && runtimeFresh(runtime.runtimeSampledAt)
    ? runtime.readyExisting
      ? "ok"
      : "error"
    : "unknown";
}

/** Where a node's problem is fixed: a section of its Manage drawer. */
export type NodeArea = "status" | "settings" | "roles";

const NODE_AREAS: NodeArea[] = ["status", "settings", "roles"];

/** Opens the node's Manage drawer on the Nodes tab, scrolled to the area. */
export function nodeHref(n: ClusterNode, area: NodeArea = "status"): string {
  return `/cluster?${new URLSearchParams({ tab: "nodes", node: n.id, area })}`;
}

const IDENTITY_REASONS = [
  "invalid_roles",
  "cluster_mismatch",
  "boot_mismatch",
  "mounted_identity_changed",
];

/**
 * One Health panel row per node. An offline node is a failure, not an
 * unknown: the database says it stopped checking in.
 */
export function nodeHealthItem(
  n: ClusterNode,
  cached: boolean,
  level: ReturnType<typeof clusterNodeHealth>,
  now = Date.now(),
  status?: ClusterStatus,
): HealthItem {
  const base = { id: "remote" as const, key: `node:${n.id}`, label: nodeName(n), details: [] };
  if (cached) return { ...base, level: "unknown", summary: t("Stale status"), href: nodeHref(n) };
  if (!nodeStatusFresh(n, now)) {
    const seen = parseTime(n.lastSeen);
    return {
      ...base,
      level: "error",
      statusLabel: t("Offline"),
      summary: seen ? t("Last seen {when}", { when: relativeTime(seen, new Date(now)) }) : "",
      href: nodeHref(n, "status"),
    };
  }
  const diagnostics = n.caps?.diagnostics;
  const reason = diagnostics?.readinessReason;
  const selfRt = status ? nodeRuntime(status, n) : undefined;
  const selfFresh = !cached && !!selfRt && runtimeFresh(selfRt.runtimeSampledAt, now);
  const diagFresh =
    !cached && !!n.caps?.diagnostics && runtimeFresh(n.caps.diagnostics.sampledAt, now);
  const clockSummary =
    diagnostics && clockReason(reason) && (diagFresh || clockDiagnosticFresh(diagnostics))
      ? clockHealthSummary(n, diagnostics)
      : "";
  if (level === "error")
    return {
      ...base,
      level: "error",
      summary: clockSummary || (reason ? readinessReason(reason) : t("Runtime unavailable")),
      href: nodeHref(n, reason && IDENTITY_REASONS.includes(reason) ? "roles" : "status"),
    };
  if (n.draining || (selfFresh && selfRt.draining) || (diagFresh && n.caps?.diagnostics?.draining))
    return {
      ...base,
      level: "warn",
      summary: [t("Not taking new streams"), clockSummary].filter(Boolean).join(" "),
      href: nodeHref(n, "settings"),
    };
  if (reason && level === "warn")
    return {
      ...base,
      level,
      summary: clockSummary || readinessReason(reason),
      href: nodeHref(n, IDENTITY_REASONS.includes(reason) ? "roles" : "status"),
    };
  // Idle on purpose: ready, and not something to fix.
  if (level === "off")
    return {
      ...base,
      level,
      statusLabel: t("Idle"),
      summary: inactiveReason(diagnostics?.inactiveReason),
      href: nodeHref(n, "status"),
    };
  return {
    ...base,
    level,
    summary: level === "ok" ? t("Healthy") : t("Playback readiness is not reported."),
    href: nodeHref(n, "status"),
  };
}

function liveTVPlacementBadge(p: ClusterLiveTV): {
  label: string;
  variant?: "warning" | "destructive";
} {
  switch (p.state) {
    case "dedicated":
    case "serverNodes":
      return { label: t("Online") };
    case "failover":
      return { label: t("Running on another server"), variant: "warning" };
    case "handingOver":
      return { label: t("Draining"), variant: "warning" };
    case "returning":
      return { label: t("Moving back"), variant: "warning" };
    case "waiting":
      return { label: t("Waiting"), variant: "warning" };
    default:
      return { label: t("Unavailable"), variant: "destructive" };
  }
}

/** One plain sentence or two: what happened to the chosen node, and where Live TV runs. */
function liveTVPlacementText(status: ClusterStatus, p: ClusterLiveTV, serving: string): string {
  const node = p.nodeId ? nodeNameById(status, p.nodeId) : "";
  const waiting = (p.waiting ?? []).map((id) => nodeNameById(status, id)).join(", ");
  let problem = "";
  switch (p.reason) {
    case "offline":
      problem = t("{node} is offline.", { node });
      break;
    case "draining":
      problem = t("{node} is not taking new streams.", { node });
      break;
    case "notReady":
      problem = t("{node} is not ready.", { node });
      break;
    case "missing":
      problem = t("{node} is no longer in the cluster.", { node });
      break;
  }
  switch (p.state) {
    case "failover":
      return [
        problem,
        t("Live TV runs on {servers} until {node} is back.", { servers: serving, node }),
      ]
        .filter(Boolean)
        .join(" ");
    case "handingOver":
      return t(
        "{node} is not taking new streams. It finishes its current streams and recordings, then another server takes over Live TV.",
        { node },
      );
    case "returning":
      return t("{node} is back. Live TV is moving back to it.", { node });
    case "waiting":
      return [
        problem,
        p.nodeId
          ? t("{servers} is ready to run Live TV and is waiting for {node} to let go of it.", {
              servers: waiting,
              node,
            })
          : t(
              "{servers} is ready to run Live TV and is waiting for another server to let go of it.",
              {
                servers: waiting,
              },
            ),
      ]
        .filter(Boolean)
        .join(" ");
    case "unavailable":
      return [
        problem,
        p.reason === "noServer" || !p.reason
          ? t("No server can run Live TV right now.")
          : t("No other server can run Live TV right now."),
      ]
        .filter(Boolean)
        .join(" ");
    default:
      return "";
  }
}

function LiveTVPlacement({
  status,
  cached,
  onChanged,
}: {
  status: ClusterStatus;
  cached: boolean;
  onChanged: () => void;
}) {
  const placement = status.liveTV;
  const [draft, setDraft] = useState<string>();
  const [saving, setSaving] = useState(false);
  if (!placement) return null;
  const workers = (status.nodes ?? []).filter((node) => node.caps.roles?.includes("livetv"));
  if (!placement.nodeId && workers.length === 0) return null;
  const selected = draft ?? placement.nodeId;
  const current = workers.find((node) => node.id === placement.nodeId);
  const known = !cached && placement.state !== "unknown";
  // Server-node placement only needs explaining when something is wrong.
  const showPlacement =
    known && (!!placement.nodeId || !["serverNodes", "dedicated"].includes(placement.state));
  const serving = (placement.servedBy ?? []).map((id) => nodeNameById(status, id)).join(", ");
  const badge = liveTVPlacementBadge(placement);
  const explanation = liveTVPlacementText(status, placement, serving);
  const save = async () => {
    setSaving(true);
    try {
      await api.setClusterLiveTVNode(selected);
      setDraft(undefined);
      onChanged();
    } catch {
      toast.error(t("Could not save changes"));
    } finally {
      setSaving(false);
    }
  };
  return (
    <Section title={t("Live TV")}>
      <div className="flex flex-wrap items-end gap-3">
        <div className="w-full sm:max-w-72">
          <Field label={t("Node")} htmlFor="cluster-live-tv-node">
            <Select
              id="cluster-live-tv-node"
              aria-label={t("Node")}
              value={selected}
              disabled={saving || cached}
              onChange={(event) => setDraft(event.target.value)}
            >
              <option value="">{t("Server nodes")}</option>
              {placement.nodeId && !current && (
                <option value={placement.nodeId} disabled>
                  {nodeNameById(status, placement.nodeId)}
                </option>
              )}
              {workers.map((node) => (
                <option key={node.id} value={node.id} disabled={!node.live || node.draining}>
                  {nodeName(node)}
                </option>
              ))}
            </Select>
          </Field>
        </div>
        <Button
          size="sm"
          disabled={saving || cached || selected === placement.nodeId}
          onClick={() => void save()}
        >
          {t("Save")}
        </Button>
      </div>
      {showPlacement && (
        <dl className="mt-4 flex flex-wrap items-center gap-5 text-sm">
          <div>
            <dt className="sr-only">{t("Status")}</dt>
            <dd>
              <Badge variant={badge.variant}>{badge.label}</Badge>
            </dd>
          </div>
          {serving && (
            <div>
              <dt className="text-muted">{t("Running on")}</dt>
              <dd>{serving}</dd>
            </div>
          )}
          {serving && (
            <>
              <div>
                <dt className="text-muted">{t("Active streams")}</dt>
                <dd>{placement.sessions.toLocaleString()}</dd>
              </div>
              <div>
                <dt className="text-muted">{t("Recordings")}</dt>
                <dd>{placement.recordings.toLocaleString()}</dd>
              </div>
            </>
          )}
          {placement.nodeId && placement.heartbeatAgeMs !== undefined && (
            <div>
              <dt className="text-muted">{t("Last seen")}</dt>
              <dd>{relativeTime(new Date(Date.now() - placement.heartbeatAgeMs))}</dd>
            </div>
          )}
        </dl>
      )}
      {showPlacement && explanation && <p className="mt-3 text-sm text-muted">{explanation}</p>}
    </Section>
  );
}

function FleetOverview({
  status: s,
  cached,
  console,
  onChanged,
}: {
  status: ClusterStatus;
  cached: boolean;
  console?: ClusterConsole | null;
  onChanged: () => void;
}) {
  const nodes = sortNodes(s.nodes ?? []);
  const fresh = !cached && runtimeFresh(s.health?.lastHeartbeat ?? "");
  const preview = import.meta.env.MODE === "mock" ? s.mockConsole : undefined;
  const healthOf = (n: ClusterNode) => clusterNodeHealth(s, n, cached, preview?.health);
  const lease = upgradeLease(s.upgrade);
  const leaseNode = lease ? nodes.find((n) => n.id === lease.nodeId) : undefined;
  const leaseHolderLabel = lease
    ? lease.nodeName || (leaseNode ? nodeName(leaseNode) : nodeNameById(s, lease.nodeId))
    : "";

  const liveNodes = nodes.filter((n) => !cached && nodeStatusFresh(n));
  const offlineCount = Math.max(0, nodes.length - liveNodes.length);
  const leaderNode = !cached ? nodes.find((n) => n.id === s.leader || n.leader) : undefined;

  const totalStreams = liveNodes.reduce(
    (sum, n) => sum + (Number.isFinite(n.load) ? n.load : 0),
    0,
  );
  const totalTranscodes = liveNodes.reduce((sum, n) => {
    const d = n.caps?.diagnostics;
    return sum + (d && runtimeFresh(d.sampledAt) && d.transcodes ? d.transcodes : 0);
  }, 0);
  const totalRemote = liveNodes.reduce(
    (sum, n) => sum + remoteTranscodeCount(n, cached, console),
    0,
  );

  const latestVersion = s.upgrade?.latestVersion || s.self?.version || "";
  const behindLiveNodes = liveNodes.filter((n) => isNodeBehind(s, n));
  const behindNodes = nodes.filter((n) => isNodeBehind(s, n));
  const skewed = Boolean(s.upgrade?.skewed || behindNodes.length > 0);
  const firstBehindNode = behindLiveNodes[0] ?? behindNodes[0];

  const items: HealthItem[] = [
    {
      id: "database",
      label: t("Database"),
      level: cached ? "error" : fresh ? "ok" : "unknown",
      summary: "PostgreSQL",
      details: [],
      href: "/cluster",
    },
    {
      id: "remote",
      key: "bus",
      label: t("Event bus"),
      level: !fresh
        ? "unknown"
        : s.health?.busConnected === true
          ? "ok"
          : s.health?.busConnected === false
            ? "error"
            : "unknown",
      summary: t("This node"),
      details: [],
      href: "/cluster",
    },
    ...(lease
      ? [
          {
            id: "remote" as const,
            key: "upgrade-lease",
            label: t("Rolling update"),
            level: "warn" as const,
            summary: lease.version
              ? t("Updating {node} to {version}", {
                  node: leaseHolderLabel,
                  version: formatVersionLabel(lease.version),
                })
              : t("Updating {node}", { node: leaseHolderLabel }),
            details: [],
            href: leaseNode ? nodeHref(leaseNode, "status") : "/cluster?tab=nodes",
          },
        ]
      : []),
    ...(s.upgrade?.schemaAhead
      ? [
          {
            id: "database" as const,
            key: "schema-ahead",
            label: t("Database migrations"),
            level: "warn" as const,
            summary: t("Database schema is newer than this node. Update this node to match."),
            details: [],
            href: s.self ? nodeHref(s.self, "status") : "/cluster?tab=nodes",
          },
        ]
      : []),
    ...behindLiveNodes.map((n): HealthItem => ({
      id: "remote",
      key: `behind:${n.id}`,
      label: nodeName(n),
      level: "warn",
      summary: latestVersion
        ? t("Running {version} (latest {latest})", {
            version: formatVersionLabel(n.version),
            latest: formatVersionLabel(latestVersion),
          })
        : t("Behind latest cluster release"),
      details: [],
      href: nodeHref(n, "status"),
    })),
    ...nodes.map((n) => nodeHealthItem(n, cached, healthOf(n), Date.now(), s)),
    ...clusterWarnings(s).map((summary, i): HealthItem => ({
      id: "storage",
      key: `warning:${i}`,
      label: t("Needs attention"),
      level: "warn",
      summary,
      details: [],
      href: "/cluster",
    })),
  ];

  const attentionCount = items.filter((i) => i.level === "error" || i.level === "warn").length;
  const hasError = items.some((i) => i.level === "error");

  return (
    <div className="app-scroll min-w-0 space-y-4 lg:min-h-0 lg:flex-1 lg:overflow-x-hidden lg:overflow-y-auto lg:[scrollbar-gutter:stable]">
      <KpiRow>
        <Kpi
          wrap
          label={t("Nodes")}
          value={`${liveNodes.length} / ${nodes.length}`}
          tone={offlineCount > 0 ? "warning" : "primary"}
          icon={<Server size={18} />}
          detail={
            <span className="flex flex-wrap items-center gap-x-1.5">
              {leaderNode ? (
                <span>
                  {t("Leader")}:{" "}
                  <Link
                    to={nodeHref(leaderNode, "status")}
                    className="font-medium text-fg underline-offset-2 hover:underline"
                  >
                    {nodeName(leaderNode)}
                  </Link>
                </span>
              ) : (
                <span>{t("No leader elected")}</span>
              )}
              {offlineCount > 0 ? (
                <span>· {tn(offlineCount, "{count} offline", "{count} offline")}</span>
              ) : null}
            </span>
          }
        />
        <Kpi
          wrap
          label={t("Active streams")}
          value={!cached ? totalStreams.toLocaleString() : t("Unknown")}
          tone="info"
          icon={<Activity size={18} />}
          detail={
            totalTranscodes > 0 && totalRemote > 0
              ? t("{transcodes} transcoding · {remote} remote", {
                  transcodes: totalTranscodes,
                  remote: totalRemote,
                })
              : totalTranscodes > 0
                ? tn(totalTranscodes, "{count} transcoding", "{count} transcoding")
                : totalStreams > 0
                  ? t("Direct play")
                  : t("No active streams")
          }
        />
        <Kpi
          wrap
          label={t("Release")}
          value={latestVersion ? formatVersionLabel(latestVersion) : t("Unknown")}
          tone={skewed || s.upgrade?.schemaAhead ? "warning" : "success"}
          icon={<ArrowUpCircle size={18} />}
          detail={
            lease ? (
              <span>
                {t("Updating")}:{" "}
                <Link
                  to={leaseNode ? nodeHref(leaseNode, "status") : "/cluster?tab=nodes"}
                  className="font-medium text-fg underline-offset-2 hover:underline"
                >
                  {leaseHolderLabel}
                </Link>
              </span>
            ) : behindNodes.length > 0 && firstBehindNode ? (
              <Link
                to={nodeHref(firstBehindNode, "status")}
                className="font-medium text-fg underline-offset-2 hover:underline"
              >
                {tn(behindNodes.length, "{count} node behind", "{count} nodes behind")}
              </Link>
            ) : s.upgrade?.schemaAhead ? (
              t("Schema ahead")
            ) : skewed ? (
              t("Mixed versions")
            ) : (
              t("All up to date")
            )
          }
        />
        <Kpi
          wrap
          label={t("Cluster health")}
          value={
            attentionCount === 0
              ? t("Healthy")
              : tn(attentionCount, "{count} needs attention", "{count} need attention")
          }
          tone={hasError ? "danger" : attentionCount > 0 ? "warning" : "success"}
          icon={<HeartPulse size={18} />}
          detail={
            cached
              ? t("Database unreachable")
              : s.health?.busConnected === false
                ? t("Event bus disconnected")
                : t("PostgreSQL · Event bus active")
          }
        />
      </KpiRow>
      {s.liveTV && <LiveTVPlacement status={s} cached={cached} onChanged={onChanged} />}
      <div className="[&_.text-fg-subtle]:text-fg-muted">
        <HealthPanel loading={false} items={items} />
      </div>
    </div>
  );
}

function Standalone({
  status,
  available,
  canPromote,
  backingUp,
  onAdd,
  message,
  messageParams,
  onComplete,
}: {
  status: ClusterStatus;
  available: boolean;
  canPromote: boolean;
  backingUp: boolean;
  onAdd: (active: boolean) => void;
  message?: string;
  messageParams?: Record<string, string>;
  onComplete: () => void;
}) {
  const postgres = status.engine === "postgres";
  const [open, setOpen] = useState(false);
  const [waiting, setWaiting] = useState(false);
  const [error, setError] = useState("");
  useInterval(
    () => {
      void databaseApi.status().then(
        ({ move }) => {
          if (move.kind !== "promote") return;
          if (move.state === "complete") {
            setWaiting(false);
            setOpen(false);
            onComplete();
          } else if (move.state === "failed") {
            setWaiting(false);
            onAdd(false);
            setError(move.message ?? "");
          }
        },
        () => undefined,
      );
    },
    waiting ? 1200 : null,
  );

  const promote = async () => {
    setWaiting(true);
    setError("");
    onAdd(true);
    try {
      await databaseApi.promote();
    } catch (err) {
      if (err instanceof ApiError && (err.status === 0 || err.status === 503)) return;
      setError(errorMessage(err));
      setWaiting(false);
      onAdd(false);
    }
  };

  return (
    <>
      {backingUp ? (
        <Alert role="status">
          <AlertDescription>{t("Creating a backup of this server…")}</AlertDescription>
        </Alert>
      ) : null}
      {message ? (
        <Alert variant="destructive" role="alert">
          <AlertTitle>{t("Cluster setup needs attention")}</AlertTitle>
          <AlertDescription>{translateSetupMessage(message, messageParams)}</AlertDescription>
        </Alert>
      ) : null}
      <SettingsSection title={t("This server")}>
        <SettingsRow
          title={t("Role")}
          control={
            <Badge variant="secondary">
              {postgres ? t("Standalone (PostgreSQL)") : t("Standalone (SQLite)")}
            </Badge>
          }
        />
        {status.self?.version ? (
          <SettingsRow title={t("Version")} description={status.self.version} />
        ) : null}
      </SettingsSection>
      <ClusterSetup
        available={available}
        backingUp={backingUp}
        onComplete={onComplete}
        existingDatabase={
          postgres
            ? {
                canPromote,
                onAdd: () => {
                  setError("");
                  setOpen(true);
                },
              }
            : undefined
        }
      />
      {open && (
        <Drawer
          open
          onClose={() => setOpen(false)}
          title={t("Add another machine")}
          footer={
            !waiting && <Button onClick={() => void promote()}>{t("Enable clustering")}</Button>
          }
        >
          <div className="space-y-4">
            {error && (
              <Alert variant="destructive" role="alert">
                <AlertDescription>{t(error)}</AlertDescription>
              </Alert>
            )}
            <p className="text-sm text-fg-muted">
              {waiting
                ? t("Waiting for Ether to reconnect…")
                : t(
                    "Ether will back up this server and restart. Then you can create a join token for the other machine.",
                  )}
            </p>
          </div>
        </Drawer>
      )}
    </>
  );
}

export function managerURL(n: ClusterNode): string | null {
  for (const addr of n.addrs ?? []) {
    try {
      const u = new URL(addr);
      if ((u.protocol === "http:" || u.protocol === "https:") && !u.username && !u.password)
        return new URL("/ether/cluster", u).href;
    } catch {
      /* skip malformed connections */
    }
  }
  return null;
}

function NodeStatusBadge({
  status,
  node,
  cached,
}: {
  status: ClusterStatus;
  node: ClusterNode;
  cached: boolean;
}) {
  const lease = upgradeLease(status.upgrade);
  if (cached) return <LevelBadge level="unknown" label={t("Stale status")} />;
  if (!node.live || !nodeStatusFresh(node)) return <LevelBadge level="off" label={t("Offline")} />;
  if (lease?.nodeId === node.id) return <LevelBadge level="warn" label={t("Updating")} />;
  const d = node.caps?.diagnostics;
  const dFresh = !!d && runtimeFresh(d.sampledAt);
  const self = nodeRuntime(status, node);
  const selfFresh = !!self && runtimeFresh(self.runtimeSampledAt);
  if (node.draining || (selfFresh && self.draining) || (dFresh && d.draining)) {
    return <LevelBadge level="warn" label={t("Draining")} />;
  }
  const level = clusterNodeHealth(status, node, cached);
  if (level === "error") return <LevelBadge level="error" label={t("Problem")} />;
  if (level === "warn") return <LevelBadge level="warn" label={t("Needs attention")} />;
  if (level === "off") return <LevelBadge level="off" label={t("Idle")} />;
  return <LevelBadge level="ok" label={t("Online")} />;
}

function Nodes({
  status,
  console,
  onChanged,
  cached,
}: {
  status: ClusterStatus;
  cached: boolean;
  console?: ClusterConsole | null;
  onChanged: () => void;
}) {
  const [params, setParams] = useSearchParams();
  const [query, setQuery] = useState("");
  const [roleFilter, setRoleFilter] = useState<RoleFilter>("all");
  const [statusFilter, setStatusFilter] = useState<StatusFilter>("all");
  const now = Date.now();
  const nodes = sortNodes(status.nodes ?? []);

  // A Health panel link (?node=…&area=…) opens that node's drawer at the problem.
  const linked = nodes.find((n) => n.id === params.get("node")) ?? null;
  const area = NODE_AREAS.find((a) => a === params.get("area"));
  const [picked, setPicked] = useState<ClusterNode | null>(null);
  const manage = picked ?? linked;
  const setManage = (n: ClusterNode | null) => {
    setPicked(n);
    if (!n && params.has("node")) {
      const next = new URLSearchParams(params);
      next.delete("node");
      next.delete("area");
      setParams(next, { replace: true });
    }
  };
  const nodeLink = (node: ClusterNode) => {
    const next = new URLSearchParams(params);
    next.set("tab", "nodes");
    next.set("node", node.id);
    next.delete("area");
    return `?${next}`;
  };

  const roleOptions: ToolbarOption<RoleFilter>[] = [
    { value: "all", label: t("All roles") },
    { value: "full", label: t("Full server") },
    { value: "transcode", label: t("Transcode only") },
    { value: "delivery", label: t("Delivery only") },
    { value: "source", label: t("Source only") },
    { value: "server", label: t("Server only") },
    { value: "livetv", label: t("Live TV only") },
  ];

  const statusOptions: ToolbarOption<StatusFilter>[] = [
    { value: "all", label: t("All states") },
    { value: "online", label: t("Online") },
    { value: "draining", label: t("Draining") },
    { value: "offline", label: t("Offline") },
  ];

  const needle = query.trim().toLowerCase();
  const filtered = nodes.filter((n) => {
    if (roleFilter !== "all" && nodeRoleKey(n.caps?.roles) !== roleFilter) return false;
    const live = !cached && nodeStatusFresh(n, now);
    const selfRt = nodeRuntime(status, n);
    const selfFresh = !cached && !!selfRt && runtimeFresh(selfRt.runtimeSampledAt, now);
    const diagFresh =
      live && !!n.caps?.diagnostics && runtimeFresh(n.caps.diagnostics.sampledAt, now);
    const draining = Boolean(
      n.draining || (selfFresh && selfRt.draining) || (diagFresh && n.caps?.diagnostics?.draining),
    );
    if (statusFilter === "offline" && live) return false;
    if (statusFilter === "draining" && (!live || !draining)) return false;
    if (statusFilter === "online" && (!live || draining)) return false;
    if (!needle) return true;
    const haystack = [
      nodeName(n),
      n.version,
      n.caps?.egressIp,
      nodeRoleLabel(n),
      formatGpuPrimary(n),
    ]
      .filter(Boolean)
      .join(" ")
      .toLowerCase();
    return haystack.includes(needle);
  });

  const filtersActive = Boolean(needle || roleFilter !== "all" || statusFilter !== "all");

  const mobileCellLabel =
    "max-sm:before:mb-0.5 max-sm:before:block max-sm:before:text-[11px] max-sm:before:font-medium max-sm:before:text-fg-subtle max-sm:before:content-[attr(data-label)]";

  return (
    <section aria-label={t("Nodes")} className="min-w-0 space-y-4">
      <div className="flex flex-nowrap items-center gap-1.5 sm:gap-2">
        <div className="relative min-w-0 flex-1 sm:max-w-xs">
          <Search
            size={14}
            className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder={t("Filter nodes…")}
            aria-label={t("Filter nodes")}
            className="h-8 pl-8 text-sm max-sm:text-xs"
          />
        </div>
        <ToolbarPicker
          ariaLabel={t("Role")}
          value={roleFilter}
          onChange={setRoleFilter}
          options={roleOptions}
          className="shrink-0 max-sm:max-w-[100px] max-sm:px-2 max-sm:text-xs"
        />
        <ToolbarPicker
          ariaLabel={t("Status")}
          value={statusFilter}
          onChange={setStatusFilter}
          options={statusOptions}
          className="shrink-0 max-sm:max-w-[100px] max-sm:px-2 max-sm:text-xs"
        />
      </div>

      <div className="min-w-0 max-sm:[&_thead]:hidden max-sm:[&_tr]:grid max-sm:[&_tr]:grid-cols-2 max-sm:[&_tr]:gap-x-3 max-sm:[&_tr]:gap-y-2 max-sm:[&_tr]:py-2.5 max-sm:[&_td]:min-w-0 max-sm:[&_td]:px-3 max-sm:[&_td]:py-0 max-sm:[&_td]:whitespace-normal max-sm:[&_td:first-child]:col-span-2 max-sm:[&_td]:text-left">
        <PagedTable<ClusterNode>
          rows={filtered}
          onRowClick={setManage}
          rowKey={(n) => n.id}
          pageSize={25}
          searchable={false}
          labels={pagedTableLabels()}
          empty={
            filtersActive ? (
              <EmptyState
                title={t("No matching nodes")}
                description={t("Try a different search or filter.")}
                action={
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => {
                      setQuery("");
                      setRoleFilter("all");
                      setStatusFilter("all");
                    }}
                  >
                    {t("Clear filters")}
                  </Button>
                }
              />
            ) : (
              <EmptyState
                title={t("No nodes reported")}
                description={t("The database couldn't be read. Nodes appear here once it can.")}
              />
            )
          }
          columns={[
            {
              key: "name",
              header: t("Node"),
              cell: (n) => (
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-1.5 sm:flex-nowrap sm:whitespace-nowrap">
                    <Link
                      to={nodeLink(n)}
                      className="max-sm:break-words sm:max-w-[180px] sm:truncate font-medium text-fg hover:underline"
                      title={nodeName(n)}
                      onClick={(event) => {
                        event.stopPropagation();
                        setPicked(null);
                      }}
                    >
                      {nodeName(n)}
                    </Link>
                    {n.leader ? <Badge variant="info">{t("Leader")}</Badge> : null}
                    {n.id === status.self?.id ? (
                      <Badge variant="outline">{t("This node")}</Badge>
                    ) : null}
                  </div>
                  {n.caps?.egressIp ? (
                    <span
                      className="block max-sm:break-all sm:whitespace-nowrap font-mono text-xs text-fg-muted"
                      title={t(
                        "The public address this computer uses for indexers, debrid and Usenet.",
                      )}
                    >
                      {n.caps.egressIp}
                    </span>
                  ) : null}
                </div>
              ),
            },
            {
              key: "role",
              header: t("Role"),
              cell: (n) => (
                <div data-label={t("Role")} className={cn("min-w-0", mobileCellLabel)}>
                  <span className="block text-sm max-sm:whitespace-normal sm:whitespace-nowrap">
                    {nodeRoleLabel(n)}
                  </span>
                  {n.caps?.acceptRemoteTranscodes && n.caps.hardwareEncoderWorking ? (
                    <Badge variant="outline" className="mt-1 sm:whitespace-nowrap">
                      {t("Accepting transcodes")}
                    </Badge>
                  ) : null}
                </div>
              ),
            },
            {
              key: "status",
              header: t("Status"),
              cell: (n) => (
                <div
                  data-label={t("Status")}
                  className={cn("min-w-0 whitespace-nowrap", mobileCellLabel)}
                >
                  <NodeStatusBadge status={status} node={n} cached={cached} />
                </div>
              ),
            },
            {
              key: "version",
              header: t("Version"),
              cell: (n) => {
                const behind = isNodeBehind(status, n);
                return (
                  <div
                    data-label={t("Version")}
                    className={cn(
                      "min-w-0 tabular-nums max-sm:whitespace-normal max-sm:break-words sm:whitespace-nowrap",
                      mobileCellLabel,
                    )}
                  >
                    <span className={cn("block text-sm", behind && "font-medium text-warning")}>
                      {n.version ? formatVersionLabel(n.version) : t("Unknown")}
                    </span>
                    {behind ? (
                      <span className="block text-xs text-warning">{t("Behind")}</span>
                    ) : null}
                  </div>
                );
              },
            },
            {
              key: "load",
              header: t("Load"),
              cell: (n) => {
                const live = !cached && nodeStatusFresh(n, now);
                const d = n.caps?.diagnostics;
                const diagFresh = live && !!d && runtimeFresh(d.sampledAt, now);
                const cpuMem = diagFresh ? formatCpuMem(d) : null;
                return (
                  <div
                    data-label={t("Load")}
                    className={cn(
                      "min-w-0 tabular-nums max-sm:whitespace-normal sm:whitespace-nowrap",
                      mobileCellLabel,
                    )}
                  >
                    <span
                      className="block text-sm"
                      aria-label={t("{node} streams", { node: nodeName(n) })}
                    >
                      {live && Number.isFinite(n.load)
                        ? tn(n.load, "{count} stream", "{count} streams")
                        : "—"}
                    </span>
                    {cpuMem ? <span className="block text-xs text-fg-muted">{cpuMem}</span> : null}
                  </div>
                );
              },
            },
            {
              key: "gpu",
              header: t("GPU"),
              cell: (n) => {
                const gpuPrimary = formatGpuPrimary(n);
                const live = !cached && nodeStatusFresh(n, now);
                const d = n.caps?.diagnostics;
                const diagFresh = live && !!d && runtimeFresh(d.sampledAt, now);
                const remoteCount = remoteTranscodeCount(n, cached, console);
                const hasSlots =
                  diagFresh && d?.transcodes !== undefined && d.transcodeCapacity !== undefined;
                const slotText = hasSlots
                  ? t("{used}/{total} slots", {
                      used: d!.transcodes!,
                      total: d!.transcodeCapacity!,
                    })
                  : null;
                const subline = [
                  slotText,
                  remoteCount > 0 ? t("{count} remote", { count: remoteCount }) : null,
                ]
                  .filter(Boolean)
                  .join(" · ");
                return (
                  <div data-label={t("GPU")} className={cn("min-w-0", mobileCellLabel)}>
                    <span
                      className="block text-sm max-sm:whitespace-normal max-sm:break-words sm:max-w-[200px] sm:truncate sm:whitespace-nowrap"
                      title={gpuPrimary}
                    >
                      {gpuPrimary}
                    </span>
                    {subline ? (
                      <span className="block text-xs text-fg-muted tabular-nums max-sm:whitespace-normal sm:whitespace-nowrap">
                        {subline}
                      </span>
                    ) : null}
                  </div>
                );
              },
            },
            {
              key: "weight",
              header: t("Weight"),
              align: "right",
              cell: (n) => (
                <div data-label={t("Weight")} className={cn("min-w-0", mobileCellLabel)}>
                  <span
                    className="whitespace-nowrap tabular-nums"
                    aria-label={t("{node} weight", { node: nodeName(n) })}
                  >
                    {hasSourceRole(n) ? n.caps?.weight || 1 : "—"}
                  </span>
                </div>
              ),
            },
            {
              key: "lastSeen",
              header: t("Last seen"),
              align: "right",
              cell: (n) => (
                <div data-label={t("Last seen")} className={cn("min-w-0", mobileCellLabel)}>
                  <span
                    className="whitespace-nowrap text-xs text-fg-muted tabular-nums"
                    title={formatDateTime(n.lastSeen)}
                  >
                    {compactRelativeTime(n.lastSeen, now)}
                  </span>
                </div>
              ),
            },
          ]}
        />
      </div>
      {manage ? (
        <NodeDrawer
          status={status}
          node={status.nodes?.find((n) => n.id === manage.id) ?? manage}
          cached={cached}
          console={console}
          area={picked ? undefined : area}
          onClose={() => setManage(null)}
          onChanged={onChanged}
        />
      ) : null}
    </section>
  );
}

export function controlFresh(
  control: ClusterControl | null | undefined,
  node: ClusterNode,
  now = Date.now(),
) {
  const at = parseTime(control?.updatedAt)?.getTime();
  return (
    !!control &&
    !!node.incarnation &&
    control.nodeId === node.id &&
    control.boot === node.incarnation &&
    at !== undefined &&
    at <= now &&
    now - at <= 30_000
  );
}

function updateStateLabel(state?: string): string | null {
  switch (state) {
    case "waiting":
    case "pending":
      return t("Update waiting");
    case "downloading":
    case "applying":
    case "draining":
    case "updating":
      return t("Updating");
    case "failed":
      return t("Update failed");
    default:
      return null;
  }
}

function roleBlockReason(reason: string): string {
  switch (reason) {
    case "deployment_managed":
      return t("Managed by deployment file");
    case "env_locked":
      return t("Set by environment");
    case "last_serving_node":
      return t("Another serving node must be online before changing this node's role.");
    case "ffmpeg_missing":
      return t("Transcoding requires FFmpeg on this node.");
    case "loopback_bind_requires_internal_address":
      return t(
        "This node listens on loopback only. Set an internal address before changing roles.",
      );
    case "private_port_unreachable":
      return t("Other nodes can't reach this node's private cluster port.");
    case "not_live":
      return t("Node must be online to change its role.");
    default:
      return t("Role changes aren't available on this node right now.");
  }
}

function NodeDrawer({
  status,
  node,
  cached,
  console,
  area,
  onClose,
  onChanged,
}: {
  status: ClusterStatus;
  node: ClusterNode;
  cached: boolean;
  console?: ClusterConsole | null;
  area?: NodeArea;
  onClose: () => void;
  onChanged: () => void;
}) {
  const control = useAsync(
    (signal) =>
      node.incarnation
        ? api.clusterControl(node.id, node.incarnation, signal).catch(() => null)
        : Promise.resolve(null),
    [node.id, node.incarnation],
  );
  const [draftRole, setDraftRole] = useState<NodeRolePreset | null>(null);
  const [draftWeight, setDraftWeight] = useState<number | null>(null);
  const [draftName, setDraftName] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [submitted, setSubmitted] = useState<ClusterControl | null>(null);
  const [, tick] = useState(0);
  useInterval(() => tick((n) => n + 1), 1000);
  useInterval(() => void control.reload(), 3000);

  // Reset local draft when switching to another node.
  useEffect(() => {
    setDraftRole(null);
    setDraftWeight(null);
    setDraftName(null);
    setSubmitted(null);
    setError("");
  }, [node.id, node.incarnation]);

  const scrolled = useRef<string | null>(null);
  useEffect(() => {
    if (!area) return;
    const target = `${node.id}:${area}`;
    if (scrolled.current === target) return;
    scrolled.current = target;
    const frame = requestAnimationFrame(() =>
      document
        .getElementById(`cluster-node-${area}`)
        ?.scrollIntoView({ block: "start", behavior: "smooth" }),
    );
    return () => cancelAnimationFrame(frame);
  }, [node.id, area]);

  const c =
    submitted &&
    (!control.data ||
      control.data.requestedVersion < submitted.requestedVersion ||
      (control.data.requestedVersion === submitted.requestedVersion &&
        control.data.requestId !== submitted.requestId))
      ? submitted
      : control.data;

  const now = Date.now();
  const fresh = !cached && !control.error && controlFresh(c, node, now);
  const pending =
    c?.state === "pending" ||
    (!!c && c.requestedVersion > c.appliedVersion && c.state !== "failed");

  const currentRole = nodeRoleKey(c?.observed.roles ?? node.caps?.roles);
  const effectiveRole = draftRole ?? currentRole;
  const currentWeight = c?.observed.weight ?? node.caps.weight ?? 1;
  const effectiveWeight = draftWeight ?? currentWeight;
  const currentName = c?.observed.name ?? node.name ?? "";
  const effectiveName = draftName ?? currentName;
  const selfRt = nodeRuntime(status, node);
  const selfFresh = !cached && !!selfRt && runtimeFresh(selfRt.runtimeSampledAt, now);
  const isDraining =
    c?.observed.draining ?? Boolean(node.draining || (selfFresh && selfRt.draining));

  const preflight = useAsync(
    (signal) =>
      !status.deploymentManaged && node.incarnation && node.live
        ? api
            .clusterRolePreflight(node.id, node.incarnation, signal, effectiveRole)
            .catch(() => null)
        : Promise.resolve(null),
    [status.deploymentManaged, node.id, node.incarnation, node.live, effectiveRole],
  );

  const roleChanged = draftRole !== null && draftRole !== currentRole;
  const weightChanged = draftWeight !== null && draftWeight !== currentWeight;
  const nameChanged = draftName !== null && draftName.trim() !== currentName;
  const dirty = roleChanged || weightChanged || nameChanged;

  const capOf = (key: string) => c?.capabilities.find((x) => x.key === key);
  const can = (key: string) =>
    fresh &&
    !busy &&
    !pending &&
    c?.capabilities.some((x) => x.key === key && x.scope === "node" && x.supported);

  const drainCap = capOf("draining");
  const rolesCap = capOf("roles");
  const nameCap = capOf("name");
  const acceptCap = capOf("acceptRemoteTranscodes");

  const isFullServer = isFullServerNode(node);
  const workingHW = c?.observed.hardwareEncoderWorking ?? node.caps.hardwareEncoderWorking ?? false;
  const acceptingRemote =
    c?.observed.acceptRemoteTranscodes ?? node.caps.acceptRemoteTranscodes ?? false;
  const acceptEnvLocked = acceptCap?.reason === "env_locked";
  const loopbackBlocked = acceptCap?.reason === "loopback_bind_requires_internal_address";
  const portUnreachable = acceptCap?.reason === "private_port_unreachable";
  const showAcceptSwitch = isFullServer && (workingHW || acceptingRemote);

  const nameEnvLocked = nameCap?.reason === "env_locked";
  const roleEnvLocked = rolesCap?.reason === "env_locked";
  const preflightBlocked = roleChanged && preflight.data != null && !preflight.data.eligible;
  const roleBlockedReason = roleEnvLocked
    ? t("Set by environment")
    : preflightBlocked && preflight.data?.reasons[0]
      ? roleBlockReason(preflight.data.reasons[0])
      : rolesCap &&
          !rolesCap.supported &&
          rolesCap.reason &&
          rolesCap.reason !== "auto_cluster_role"
        ? roleBlockReason(rolesCap.reason)
        : null;

  const weightValid =
    !weightChanged ||
    (Number.isInteger(effectiveWeight) && effectiveWeight >= 1 && effectiveWeight <= 100);
  const nameValid = !nameChanged || effectiveName.trim().length > 0;
  const roleValid = !roleChanged || (can("roles") && !preflightBlocked);
  const canSave =
    dirty &&
    fresh &&
    !busy &&
    !pending &&
    weightValid &&
    nameValid &&
    roleValid &&
    (!weightChanged || can("weight")) &&
    (!nameChanged || can("name"));

  const sendControlPatch = async (patch: ClusterControlRequest["patch"]) => {
    if (!c || !controlFresh(c, node) || pending) return false;
    setBusy(true);
    setError("");
    try {
      const result = await api.updateClusterControl(node.id, {
        requestId: uuid(),
        boot: node.incarnation!,
        expectedVersion: c.requestedVersion,
        patch,
      });
      setSubmitted(result);
      void control.reload();
      onChanged();
      return true;
    } catch (e) {
      setError(errorMessage(e));
      return false;
    } finally {
      setBusy(false);
    }
  };

  const saveDraft = async () => {
    const patch: ClusterControlRequest["patch"] = {};
    if (weightChanged) patch.weight = effectiveWeight;
    if (nameChanged) patch.name = effectiveName.trim();
    if (roleChanged) patch.roles = rolePresetToApiRoles(effectiveRole);
    const ok = await sendControlPatch(patch);
    if (ok) {
      setDraftRole(null);
      setDraftWeight(null);
      setDraftName(null);
      toast.success(roleChanged ? t("Role update requested") : t("Node settings saved"));
    }
  };

  const discardDraft = () => {
    setDraftRole(null);
    setDraftWeight(null);
    setDraftName(null);
    setError("");
  };

  const runStepDown = async () => {
    const ok = await confirmDialog({
      title: t("Transfer leadership?"),
      message: t(
        "Another online node will take over cluster coordination. Active streams keep playing.",
      ),
      confirmLabel: t("Transfer leadership"),
    });
    if (!ok) return;
    const sent = await sendControlPatch({ stepDown: true });
    if (sent) toast.success(t("Leadership transfer requested"));
  };

  const runTriggerUpdate = async () => {
    const sent = await sendControlPatch({ triggerUpdate: true });
    if (sent) toast.success(t("Update check requested"));
  };

  const runRemoveOfflineNode = async () => {
    const ok = await confirmDialog({
      title: t("Remove offline node?"),
      message: t(
        "Remove {node} from the cluster list? If it comes back online later, it will rejoin automatically.",
        { node: nodeName(node) },
      ),
      confirmLabel: t("Remove node"),
      tone: "danger",
    });
    if (!ok) return;
    setBusy(true);
    setError("");
    try {
      await api.removeClusterNode(node.id);
      toast.success(t("Node removed"));
      onChanged();
      onClose();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const externalConsole = managerURL(node);
  const canRemoveOffline = !node.live && node.id !== status.self?.id;
  const menuItems: ContextMenuEntry[] = [];
  if (node.leader && can("stepDown")) {
    menuItems.push({
      key: "step-down",
      label: t("Transfer leadership"),
      onSelect: () => void runStepDown(),
    });
  }
  if (can("triggerUpdate")) {
    menuItems.push({
      key: "trigger-update",
      label: isNodeBehind(status, node) ? t("Update this node") : t("Check for update"),
      onSelect: () => void runTriggerUpdate(),
    });
  }
  if (externalConsole) {
    menuItems.push({
      key: "open-console",
      label: t("Open node console"),
      onSelect: () => window.open(externalConsole, "_blank", "noopener,noreferrer"),
    });
  }
  if (canRemoveOffline) {
    if (menuItems.length > 0) menuItems.push({ key: "sep-remove", separator: true });
    menuItems.push({
      key: "remove-offline",
      label: t("Remove offline node"),
      danger: true,
      disabled: busy,
      onSelect: () => void runRemoveOfflineNode(),
    });
  }

  const remoteEncodes = remoteAssignmentsForNode(console, node.id);
  const d = node.caps?.diagnostics;
  const live = !cached && nodeStatusFresh(node, now);
  const diagFresh = live && !!d && runtimeFresh(d.sampledAt, now);
  const rt = selfFresh ? selfRt : diagFresh || (live && clockDiagnosticFresh(d)) ? d : undefined;
  const remoteCount = remoteTranscodeCount(node, cached, console);
  const cpuMem = diagFresh ? formatCpuMem(d) : null;
  const behind = isNodeBehind(status, node);
  const updateState = c?.observed.updateState;
  const seen = parseTime(node.lastSeen);
  const subtitle = [
    node.version ? formatVersionLabel(node.version) : null,
    node.leader ? t("Leader") : null,
    node.id === status.self?.id ? t("This node") : null,
    seen ? t("Last seen {when}", { when: compactRelativeTime(node.lastSeen, now) }) : null,
  ]
    .filter(Boolean)
    .join(" · ");

  // AppKit Drawer mounts its portal after a state flip, then focuses
  // `[autofocus] ?? firstFocusable` on a 0ms timer. Mark and focus the
  // non-outlined body container via ref callback so header ⋯ never autofocuses.
  const focusBodyRef = useCallback((el: HTMLDivElement | null) => {
    if (!el) return;
    el.setAttribute("autofocus", "");
    const dialog = el.closest<HTMLElement>('[role="dialog"]');
    if (!dialog || !dialog.contains(document.activeElement)) {
      el.focus({ preventScroll: true });
    }
  }, []);

  const drainDescription =
    drainCap?.reason === "rolling_update_active" ||
    drainCap?.reason === "controlled_by_other_operation"
      ? t("Controlled by active update")
      : drainCap?.reason === "last_serving_node"
        ? t("Another serving node must be online")
        : !node.live
          ? t("Node is offline.")
          : t("Maintenance mode. Keeps current viewers playing and hands off leadership.");

  return (
    <Drawer
      open
      onClose={onClose}
      documentTitle={nodeName(node)}
      title={
        <span className="flex min-w-0 items-center gap-2">
          <span className="truncate">{nodeName(node)}</span>
          <NodeStatusBadge status={status} node={node} cached={cached} />
        </span>
      }
      description={subtitle}
      headerActions={
        menuItems.length > 0 ? (
          <ActionMenu label={t("Node actions")} items={menuItems} />
        ) : undefined
      }
      footer={
        dirty ? (
          <div className="flex w-full flex-col gap-2">
            {roleChanged ? (
              <p className="text-xs text-fg-muted">
                {t("Saving will pause new streams and restart this node.")}
              </p>
            ) : null}
            <div className="flex items-center justify-end gap-2">
              <Button variant="outline" disabled={busy} onClick={discardDraft}>
                {t("Cancel")}
              </Button>
              <Button disabled={!canSave} onClick={() => void saveDraft()}>
                {busy ? t("Saving…") : roleChanged ? t("Save & restart") : t("Save changes")}
              </Button>
            </div>
          </div>
        ) : (
          <div className="flex w-full justify-end">
            <Button variant="outline" onClick={onClose}>
              {t("Done")}
            </Button>
          </div>
        )
      }
    >
      <div ref={focusBodyRef} tabIndex={-1} className="space-y-6 outline-none">
        <div id="cluster-node-status" className="scroll-mt-4 space-y-3">
          {pending ||
          c?.state === "failed" ||
          (c && !fresh && node.live) ||
          (node.caps?.acceptRemoteTranscodes && node.caps.hardwareEncoderWorking) ? (
            <div className="flex flex-wrap items-center gap-2">
              {c && (!fresh || pending || c.state === "failed") && node.live ? (
                <Badge variant={!fresh ? "warning" : pending ? "info" : "destructive"}>
                  {!fresh ? t("Stale status") : pending ? t("Pending") : t("Failed")}
                </Badge>
              ) : null}
              {node.caps?.acceptRemoteTranscodes && node.caps.hardwareEncoderWorking ? (
                <Badge variant="outline">{t("Accepting transcodes")}</Badge>
              ) : null}
            </div>
          ) : null}
          {error ? <ErrorPanel error={error} /> : null}
          {c?.errorCode ? (
            <Alert variant="destructive" role="alert">
              <AlertDescription>
                {t("Last change failed ({code}).", { code: c.errorCode })}
              </AlertDescription>
            </Alert>
          ) : null}
          <dl className="grid min-w-0 grid-cols-2 gap-x-4 gap-y-3 text-sm">
            <div className="min-w-0">
              <dt className="text-xs text-fg-muted">{t("Active streams")}</dt>
              <dd className="mt-0.5 tabular-nums">
                {live && Number.isFinite(node.load) ? node.load.toLocaleString() : "—"}
                {remoteCount > 0 ? (
                  <span className="ml-1.5 text-xs text-fg-muted">
                    · {t("{count} remote", { count: remoteCount })}
                  </span>
                ) : null}
              </dd>
            </div>
            <div className="min-w-0">
              <dt className="text-xs text-fg-muted">{t("CPU & memory")}</dt>
              <dd className="mt-0.5 break-words tabular-nums">{cpuMem ?? "—"}</dd>
            </div>
            <div className="min-w-0">
              <dt className="text-xs text-fg-muted">{t("GPU")}</dt>
              <dd className="mt-0.5">
                <span className="block break-words">{formatGpuPrimary(node)}</span>
                {(() => {
                  const slotText =
                    diagFresh && d?.transcodes !== undefined && d.transcodeCapacity !== undefined
                      ? t("{used}/{total} slots", {
                          used: d.transcodes,
                          total: d.transcodeCapacity,
                        })
                      : null;
                  const canTranscode =
                    (!node.caps?.roles?.length || node.caps.roles.includes("transcode")) &&
                    node.caps?.transcode &&
                    node.caps.videoTranscoding !== "off";
                  const hwHealth = !canTranscode
                    ? null
                    : workingHW
                      ? t("Encoder ready")
                      : node.caps?.hwAccel && node.caps.hwAccel !== "none"
                        ? t("Encoder offline")
                        : null;
                  const meta = [slotText, hwHealth].filter(Boolean).join(" · ");
                  return meta ? (
                    <span className="block break-words text-xs text-fg-muted tabular-nums">
                      {meta}
                    </span>
                  ) : null;
                })()}
              </dd>
            </div>
            <div className="min-w-0">
              <dt className="text-xs text-fg-muted">{t("Version")}</dt>
              <dd className="mt-0.5 break-words tabular-nums">
                <span className={cn(behind && "font-medium text-warning")}>
                  {node.version ? formatVersionLabel(node.version) : t("Unknown")}
                </span>
                {behind ? <span className="ml-1.5 text-xs text-warning">{t("Behind")}</span> : null}
                {status.upgrade?.schemaAhead ? (
                  <span className="block text-xs text-warning">{t("Schema ahead")}</span>
                ) : null}
                {updateStateLabel(updateState) ? (
                  <span className="block text-xs text-fg-muted">
                    {updateStateLabel(updateState)}
                  </span>
                ) : null}
              </dd>
            </div>
            {d?.clock ? (
              <div className="min-w-0">
                <dt className="text-xs text-fg-muted">{t("Clock skew")}</dt>
                <dd className="mt-0.5 tabular-nums">
                  {live && d.clock.sampleUnavailable === true
                    ? t("Could not check the clock against the database.")
                    : live &&
                        (d.clock.sampleUnavailable === false ||
                          (diagFresh && runtimeFresh(d.clock.sampledAt, now)))
                      ? t("{value} ms", { value: Math.round(d.clock.clockSkewNs / 1e6) })
                      : t("Stale status")}
                </dd>
              </div>
            ) : null}
            {node.caps?.egressIp ? (
              <div className="min-w-0">
                <dt className="text-xs text-fg-muted">{t("Outbound IP")}</dt>
                <dd className="mt-0.5 break-all font-mono text-xs">{node.caps.egressIp}</dd>
              </div>
            ) : null}
            {d?.sourceConnections !== undefined && d.sourceConnectionCapacity !== undefined ? (
              <div className="min-w-0">
                <dt className="text-xs text-fg-muted">{t("Source connections")}</dt>
                <dd className="mt-0.5 tabular-nums">
                  {diagFresh
                    ? `${d.sourceConnections.toLocaleString()} / ${d.sourceConnectionCapacity.toLocaleString()}`
                    : t("Stale status")}
                </dd>
              </div>
            ) : null}
            {rt ? (
              <div className="min-w-0">
                <dt className="text-xs text-fg-muted">{t("Accepting new work")}</dt>
                <dd className="mt-0.5">{rt.acceptingNew ? t("Yes") : t("No")}</dd>
              </div>
            ) : null}
          </dl>
        </div>

        <section
          id="cluster-node-roles"
          className="scroll-mt-4 space-y-3 border-t border-border pt-5"
        >
          <div className="flex items-center justify-between gap-2">
            <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">
              {t("Role")}
            </h3>
            {c?.observed.roleRestartPending ? (
              <Badge variant="warning">{t("Restart required")}</Badge>
            ) : null}
          </div>
          {status.deploymentManaged ? (
            <div className="flex items-start justify-between gap-4">
              <div className="min-w-0 space-y-0.5">
                <p className="text-sm font-medium text-fg">{t("Configured role")}</p>
                <p className="text-xs text-fg-muted">{t("Managed by deployment file")}</p>
              </div>
              <Badge variant="outline" className="shrink-0">
                {nodeRoleLabel(node)}
              </Badge>
            </div>
          ) : (
            <Field
              label={t("Node role")}
              htmlFor="cluster-node-role"
              hint={roleBlockedReason ?? undefined}
            >
              <Select
                id="cluster-node-role"
                sheetTitle={t("Node role")}
                aria-label={t("Node role")}
                value={effectiveRole}
                disabled={
                  !node.live ||
                  busy ||
                  pending ||
                  roleEnvLocked ||
                  (rolesCap != null && !rolesCap.supported)
                }
                onChange={(e) => setDraftRole(e.target.value as NodeRolePreset)}
              >
                <option value="full">{t("Full server")}</option>
                <option value="transcode">{t("Transcode only")}</option>
                <option value="delivery">{t("Delivery only")}</option>
                <option value="source">{t("Source only")}</option>
                <option value="server">{t("Server only")}</option>
                <option value="livetv">{t("Live TV only")}</option>
              </Select>
            </Field>
          )}
        </section>

        <section
          id="cluster-node-settings"
          className="scroll-mt-4 space-y-4 border-t border-border pt-5"
        >
          <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">
            {t("Controls")}
          </h3>
          <div className="flex items-start justify-between gap-4">
            <div className="min-w-0 space-y-0.5">
              <p className="text-sm font-medium text-fg">{t("Pause new streams")}</p>
              <p className="text-xs text-fg-muted">{drainDescription}</p>
            </div>
            <div className="shrink-0 pt-0.5">
              <Switch
                aria-label={t("Pause new streams")}
                checked={isDraining}
                disabled={!can("draining")}
                onChange={(e) => void sendControlPatch({ draining: e.currentTarget.checked })}
              />
            </div>
          </div>
          {showAcceptSwitch ? (
            <div className="flex items-start justify-between gap-4 border-t border-border pt-4">
              <div className="min-w-0 space-y-0.5">
                <p className="text-sm font-medium text-fg">
                  {t("Accept transcodes from other nodes")}
                </p>
                <p className="text-xs text-fg-muted">
                  {acceptEnvLocked
                    ? t("Set by environment")
                    : loopbackBlocked
                      ? t(
                          "This node listens on loopback only. Set an internal address to accept transcodes from other nodes.",
                        )
                      : portUnreachable
                        ? t("Other nodes can't reach this node's transcode port")
                        : !workingHW
                          ? t("Hardware encoder unavailable")
                          : t(
                              "Let other nodes send video conversions here when this node has room.",
                            )}
                </p>
              </div>
              <div className="shrink-0 pt-0.5">
                <Switch
                  aria-label={t("Accept transcodes from other nodes")}
                  checked={acceptingRemote}
                  disabled={!can("acceptRemoteTranscodes") || acceptEnvLocked}
                  onChange={(e) =>
                    void sendControlPatch({
                      acceptRemoteTranscodes: e.currentTarget.checked,
                    })
                  }
                />
              </div>
            </div>
          ) : null}
          <div className="space-y-4 border-t border-border pt-4">
            <Field
              label={t("Share weight")}
              htmlFor="cluster-weight"
              hint={t("Share of provider connections, relative to other nodes.")}
            >
              <Input
                id="cluster-weight"
                type="number"
                min={1}
                max={100}
                value={Number.isNaN(effectiveWeight) ? "" : effectiveWeight}
                disabled={!can("weight")}
                onChange={(e) => setDraftWeight(e.target.valueAsNumber)}
              />
            </Field>
            <Field
              label={t("Display name")}
              htmlFor="cluster-node-name"
              hint={nameEnvLocked ? t("Set by environment") : undefined}
            >
              <Input
                id="cluster-node-name"
                value={effectiveName}
                disabled={!can("name") || nameEnvLocked}
                onChange={(e) => setDraftName(e.target.value)}
              />
            </Field>
          </div>
        </section>

        {remoteEncodes.length > 0 ? (
          <section className="space-y-3 border-t border-border pt-5">
            <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">
              {t("Transcodes for other nodes")}
            </h3>
            <ul className="divide-y divide-border">
              {remoteEncodes.map((a) => {
                const source = nodeNameById(status, a.sourceNodeId);
                const sub = [a.playback?.viewer, t("From {node}", { node: source })]
                  .filter(Boolean)
                  .join(" · ");
                const codec = [a.playback?.video, a.encoder].filter(Boolean).join(" · ");
                return (
                  <li
                    key={`${a.sessionId}-${a.generation}`}
                    className="flex items-start justify-between gap-3 py-2.5 text-sm first:pt-0 last:pb-0"
                  >
                    <div className="min-w-0">
                      <p className="break-words font-medium text-fg">
                        {a.playback?.title || a.sessionId}
                      </p>
                      <p className="text-xs text-fg-muted">{sub}</p>
                    </div>
                    {codec ? (
                      <Badge variant="outline" className="shrink-0">
                        {codec}
                      </Badge>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          </section>
        ) : null}
      </div>
    </Drawer>
  );
}

type SettingsState = AsyncState<ClusterSettings | null>;

const TOKEN_STATE: Record<
  TokenState,
  { label: string; variant: "success" | "secondary" | "warning" }
> = localized(() => ({
  unused: { label: t("Unused"), variant: "success" },
  used: { label: t("Used"), variant: "secondary" },
  expired: { label: t("Expired"), variant: "warning" },
}));

function JoinTokens({ settings }: { settings: SettingsState }) {
  const [open, setOpen] = useState(false);
  const [selectedTokenId, setSelectedTokenId] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [, tick] = useState(0);
  useInterval(() => tick((n) => n + 1), 1000);
  const tokens = (settings.data?.joinTokens ?? []).filter(
    (token) => tokenState(token) === "unused",
  );
  const selectedIndex = selectedTokenId
    ? tokens.findIndex((token) => token.id === selectedTokenId)
    : -1;
  const selectedToken = selectedIndex >= 0 ? tokens[selectedIndex] : null;

  const revoke = async (token: JoinTokenInfo) => {
    const ok = await confirmDialog({
      title: t("Revoke join token?"),
      message: t(
        "Token {id} stops working right away. Nodes that already joined are not affected.",
        { id: tokens.indexOf(token) + 1 },
      ),
      confirmLabel: t("Revoke"),
      tone: "danger",
    });
    if (!ok) return;
    setBusy(token.id);
    try {
      await api.revokeJoinToken(token.id);
      await settings.reload();
      setSelectedTokenId((prev) => (prev === token.id ? null : prev));
      toast.success(t("Join token revoked"));
    } catch (e) {
      toast.error(t("Couldn't revoke the token"), { description: errorMessage(e) });
    } finally {
      setBusy(null);
    }
  };

  return (
    <Section
      title={t("Join tokens")}
      description={t(
        "A new node joins with a one-time token created here. Each token works once and expires within the hour.",
      )}
      bodyClassName="p-0"
      actions={
        <Button size="sm" onClick={() => setOpen(true)}>
          <Plus size={14} /> {t("Create join token")}
        </Button>
      }
    >
      {settings.error ? (
        <div className="px-5 py-4">
          <ErrorPanel error={settings.error} onRetry={() => void settings.reload()} />
        </div>
      ) : !settings.data ? (
        <div className="px-5 py-4">
          <LoadingRows rows={2} />
        </div>
      ) : (
        <div className="[&_div:has(>table)]:rounded-none [&_div:has(>table)]:border-0 [&_div:has(>table)]:bg-transparent [&_div:has(>table)]:shadow-none [&_div:has(>table)+div]:px-5 [&_div:has(>table)+div]:pb-4 sm:[&_tr>:first-child]:pl-5 sm:[&_tr>:last-child]:pr-5 max-sm:[&_thead]:hidden max-sm:[&_tr]:grid max-sm:[&_tr]:grid-cols-2 max-sm:[&_tr]:gap-x-3 max-sm:[&_tr]:gap-y-2 max-sm:[&_tr]:py-2.5 max-sm:[&_td]:px-4 max-sm:[&_td]:py-0 max-sm:[&_td]:whitespace-normal max-sm:[&_td:first-child]:col-span-2 max-sm:[&_td]:text-left">
          <PagedTable<JoinTokenInfo>
            rows={tokens}
            onRowClick={(token) => setSelectedTokenId(token.id)}
            rowKey={(token) => token.id}
            pageSize={10}
            searchable={false}
            labels={pagedTableLabels()}
            empty={<EmptyState icon={<KeyRound />} title={t("No join tokens")} />}
            columns={[
              {
                key: "id",
                header: t("Token"),
                cell: (token) => (
                  <span className="text-sm font-medium">
                    {t("Join token {number}", { number: tokens.indexOf(token) + 1 })}
                  </span>
                ),
              },
              {
                key: "created",
                header: t("Created"),
                cell: (token) => (
                  <span className="text-fg-muted" title={formatDateTime(token.createdAt)}>
                    <span className="block text-[11px] font-medium text-fg-subtle sm:hidden">
                      {t("Created")}
                    </span>
                    {relativeTime(token.createdAt)}
                  </span>
                ),
              },
              {
                key: "expires",
                header: t("Expires"),
                cell: (token) => (
                  <span className="text-fg-muted" title={formatDateTime(token.expiresAt)}>
                    <span className="block text-[11px] font-medium text-fg-subtle sm:hidden">
                      {t("Expires")}
                    </span>
                    {tokenState(token) === "used" ? "—" : relativeTime(token.expiresAt)}
                  </span>
                ),
              },
              {
                key: "state",
                header: t("Status"),
                cell: (token) => {
                  const state = tokenState(token);
                  return (
                    <span className="flex flex-col items-start gap-0.5">
                      <span className="block text-[11px] font-medium text-fg-subtle sm:hidden">
                        {t("Status")}
                      </span>
                      <Badge variant={TOKEN_STATE[state].variant}>{TOKEN_STATE[state].label}</Badge>
                      {state === "used" ? (
                        <span
                          className="text-xs text-fg-muted"
                          title={formatDateTime(token.usedAt)}
                        >
                          {token.usedBy
                            ? t("by {node}, {when}", {
                                node: token.usedBy,
                                when: relativeTime(token.usedAt),
                              })
                            : relativeTime(token.usedAt)}
                        </span>
                      ) : null}
                    </span>
                  );
                },
              },
            ]}
          />
        </div>
      )}
      {selectedToken ? (
        <JoinTokenDetailDrawer
          token={selectedToken}
          number={selectedIndex + 1}
          busy={busy === selectedToken.id}
          onClose={() => setSelectedTokenId(null)}
          onRevoke={(token) => void revoke(token)}
        />
      ) : null}
      {open ? (
        <JoinTokenDrawer onClose={() => setOpen(false)} onCreated={() => void settings.reload()} />
      ) : null}
    </Section>
  );
}

function JoinTokenDetailDrawer({
  token,
  number,
  busy,
  onClose,
  onRevoke,
}: {
  token: JoinTokenInfo;
  number: number;
  busy: boolean;
  onClose: () => void;
  onRevoke: (token: JoinTokenInfo) => void;
}) {
  const focusBodyRef = useCallback((el: HTMLDivElement | null) => {
    if (!el) return;
    el.setAttribute("autofocus", "");
    const dialog = el.closest<HTMLElement>('[role="dialog"]');
    if (!dialog || !dialog.contains(document.activeElement)) {
      el.focus({ preventScroll: true });
    }
  }, []);

  const state = tokenState(token);
  const title = t("Join token {number}", { number });
  return (
    <Drawer
      open
      onClose={onClose}
      documentTitle={title}
      title={
        <span className="flex min-w-0 items-center gap-2">
          <span className="truncate">{title}</span>
          <Badge variant={TOKEN_STATE[state].variant}>{TOKEN_STATE[state].label}</Badge>
        </span>
      }
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          {state !== "used" ? (
            <Button variant="destructive" disabled={busy} onClick={() => onRevoke(token)}>
              {t("Revoke")}
            </Button>
          ) : (
            <span />
          )}
          <Button variant="outline" onClick={onClose}>
            {t("Done")}
          </Button>
        </div>
      }
    >
      <div ref={focusBodyRef} tabIndex={-1} className="space-y-4 outline-none">
        <dl className="grid grid-cols-1 gap-x-6 gap-y-3 text-sm sm:grid-cols-2">
          <div className="min-w-0">
            <dt className="text-xs text-fg-muted">{t("Created")}</dt>
            <dd className="mt-0.5" title={formatDateTime(token.createdAt)}>
              {relativeTime(token.createdAt)}
            </dd>
          </div>
          <div className="min-w-0">
            <dt className="text-xs text-fg-muted">{t("Expires")}</dt>
            <dd className="mt-0.5" title={formatDateTime(token.expiresAt)}>
              {state === "used" ? "—" : relativeTime(token.expiresAt)}
            </dd>
          </div>
        </dl>
      </div>
    </Drawer>
  );
}

const TTL_OPTIONS = localized(() => [
  { value: "15", label: tn(15, "{count} minute", "{count} minutes") },
  { value: "30", label: tn(30, "{count} minute", "{count} minutes") },
  { value: "60", label: tn(1, "{count} hour", "{count} hours") },
]);

function JoinTokenDrawer({ onClose, onCreated }: { onClose: () => void; onCreated: () => void }) {
  const [ttl, setTtl] = useState("60");
  const [busy, setBusy] = useState(false);
  // Held only while the drawer is open: the server never returns it again.
  const [created, setCreated] = useState<CreatedJoinToken | null>(null);

  const create = async () => {
    setBusy(true);
    try {
      setCreated(await api.createJoinToken(Number(ttl)));
      onCreated();
    } catch (e) {
      toast.error(t("Couldn't create a join token"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("Create join token")}
      size="lg"
      footer={
        created ? (
          <Button variant="outline" onClick={onClose}>
            {t("Done")}
          </Button>
        ) : (
          <Button disabled={busy} onClick={() => void create()}>
            {busy ? t("Creating…") : t("Create join token")}
          </Button>
        )
      }
    >
      <div className="space-y-5">
        <Field
          label={t("Valid for")}
          hint={t("Use the token before it expires; you can always create another.")}
        >
          {created ? (
            <p className="text-sm text-fg">
              {t("Expires {when}", { when: formatDateTime(created.expiresAt) })}
            </p>
          ) : (
            <Segmented
              ariaLabel={t("Valid for")}
              options={TTL_OPTIONS}
              value={ttl}
              onChange={setTtl}
            />
          )}
        </Field>
        {created ? (
          <>
            <Alert variant="warning" role="alert">
              <AlertTitle>{t("Keep this token secret")}</AlertTitle>
              <AlertDescription>
                {created.warning ||
                  t(
                    "It contains the database password and the key that decrypts every stored credential.",
                  )}{" "}
                {t("It's shown only once: after you close this drawer it can't be shown again.")}
              </AlertDescription>
            </Alert>
            <Field label={t("Join token")}>
              <Textarea
                aria-label={t("Join token")}
                readOnly
                rows={4}
                value={created.token}
                className="font-mono text-xs break-all"
              />
            </Field>
            <Button variant="outline" size="sm" onClick={() => copyToken(created.token)}>
              <Copy size={14} /> {t("Copy token")}
            </Button>
            <Field
              label={t("On the new machine")}
              hint={t(
                "Open its Server Manager, choose Cluster → Join cluster and paste this token. Ether checks the connection, backs up its data and restarts automatically.",
              )}
            >
              <p className="text-sm text-fg-muted">
                {t(
                  "Install and open Ether on the new machine. You can join before completing its standalone setup.",
                )}
              </p>
            </Field>
          </>
        ) : (
          <p className="text-sm text-fg-muted">
            {t(
              "Paste the token into Cluster → Join cluster on the new machine. It is shown once and contains the database password and the credential key, so treat it like a password.",
            )}
          </p>
        )}
      </div>
    </Drawer>
  );
}

/** Why a ready node is idle on purpose. */
function inactiveReason(reason?: string): string {
  switch (reason) {
    case "liveTVServerNodes":
      return t("Not running Live TV. Live TV is set to run on the server nodes.");
    case "liveTVOtherNode":
      return t("Not running Live TV. Another node is chosen for Live TV.");
    default:
      return t("Not in use right now.");
  }
}

function readinessReason(reason: string): string {
  switch (reason) {
    case "age_at_or_above_maximum":
    case "not_live":
    case "self_missing":
      return t("Heartbeat unavailable");
    case "set_pool":
    case "set_target":
    case "initial_quota_read":
      return t("Placement unavailable");
    case "invalid_roles":
    case "cluster_mismatch":
    case "boot_mismatch":
    case "mounted_identity_changed":
      return t("Node identity or roles need attention");
    case "clock_skew":
      return t("Clock skew");
    case "clock_check_unavailable":
      return t("Could not check the clock against the database.");
    case "clock_check_uncertain":
      return t("The time check was too imprecise to tell whether the clocks agree.");
    case "clock_check_pending":
      return t("Waiting for the clocks to agree on two checks.");
    case "credential_rotation_failed":
      return t("Credentials need attention");
    default:
      return t("Runtime unavailable");
  }
}
