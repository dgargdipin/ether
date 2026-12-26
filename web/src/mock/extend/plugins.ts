/**
 * Mock plugin host (WS7, extended by WS10a): stateful fixture data for every
 * /api/plugins route the real host serves, so Server › Plugins works against
 * the same shapes. Three installed plugins: a verified Live TV source with an
 * update waiting, an Unverified ranking-step extension, and a verified
 * extension with a page, a list source and an attention health.
 */
import type { Descriptor } from "../../lib/extend";
import type {
  CatalogueEntry,
  DeclaredPermissions,
  PluginLiveEventsOverview,
} from "../../pages/plugins/types";
import type { ExtendHandler } from "./index";
import { bookSetupCopy, bookSetupSteps } from "../plugin-setup";
import { createStudioMock } from "./studio";

interface PluginSummary {
  id: string;
  name: string;
  version: string;
  kind?: string;
  summary?: string;
  icon?: string;
  enabled: boolean;
  verified: boolean;
  shadow: boolean;
  autoUpdate: boolean;
  updateVersion?: string;
  prevVersion?: string;
  health: string;
  capabilities?: string[];
  sourceKind?: string;
  stremioOnly?: boolean;
  installedAt: number;
  roles?: { role: string; on: boolean }[];
  host?: string;
}

interface PluginHealth {
  status: string;
  reason?: string;
  restarts: number;
  slow: number;
  drops: number;
  lastError?: string;
  lastOk?: string;
  nextRetry?: string;
  observed?: Record<string, number>;
  egressBytes: number;
}

interface PluginDetail extends PluginSummary {
  listItems?: { requested: number; granted: number };
  manifest: Record<string, unknown>;
  permissions: {
    lines: string[];
    declared: Record<string, unknown>;
    grants: {
      viewers?: number[];
      folders?: string[];
      revoked?: string[];
      lan?: boolean;
      localHosts?: string[];
      operatorHosts?: string[];
    };
    needsViewers: boolean;
    needsFolders: boolean;
    needsOperatorHosts?: boolean;
  };
  blockedLocalHosts?: string[];
  pendingOperatorHosts?: string[];
  healthDetail: PluginHealth;
  privacy: {
    declaredHosts: string[];
    observedHosts: Record<string, number>;
    undeclared?: string[];
  };
  impact: {
    calls: number;
    errors: number;
    p50Ms: number;
    p95Ms: number;
    egressBytes: number;
    kvBytes: number;
    slow: number;
    eventDrops: number;
    restarts: number;
  };
  addedPermissions?: string[];
  changelog?: string;
}

interface CatalogueFixture {
  item: Omit<CatalogueEntry, "installed" | "installedVersion" | "updateAvailable">;
  manifest: Record<string, unknown>;
}

export interface MockSourcePlugin {
  id: string;
  name: string;
  enabled: boolean;
  streamsOn: boolean;
  rolesOff: string[];
  source?: { class?: string; abilities?: string[]; limits?: Record<string, number> };
  version: string;
}

export interface MockMetadataSourcePlugin {
  id: string;
  name: string;
  enabled: boolean;
  mediaTypes: string[];
  episodeOrders?: string[];
}

interface Fixture {
  detail: PluginDetail;
  settings: Record<string, unknown>;
  schema: Record<string, unknown>;
  descriptors: Descriptor[];
  journal: Record<string, unknown>[];
  shadowJournal: Record<string, unknown>[];
  logs: string[];
  calls: Record<string, unknown>[];
}

const NOW = 1_762_000_000;

function makeCatalogueFixture(spec: {
  id: string;
  name: string;
  version: string;
  kind: string;
  category: string;
  summary: string;
  description?: string;
  author: string;
  repo: string;
  license?: string;
  capabilities: string[];
  permissions: DeclaredPermissions;
  permissionLines: string[];
  sha256: string;
  contributes?: Record<string, unknown>;
}): CatalogueFixture {
  const artifactUrl = `${spec.repo}/releases/download/v${spec.version}/${spec.id}-${spec.version}.etherpkg`;
  return {
    item: {
      id: spec.id,
      name: spec.name,
      summary: spec.summary,
      description: spec.description,
      kind: spec.kind,
      category: spec.category,
      repo: spec.repo,
      author: spec.author,
      license: spec.license ?? "MIT",
      capabilities: spec.capabilities,
      permissions: spec.permissions,
      versions: [
        {
          version: spec.version,
          url: artifactUrl,
          sha256: spec.sha256,
          releasedAt: "2026-11-16T00:00:00Z",
          minEther: "0.3.14",
        },
      ],
      latestVersion: spec.version,
      artifactUrl,
      sha256: spec.sha256,
      permissionLines: spec.permissionLines,
    },
    manifest: {
      id: spec.id,
      version: spec.version,
      name: spec.name,
      description: spec.description,
      ether: {
        protocol: 1,
        kind: spec.kind,
        summary: spec.summary,
        author: { name: spec.author, url: spec.repo },
        repo: spec.repo,
        license: spec.license ?? "MIT",
        capabilities: spec.capabilities,
        permissions: spec.permissions,
        contributes: spec.contributes ?? {},
      },
    },
  };
}

function catalogueFixtures(): CatalogueFixture[] {
  return [
    makeCatalogueFixture({
      id: "community.plutotv.ether",
      name: "Pluto TV",
      version: "1.3.0",
      kind: "livetv_source",
      category: "live_tv",
      summary: "Free Pluto TV channels with their guide",
      description: "Adds regional Pluto TV live channels and a six-day programme guide.",
      author: "Ether Community",
      repo: "https://github.com/ether-plugins/pluto",
      capabilities: ["livetv_channels"],
      permissions: { network: ["api.pluto.tv", "*.pluto.tv"] },
      permissionLines: ["Connects to api.pluto.tv", "Connects to *.pluto.tv"],
      sha256: "1111111111111111111111111111111111111111111111111111111111111111",
      contributes: { channels: { refresh: "6h", test: true } },
    }),
    makeCatalogueFixture({
      id: "community.subdl.subtitles",
      name: "SubDL Subtitles",
      version: "1.1.0",
      kind: "integration",
      category: "subtitles",
      summary: "Regional subtitles fetched on demand when picked",
      description: "Searches SubDL for subtitles in your preferred languages when a viewer asks.",
      author: "Ether Community",
      repo: "https://github.com/ether-plugins/subdl",
      capabilities: ["subtitles"],
      permissions: { network: ["api.subdl.com"], secrets: ["apiKey"] },
      permissionLines: ["Connects to api.subdl.com", "Stores an access token"],
      sha256: "2222222222222222222222222222222222222222222222222222222222222222",
      contributes: {
        subtitles: { languages: "any", formats: ["srt", "vtt"] },
        integration: {
          category: "subtitles",
          adds: ["On-demand regional subtitles"],
          connect: "fields",
          test: true,
        },
      },
    }),
    makeCatalogueFixture({
      id: "community.homeassistant.notify",
      name: "Home Assistant",
      version: "0.9.0",
      kind: "notification_channel",
      category: "automation",
      summary: "Sends household alerts and playback events to Home Assistant",
      description: "Delivers playback and release events to your Home Assistant webhook.",
      author: "Ether Community",
      repo: "https://github.com/ether-plugins/homeassistant",
      capabilities: ["notify", "events"],
      permissions: { network: ["homeassistant.local"], secrets: ["webhookToken"] },
      permissionLines: [
        "Connects to homeassistant.local",
        "Gets play and new-release events",
        "Stores an access token",
      ],
      sha256: "4444444444444444444444444444444444444444444444444444444444444444",
      contributes: {
        notification: { sendTest: true, formats: ["text"] },
        events: { subscribe: ["playback.started", "playback.stopped"] },
      },
    }),
  ];
}

/** An installed Stremio add-on (no ether block) and its roles. */
function addonDetail(
  id: string,
  name: string,
  host: string,
  roles: { role: string; on: boolean }[],
): PluginDetail {
  return {
    id,
    name,
    version: "1.0.0",
    summary: `${name} streams and catalogs`,
    enabled: true,
    verified: false,
    shadow: false,
    autoUpdate: false,
    health: "ok",
    capabilities: roles.filter((r) => r.on).map((r) => r.role),
    sourceKind: "url",
    stremioOnly: true,
    installedAt: NOW - 86400 * 3,
    roles,
    host,
    manifest: { id: "org.example.addon", version: "1.0.0", name, types: ["movie", "series"] },
    permissions: {
      lines: ["Connects to the plugin address you gave"],
      declared: {},
      grants: {},
      needsViewers: false,
      needsFolders: false,
    },
    healthDetail: { status: "ok", restarts: 0, slow: 0, drops: 0, observed: {}, egressBytes: 0 },
    privacy: { declaredHosts: [host], observedHosts: { [host]: 12 } },
    impact: {
      calls: 12,
      errors: 0,
      p50Ms: 900,
      p95Ms: 2400,
      egressBytes: 0,
      kvBytes: 0,
      slow: 0,
      eventDrops: 0,
      restarts: 0,
    },
  };
}

