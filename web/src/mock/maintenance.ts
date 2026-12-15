/**
 * Fake notification, connection-check and discovery endpoints for the
 * mock backend, so the server and maintenance pages render with real content.
 */

type Result = { status: number; body: unknown };

export function createMaintenance(hostedHealth = false) {
  const day = 86_400_000;
  const now = Date.now();
  const channels = [
    {
      id: "ch-discord",
      name: "Owner Discord",
      kind: "discord",
      enabled: true,
      events: ["playback.error", "provider.outage", "indexer.outage", "update.available"],
      secrets: { endpoint: "[configured]" },
      perMinute: 5,
      digestMinutes: 0,
    },
  ];
  let heartbeat = { enabled: false, endpoint: "" };
  const deliveries = Array.from({ length: 12 }, (_, i) => ({
    id: i + 1,
    channel: "ch-discord",
    created: Math.floor((now - i * 3.7 * 3_600_000) / 1000),
    status: i === 3 ? "failed: timeout" : i === 4 ? "failed" : "sent",
    ...(i === 4 ? { error: "Invalid notification data" } : {}),
  }));
  let newsletter = {
    enabled: true,
    weekday: 1,
    hour: 9,
    userId: 1,
    nextDue: Math.floor((now + 3 * day) / 1000),
    lastAttempt: Math.floor((now - 4 * day) / 1000),
    lastStatus: "sent",
  };
  let discovery: Record<string, unknown> = {
    enabled: true,
    plex: true,
    trakt: false,
    notify: true,
    prewarm: true,
    checkHours: 6,
    naturalSearch: true,
    recaps: false,
    subtitleTranslate: false,
    speechToText: false,
    overviewTranslate: false,
  };
  function applyDiscoverySave(incoming: Record<string, unknown>) {
    const next: Record<string, unknown> = { ...discovery, ...incoming };
    for (const [urlKey, statusKey] of [
      ["plexFriendsRssUrl", "plexFriendsRssStatus"],
      ["plexOwnerRssUrl", "plexOwnerRssStatus"],
    ] as const) {
      const raw = typeof next[urlKey] === "string" ? next[urlKey].trim() : "";
      if (!raw) {
        delete next[urlKey];
        delete next[statusKey];
      } else {
        next[urlKey] = "••••";
        next[statusKey] ??= {
          configured: true,
          lastRead: 0,
          imported: 0,
          unmatchedTitles: 0,
        };
      }
    }
    discovery = next;
  }
  const diagnostics = {
    compatibilityVersion: "1.43.4",
    latestPublicVersion: "1.43.4",
    steps: [
      {
        name: "Local discovery",
        state: "ok",
        detail: "Plex apps on your network find this server.",
        action: "",
      },
      {
        name: "Account access",
        state: "ok",
        detail: "The server is published to plex.tv under your account.",
        action: "",
      },
      {
        name: "Port forwarding",
        state: "warn",
        detail: "Plex couldn't reach 203.0.113.7:32400 from outside.",
        action: "Forward TCP 32400 on your router to this computer, or turn on UPnP.",
      },
      hostedHealth
        ? {
            name: "plex.direct certificate",
            state: "ok",
            detail: "Not needed. The HTTPS public URL provides TLS.",
            action: "",
          }
        : {
            name: "Secure connections",
            state: "ok",
            detail: "plex.direct certificate valid for 81 more days.",
            action: "",
          },
    ],
  };

  function handle(method: string, seg: string[], body: unknown): Result | null {
    const path = "/" + seg.join("/");
    const route = `${method} ${path}`;
    switch (route) {
      case "GET /notifications":
        return { status: 200, body: { channels, deliveries, crashWatcher: true } };
      case "GET /notifications/heartbeat":
        return { status: 200, body: heartbeat };
      case "PUT /notifications/heartbeat":
        heartbeat = { ...heartbeat, ...(body as object) };
        return { status: 200, body: { ok: true } };
      case "POST /notifications/heartbeat/test":
        return { status: 200, body: { sent: true } };
      case "GET /stats/newsletter/settings":
        return { status: 200, body: newsletter };
      case "PUT /stats/newsletter/settings":
        newsletter = { ...newsletter, ...(body as object) };
        return { status: 200, body: newsletter };
      case "GET /safety/diagnostics":
        return { status: 200, body: diagnostics };
      case "POST /safety/diagnostics/refresh":
        return { status: 200, body: { ok: true } };
      case "GET /discovery/settings":
        return { status: 200, body: discovery };
      case "PUT /discovery/settings":
        applyDiscoverySave((body ?? {}) as Record<string, unknown>);
        return { status: 200, body: discovery };
      case "POST /discovery/rss/sync": {
        const ts = Math.floor(Date.now() / 1000);
        for (const statusKey of ["plexFriendsRssStatus", "plexOwnerRssStatus"] as const) {
          const cur = discovery[statusKey] as Record<string, unknown> | undefined;
          if (cur?.configured) discovery[statusKey] = { ...cur, lastRead: ts };
        }
        return { status: 200, body: discovery };
      }
      case "POST /discovery/translate":
        return {
          status: 200,
          body: { summary: "Un insomniaque.", tagline: "Les eaux calmes." },
        };
      case "GET /discovery/ratings/settings":
        return { status: 200, body: { enabled: true, provider: "omdb" } };
    }
    if (method === "POST" && seg[0] === "notifications" && seg[2] === "test")
      return { status: 200, body: { sent: true } };
    if (method === "PUT" && seg[0] === "notifications" && seg[1]) {
      const c = body as (typeof channels)[number];
      const i = channels.findIndex((x) => x.id === seg[1]);
      if (i >= 0) channels[i] = c;
      else channels.push(c);
      return { status: 200, body: c };
    }
    if (method === "DELETE" && seg[0] === "notifications" && seg[1]) {
      const i = channels.findIndex((x) => x.id === seg[1]);
      if (i >= 0) channels.splice(i, 1);
      return { status: 200, body: { ok: true } };
    }
    return null;
  }

  return { handle, channels };
}
