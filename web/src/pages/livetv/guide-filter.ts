import type { LiveApp } from "./ChannelApps";
import { inOwnerGroup, type ChannelSummary } from "./model";

/** Apps the TV guide can preview: every Live TV app, plus Vela. */
export type GuideAppFilter = "all" | LiveApp | "vela";

/** The channel fields the guide's filters read. */
export type GuideFilterChannel = {
  id: string;
  enabled: boolean;
  group?: string;
  customGroup?: boolean;
  hiddenApps?: string[];
};

/** Whether one app's lineup includes this channel ("all" always does). */
export function channelSeenInApp(c: GuideFilterChannel, app: GuideAppFilter): boolean {
  return app === "all" || !(c.hiddenApps ?? []).includes(app);
}

/**
 * Group filter values: "" every group, "yours" the owner's own groups,
 * "provider" groups that came from a provider, "name:<group>" one group.
 */
export function channelInGroup(c: GuideFilterChannel, group: string): boolean {
  if (!group) return true;
  if (group === "yours") return Boolean(c.customGroup && c.group);
  if (group === "provider") return Boolean(c.group && !c.customGroup);
  if (group.startsWith("name:")) return c.group === group.slice(5);
  return true;
}

/** On-air channels one app and group selection gets, in lineup order. */
export function filterGuideChannels<C extends GuideFilterChannel>(
  channels: C[],
  filter: { app: GuideAppFilter; group: string },
): C[] {
  return channels.filter(
    (c) => c.enabled && channelSeenInApp(c, filter.app) && channelInGroup(c, filter.group),
  );
}

/** Distinct group names, split into the owner's own and providers'. */
export function groupGuideChannels(channels: GuideFilterChannel[]): {
  yours: string[];
  provider: string[];
} {
  const yours = new Set<string>();
  const provider = new Set<string>();
  for (const c of channels) {
    if (!c.group) continue;
    (c.customGroup ? yours : provider).add(c.group);
  }
  return { yours: [...yours].sort(), provider: [...provider].sort() };
}

export type ChannelScope =
  | { kind: "every" }
  | { kind: "ownerGroup"; id: string }
  | { kind: "virtual" }
  | { kind: "source"; sourceId: string }
  | { kind: "providerGroup"; sourceId: string; group: string }
  | { kind: "named"; filter: string };

export function scopeValue(scope: ChannelScope): string {
  switch (scope.kind) {
    case "every":
      return "";
    case "ownerGroup":
      return `owner:${scope.id}`;
    case "virtual":
      return "virtual";
    case "source":
      return `source:${scope.sourceId}`;
    case "providerGroup":
      return `provider:${JSON.stringify([scope.sourceId, scope.group])}`;
    case "named":
      return scope.filter;
  }
}

export function scopeFromValue(value: string): ChannelScope {
  if (value.startsWith("owner:")) return { kind: "ownerGroup", id: value.slice(6) };
  if (value === "virtual") return { kind: "virtual" };
  if (value.startsWith("source:")) return { kind: "source", sourceId: value.slice(7) };
  if (value.startsWith("provider:")) {
    try {
      const pair: unknown = JSON.parse(value.slice(9));
      if (Array.isArray(pair) && typeof pair[0] === "string" && typeof pair[1] === "string") {
        return { kind: "providerGroup", sourceId: pair[0], group: pair[1] };
      }
    } catch {
      return { kind: "every" };
    }
  }
  if (value === "provider" || value === "yours" || value.startsWith("name:")) {
    return { kind: "named", filter: value };
  }
  return { kind: "every" };
}

export function channelMatchesScope(channel: ChannelSummary, scope: ChannelScope): boolean {
  switch (scope.kind) {
    case "every":
      return true;
    case "ownerGroup":
      return inOwnerGroup(channel, scope.id);
    case "virtual":
      return channel.kind === "virtual";
    case "source":
      return channel.kind !== "virtual" && (channel.sourceId ?? "") === scope.sourceId;
    case "providerGroup":
      return (
        channel.kind !== "virtual" &&
        (channel.sourceId ?? "") === scope.sourceId &&
        (channel.group ?? "") === scope.group
      );
    case "named":
      return channelInGroup(channel, scope.filter);
  }
}