/** An installed stream_source plugin, shown on Sources › Indexers. */
function sourcePluginFixture(spec: {
  id: string;
  name: string;
  version: string;
  summary: string;
  source: { class: string; abilities: string[]; limits?: Record<string, number> };
  hosts: string[];
  calls: number;
  p50Ms: number;
}): Fixture {
  const manifest = {
    id: spec.id,
    version: spec.version,
    name: spec.name,
    ether: {
      protocol: 1,
      kind: "source",
      summary: spec.summary,
      capabilities: ["stream_source"],
      runtime: { kind: "hosted" },
      permissions: { network: spec.hosts },
      contributes: { source: spec.source },
    },
  };
  return {
    detail: {
      id: spec.id,
      name: spec.name,
      version: spec.version,
      kind: "source",
      summary: spec.summary,
      enabled: true,
      verified: true,
      shadow: false,
      autoUpdate: true,
      health: "ok",
      capabilities: ["stream_source"],
      roles: [{ role: "stream_source", on: true }],
      sourceKind: "catalogue",
      installedAt: NOW - 86400 * 9,
      manifest,
      permissions: {
        lines: spec.hosts.map((h) => `Connects to ${h}`),
        declared: { network: spec.hosts },
        grants: {},
        needsViewers: false,
        needsFolders: false,
      },
      healthDetail: { status: "ok", restarts: 0, slow: 0, drops: 0, observed: {}, egressBytes: 0 },
      privacy: { declaredHosts: spec.hosts, observedHosts: {} },
      impact: {
        calls: spec.calls,
        errors: 0,
        p50Ms: spec.p50Ms,
        p95Ms: spec.p50Ms * 3,
        egressBytes: 0,
        kvBytes: 0,
        slow: 0,
        eventDrops: 0,
        restarts: 0,
      },
    } as unknown as PluginDetail,
    settings: {},
    schema: {},
    descriptors: [
      {
        kind: "sourceKind",
        id: `plugin:${spec.id}/stream`,
        owner: spec.id,
        label: { resolved: spec.name, plugin: spec.id },
        order: 100,
        meta: { ...spec.source },
      },
    ],
    journal: [],
    shadowJournal: [],
    logs: [],
    calls: [],
  };
}

