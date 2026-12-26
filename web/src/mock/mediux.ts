import type {
  MediuxApplication,
  MediuxAsset,
  MediuxAssetKind,
  MediuxPreview,
  MediuxSetCard,
  MediuxSetType,
} from "../lib/mediux";

/**
 * Fake MediUX backend for `pnpm dev:mock` and console tests. It follows the
 * agreed #1760 contract: browse, preview, apply, per-image revert and sync,
 * with images as generated placeholders (no real MediUX artwork is bundled).
 */

type Target = { key: string; title: string; type: "movie" | "show" | string; seasons?: number[] };

type Reply = { status: number; body: unknown } | undefined;

const PALETTES = [
  ["#1f3a2e", "#6b7f4a", "#e2b77a"],
  ["#1b2238", "#4b3f72", "#d98b5f"],
  ["#2a1d1d", "#7a3b2e", "#f1c27d"],
];

function art(label: string, sub: string, landscape: boolean, palette = 0): string {
  const [a, b, c] = PALETTES[palette % PALETTES.length]!;
  const w = landscape ? 640 : 400;
  const h = landscape ? 360 : 600;
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}"><defs><linearGradient id="g" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="${b}"/><stop offset="0.55" stop-color="${c}" stop-opacity="0.55"/><stop offset="1" stop-color="${a}"/></linearGradient></defs><rect width="100%" height="100%" fill="url(#g)"/><text x="50%" y="${landscape ? 62 : 80}%" fill="#fff" font-family="Impact,Arial Black,sans-serif" font-size="${landscape ? 44 : 46}" text-anchor="middle">${escapeXml(label.toUpperCase())}</text><text x="50%" y="${landscape ? 76 : 88}%" fill="#ffffffcc" font-family="Arial,sans-serif" font-size="20" text-anchor="middle">${escapeXml(sub)}</text></svg>`;
  return `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg)}`;
}

