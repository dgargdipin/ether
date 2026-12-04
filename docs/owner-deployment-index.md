# Ether setup and code index

Start here when working on this deployment. This is a local fork of Ether
with TorBox streaming and owner-managed torrent overrides. The owner uses
Silo on Apple devices and Vela in the browser. Preserve compatibility with
installed clients by changing the server where possible. Use local source,
container state, and the user's playback evidence for investigation.

## Find the running code

| What | Where |
| --- | --- |
| Docker Compose and host build helper | `~/ether/docker-compose.yml`, `~/ether/build.sh` |
| Ether checkout used for builds | `/tmp/ether-src` |
| Durable source backup | `dgargdipin/ether`, branch `source-overrides`. The checkout calls this remote `fork`. |
| Upstream base for this patch stack | `47ff5de` (0.3.27) |
| Silo Apple source for checking client behavior | `/tmp/apple`, mainly `iosApp/iosApp` and `iosApp/Tests` |
| Persistent config, database, identities, playback records | `~/ether/config` on the host, `/config` in the container |
| Segment cache | `~/ether/cache` on the host, `/cache` in the container |
| Local owner API | `http://127.0.0.1:32400/ether/api` |
| Silo API | Port 8090, or `/silo/api/v2` on port 32400. Some requests use `/api/v2` on the shared listener. |

```bash
docker ps --filter name='^/ether$' --format '{{.Image}} {{.Status}}'
docker exec ether /usr/lib/ether/ether version
git -C /tmp/ether-src status --short --branch
git -C /tmp/ether-src log --oneline 47ff5de..HEAD
```

The Compose file and running image determine what is deployed. The Git
checkout can have changes absent from the image, and the binary's version
string can differ from its image tag. Treat `RUNBOOK.md`, `PATCHES.md`,
`HANDOFF.md`, and the patch copies in `~/ether` as historical references.
Both source checkouts in `/tmp` can disappear. Push deliberate changes to
the fork and keep the current local Docker image for rollback.

The owner token is in `~/ether/.env` as `ETHER_OWNER_TOKEN`. Use it in the
`X-Ether-Admin-Token` header and use `X-Ether-Request: 1` with JSON for
owner writes. Keep secrets in process memory or their existing files. The
signed TorBox redirect URL carries a credential. Record the status and
hostname without printing or sharing the full URL. Keep the owner console
and Silo listeners on the private network.

## How playback is wired

| Layer | Where to start | Responsibility |
| --- | --- | --- |
| App wiring | `internal/app/app.go`, `build_sources.go`, `session_broker.go`, `extensions.go` | Instantiates services and mounts protocol and owner API routes. |
| Catalog | `internal/catalog/get.go`, `source_episode_projection.go`, `internal/core/ratingkey.go` | Resolves titles, season membership, and alternate episode ordering. Use the projected `Title.ParentKey` for season membership when present. |
| Release selection | `internal/resolver/resolver.go`, `source_overrides*.go`, `version_slots.go` | Chooses Auto or the requested version, applies overrides, ranks search results, and records the decision. |
| Torrent acquisition | `internal/debrid/service.go`, `provider.go`, `torbox.go`, `engine.go` | Checks the provider cache, selects a file, obtains a provider link, and supplies readable media. |
| Playback | `internal/playback/failover.go`, `release_identity.go`, `delivery.go` | Opens and probes the chosen file, applies device and track limits, reuses prepared sources, and selects fallbacks. |
| Session and delivery | `internal/sessions/broker.go`, `media.go`, `silo_direct_delivery.go` | Admits sessions, validates device access, and serves media or an eligible provider redirect. |
| Client adapters | `internal/frontends/silo`, `vela`, `plex`, `mediabrowser` | Translate each client's wire protocol into shared playback requests. |
| Owner console | `web/src/pages/releases/SourceOverrides.tsx`, `internal/resolver/source_overrides_http.go` | Previews files and mappings, saves overrides, and exposes release history. |

For Silo, a watch request issues a file offer. The app supplies that ID to
playback start, then reads the returned stream route. On an overridden
episode, the offer represents Auto so the shared resolver can honor the
override. The resolver winning trace is only one checkpoint. A later
playback check can reject the candidate, and a Direct Play decision can
still end up relaying bytes. Confirm the final chosen release and the
actual media response separately.

Set `ETHER_SILO_PRIMARY_INDEXER=torrentdb` to give the configured TorrentDB
indexer the first attempt for a fresh owner Silo Auto play in cached-only
mode. A release must meet the effective resolution, audio, and other source
requirements and pass normal health checks with a direct TorBox file. The
lookup has a 450 ms budget and the attempt has a 1.5 s budget. Ether falls back
to the configured indexer fleet on a miss and reuses a full result when it is
already available. `silo primary indexer finished` logs the decision and phase
timings. Existing detail and next-episode warmups can search the full fleet.

## Custom patch map