function fixturePlugins(): Fixture[] {
  const pluto: PluginDetail = {
    id: "community.plutotv.ether",
    name: "Pluto TV",
    version: "1.2.0",
    prevVersion: "1.1.0",
    kind: "livetv_source",
    summary: "Free Pluto TV channels with their guide",
    enabled: true,
    verified: true,
    shadow: false,
    autoUpdate: true,
    updateVersion: "1.3.0",
    health: "ok",
    capabilities: ["livetv_channels"],
    sourceKind: "catalogue",
    installedAt: NOW - 86400 * 30,
    changelog: "Adds regional guide categories and faster channel refreshes.",
    manifest: {
      id: "community.plutotv.ether",
      version: "1.2.0",
      name: "Pluto TV",
      description: "Free Pluto TV channels with their guide.",
      types: ["tv"],
      ether: {
        protocol: 1,
        kind: "livetv_source",
        summary: "Free Pluto TV channels with their guide",
        author: { name: "Ether Community", url: "https://github.com/ether-plugins/pluto" },
        repo: "https://github.com/ether-plugins/pluto",
        license: "MIT",
        capabilities: ["livetv_channels"],
        permissions: { network: ["api.pluto.tv", "*.pluto.tv"], secrets: ["token"] },
        contributes: { channels: { refresh: "6h", test: true } },
      },
    },
    permissions: {
      lines: ["Connects to api.pluto.tv", "Connects to *.pluto.tv", "Stores an access token"],
      declared: { network: ["api.pluto.tv", "*.pluto.tv"], secrets: ["token"] },
      grants: {},
      needsViewers: false,
      needsFolders: false,
    },
    healthDetail: {
      status: "ok",
      restarts: 0,
      slow: 1,
      drops: 0,
      observed: { "api.pluto.tv": 42, "boot.pluto.tv": 6 },
      egressBytes: 1_200_000,
    },
    privacy: {
      declaredHosts: ["api.pluto.tv", "*.pluto.tv"],
      observedHosts: { "api.pluto.tv": 42, "boot.pluto.tv": 6 },
    },
    impact: {
      calls: 48,
      errors: 0,
      p50Ms: 180,
      p95Ms: 720,
      egressBytes: 1_200_000,
      kvBytes: 2048,
      slow: 1,
      eventDrops: 0,
      restarts: 0,
    },
    addedPermissions: ["Connects to ads.pluto.tv"],
  };
  const dub: PluginDetail = {
    id: "community.example.dub",
    name: "Dub language",
    version: "0.4.0",
    kind: "extension",
    summary: "Prefers releases dubbed in your language",
    enabled: true,
    verified: false,
    shadow: false,
    autoUpdate: false,
    health: "ok",
    capabilities: ["ranking_step", "rule_condition"],
    sourceKind: "url",
    installedAt: NOW - 86400 * 5,
    manifest: {
      id: "community.example.dub",
      version: "0.4.0",
      name: "Dub language",
      ether: {
        protocol: 1,
        kind: "extension",
        summary: "Prefers releases dubbed in your language",
        author: { name: "Alex Rivera", url: "https://github.com/example/dub" },
        repo: "https://github.com/example/dub",
        capabilities: ["ranking_step", "rule_condition"],
        runtime: { kind: "hosted", entry: "dist/plugin.js" },
        contributes: {
          rankingSteps: [{ key: "dub", label: "Dub language" }],
          ruleConditions: [{ key: "dubbed", label: "Dubbed" }],
        },
      },
    },
    permissions: {
      lines: ["Needs no access to your server or the network"],
      declared: {},
      grants: {},
      needsViewers: false,
      needsFolders: false,
    },
    healthDetail: { status: "ok", restarts: 0, slow: 0, drops: 0, observed: {}, egressBytes: 0 },
    privacy: { declaredHosts: [], observedHosts: {} },
    impact: {
      calls: 200,
      errors: 0,
      p50Ms: 1,
      p95Ms: 2,
      egressBytes: 0,
      kvBytes: 0,
      slow: 0,
      eventDrops: 0,
      restarts: 0,
    },
  };
  const wrapped: PluginDetail = {
    listItems: { requested: 100, granted: 100 },
    id: "community.example.wrapped",
    name: "Ether Wrapped",
    version: "1.0.1",
    prevVersion: "1.0.0",
    kind: "extension",
    summary: "Your year in viewing, with a shelf to match",
    enabled: true,
    verified: true,
    shadow: true,
    autoUpdate: false,
    health: "attention",
    capabilities: ["ui", "list_source", "events"],
    sourceKind: "catalogue",
    installedAt: NOW - 86400 * 12,
    manifest: {
      id: "community.example.wrapped",
      version: "1.0.1",
      name: "Ether Wrapped",
      ether: {
        protocol: 1,
        kind: "extension",
        summary: "Your year in viewing, with a shelf to match",
        author: { name: "Ether Community", url: "https://github.com/ether-plugins/wrapped" },
        repo: "https://github.com/ether-plugins/wrapped",
        capabilities: ["ui", "list_source", "events"],
        permissions: {
          catalog: "read",
          viewers: { watch_history: "granted_viewers" },
          collections: "write",
        },
        contributes: {
          pages: [{ key: "wrapped", label: "Ether Wrapped", route: "/ether/view/wrapped" }],
          listSources: [
            {
              key: "wrapped",
              label: "Your year in viewing",
              catalog: "wrapped",
              maxItems: 100,
              refresh: "24h",
            },
          ],
          events: { subscribe: ["playback.completed"] },
        },
      },
    },
    permissions: {
      lines: [
        "Reads your catalogue",
        "Reads watch history",
        "Creates and updates collections",
        "Gets play and new-release events",
        "Syncs up to 100 titles per list",
      ],
      declared: {
        catalog: "read",
        viewers: { watch_history: "granted_viewers" },
        collections: "write",
      },
      grants: { viewers: [1] },
      needsViewers: true,
      needsFolders: false,
    },
    healthDetail: {
      status: "attention",
      reason: "Recent calls were slow.",
      lastError: "GET /ether/view/wrapped took 1900 ms",
      restarts: 1,
      slow: 3,
      drops: 2,
      observed: {},
      egressBytes: 0,
    },
    privacy: { declaredHosts: [], observedHosts: {} },
    impact: {
      calls: 31,
      errors: 1,
      p50Ms: 240,
      p95Ms: 1900,
      egressBytes: 0,
      kvBytes: 8192,
      slow: 3,
      eventDrops: 2,
      restarts: 1,
    },
  };
  const text = (plugin: string, s: string) => ({ resolved: s, plugin });
  // A remote plugin with a sidecar block: the console shows a ready command.
  const hass: PluginDetail = {
    id: "community.homeassistant.notify",
    name: "Home Assistant",
    version: "0.9.0",
    kind: "notification_channel",
    summary: "Sends household alerts and playback events to Home Assistant",
    enabled: true,
    verified: true,
    shadow: false,
    autoUpdate: false,
    health: "waiting",
    capabilities: ["notify", "events"],
    sourceKind: "url",
    installedAt: NOW - 86400,
    manifest: {
      id: "community.homeassistant.notify",
      version: "0.9.0",
      name: "Home Assistant",
      ether: {
        protocol: 1,
        kind: "notification_channel",
        summary: "Sends household alerts and playback events to Home Assistant",
        capabilities: ["notify", "events"],
        runtime: { kind: "remote" },
        sidecar: {
          docker: "ghcr.io/ether/home-assistant:0.9.0",
          docs: "https://docs.ether.video/plugins/sidecars",
        },
        permissions: { network: ["homeassistant.local"], secrets: ["webhookToken"] },
        contributes: {
          notification: { sendTest: true, formats: ["text"] },
          events: { subscribe: ["playback.started", "playback.stopped"] },
        },
      },
    },
    permissions: {
      lines: ["Connects to homeassistant.local", "Stores an access token"],
      declared: { network: ["homeassistant.local"], secrets: ["webhookToken"] },
      grants: {},
      needsViewers: false,
      needsFolders: false,
    },
    healthDetail: {
      status: "waiting",
      restarts: 0,
      slow: 0,
      drops: 0,
      observed: {},
      egressBytes: 0,
    },
    privacy: { declaredHosts: ["homeassistant.local"], observedHosts: {} },
    impact: {
      calls: 0,
      errors: 0,
      p50Ms: 0,
      p95Ms: 0,
      egressBytes: 0,
      kvBytes: 0,
      slow: 0,
      eventDrops: 0,
      restarts: 0,
    },
  };
  const streamAddon: Fixture = {
    detail: addonDetail("addon.mockstreams", "Community Streams", "addon.example", [
      { role: "stream_source", on: true },
      { role: "list_source", on: false },
    ]),
    settings: {},
    schema: {},
    descriptors: [],
    journal: [],
    shadowJournal: [],
    logs: [],
    calls: [],
  } as unknown as Fixture;

  const sports: PluginDetail = {
    id: "org.ether.sports",
    name: "Sports",
    version: "1.0.0",
    kind: "extension",
    summary: "Live scores, standings and schedules across your followed leagues.",
    enabled: true,
    verified: true,
    shadow: false,
    autoUpdate: true,
    health: "ok",
    capabilities: ["live_events"],
    roles: [{ role: "live_events", on: true }],
    installedAt: NOW - 86400 * 3,
    manifest: {
      id: "org.ether.sports",
      version: "1.0.0",
      name: "Sports",
      description: "Live scores, standings and schedules across your followed leagues.",
      ether: {
        protocol: 1,
        kind: "extension",
        summary: "Live scores, standings and schedules across your followed leagues.",
        capabilities: ["live_events"],
        author: { name: "Ether" },
        license: "MIT",
        runtime: { kind: "hosted", entry: "src/plugin.ts", limits: { memoryBytes: 67108864 } },
        permissions: {
          network: ["site.api.espn.com", "site.web.api.espn.com"],
        },
        contributes: {
          liveFeeds: [
            {
              id: "sports",
              title: "Live scores",
              minIntervalSec: 15,
              entityKinds: ["team", "driver"],
            },
          ],
          screens: [
            {
              id: "sports",
              title: "Sports",
              icon: "trophy",
              frontends: ["vela"],
              sections: [
                { id: "leagues", type: "leagues", feed: "sports" },
                { id: "live", type: "events", title: "Live now", feed: "sports" },
                { id: "today", type: "events", title: "Today", feed: "sports" },
              ],
            },
          ],
        },
      },
    },
    permissions: {
      lines: [
        "Connects to site.api.espn.com, site.web.api.espn.com",
        "Adds a screen: Sports",
        "Provides live event feeds",
      ],
      declared: { network: ["site.api.espn.com", "site.web.api.espn.com"] },
      grants: {},
      needsViewers: false,
      needsFolders: false,
    },
    healthDetail: {
      status: "ok",
      restarts: 0,
      slow: 0,
      drops: 0,
      lastOk: new Date(Date.now() - 12_000).toISOString(),
      observed: { "site.api.espn.com": 84, "site.web.api.espn.com": 14 },
      egressBytes: 428_000,
    },
    privacy: {
      declaredHosts: ["site.api.espn.com", "site.web.api.espn.com"],
      observedHosts: { "site.api.espn.com": 84, "site.web.api.espn.com": 14 },
    },
    impact: {
      calls: 98,
      errors: 0,
      p50Ms: 145,
      p95Ms: 410,
      egressBytes: 428_000,
      kvBytes: 24_576,
      slow: 0,
      eventDrops: 0,
      restarts: 0,
    },
  };

  const easynews = sourcePluginFixture({
    id: "community.easynews.source",
    name: "Easynews",
    version: "1.4.0",
    summary: "Streams Easynews search results directly over HTTPS",
    source: { class: "direct", abilities: ["search", "movie-search", "tv-search"] },
    hosts: ["members.easynews.com"],
    calls: 212,
    p50Ms: 380,
  });
  const animeTosho = sourcePluginFixture({
    id: "org.ether.examples.anime-tosho",
    name: "Anime Tosho",
    version: "0.6.1",
    summary: "Searches the Anime Tosho feed for anime releases",
    source: {
      class: "indexer",
      abilities: ["search"],
      limits: { dailySearches: 1000, dailyGrabs: 300 },
    },
    hosts: ["feed.animetosho.org"],
    calls: 64,
    p50Ms: 540,
  });

  return [
    {
      detail: {
        id: "ether.ldap",
        name: "LDAP and Active Directory",
        version: "0.1.0",
        kind: "integration",
        summary: "Sign in with an existing directory account",
        enabled: true,
        verified: true,
        shadow: false,
        autoUpdate: false,
        health: "ok",
        capabilities: ["sign_in"],
        sourceKind: "pkg",
        installedAt: 1762000000,
        manifest: {
          id: "ether.ldap",
          name: "LDAP and Active Directory",
          version: "0.1.0",
          description: "Sign in to Ether with an existing directory account.",
          ether: {
            protocol: 1,
            kind: "integration",
            summary: "Sign in with an existing directory account",
            author: {
              name: "Ether",
            },
            license: "MIT",
            runtime: {
              kind: "remote",
            },
            sidecar: {
              command: "ether-plugin-ldap",
            },
            capabilities: ["sign_in"],
            permissions: {
              secrets: ["bindPassword"],
            },
          },
        },
        permissions: {
          lines: ["Stores a directory search password"],
          declared: {
            secrets: ["bindPassword"],
          },
          grants: {},
          needsViewers: false,
          needsFolders: false,
        },
        healthDetail: {
          status: "ok",
          restarts: 0,
          slow: 0,
          drops: 0,
          egressBytes: 0,
        },
        privacy: {
          declaredHosts: [],
          observedHosts: {},
        },
        impact: {
          calls: 2,
          errors: 0,
          p50Ms: 42,
          p95Ms: 56,
          egressBytes: 0,
          kvBytes: 0,
          slow: 0,
          eventDrops: 0,
          restarts: 0,
        },
      },
      settings: {
        directory: "ad",
        servers: "ldaps://directory.example.net",
        userBase: "DC=example,DC=net",
        groupBase: "OU=Groups,DC=example,DC=net",
        bindDN: "CN=Ether Search,OU=Services,DC=example,DC=net",
        bindPassword: "••••",
        startTLS: true,
        nestedGroups: true,
        timeoutSeconds: 4,
      },
      schema: {
        groups: [
          {
            key: "connection",
            label: "Directory connection",
            fields: [
              { key: "servers", kind: "text", label: "Directory addresses", required: true },
              {
                key: "directory",
                kind: "select",
                label: "Directory type",
                default: "ldap",
                options: [
                  { value: "ldap", label: "OpenLDAP or LLDAP" },
                  { value: "ad", label: "Active Directory" },
                  { value: "freeipa", label: "FreeIPA" },
                ],
              },
              {
                key: "startTLS",
                kind: "bool",
                label: "Encrypt ldap:// connections",
                default: true,
              },
              { key: "caCertificate", kind: "textarea", label: "Trusted certificate (PEM)" },
              { key: "skipVerify", kind: "bool", label: "Skip certificate checks", default: false },
              { key: "bindDN", kind: "text", label: "Search account name (DN)" },
              { key: "bindPassword", kind: "secret", label: "Search account password" },
              {
                key: "timeoutSeconds",
                kind: "number",
                label: "Connection timeout in seconds",
                default: 4,
                min: 1,
                max: 15,
              },
            ],
          },
          {
            key: "accounts",
            label: "Account search",
            fields: [
              { key: "userBase", kind: "text", label: "Where to find accounts", required: true },
              { key: "userFilter", kind: "text", label: "Account search filter" },
              { key: "idAttribute", kind: "text", label: "Permanent account ID field" },
              {
                key: "nameAttribute",
                kind: "text",
                label: "Display name field",
                default: "displayName",
              },
              { key: "emailAttribute", kind: "text", label: "Email field", default: "mail" },
            ],
          },
          {
            key: "groups",
            label: "Group search",
            fields: [
              { key: "groupBase", kind: "text", label: "Where to find groups" },
              { key: "groupFilter", kind: "text", label: "Group search filter" },
              { key: "nestedGroups", kind: "bool", label: "Include parent groups", default: true },
            ],
          },
        ],
      },
      descriptors: [],
      journal: [],
      shadowJournal: [],
      logs: [],
      calls: [],
    },
    streamAddon,
    easynews,
    animeTosho,
    {
      detail: sports,
      settings: {
        leagues: ["nfl", "nba", "nhl", "f1", "epl", "mlb"],
        favoriteTeams: ["nba:bos"],
        region: "us",
      },
      schema: {
        groups: [
          {
            key: "general",
            label: "Feeds and teams",
            fields: [
              {
                key: "leagues",
                kind: "multiSelect",
                label: "Leagues",
                hint: "Leagues included in the live event feed.",
                options: [
                  { value: "nfl", label: "NFL" },
                  { value: "nba", label: "NBA" },
                  { value: "nhl", label: "NHL" },
                  { value: "mlb", label: "MLB" },
                  { value: "mls", label: "MLS" },
                  { value: "epl", label: "Premier League" },
                  { value: "laliga", label: "La Liga" },
                  { value: "bundesliga", label: "Bundesliga" },
                  { value: "seriea", label: "Serie A" },
                  { value: "ligue1", label: "Ligue 1" },
                  { value: "ucl", label: "UEFA Champions League" },
                  { value: "ncaaf", label: "College Football" },
                  { value: "ncaam", label: "Men's College Basketball" },
                  { value: "wnba", label: "WNBA" },
                  { value: "f1", label: "Formula 1" },
                  { value: "ufc", label: "UFC" },
                  { value: "pga", label: "PGA Tour" },
                ],
              },
              {
                key: "favoriteTeams",
                kind: "multiSelect",
                search: true,
                label: "Followed teams",
                hint: "Search teams to follow across leagues.",
                placeholder: "Search teams…",
              },
            ],
          },
          {
            key: "tuning",
            label: "Broadcast and polling",
            hint: "Rarely needed; defaults match league schedules.",
            advanced: true,
            fields: [
              {
                key: "region",
                kind: "select",
                label: "Broadcast region",
                options: [
                  { value: "us", label: "United States" },
                  { value: "ca", label: "Canada" },
                  { value: "gb", label: "United Kingdom" },
                  { value: "eu", label: "Europe" },
                  { value: "au", label: "Australia" },
                ],
              },
            ],
          },
        ],
      },
      descriptors: [],
      journal: [],
      shadowJournal: [],
      logs: ["info: polled 6 leagues (21 events cached)", "info: loaded 144 entities"],
      calls: [
        {
          id: 12,
          plugin: sports.id,
          route: "/ether/v1/live/sports/events",
          method: "GET",
          status: 200,
          ms: 142,
          created: new Date(Date.now() - 12_000).toISOString(),
        },
        {
          id: 11,
          plugin: sports.id,
          route: "/ether/v1/live/sports/entities",
          method: "GET",
          status: 200,
          ms: 215,
          created: new Date(Date.now() - 4 * 60_000).toISOString(),
        },
      ],
    },
    {
      detail: hass,
      settings: {},
      schema: {},
      descriptors: descriptorsFromManifest(hass.id, hass.name, hass.manifest),
      journal: [],
      shadowJournal: [],
      logs: [],
      calls: [],
    },
    {
      detail: pluto,
      settings: { region: "us", token: "Saved" },
      schema: {
        fields: [
          { key: "region", kind: "select", label: "Region", required: true },
          {
            key: "token",
            kind: "secret",
            label: "Access token",
            hint: "Optional token for regional channels.",
          },
        ],
      },
      descriptors: [
        {
          kind: "liveTVSource",
          id: "plugin:community.plutotv.ether/channels",
          owner: pluto.id,
          label: text(pluto.id, "Pluto TV"),
          meta: { refresh: "6h" },
        },
      ],
      journal: [],
      shadowJournal: [],
      logs: ["info: refreshed 214 channels", "info: guide covers 6 days"],
      calls: [
        {
          id: 2,
          plugin: pluto.id,
          route: "/ether/health",
          method: "GET",
          status: 200,
          ms: 120,
          created: "2026-11-01T10:00:00Z",
        },
        {
          id: 1,
          plugin: pluto.id,
          route: "/ether/channels.json",
          method: "GET",
          status: 200,
          ms: 640,
          created: "2026-11-01T06:00:00Z",
        },
      ],
    },
    {
      detail: dub,
      settings: { language: "fr" },
      schema: {
        fields: [{ key: "language", kind: "language", label: "Dub language", required: true }],
      },
      descriptors: [
        {
          kind: "rankingStep",
          id: "plugin:community.example.dub/dub",
          owner: dub.id,
          label: text(dub.id, "Dub language"),
          meta: {},
        },
        {
          kind: "ruleField",
          id: "plugin:community.example.dub/dubbed",
          owner: dub.id,
          label: text(dub.id, "Dubbed"),
          meta: {},
        },
      ],
      journal: [],
      shadowJournal: [],
      logs: ["info: loaded ranking step dub"],
      calls: [],
    },
    {
      detail: wrapped,
      settings: {},
      schema: {},
      descriptors: [
        // Fixture plugin contributions exercise every native console slot.
        ...[
          "title.panel",
          "viewer.tab",
          "dashboard.panel",
          "actionMenu.title",
          "actionMenu.viewer",
          "actionMenu.collection",
          "actionMenu.release",
        ].map((slot) => ({
          kind: "slot" as const,
          id: `plugin:${wrapped.id}/fixture-${slot}`,
          owner: wrapped.id,
          group: wrapped.name,
          label: text(wrapped.id, `Fixture ${slot}`),
          meta: {
            slot,
            key: `fixture-${slot}`,
            route: slot.startsWith("actionMenu.") ? undefined : "/ether/view/fixture",
            action: slot.startsWith("actionMenu.") ? "fixture" : undefined,
          },
        })),
        {
          kind: "page",
          id: "plugin:community.example.wrapped/wrapped",
          owner: wrapped.id,
          label: text(wrapped.id, "Ether Wrapped"),
          meta: { route: "/ether/view/wrapped" },
        },
        {
          kind: "collectionSource",
          id: "plugin:community.example.wrapped/wrapped",
          owner: wrapped.id,
          label: text(wrapped.id, "Your year in viewing"),
          meta: { catalog: "wrapped", maxItems: 100 },
        },
      ],
      journal: [
        {
          id: 1,
          plugin: wrapped.id,
          op: "collections.upsert",
          detail: "Your year in viewing",
          shadow: false,
          undone: false,
          created: "2026-10-30T09:00:00Z",
        },
      ],
      shadowJournal: [
        {
          id: 2,
          plugin: wrapped.id,
          op: "collections.upsert",
          detail: "Your year in viewing",
          shadow: true,
          undone: false,
          created: "2026-11-01T09:00:00Z",
        },
      ],
      logs: ["info: built the year shelf with 48 titles", "warn: poster lookup was slow"],
      calls: [
        {
          id: 1,
          plugin: wrapped.id,
          route: "/ether/view/wrapped",
          method: "GET",
          status: 200,
          ms: 1900,
          error: "",
          created: "2026-11-01T09:30:00Z",
        },
      ],
    },
  ];
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

function summary(d: PluginDetail): PluginSummary {
  const {
    manifest: _m,
    permissions: _p,
    blockedLocalHosts: _bl,
    pendingOperatorHosts: _po,
    healthDetail,
    privacy: _pr,
    impact: _i,
    addedPermissions: _a,
    changelog: _c,
    ...s
  } = d;
  return { ...s, health: healthDetail.status };
}

function mockOperatorHostCovers(approved: string[], candidate: string): boolean {
  const target = candidate.toLowerCase();
  const targetName = target.split(":")[0]!;
  return approved.some((entry) => {
    const clean = entry.toLowerCase();
    if (clean === target || clean === targetName) return true;
    if (clean.startsWith("*.")) {
      const suffix = clean.slice(1);
      return targetName.endsWith(suffix) && targetName.length > suffix.length;
    }
    return false;
  });
}

function extractMockSettingsHosts(
  settings: Record<string, unknown>,
  schema: Record<string, unknown>,
): string[] {
  const secretKeys = new Set(
    ((schema as { fields?: { key: string; kind?: string }[] }).fields ?? [])
      .filter((f) => f.kind === "secret")
      .map((f) => f.key),
  );
  const out: string[] = [];
  const seen = new Set<string>();
  const add = (host: string) => {
    const clean = host.trim().toLowerCase();
    if (!clean || clean === "*" || clean === "operator" || seen.has(clean)) return;
    seen.add(clean);
    out.push(clean);
  };
  for (const key of Object.keys(settings).sort()) {
    if (secretKeys.has(key)) continue;
    const raw = settings[key];
    const values = Array.isArray(raw) ? raw : [raw];
    for (const item of values) {
      if (typeof item !== "string" || !item.trim()) continue;
      if (/^https?:\/\//i.test(item.trim())) {
        try {
          const u = new URL(item.trim());
          if (u.host) add(u.host);
        } catch {
          // ignore malformed URL
        }
      } else if (/url|host|server|endpoint|address|domain/i.test(key)) {
        const candidate = item.trim().split(/[/?#\s]/)[0] ?? "";
        if (candidate.includes(".") || candidate.includes(":")) add(candidate);
      }
    }
  }
  return out;
}

function recomputePendingOperatorHosts(
  d: PluginDetail,
  settings: Record<string, unknown>,
  schema: Record<string, unknown>,
  blockedOperatorHosts: string[] = [],
) {
  if (!d.permissions.needsOperatorHosts) {
    d.pendingOperatorHosts = undefined;
    return;
  }
  const declaredFixed = ((d.permissions.declared.network as string[] | undefined) ?? []).filter(
    (h) => h !== "operator",
  );
  const approved = [...declaredFixed, ...(d.permissions.grants.operatorHosts ?? [])];
  const candidates = [...extractMockSettingsHosts(settings, schema), ...blockedOperatorHosts];
  const pending: string[] = [];
  const seen = new Set<string>();
  for (const host of candidates) {
    const lower = host.toLowerCase();
    if (seen.has(lower) || mockOperatorHostCovers(approved, lower)) continue;
    seen.add(lower);
    pending.push(lower);
  }
  d.pendingOperatorHosts = pending.length > 0 ? pending : undefined;
}

function descriptorsFromManifest(
  id: string,
  name: string,
  manifest: Record<string, unknown>,
): Descriptor[] {
  const text = (s: string) => ({ resolved: s, plugin: id });
  const ether = (manifest.ether ?? {}) as {
    kind?: string;
    capabilities?: string[];
    contributes?: {
      pages?: { key: string; label: string; route: string }[];
      slots?: { key: string; label: string; slot: string; route?: string; action?: string }[];
      listSources?: { key: string; label: string }[];
      rankingSteps?: { key: string; label: string }[];
      ruleConditions?: { key: string; label: string }[];
    };
  };
  const out: Descriptor[] = [];
  for (const p of ether.contributes?.pages ?? []) {
    out.push({
      kind: "page",
      id: `plugin:${id}/${p.key}`,
      owner: id,
      label: text(p.label),
      meta: { route: p.route },
    });
  }
  for (const slot of ether.contributes?.slots ?? []) {
    out.push({
      kind: "slot",
      id: `plugin:${id}/${slot.key}`,
      owner: id,
      group: name,
      label: text(slot.label),
      meta: { slot: slot.slot, key: slot.key, route: slot.route, action: slot.action },
    });
  }
  for (const ls of ether.contributes?.listSources ?? []) {
    out.push({
      kind: "collectionSource",
      id: `plugin:${id}/${ls.key}`,
      owner: id,
      label: text(ls.label),
      meta: {},
    });
  }
  for (const rs of ether.contributes?.rankingSteps ?? []) {
    out.push({
      kind: "rankingStep",
      id: `plugin:${id}/${rs.key}`,
      owner: id,
      label: text(rs.label),
      meta: {},
    });
  }
  if (ether.capabilities?.includes("livetv_channels")) {
    out.push({
      kind: "liveTVSource",
      id: `plugin:${id}/channels`,
      owner: id,
      label: text(name),
      meta: {},
    });
  }
  if (ether.capabilities?.includes("subtitles")) {
    out.push({
      kind: "subtitleProvider",
      id: `plugin:${id}/subtitles`,
      owner: id,
      label: text(name),
      meta: {},
    });
  }
  if (ether.capabilities?.includes("stream_source")) {
    out.push({
      kind: "sourceKind",
      id: `plugin:${id}/stream`,
      owner: id,
      label: text(name),
      meta: {},
    });
  }
  if (ether.capabilities?.includes("notify")) {
    out.push({
      kind: "channelKind",
      id: `plugin:${id}/notify`,
      owner: id,
      label: text(name),
      meta: {},
    });
  }
  if (out.length === 0) {
    out.push({
      kind: "page",
      id: `plugin:${id}/home`,
      owner: id,
      label: text(name),
      meta: { route: "/ether/view/home" },
    });
  }
  return out;
}

export function createPluginsMock(): {
  handle: ExtendHandler;
  descriptors: () => Descriptor[];
  pluginEnabled: (id: string) => boolean | undefined;
  sourcePlugins: () => MockSourcePlugin[];
  metadataSourcePlugins: () => MockMetadataSourcePlugin[];
  version: () => number;
} {
  let version = 1;
  const fixtures = fixturePlugins();
  const books = addonDetail("demo", "Open Library", "books.example", []);
  books.permissions.needsFolders = true;
  books.permissions.declared.folders = "read";
  books.manifest = {
    id: "demo",
    name: "Open Library",
    version: "1.0.0",
    ether: {
      protocol: 1,
      kind: "integration",
      contributes: {
        setup: { ...bookSetupCopy, steps: bookSetupSteps },
        mediaKinds: [
          {
            key: "book",
            label: "Books",
            library: { name: "Books" },
            levels: [{ key: "book", label: "Book", playable: true }],
            present: {},
            browse: { search: true },
            sync: { mode: "push" },
          },
        ],
      },
    },
  };
  const cinema = addonDetail("cinemeta", "Cinemeta", "catalogue.example", [
    { role: "list_source", on: true },
  ]);
  cinema.manifest = {
    ...cinema.manifest,
    catalogs: [
      { type: "movie", id: "popular", name: "Popular movies" },
      { type: "series", id: "popular", name: "Popular series" },
      { type: "movie", id: "classics", name: "Classic movies" },
    ],
    resources: ["catalog"],
  };
  const clips = addonDetail("demo-clips", "Studio Clips", "clips.example", []);
  clips.manifest = {
    id: clips.id,
    name: clips.name,
    version: clips.version,
    ether: {
      protocol: 1,
      kind: "integration",
      contributes: {
        mediaKinds: [
          {
            key: "clip",
            label: "Clips",
            library: { name: "Studio Clips" },
            levels: [{ key: "clip", label: "Clip", playable: true }],
            present: {},
            browse: { search: true },
            sync: { mode: "push" },
          },
        ],
      },
    },
  };
  for (const detail of [books, clips]) {
    detail.stremioOnly = false;
    detail.sourceKind = "studio";
    delete detail.host;
    delete detail.roles;
    fixtures.push({
      detail,
      settings: {},
      schema: {},
      descriptors: [],
      journal: [],
      shadowJournal: [],
      logs: [],
      calls: [],
    });
  }
  fixtures.push({
    detail: cinema,
    settings: {},
    schema: {},
    descriptors: [
      {
        kind: "collectionSource",
        id: "plugin:cinemeta/movie/popular",
        owner: "cinemeta",
        group: "Cinemeta",
        label: { resolved: "Popular movies · movie" },
        meta: { editor: "plugin", catalog: "movie/popular" },
      },
      {
        kind: "collectionSource",
        id: "plugin:cinemeta/series/popular",
        owner: "cinemeta",
        group: "Cinemeta",
        label: { resolved: "Popular series · series" },
        meta: { editor: "plugin", catalog: "series/popular" },
      },
      {
        kind: "collectionSource",
        id: "plugin:cinemeta/movie/classics",
        owner: "cinemeta",
        group: "Cinemeta",
        label: { resolved: "Classic movies · movie" },
        meta: { editor: "plugin", catalog: "movie/classics" },
      },
    ],
    journal: [],
    shadowJournal: [],
    logs: [],
    calls: [],
  });
  const pairings = new Map<
    string,
    { id: string; created: number; lastUsed: number; expires: number }[]
  >();
  const catalogue = catalogueFixtures();
  const bump = () => version++;
  const byId = (id: string) => fixtures.find((f) => f.detail.id === id);
  const studio = createStudioMock(() => bump());

  function searchCatalogue(q: URLSearchParams): CatalogueEntry[] {
    const query = (q.get("q") ?? q.get("query") ?? q.get("search") ?? "").trim().toLowerCase();
    const kind = (q.get("kind") ?? "").trim().toLowerCase();
    const category = (q.get("category") ?? "").trim().toLowerCase();
    const capability = (q.get("capability") ?? "").trim().toLowerCase();
    const out: CatalogueEntry[] = [];
    for (const entry of catalogue) {
      const e = entry.item;
      if (kind && e.kind.toLowerCase() !== kind) continue;
      if (category && (e.category ?? "").toLowerCase() !== category) continue;
      if (capability && !(e.capabilities ?? []).some((c) => c.toLowerCase() === capability))
        continue;
      if (query) {
        const hay = [e.id, e.name, e.summary, e.description ?? "", e.category ?? "", e.author ?? ""]
          .join(" ")
          .toLowerCase();
        if (!hay.includes(query)) continue;
      }
      const existing = byId(e.id);
      const installed = Boolean(existing);
      const installedVersion = existing?.detail.version;
      const updateAvailable = Boolean(
        existing && e.latestVersion && existing.detail.version !== e.latestVersion,
      );
      out.push({
        ...e,
        installed,
        installedVersion,
        updateAvailable: updateAvailable || undefined,
      });
    }
    return out;
  }

  function buildPreview(body: unknown) {
    const req = (body && typeof body === "object" ? body : {}) as {
      id?: string;
      version?: string;
      url?: string;
      kind?: string;
      manifest?: Record<string, unknown>;
    };
    const rawUrl = (req.url ?? "").trim();
    const lookupKey = req.kind === "catalogue" ? (req.id ?? rawUrl).trim() : rawUrl;
    const catMatch = lookupKey
      ? catalogue.find(
          (c) =>
            c.item.id === lookupKey ||
            c.item.artifactUrl === lookupKey ||
            (c.item.repo && c.item.repo.toLowerCase() === lookupKey.toLowerCase()),
        )
      : undefined;
    if (req.kind === "catalogue" && !catMatch) {
      return null;
    }
    if (catMatch) {
      const existing = byId(catMatch.item.id);
      const perms = catMatch.item.permissions ?? {};
      const needsViewers = Boolean(
        (perms.viewers?.identity && perms.viewers.identity !== "none") ||
        (perms.viewers?.watch_history && perms.viewers.watch_history !== "none") ||
        (perms.viewers?.write_watch_state && perms.viewers.write_watch_state !== "none"),
      );
      const needsFolders = perms.folders === "read";
      const needsOperatorHosts = Boolean(perms.network?.includes("operator"));
      return {
        manifest: catMatch.manifest,
        summary: catMatch.item.summary,
        icon: catMatch.item.icon,
        permissions: catMatch.item.permissionLines ?? [],
        needsViewers,
        needsFolders,
        needsOperatorHosts: needsOperatorHosts || undefined,
        verified: req.kind === "catalogue",
        stremioOnly: false,
        alreadyInstalled: Boolean(existing),
        installedVersion: existing?.detail.version,
      };
    }
    if (!rawUrl && !req.manifest) {
      // Uploaded .etherpkg binary body
      const man = {
        id: "community.example.pkg",
        version: "1.0.0",
        name: "Packaged plugin",
        ether: {
          protocol: 1,
          kind: "extension",
          summary: "Installed from a package file",
          capabilities: ["ui"],
          contributes: {
            pages: [{ key: "home", label: "Packaged plugin", route: "/ether/view/home" }],
          },
        },
      };
      return {
        manifest: man,
        permissions: ["Needs no access to your server or the network"],
        needsViewers: false,
        needsFolders: false,
        verified: false,
        stremioOnly: false,
      };
    }
    if (rawUrl.includes("lists")) {
      // A list plugin: the review shows how many titles each list syncs.
      return {
        manifest: {
          id: "community.example.anime-dubs",
          version: "1.2.0",
          name: "Anime dubs",
          ether: {
            protocol: 1,
            kind: "extension",
            summary: "Anime with an English dub, as lists for your libraries",
            author: { name: "Community author", url: rawUrl },
            capabilities: ["list_source"],
            permissions: { network: ["api.example-anime.org"] },
            contributes: {
              listSources: [
                {
                  key: "dubbed",
                  label: "Anime with an English dub",
                  catalog: "dubbed",
                  maxItems: 2000,
                },
              ],
            },
          },
        },
        permissions: ["Connects to api.example-anime.org", "Syncs up to 2,000 titles per list"],
        listItems: { requested: 2000, granted: 2000 },
        needsViewers: false,
        needsFolders: false,
        verified: false,
        stremioOnly: false,
      };
    }
    const isFolderUrl = rawUrl.includes("folder");
    const isViewerUrl = rawUrl.includes("viewer");
    const isOperatorUrl = rawUrl.includes("operator");
    const host = safeHost(rawUrl);
    const permissions = [
      isOperatorUrl ? "Connects to addresses you approve" : `Connects to ${host}`,
    ];
    if (isViewerUrl) permissions.push("Reads watch history");
    if (isFolderUrl) permissions.push("Reads folders you choose");
    const man = req.manifest ?? {
      id: isOperatorUrl ? "community.example.selfhosted" : "community.example.preview",
      version: "1.0.0",
      name: isOperatorUrl ? "Self-hosted connector" : "Preview plugin",
      ether: {
        protocol: 1,
        kind: "extension",
        summary: "A plugin from a link",
        author: { name: "Community author", url: rawUrl },
        capabilities: ["ui"],
        permissions: {
          network: [isOperatorUrl ? "operator" : host],
          ...(isViewerUrl ? { viewers: { watch_history: "granted_viewers" } } : {}),
          ...(isFolderUrl ? { folders: "read" } : {}),
        },
        contributes: {
          pages: [{ key: "home", label: "Preview plugin", route: "/ether/view/home" }],
        },
      },
    };
    const declaredNet =
      (man as { ether?: { permissions?: { network?: string[] } } }).ether?.permissions?.network ??
      [];
    const needsOperatorHosts = declaredNet.includes("operator");
    const pendingOperatorHosts =
      needsOperatorHosts && rawUrl.includes("default") ? ["library.example.com"] : undefined;
    return {
      manifest: man,
      permissions,
      needsViewers: isViewerUrl,
      needsFolders: isFolderUrl,
      needsOperatorHosts: needsOperatorHosts || undefined,
      pendingOperatorHosts,
      verified: false,
      stremioOnly: rawUrl.includes("stremio"),
    };
  }

  const runtimePolicy: {
    runtimeLimits: Record<string, unknown>;
    runtimeOverrides: Record<string, Record<string, unknown>>;
  } = { runtimeLimits: {}, runtimeOverrides: {} };

  const handle: ExtendHandler = (method, seg, q, body) => {
    if (seg[0] !== "plugins") return null;
    const studioResp = studio.handle(method, seg, q, body);
    if (studioResp) return studioResp;
    if (method === "GET" && seg.length === 1) {
      return json({ plugins: fixtures.map((f) => summary(f.detail)) });
    }
    if (
      (method === "GET" && seg[1] === "catalogue" && seg.length === 2) ||
      (method === "POST" && seg[1] === "catalogue" && seg[2] === "refresh" && seg.length === 3)
    ) {
      if (q.get("unconfigured") === "1") {
        return json({ entries: [], configured: false, fetchedAt: 0 });
      }
      if (q.get("empty") === "1") {
        return json({ entries: [], configured: true, fetchedAt: NOW });
      }
      return json({ entries: searchCatalogue(q), configured: true, fetchedAt: NOW });
    }
    if (method === "POST" && seg[1] === "addons" && seg[2] === "preview") {
      const url = String((body as { url?: string })?.url ?? "").trim();
      if (!/^(https?|stremio):\/\//.test(url)) {
        return json(
          { error: { code: "invalid", message: "That is not a plugin install link." } },
          400,
        );
      }
      const host = safeHost(url.replace(/^stremio:/, "https:"));
      const id = `addon.${host.replace(/[^a-z0-9]/gi, "")}`;
      const existing = byId(id);
      return json({
        id,
        name: existing?.detail.name ?? (host.split(".")[0] || "Plugin"),
        description: "Streams, catalogs and subtitles from one plugin.",
        version: "1.0.0",
        host,
        alreadyInstalled: Boolean(existing),
        roles: existing?.detail.roles ?? [
          { role: "stream_source", on: true },
          { role: "list_source", on: true },
          { role: "subtitles", on: true },
        ],
        catalogs: [
          { key: "catalog-top", type: "movie", id: "top", name: "Popular" },
          { key: "catalog-new", type: "series", id: "new", name: "New series" },
        ],
      });
    }
    if (method === "POST" && seg[1] === "addons" && seg.length === 2) {
      const req = (body ?? {}) as { url?: string; roles?: string[] };
      const host = safeHost(String(req.url ?? "").replace(/^stremio:/, "https:"));
      const id = `addon.${host.replace(/[^a-z0-9]/gi, "")}`;
      let f = byId(id);
      const offered = ["stream_source", "list_source", "subtitles"];
      if (!f) {
        f = {
          detail: addonDetail(
            id,
            host.split(".")[0] || "Plugin",
            host,
            offered.map((role) => ({ role, on: (req.roles ?? offered).includes(role) })),
          ),
          settings: {},
          schema: {},
          descriptors: [],
          journal: [],
          shadowJournal: [],
          logs: [],
          calls: [],
        } as unknown as Fixture;
        fixtures.push(f);
      } else {
        f.detail.roles = (f.detail.roles ?? []).map((r) => ({
          ...r,
          on: r.on || (req.roles ?? []).includes(r.role),
        }));
      }
      bump();
      return json(summary(f.detail));
    }
    if (method === "PUT" && seg[2] === "roles") {
      const f = byId(seg[1] ?? "");
      if (!f) return json({ error: { code: "not_found", message: "not found" } }, 404);
      const off = ((body ?? {}) as { off?: string[] }).off ?? [];
      f.detail.roles = (f.detail.roles ?? []).map((r) => ({ ...r, on: !off.includes(r.role) }));
      f.detail.capabilities = f.detail.roles.filter((r) => r.on).map((r) => r.role);
      bump();
      return json({ roles: f.detail.roles });
    }
    if (seg[1] === "runtime-limits" && seg.length === 2) {
      if (method === "PUT") {
        const req = (body ?? {}) as { plugin?: string; limits?: Record<string, unknown> };
        if (req.plugin) runtimePolicy.runtimeOverrides[req.plugin] = req.limits ?? {};
        else runtimePolicy.runtimeLimits = req.limits ?? {};
      }
      return json(runtimePolicy);
    }
    if (method === "POST" && seg[1] === "install" && seg[2] === "preview") {
      const req = (body && typeof body === "object" ? body : {}) as { url?: string };
      if (req.url === "invalid") {
        return json(
          {
            error: {
              code: "validation",
              message: "Could not read a plugin manifest from that address.",
              fields: [{ field: "url", message: "Enter a valid manifest or repository URL." }],
            },
          },
          400,
        );
      }
      const prev = buildPreview(body);
      if (!prev) {
        return json(
          { error: { code: "not_found", message: "That plugin is not in the catalogue." } },
          404,
        );
      }
      return json({ ...prev, reviewFingerprint: "0".repeat(64) });
    }
    if (method === "POST" && seg[1] === "install" && seg.length === 2) {
      const options =
        body instanceof FormData ? JSON.parse(String(body.get("options") ?? "{}")) : body;
      const req = (options && typeof options === "object" ? options : {}) as {
        id?: string;
        url?: string;
        kind?: string;
        lan?: boolean;
        grants?: PluginDetail["permissions"]["grants"];
        settings?: Record<string, unknown>;
        autoUpdate?: boolean;
        shadow?: boolean;
      };
      if (req.url === "invalid") {
        return json(
          {
            error: {
              code: "validation",
              message: "Preview a plugin first, then confirm.",
              fields: [],
            },
          },
          400,
        );
      }
      const prev = buildPreview(options);
      if (!prev) {
        return json(
          { error: { code: "not_found", message: "That plugin is not in the catalogue." } },
          404,
        );
      }
      const man = prev.manifest as {
        id: string;
        version: string;
        name: string;
        ether?: {
          kind?: string;
          summary?: string;
          icon?: string;
          capabilities?: string[];
          permissions?: Record<string, unknown>;
        };
      };
      const id = man.id || "community.example.preview";
      const name = man.name || "Preview plugin";
      const declared = (man.ether?.permissions ?? {}) as { network?: string[] };
      const rawIcon = (prev as { icon?: string }).icon ?? man.ether?.icon;
      const detail: PluginDetail = {
        id,
        name,
        version: man.version || "1.0.0",
        kind: man.ether?.kind ?? "extension",
        summary: man.ether?.summary ?? "A plugin from a link",
        icon: rawIcon && /^(https?:|data:|\/)/.test(rawIcon) ? rawIcon : undefined,
        enabled: true,
        verified: prev.verified,
        shadow: Boolean(req.shadow),
        autoUpdate: Boolean(req.autoUpdate),
        health: "ok",
        capabilities: man.ether?.capabilities ?? ["ui"],
        sourceKind: req.kind || (req.url ? "url" : "pkg"),
        stremioOnly: prev.stremioOnly,
        installedAt: NOW,
        manifest: prev.manifest,
        permissions: {
          lines: prev.permissions,
          declared: man.ether?.permissions ?? {},
          grants: req.grants ?? {},
          needsViewers: prev.needsViewers,
          needsFolders: prev.needsFolders,
          needsOperatorHosts: (prev as { needsOperatorHosts?: boolean }).needsOperatorHosts,
        },
        healthDetail: {
          status: "ok",
          restarts: 0,
          slow: 0,
          drops: 0,
          observed: {},
          egressBytes: 0,
        },
        privacy: {
          declaredHosts: declared.network ?? [],
          observedHosts: {},
        },
        impact: {
          calls: 0,
          errors: 0,
          p50Ms: 0,
          p95Ms: 0,
          egressBytes: 0,
          kvBytes: 0,
          slow: 0,
          eventDrops: 0,
          restarts: 0,
        },
      };
      const existingIdx = fixtures.findIndex((f) => f.detail.id === id);
      const defaultSchema = detail.permissions.needsOperatorHosts
        ? {
            fields: [
              { key: "serverUrl", kind: "url", label: "Server URL" },
              { key: "apiKey", kind: "secret", label: "API token" },
            ],
          }
        : {};
      recomputePendingOperatorHosts(
        detail,
        req.settings ?? {},
        defaultSchema,
        (prev as { pendingOperatorHosts?: string[] }).pendingOperatorHosts ?? [],
      );
      const newFixture: Fixture = {
        detail,
        settings: req.settings ?? {},
        schema: defaultSchema,
        descriptors: descriptorsFromManifest(id, name, prev.manifest),
        journal: [],
        shadowJournal: [],
        logs: [`info: installed ${name} ${detail.version}`],
        calls: [],
      };
      if (existingIdx >= 0) {
        fixtures[existingIdx] = newFixture;
      } else {
        fixtures.push(newFixture);
      }
      bump();
      return json(summary(detail), 201);
    }
    const f = byId(seg[1] ?? "");
    if (!f) {
      return json({ error: { code: "not_found", message: "That plugin is not installed." } }, 404);
    }
    const d = f.detail;
    if (method === "POST" && seg[2] === "pair") {
      return json({
        code: "PAIR-1234",
        expiresAt: new Date(Date.now() + 600000).toISOString(),
        tunnelUrl: "wss://ether.example.test/tunnel",
        exchangePath: "/api/plugins/pair/exchange",
      });
    }
    if (method === "GET" && seg[2] === "pairings")
      return json({ pairings: pairings.get(d.id) ?? [] });
    if (method === "DELETE" && seg[2] === "pairings" && seg[3]) {
      pairings.set(
        d.id,
        (pairings.get(d.id) ?? []).filter((p) => p.id !== seg[3]),
      );
      return json({ status: "revoked" });
    }
    if (method === "GET" && seg.length === 2) return json(d);
    if (method === "GET" && seg[2] === "settings") {
      return json({ settings: f.settings, schema: f.schema });
    }
    if (method === "PUT" && seg[2] === "settings") {
      const b = (body ?? {}) as { settings?: Record<string, unknown> };
      const incoming = b.settings ?? {};
      const schemaFields =
        (f.schema as { fields?: { key: string; kind?: string; required?: boolean }[] }).fields ??
        [];
      const fieldErrors: { field: string; message: string }[] = [];
      for (const sf of schemaFields) {
        const val = incoming[sf.key];
        if (
          (sf.required && (val === "" || val === undefined || val === null)) ||
          val === "invalid"
        ) {
          fieldErrors.push({
            field: `/${sf.key}`,
            message: val === "invalid" ? "This value is not supported." : "is required",
          });
        }
      }
      for (const [k, v] of Object.entries(incoming)) {
        if (v === "invalid" && !fieldErrors.some((e) => e.field === `/${k}`)) {
          fieldErrors.push({ field: `/${k}`, message: "This value is not supported." });
        }
      }
      if (fieldErrors.length > 0) {
        return json(
          {
            error: {
              code: "validation",
              message: "The plugin did not accept these settings.",
              fields: fieldErrors,
            },
          },
          400,
        );
      }
      const nextSettings: Record<string, unknown> = { ...incoming };
      for (const sf of schemaFields) {
        if (sf.kind === "secret" && nextSettings[sf.key] && nextSettings[sf.key] !== "") {
          nextSettings[sf.key] = "Saved";
        }
      }
      f.settings = nextSettings;
      recomputePendingOperatorHosts(d, f.settings, f.schema, d.pendingOperatorHosts ?? []);
      return json({ status: "saved" });
    }
    if (method === "POST" && seg[2] === "options") {
      if (seg[3] === "favoriteTeams") {
        const needle = (q.get("q") ?? "").trim().toLowerCase();
        const teams = [
          { value: "nba:bos", label: "Boston Celtics", hint: "NBA" },
          { value: "nba:lal", label: "Los Angeles Lakers", hint: "NBA" },
          { value: "nba:tor", label: "Toronto Raptors", hint: "NBA" },
          { value: "nhl:bos", label: "Boston Bruins", hint: "NHL" },
          { value: "nhl:tor", label: "Toronto Maple Leafs", hint: "NHL" },
          { value: "mlb:bos", label: "Boston Red Sox", hint: "MLB" },
          { value: "nfl:ne", label: "New England Patriots", hint: "NFL" },
          { value: "epl:ars", label: "Arsenal", hint: "Premier League" },
        ];
        return json({
          options: needle
            ? teams.filter(
                (t) =>
                  t.label.toLowerCase().includes(needle) ||
                  t.hint.toLowerCase().includes(needle) ||
                  t.value.toLowerCase().includes(needle),
              )
            : [],
        });
      }
      return json({
        options: [
          { value: "us", label: "United States" },
          { value: "ca", label: "Canada" },
          { value: "uk", label: "United Kingdom" },
        ],
      });
    }
    if (method === "POST" && seg[2] === "test") {
      return json({ ok: d.enabled, message: d.enabled ? "Works" : "Turned off", details: [] });
    }
    if (method === "POST" && seg[2] === "enable") {
      d.enabled = true;
      bump();
      return json({ status: "enabled" });
    }
    if (method === "POST" && seg[2] === "disable") {
      d.enabled = false;
      bump();
      return json({ status: "disabled" });
    }
    if (method === "PUT" && seg[2] === "grants") {
      const next = (body ?? {}) as PluginDetail["permissions"]["grants"];
      if (
        next.operatorHosts?.some(
          (h) => !h.trim() || h.trim() === "*" || h.trim().toLowerCase() === "operator",
        )
      ) {
        return json(
          {
            error: {
              code: "validation",
              message: "Approve a specific server address, not a wildcard.",
            },
          },
          400,
        );
      }
      if (next.localHosts && d.blockedLocalHosts?.length) {
        const allowed = new Set(next.localHosts.map((h) => h.toLowerCase()));
        d.blockedLocalHosts = d.blockedLocalHosts.filter(
          (b) => !allowed.has(b.toLowerCase()) && !allowed.has(b.toLowerCase().split(":")[0]!),
        );
      }
      d.permissions.grants = next;
      recomputePendingOperatorHosts(d, f.settings, f.schema, d.pendingOperatorHosts ?? []);
      return json({ status: "saved", grants: d.permissions.grants });
    }
    if (method === "POST" && seg[2] === "shadow") {
      d.shadow = Boolean((body as { shadow?: boolean } | null)?.shadow);
      return json({ shadow: d.shadow });
    }
    if (method === "GET" && seg[2] === "shadow") {
      return json({ entries: f.shadowJournal, count: f.shadowJournal.length });
    }
    if (method === "GET" && seg[2] === "auto-update") return json({ autoUpdate: d.autoUpdate });
    if (method === "PUT" && seg[2] === "auto-update") {
      d.autoUpdate = Boolean((body as { autoUpdate?: boolean } | null)?.autoUpdate);
      return json({ autoUpdate: d.autoUpdate });
    }
    if (method === "GET" && seg[2] === "journal") {
      const entries = q.get("shadow") === "1" ? f.shadowJournal : f.journal;
      return json({ entries });
    }
    if (method === "POST" && seg[2] === "undo") {
      const live = f.journal.filter((e) => !e.undone);
      for (const e of live) e.undone = true;
      return json({ undone: live.length });
    }
    if (method === "GET" && seg[2] === "logs") return json({ lines: f.logs });
    if (method === "GET" && seg[2] === "calls") return json({ calls: f.calls });
    if (method === "GET" && seg[2] === "jobs") return json([]);
    if (method === "GET" && seg[2] === "live-events") {
      const limit = Math.max(1, Math.min(50, Number(q.get("limit")) || 12));
      const failing =
        q.get("fail") === "1" ||
        (typeof window !== "undefined" &&
          new URLSearchParams(window.location.search).get("mockLiveFeedFail") === "1");
      return json(mockLiveEventsOverview(d, limit, failing));
    }
    if (method === "POST" && seg[2] === "update" && seg[3] === "check") {
      return json({
        updateAvailable: Boolean(d.updateVersion),
        version: d.updateVersion ?? d.version,
        addedPermissions: d.addedPermissions ?? [],
      });
    }
    if (method === "POST" && seg[2] === "update" && seg.length === 3) {
      const fromFile = body instanceof FormData;
      const options = fromFile ? JSON.parse(String(body.get("options") ?? "{}")) : body;
      const accept = fromFile
        ? options?.acceptAddedPermissions && options?.permissionConfirmation === "mock-file-access"
        : options?.acceptAddedPermissions;
      const nextVersion = fromFile ? (d.updateVersion ?? "2.0.0") : d.updateVersion;
      const added = fromFile ? ["Connects to api.example.com"] : (d.addedPermissions ?? []);
      if (!nextVersion) {
        return json({ error: { code: "error", message: "No update is waiting." } }, 400);
      }
      if (added.length > 0 && !accept) {
        return json(
          {
            error: {
              code: "permission_increase",
              message: "This update asks for more access. Review it, then confirm.",
              fields: added.map((a) => ({ field: "permissions", message: a })),
              confirmation: fromFile ? "mock-file-access" : undefined,
            },
          },
          409,
        );
      }
      d.prevVersion = d.version;
      d.version = nextVersion;
      d.updateVersion = undefined;
      d.addedPermissions = undefined;
      bump();
      return json(summary(d));
    }
    if (method === "POST" && seg[2] === "rollback") {
      if (!d.prevVersion) {
        return json(
          { error: { code: "error", message: "There is no earlier version to go back to." } },
          400,
        );
      }
      d.version = d.prevVersion;
      d.prevVersion = undefined;
      bump();
      return json(summary(d));
    }
    if (method === "DELETE" && seg.length === 2) {
      if (q.get("undo") === "1") {
        f.journal = [];
      }
      fixtures.splice(fixtures.indexOf(f), 1);
      bump();
      return json({ status: "removed" });
    }
    if (method === "POST" && seg[2] === "views") {
      return json({
        spec: {
          specVersion: 1,
          layout: "bare",
          header: [],
          body: [{ kind: "text", content: "Fixture plugin content" }],
        },
        data: {},
      });
    }
    if (method === "POST" && seg[2] === "actions") {
      return json({ toast: "Done" });
    }
    return null;
  };

  return {
    handle,
    pluginEnabled: (id) => byId(id)?.detail.enabled,
    // Installed plugins that offer a streams role, in name order like
    // plugins.Manager.List: the rows /indexer-order lists.
    sourcePlugins: () =>
      fixtures
        .filter(
          (f) =>
            f.detail.roles?.some((r) => r.role === "stream_source") ||
            f.detail.capabilities?.includes("stream_source"),
        )
        .map((f) => {
          const role = f.detail.roles?.find((r) => r.role === "stream_source");
          const ether = (f.detail.manifest as { ether?: { contributes?: { source?: unknown } } })
            .ether;
          return {
            id: f.detail.id,
            name: f.detail.name,
            enabled: f.detail.enabled,
            streamsOn: role ? role.on : true,
            rolesOff: (f.detail.roles ?? []).filter((r) => !r.on).map((r) => r.role),
            source: ether?.contributes?.source as MockSourcePlugin["source"],
            version: f.detail.version,
          };
        })
        .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id)),
    metadataSourcePlugins: () =>
      fixtures
        .flatMap((f) => {
          const meta = (
            f.detail.manifest as {
              ether?: {
                contributes?: {
                  metadata?: {
                    source?: boolean;
                    types?: string[];
                    episodeOrders?: string[];
                  };
                };
              };
            }
          ).ether?.contributes?.metadata;
          if (!meta?.source || !Array.isArray(meta.types) || meta.types.length === 0) {
            return [];
          }
          const role = f.detail.roles?.find((r) => r.role === "metadata");
          return [
            {
              id: f.detail.id,
              name: f.detail.name,
              enabled: f.detail.enabled && (role ? role.on : true),
              mediaTypes: meta.types,
              episodeOrders: meta.episodeOrders,
            },
          ];
        })
        .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id)),
    descriptors: () =>
      fixtures
        .filter((f) => f.detail.enabled)
        .flatMap((f) => [
          ...f.descriptors,
          // A Stremio add-on with its subtitles role on is a subtitle
          // provider, as on the real server.
          ...(f.detail.stremioOnly && f.detail.roles?.some((r) => r.role === "subtitles" && r.on)
            ? [
                {
                  kind: "subtitleProvider",
                  id: `plugin:${f.detail.id}/subtitles`,
                  owner: f.detail.id,
                  label: { resolved: f.detail.name },
                  meta: {},
                } satisfies Descriptor,
              ]
            : []),
        ]),
    version: () => version,
  };
}