function escapeXml(s: string) {
  return s.replace(/[<>&"']/g, (ch) => `&#${ch.charCodeAt(0)};`);
}

const CREATORS: { setId: string; username: string; textless?: boolean; palette: number }[] = [
  { setId: "18492", username: "RedHeadJedi", palette: 0 },
  { setId: "20311", username: "DIIIVOY", palette: 1 },
  { setId: "9921", username: "willtong93", textless: true, palette: 2 },
];

const EPISODES_PER_SEASON: Record<number, number> = { 0: 2, 1: 9, 2: 7 };

export function createMediuxMock(resolve: (key: string) => Target | null) {
  const applications = new Map<string, MediuxApplication>();
  const previews = new Map<
    string,
    MediuxPreview & { targetKey: string; versions: Map<string, number> }
  >();
  let nextPreview = 1;
  let clock = 0;
  // Each image slot's version; previews remember the versions they saw.
  const versions = new Map<string, number>();
  const slotOf = (kind: string, targetKey: string) => `${targetKey}/${kind}`;
  const bump = (slot: string) => versions.set(slot, (versions.get(slot) ?? 0) + 1);
  const choices = new Map<string, string>();
  const newestFirst = () => [...applications.values()].reverse();

  const seasonsOf = (target: Target) =>
    target.type === "show" ? (target.seasons?.length ? target.seasons : [0, 1, 2]) : [];

  function assetsFor(target: Target, setId: string, palette: number, textless?: boolean) {
    const out: MediuxAsset[] = [];
    const titled = !textless;
    const label = textless ? "" : target.title;
    const add = (
      kind: MediuxAssetKind,
      id: string,
      targetLabel: string,
      image: string,
      extra: Partial<MediuxAsset> = {},
    ) =>
      out.push({
        id: `${setId}:${id}`,
        setId,
        kind,
        targetKey: `${target.key}`,
        targetLabel,
        imageUrl: image,
        fullUrl: image,
        titled,
        allowed: true,
        current: {
          imageUrl: art("", "Current", kind === "backdrop" || kind === "title_card", 1),
          source: "automatic",
        },
        ...extra,
      });
    add("poster", "poster", "Poster", art(label, "", false, palette));
    add("backdrop", "backdrop", "Backdrop", art("", "", true, palette), { titled: false });
    for (const season of seasonsOf(target)) {
      const name = season === 0 ? "Specials" : `Season ${season}`;
      add("season_poster", `s${season}`, name, art(label, name, false, palette), {
        seasonNumber: season,
        targetKey: `${target.key}:s${season}`,
      });
    }
    for (const season of seasonsOf(target)) {
      const count = EPISODES_PER_SEASON[season] ?? 6;
      for (let e = 1; e <= count; e++) {
        const code = `S${String(season).padStart(2, "0")}E${String(e).padStart(2, "0")}`;
        add("title_card", `s${season}e${e}`, code, art(label, code, true, palette), {
          seasonNumber: season,
          episodeNumber: e,
          targetKey: `${target.key}:${code}`,
          // One special has no matching episode in the library.
          ...(season === 0 && e === 2
            ? { allowed: false, reason: "not_in_library", targetKey: undefined }
            : {}),
        });
      }
    }
    if (target.type === "movie" || target.type === "show")
      add("logo", "logo", "ClearLogo", art(target.title, "", true, palette), { titled: true });
    return out;
  }

  function cardFor(target: Target, c: (typeof CREATORS)[number]): MediuxSetCard {
    const assets = assetsFor(target, c.setId, c.palette, c.textless);
    const count = (k: MediuxAssetKind) => assets.filter((a) => a.kind === k).length;
    const setType: MediuxSetType = target.type === "show" ? "show" : "movie";
    const thumbs = [
      assets.find((a) => a.kind === "poster"),
      assets.find((a) => a.kind === "season_poster" && a.seasonNumber === 1),
      assets.find((a) => a.kind === "title_card" && a.seasonNumber === 1),
      assets.find((a) => a.kind === "backdrop"),
    ]
      .filter((a): a is MediuxAsset => Boolean(a))
      .map((a) => ({ kind: a.kind, label: a.targetLabel, imageUrl: a.imageUrl }));
    const app = newestFirst().find(
      (x) => x.setId === c.setId && x.assets.some((a) => a.targetKey.startsWith(target.key)),
    );
    return {
      setId: c.setId,
      setType,
      title: target.title,
      creator: { username: c.username },
      languages: c.textless ? ["xx"] : ["en"],
      textless: c.textless,
      popularity: 100 - Number(c.setId) / 1000,
      dateUpdated: "2026-12-01",
      counts: {
        poster: count("poster"),
        backdrop: count("backdrop"),
        seasonPosters: count("season_poster"),
        titleCards: count("title_card"),
        logo: count("logo"),
      },
      thumbs,
      application: app
        ? { id: app.id, autoSync: app.autoSync, skipTitleOverlays: app.skipTitleOverlays }
        : undefined,
    };
  }

  function preview(target: Target, setId: string, setType?: MediuxSetType) {
    const creator = CREATORS.find((c) => c.setId === setId) ?? {
      setId,
      username: "MediUX creator",
      palette: Number(setId) || 0,
    };
    const card = cardFor(target, creator);
    if (setType === "collection") card.setType = "collection";
    const p: MediuxPreview & { targetKey: string; versions: Map<string, number> } = {
      previewId: `pv${nextPreview++}`,
      set: card,
      assets: assetsFor(target, creator.setId, creator.palette, creator.textless).map((asset) => ({
        ...asset,
        creator: card.creator,
      })),
      syncAvailable: true,
      targetKey: target.key,
      versions: new Map(versions),
    };
    const app = newestFirst().find((a) => a.setId === setId);
    for (const asset of p.assets)
      asset.applied = app?.assets.some((x) => x.assetId === asset.id && x.status === "applied");
    previews.set(p.previewId, p);
    return p;
  }

  const err = (status: number, code: string, message: string, details?: unknown): Reply => ({
    status,
    body: { error: { code, message, details } },
  });

  function handle(method: string, path: string, query: URLSearchParams, body: unknown): Reply {
    if (!path.startsWith("/artwork/mediux/")) return undefined;
    const rest = path.slice("/artwork/mediux/".length);
    if (method === "GET" && rest === "sets") {
      const target = resolve(query.get("targetKey") ?? "");
      if (!target) return err(404, "not_found", "No such title");
      const q = (query.get("q") ?? "").toLowerCase();
      const creator = (query.get("creator") ?? "").toLowerCase();
      const language = query.get("language");
      const sets = CREATORS.filter(
        (c) =>
          (!q || c.username.toLowerCase().includes(q)) &&
          (!creator || c.username.toLowerCase().includes(creator)) &&
          (!language || (language === "xx" ? c.textless : !c.textless)),
      ).map((c) => cardFor(target, c));
      return { status: 200, body: { sets, nextCursor: null } };
    }
    if (method === "POST" && rest === "preview") {
      const b = body as { targetKey?: string; input: string; setType?: MediuxSetType };
      const target = resolve(b.targetKey ?? "");
      if (!target) return err(404, "not_found", "No such title");
      const input = String(b.input ?? "").trim();
      const id = /(\d{3,})/.exec(input)?.[1];
      if (!id) return err(400, "invalid_input", "Paste a MediUX link, set ID or YAML export.");
      if (/^\d+$/.test(input) && !b.setType && !CREATORS.some((c) => c.setId === input))
        return err(409, "ambiguous_input", "That ID matches more than one set.", {
          setTypes: ["show", "collection"],
        });
      const p = preview(target, id, b.setType);
      if (/ya?ml|^\w+:\s/m.test(input) && !/mediux\.io\/(show|movie|collection)-set/.test(input)) {
        // Pasted YAML: no MediUX set behind it, so setId "0" and no sync.
        p.syncAvailable = false;
        p.set = { ...p.set, setId: "0", application: undefined };
        p.assets = p.assets.map((a) => ({ ...a, id: `${p.previewId}:${a.id}`, setId: "0" }));
      }
      const { targetKey: _targetKey, versions: _versions, ...out } = p;
      return { status: 200, body: out };
    }
    if (method === "POST" && rest === "apply") {
      const b = body as {
        previewId: string;
        assetIds: string[];
        autoSync: boolean;
        skipTitleOverlays: boolean;
      };
      // As on the server, the preview ID becomes the application's ID: the same
      // choice again returns that record untouched, another choice is refused.
      const choice = JSON.stringify([[...b.assetIds].sort(), b.autoSync, b.skipTitleOverlays]);
      const used = applications.get(b.previewId);
      if (used)
        return choices.get(b.previewId) === choice
          ? { status: 200, body: { application: structuredClone(used), conflicts: [] } }
          : err(409, "edited_after", "Open a new preview before applying the set.", {
              conflicts: null,
            });
      const p = previews.get(b.previewId);
      if (!p) return err(410, "preview_expired", "This preview expired. Open the set again.");
      const chosen = p.assets.filter((a) => b.assetIds.includes(a.id));
      const slot = (a: MediuxAsset) => slotOf(a.kind, a.targetKey ?? p.targetKey);
      const conflicts = chosen
        .filter((a) => (versions.get(slot(a)) ?? 0) !== (p.versions.get(slot(a)) ?? 0))
        .map((a) => ({ assetId: a.id, reason: "edited_after" }));
      if (conflicts.length) return err(409, "edited_after", "Some artwork changed.", { conflicts });
      const id = p.previewId;
      const taken = new Set(chosen.map(slot));
      for (const slotKey of taken) bump(slotKey);
      for (const old of applications.values())
        for (const a of old.assets)
          if (a.status === "applied" && taken.has(slotOf(a.kind, a.targetKey)))
            a.status = "edited_after";
      const app: MediuxApplication = {
        id,
        setId: p.set.setId,
        setType: p.set.setType,
        creator: p.set.creator,
        title: p.set.title,
        appliedAt: new Date(Date.UTC(2026, 11, 21, 12, clock++)).toISOString(),
        dateUpdated: p.set.dateUpdated,
        autoSync: false,
        skipTitleOverlays: b.skipTitleOverlays,
        syncAvailable: p.syncAvailable,
        assets: chosen.map((a) => ({
          assetId: a.id,
          kind: a.kind,
          targetKey: a.targetKey ?? p.targetKey,
          targetLabel: a.targetLabel,
          imageUrl: a.imageUrl,
          creator: p.set.creator,
          status: "applied" as const,
        })),
      };
      applications.set(id, app);
      choices.set(id, choice);
      return { status: 200, body: { application: structuredClone(app), conflicts: [] } };
    }
    if (method === "GET" && rest === "applications") {
      const key = query.get("targetKey") ?? "";
      return {
        status: 200,
        body: newestFirst().filter((a) => a.assets.some((x) => x.targetKey.startsWith(key))),
      };
    }
    const m = /^applications\/([^/]+)(?:\/(sync|revert))?$/.exec(rest);
    if (m) {
      const app = applications.get(decodeURIComponent(m[1]!));
      if (!app) return err(404, "not_found", "No such application");
      if (method === "PATCH" && !m[2]) {
        const b = body as { skipTitleOverlays?: boolean };
        if (b.skipTitleOverlays !== undefined) app.skipTitleOverlays = b.skipTitleOverlays;
        return { status: 200, body: { application: app } };
      }
      if (method === "POST" && m[2] === "sync")
        return {
          status: 200,
          body: { application: app, preview: null, changed: 0, changedAssetIds: [], conflicts: [] },
        };
      if (method === "POST" && m[2] === "revert") {
        const ids = (body as { assetIds?: string[] }).assetIds ?? [];
        let restored = 0;
        for (const a of app.assets) {
          if (a.status === "applied" && (!ids.length || ids.includes(a.assetId))) {
            a.status = "reverted";
            bump(slotOf(a.kind, a.targetKey));
            restored++;
          }
        }
        if (!ids.length) app.autoSync = false;
        // Fully restored records stay, with nothing left to sync.
        if (app.assets.every((a) => a.status === "reverted")) {
          app.autoSync = false;
          app.syncAvailable = false;
        }
        return { status: 200, body: { application: app, restored, conflicts: [] } };
      }
    }
    return err(404, "not_found", "No such MediUX route");
  }

  /** Layers the overlay pipeline suppresses on titled MediUX art for this key. */
  function skippedLayers(key: string): string[] {
    for (const app of applications.values()) {
      if (!app.skipTitleOverlays) continue;
      if (
        app.assets.some((a) => a.status === "applied" && a.kind === "poster" && a.targetKey === key)
      )
        return ["logo", "vignette"];
    }
    return [];
  }

  return { handle, skippedLayers };
}
