type Preference = { groupId: string; specials: "first" | "last" | "hidden" };
type ReleasePreference = { mode: "automatic" | "tmdb" | "group"; groupId: string };

export const mockEpisodeGroups = [
  {
    id: "mock-story",
    name: "Story arcs",
    type: 5,
    description: "Episodes grouped by story.",
    episode_count: 12,
    group_count: 2,
  },
  {
    id: "mock-dvd",
    name: "DVD order",
    type: 3,
    description: "The order used on the home video release.",
    episode_count: 12,
    group_count: 1,
  },
];

export function createMetadataEpisodeOrders() {
  const preferences = new Map<string, Preference>();
  const releasePreferences = new Map<string, ReleasePreference>();
  const aired: Preference = { groupId: "", specials: "last" };

  function preference(show: string, viewer: string) {
    const owner = preferences.get(`${show}/0`) ?? aired;
    if (viewer === "0") return owner;
    return preferences.get(`${show}/${viewer}`) ?? { ...owner, inherited: true };
  }

  return function handle(method: string, path: string, body: unknown) {
    const route =
      /^\/metadata\/shows\/([^/]+)\/(groups|release-numbering|users\/(\d+)(\/preview)?)$/.exec(
        path,
      );
    if (!route?.[1]) return;
    const [, show, action, viewer, preview] = route;
    if (method === "GET" && action === "groups") return Response.json(mockEpisodeGroups);
    if (action === "release-numbering") {
      if (method === "PUT") releasePreferences.set(show, body as ReleasePreference);
      return Response.json(releasePreferences.get(show) ?? { mode: "automatic", groupId: "" });
    }

    if (!viewer) return;
    const key = `${show}/${viewer}`;
    if (method === "PUT") preferences.set(key, body as Preference);
    if (method === "DELETE") preferences.delete(key);
    const current = preference(show, viewer);
    if (method === "POST" && preview) {
      const episodes = ["First Light", "The Crossing", "A Place to Land", "The Way Home"];
      const order = current.groupId ? [0, 2, 1, 3] : [0, 1, 2, 3];
      return Response.json(
        order.map((index, position) => ({
          key: `${show}-${index + 1}`,
          title: episodes[index],
          canonicalSeason: 1,
          canonicalEpisode: index + 1,
          group:
            mockEpisodeGroups.find((group) => group.id === current.groupId)?.name ?? "Season 1",
          index: position + 1,
        })),
      );
    }
    return Response.json(current);
  };
}
