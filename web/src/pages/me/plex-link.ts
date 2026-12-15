// Both viewer flows must poll the Plex link with a CSRF-protected POST.
export function pollPlexLink(
  post: (path: string, body: object) => Promise<{ done: boolean }>,
  handle: string,
) {
  return post(`/link/plex/${encodeURIComponent(handle)}`, {});
}