function mockLiveEventsOverview(
  d: PluginDetail,
  limit: number,
  failing: boolean,
): PluginLiveEventsOverview {
  const roleOff = Boolean(d.roles?.some((r) => r.role === "live_events" && !r.on));
  const published = d.enabled && !d.shadow && !roleOff;
  const reason = !d.enabled
    ? "plugin_disabled"
    : d.shadow
      ? "shadow"
      : roleOff
        ? "capability_off"
        : "published";

  const ether = (d.manifest.ether ?? {}) as {
    contributes?: {
      liveFeeds?: { id: string; title?: string; minIntervalSec?: number; entityKinds?: string[] }[];
      screens?: {
        id: string;
        title?: string;
        icon?: string;
        feed?: string;
        frontends?: string[];
      }[];
    };
  };
  const declaredScreens = ether.contributes?.screens ?? [];
  const declaredFeeds = ether.contributes?.liveFeeds ?? [];

  const screens = declaredScreens.map((sc) => ({
    id: sc.id,
    title: sc.title || sc.id,
    icon: sc.icon,
    feed: sc.feed,
    frontends: (sc.frontends?.length ? sc.frontends : ["vela"]).map((feId) => ({
      id: feId,
      name: feId === "vela" ? "Vela" : feId,
      published,
      reason,
    })),
  }));

  if (d.id !== "org.ether.sports") {
    return {
      pluginId: d.id,
      feeds: declaredFeeds.map((lf) => ({
        id: lf.id,
        title: lf.title || lf.id,
        minIntervalSec: lf.minIntervalSec ?? 15,
        entityKinds: lf.entityKinds,
        active: published,
        health: { consecutiveErrors: 0, subscribers: 0, polling: false },
        eventCount: 0,
        liveCount: 0,
        upcomingCount: 0,
        leagues: [],
        entityTotal: 0,
      })),
      screens,
      events: [],
      totalEvents: 0,
      liveCount: 0,
      upcomingCount: 0,
    };
  }

  const nowMs = Date.now();
  const events: PluginLiveEventsOverview["events"] = [
    {
      id: "nfl-kc-buf",
      feed: "sports",
      title: "Kansas City Chiefs vs Buffalo Bills",
      league: { id: "nfl", name: "National Football League", abbr: "NFL" },
      status: { state: "in", detail: "4th · 2:14", period: 4, clock: "2:14", close: true },
      start: new Date(nowMs - 2 * 3600_000).toISOString(),
      competitors: [
        { id: "team:kc", name: "Kansas City Chiefs", abbr: "KC", score: "24", home: false },
        { id: "team:buf", name: "Buffalo Bills", abbr: "BUF", score: "21", home: true },
      ],
      watchCount: 3,
      watch: [
        {
          kind: "channel",
          channelId: "ch-cbs-buf",
          name: "CBS Buffalo HD",
          number: "4",
          live: true,
          confidence: 0.98,
          available: true,
          sourceName: "Home antenna",
          alternates: [
            {
              kind: "channel",
              channelId: "ch-cbs-ny",
              name: "CBS New York",
              number: "2",
              live: true,
              available: true,
              sourceName: "Home antenna",
            },
          ],
        },
        {
          kind: "channel",
          channelId: "ch-nfl-network",
          name: "NFL Network",
          number: "212",
          live: true,
          confidence: 0.82,
          available: true,
          sourceName: "Cable lineup",
        },
        {
          kind: "channel",
          channelId: "ch-cbs-kc",
          name: "CBS Kansas City",
          number: "5",
          live: true,
          confidence: 0.9,
          available: false,
          sourceName: "Cable lineup",
        },
      ],
    },
    {
      id: "nba-bos-lal",
      feed: "sports",
      title: "Boston Celtics vs Los Angeles Lakers",
      league: { id: "nba", name: "National Basketball Association", abbr: "NBA" },
      status: { state: "in", detail: "Q3 · 4:32", period: 3, clock: "4:32", close: true },
      start: new Date(nowMs - 75 * 60_000).toISOString(),
      competitors: [
        { id: "team:bos", name: "Boston Celtics", abbr: "BOS", score: "88", home: false },
        { id: "team:lal", name: "Los Angeles Lakers", abbr: "LAL", score: "84", home: true },
      ],
      watchCount: 1,
      watch: [
        {
          kind: "channel",
          channelId: "ch-espn",
          name: "ESPN HD",
          number: "206",
          live: true,
          available: true,
          sourceName: "Cable lineup",
        },
      ],
    },
    {
      id: "f1-lv-gp",
      feed: "sports",
      title: "Las Vegas Grand Prix",
      league: { id: "f1", name: "Formula 1", abbr: "F1" },
      status: { state: "in", detail: "Lap 38 / 50" },
      start: new Date(nowMs - 50 * 60_000).toISOString(),
      competitors: [],
      ranking: [
        { pos: 1, name: "Max Verstappen", detail: "1:33.412" },
        { pos: 2, name: "Lando Norris", detail: "+1.842s" },
      ],
      watchCount: 1,
    },
    {
      id: "nhl-tor-mtl",
      feed: "sports",
      title: "Toronto Maple Leafs vs Montreal Canadiens",
      league: { id: "nhl", name: "National Hockey League", abbr: "NHL" },
      status: { state: "pre", detail: "Tonight · 7:00 PM" },
      start: new Date(nowMs + 2 * 3600_000).toISOString(),
      competitors: [
        { id: "team:tor", name: "Toronto Maple Leafs", abbr: "TOR", home: false },
        { id: "team:mtl", name: "Montreal Canadiens", abbr: "MTL", home: true },
      ],
      watchCount: 2,
      watch: [
        {
          kind: "channel",
          channelId: "ch-sn-ontario",
          name: "Sportsnet Ontario",
          number: "406",
          live: false,
          available: true,
          sourceName: "Cable lineup",
        },
        { kind: "addon", name: "Hockey Night", live: false, confidence: 0.75, available: true },
      ],
    },
    {
      id: "nba-gsw-den",
      feed: "sports",
      title: "Golden State Warriors vs Denver Nuggets",
      league: { id: "nba", name: "National Basketball Association", abbr: "NBA" },
      status: { state: "pre", detail: "Tonight · 9:30 PM" },
      start: new Date(nowMs + 4 * 3600_000).toISOString(),
      competitors: [
        { id: "team:gsw", name: "Golden State Warriors", abbr: "GSW", home: false },
        { id: "team:den", name: "Denver Nuggets", abbr: "DEN", home: true },
      ],
      watchCount: 0,
    },
  ];

  const feedHealth = failing
    ? {
        lastPollAt: new Date(nowMs - 95_000).toISOString(),
        lastOkAt: new Date(nowMs - 12 * 60_000).toISOString(),
        lastError: "liveevents: upstream HTTP 503: site.api.espn.com unavailable",
        consecutiveErrors: 3,
        nextPollSec: 120,
        nextPollAt: new Date(nowMs + 25_000).toISOString(),
        subscribers: 1,
        polling: true,
      }
    : {
        lastPollAt: new Date(nowMs - 12_000).toISOString(),
        lastOkAt: new Date(nowMs - 12_000).toISOString(),
        consecutiveErrors: 0,
        nextPollSec: 15,
        nextPollAt: new Date(nowMs + 3_000).toISOString(),
        subscribers: 1,
        polling: published,
      };

  return {
    pluginId: d.id,
    feeds: [
      {
        id: "sports",
        title: "Live scores",
        minIntervalSec: 15,
        entityKinds: ["team", "driver"],
        active: published,
        health: feedHealth,
        eventCount: 21,
        liveCount: 3,
        upcomingCount: 2,
        leagues: [
          { id: "nba", name: "National Basketball Association", abbr: "NBA", eventCount: 6 },
          { id: "nhl", name: "National Hockey League", abbr: "NHL", eventCount: 5 },
          { id: "nfl", name: "National Football League", abbr: "NFL", eventCount: 4 },
          { id: "epl", name: "Premier League", abbr: "EPL", eventCount: 3 },
          { id: "mlb", name: "Major League Baseball", abbr: "MLB", eventCount: 2 },
          { id: "f1", name: "Formula 1", abbr: "F1", eventCount: 1 },
        ],
        entityCounts: { team: 124, driver: 20 },
        entityTotal: 144,
      },
    ],
    screens,
    events: events.slice(0, limit),
    totalEvents: 21,
    liveCount: 3,
    upcomingCount: 2,
  };
}

function safeHost(url: string): string {
  try {
    return new URL(url).hostname || "the address you gave";
  } catch {
    return "the address you gave";
  }
}
