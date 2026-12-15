const RATING_KEY_BASE = 1_000_000_000_000_000;
const EPISODE_SHOW_STRIDE = 10_000_000;
// Allocated episode keys open their own title detail, since the key doesn't encode the show.
const ALLOCATED_EPISODE_BASE = 9_007_199_000_000_000;
const ALLOCATED_EPISODE_END = ALLOCATED_EPISODE_BASE + 250_000_000;

export function releaseTitleHref(key: string) {
  const mockEpisode = /^(\d+)\.s\d+\.e\d+$/.exec(key);
  const ratingKey = Number(key);
  const kind = Math.floor(ratingKey / RATING_KEY_BASE);
  const packedEpisode = kind === 4;
  const episode = mockEpisode !== null || packedEpisode;
  const allocatedEpisode = ratingKey > ALLOCATED_EPISODE_BASE && ratingKey < ALLOCATED_EPISODE_END;
  const show =
    mockEpisode?.[1] ??
    (packedEpisode
      ? String(
          2 * RATING_KEY_BASE + Math.floor((ratingKey % RATING_KEY_BASE) / EPISODE_SHOW_STRIDE),
        )
      : null);
  const params = new URLSearchParams({ title: show ?? key, inspector: "availability" });
  if (episode) params.set("episode", key);
  return `/libraries/${episode || allocatedEpisode || kind === 2 ? 2 : 1}?${params}`;
}