| Patch | What to keep in mind |
| --- | --- |
| TorBox routing and direct delivery | `35e3d3b`, `ba2e466`, `a25aee7`, `300b467`. `debrid.userIp` is sent as TorBox's `user_ip`. With `debrid.directToClient` enabled, eligible owner Silo and Vela original-file reads receive HTTP 307. The broker still checks owner, protocol, device or grant, and request shape. `ETHER_VELA_DIRECT=0` only disables the Vela redirect. |
| Vela playback | `8ac9097`, `7b09dd3`. Aligns browser container capabilities with the owner override. Embedded text subtitles can still require remux. The out-of-band subtitle experiment was withdrawn. |
| Indexer link extraction | `23dab33`. Ether recognizes StremThru `/strem/{id}/{store}/{hash}` and Meteor `/play/{hash}` so eligible add-on results run through the native torrent path. See `internal/stremio/links.go`. |
| Version menus | `49efaa9`, `2c7b79a`, `4a8c48d`. Logical slots keep the detail path quick. The earlier Vela concrete-label and release-group experiment was rolled back after it delayed page loads and regressed the picker. Current limits are nine slots overall and four same-quality alternatives. |
| Source overrides | `c54d406`, `3f8460d`, `a7a6b03`, `563888f`. Saved in the database with exact episode-to-file mappings. Remembered playback cannot bypass an applicable Auto override. The selected torrent, title key, and path define the release identity. Series previews reuse parsed filenames. |
| Trakt | `26c794a`. A manual check retries matching previously unmatched episodes. |

## Verify overrides and direct playback

- **Releases → Source overrides** supports movie, episode, season, and series
  targets. The most specific applicable scope wins: episode, then season,
  then series. `prefer` falls back to normal discovery if the chosen
  override cannot play. `only` fails if it cannot play. Explicit version
  picks and offline downloads follow their own paths.
- Use `GET /ether/api/releases/source-overrides` to see what is saved.
  `POST /ether/api/releases/source-overrides/preview` is a dry run for the
  mapping. Compare the preview coverage with the torrent's actual files.
  A season pack targeted at a series only covers that season. The API
  contract is documented under **Use a specific torrent** in `docs/user-guide.md`.
- Use `GET /ether/api/releases/history?key=<episode-key>` and
  `GET /ether/api/releases/history/<id>` to see the winning release and
  rejection reasons. Distinguish an unavailable override from a valid
  override that was later rejected at playback open.
- An actual Silo original-file media request should produce HTTP 307 to
  an approved TorBox CDN hostname when eligible. Check without following
  or printing the redirect, or look for `silo original redirected to provider`
  in the logs. Vela logs `vela original redirected to provider`.
- `GET /ether/api/activity/plays/<id>/timeline` separates source resolution,
  open/probe, delivery, and stalls reported by the player. A redirect
  shows how the file was delivered. It does not measure phone-to-CDN speed.

### Known evidence from The Mentalist

There are saved **preferred** season overrides for Seasons 1 and 3. Silo API
playback of S01E01, S01E02, S03E02, S03E05, and S03E06 used the mapped files
and returned TorBox redirects with compatible capabilities. An H.264-only
client fell back, then an HEVC-capable request returned to the override.
The installed iPhone also received TorBox redirects. Its slow S03E06
request had a 720p ceiling and skipped the 1080p override with video
transcoding off. Source selection took about 20 seconds and the selected
720p fallback redirected to TorBox. Two later stalls were recorded.
Check the app's Playback Resolution and Cellular Quality settings when
reproducing. The one-off replan rejection was not reproduced.

After deploying the scope fix, the live series preview examined 153
episodes and matched all 23 files in the Season 1 magnet in about 23 seconds.
The resolver tests also cover series inheritance across season boundaries,
season precedence, and alternate episode ordering. The live overrides
remain scoped to the two seasons.

## Build, deploy, and back up

1. Confirm the checkout, pending edits, and current image. Build under a
   fresh tag using `TAG=ether-patched:<unique-tag> ~/ether/build.sh`.
   The build uses the `ether-gomod` and `ether-gocache` Docker volumes.
   `Dockerfile.dpsubs` copies the binary into the local
   `ether-patched:0.3.27-strem-hash` base, which contains ffmpeg and the
   entrypoint. A first rebuild can take several minutes.
2. Keep the embedded console assets in `internal/admin/dist` current.
   Rebuild the console from `web/` with the repo's pinned pnpm dependencies
   after UI changes or when restoring a fresh checkout. The Go build embeds
   those assets. Preserve a semver-compatible runtime version for Vela.
3. Check active streams through the owner status API, save the previous
   Compose file, update the image tag, and run
   `docker compose up -d --wait ether` from `~/ether`. Check the health
   state and replay the relevant title. Roll back by restoring the prior
   tag and recreating the service if needed.
4. Commit and push source changes to `fork/source-overrides`. That backup
   covers code and docs. Back up the live config and SQLite data separately
   using a consistent database snapshot. Keep the credentials, signed media
   URLs, and live override data out of Git.
