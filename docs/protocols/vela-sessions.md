# Vela v0 playback sessions

## Source display names

`GET /vela/v0/titles/{id}/versions` may include a `releaseName` on
each `versions[]` item. Version rows use a formatted quality description,
such as `DVD · SD · 9.4 GB`.

For Playback info, read `releaseName?: string` from the `PlaybackPlan.paths[]`
entry whose `id` matches `selectedPathId`. It contains the filtered release
name or, for a season pack, the opened episode filename when available.
`playingLabel` continues to carry the playing quality description.

`PlaybackPlan.sourceOrigin?: string` names the service supplying the active
source, such as `Real-Debrid`, `Usenet`, `Debrid`, `Local file`, or a plugin's
display name. Show it alongside the release name when supplied. Missing or
rejected values are omitted. Use the latest plan after a version switch or
source failover, including original-file replacement.

## Version selection

A VOD playback plan with an active release includes `playingVersionId`
and `playingLabel`. The ID is an opaque version handle for that exact
release. It can be outside `versions[]`, including when Auto is selected
or when Auto has failed over. `selectedVersionId` continues to describe
the selection in the version menu. Video HLS starts can publish the version
menu in a subsequent plan event. Read the latest plan or session snapshot
to get the menu and follow changes to the playing release.

Pass `playingVersionId` as `versionId` on `POST /vela/v0/playback` to
reopen that release, or send it on
`POST /vela/v0/sessions/{id}/commands` with `kind: "version"` to select it
on the active session. An explicit selection opens the requested release.
If it is unavailable, Ether returns HTTP 409 with `version_unavailable`
and keeps the existing session on its current source. A source still
being prepared can return HTTP 503 with `version_preparing` and retry
guidance. Auto can choose another release and reports the release it
actually opened.

A listed release with a recorded source failure has
`sourceAvailability: "unavailable"`, `availability: "unavailable"`,
`deliveryEligibility: "ineligible"`, and
`unavailableReason: "source_unavailable"`. A fresh title version response
or session snapshot reflects the recorded health, including for an
already-open version menu. A subsequent plan event can update that menu.

## SDR display viewport

Check `features.sdrViewport.available` in `GET /vela/v0/capabilities` or
`capabilities.features.sdrViewport.available` in the `POST /vela/v0/negotiate`
response. Ether advertises the feature as `{"available": true}` and advances
the capabilities revision. When the value is `true`, clients can include this
optional top-level field in the initial `POST /vela/v0/playback` request.

```json
{"sdrViewport":{"maxWidth":1920,"maxHeight":1080}}
```

Supply both dimensions as integers of at least 2 pixels. Ether uses the box
when the selected source is HDR10, HLG or Dolby Vision and `client.hdr`
declares none of `hdr10`, `hlg` or `dv`. Output fits the box while keeping the
source aspect ratio and avoiding upscaling. The box also limits the highest
quality in the playback ladder. SDR sources and clients declaring HDR output
ignore the box. The existing client size and bitrate limits still apply.
Ether ignores sdrViewport when the version comes from an explicit or remembered choice.

## Audio shaping

Discover per-play override support from `GET /vela/v0/capabilities`. Ether
advertises `features.audioShaping: {"available": true}` and advances the
capabilities revision.

In `POST /vela/v0/playback`, declare which effects the client can apply in
`client.features.audioShaping`. Each field is optional and defaults to
`false`. A `true` field delegates that effect to the client for the entire
play, including when the client switches the effect off locally. Ether skips
its corresponding filter when choosing the playback path.

```json
{"client":{"features":{"audioShaping":{"nightMode":true,"dialogueBoost":false,"loudness":true}}},"audioShaping":{"dialogueBoost":"high"}}
```

The top-level `audioShaping` object is optional. Its fields are
`nightMode?: boolean`, `dialogueBoost?: "off" | "low" | "high"`, and
`loudness?: boolean`. Ether uses an override only for an effect the client
has not declared. Explicit `false` and `"off"` turn the corresponding
effect off. Omitted fields keep the existing server behavior. Ether has one
server-side dialogue boost, so `"low"` and `"high"` both enable it. Direct
trailer and teaser file delivery has no server audio filter path.

The playback plan includes the stored viewer defaults, inherited from the
owner and then overridden by the viewer. Ether maps enabled dialogue boost
to `"low"`. These values stay independent of per-play overrides and retain
the same meaning on direct, remuxed and transcoded delivery.

```json
{"audioDefaults":{"nightMode":false,"dialogueBoost":"low","loudness":true}}
```

For video titles, plan `loudness` describes Ether's measurement for the
selected audio track of the opened source. If that track has no measurement,
Ether uses the source's default audio track (the first embedded audio track
when the container has no default flag). Ether omits the field when neither
track has been measured. Track and version changes refresh this metadata.

Catalogue cards can include `media.loudness` for a measured video title.
A card has no selected track or version, so it prefers a measured default
track when known and otherwise uses a measured track for the title. Use the
plan value for playback. Video measurements use the same shape as measured
audio titles, including integrated `lufs`, `trackGainDb`, linear `trackPeak`,
`reference: -18`, and `source: "measured"`.

For an effect delegated to the client, update it locally during playback.
To change a server-side override during title playback, restart with a new
`POST /vela/v0/playback` request, a fresh idempotency key, and
`positionSeconds` set to the current position. Send the desired overrides
along with the current version and track selections.

## Observations and events

Send an increasing `sequence`, the current `sourceGeneration` and
`seekGeneration`, the selected path, state, and absolute title position to
`POST /vela/v0/sessions/{id}/observations`. Duplicate or older sequences
are acknowledged without applying them again. A stale generation returns
`409 stale_generation`.

Observations can include this optional `audioShaping` object with all four
fields. Use `appliedBy: "client"` for effects active on the device and
`appliedBy: "server"` when reporting server effects. Send explicit off
values to clear the displayed state. The latest accepted report appears in
the session snapshot. This report feeds Activity and never changes
conversion or negotiation.

```json
{"audioShaping":{"nightMode":true,"dialogueBoost":"off","loudness":false,"appliedBy":"client"}}
```

An accepted observation advances the plan revision and updates the snapshot's
position, state, and `lastObservationSequence` even when the server suppresses
the SSE plan event. A position update or a transition between the player's
`playing` and `recovering` echoes can produce a plan keep-alive at most once
per 10 seconds, while observations continue. Derived live lag follows the
same position rule. Substantive changes such as pause, track selection, path
changes, and updated delivery facts publish immediately. The SSE comment
heartbeat is independent.

`GET /vela/v0/sessions/{id}/events` uses the event cursor for replay.
A cursor advances only when an event is appended. Plan revisions order
plans and snapshots and may skip between events. A snapshot may have the
same cursor as an earlier event with a newer revision. Match observations
and commands by source and seek generation.

Playing and buffering observations may include `throughputBps`, the client's
measured active download rate for playback media in bits per second. Omit
the field until there is a fresh measurement. A supplied value must be a
finite number greater than zero and at most 10,000,000,000. Use bytes read
while downloading to calculate the rate, excluding idle player time.
Ether discards invalid optional observation fields and still accepts current,
valid progress and state. Discarded measurements do not update delivery estimates.

Ether keeps at most five recent samples per viewer, device, and client
address on the serving node. It takes at most one sample every two seconds
and requires three usable samples within 90 seconds. The lower median with
25% headroom is an advisory bitrate budget for Auto source ranking and
existing down-failover. Client throughput alone does not trigger a source
swap. An explicit source selection or owner pin still takes precedence.
The estimate expires in memory as samples age out.

The title versions response and an Auto playback plan may contain
`autoSelectionReason: {code, message}`. The versions response describes
the offered Auto pick. An active playback plan describes the admitted pick.
`connection_estimate` indicates recent client download measurements
favored a lower bitrate. `source_delivery` indicates recent media-source
delivery favored a lower bitrate. `resume_source` indicates that Auto reused
a source saved from earlier playback. `source_selection` indicates that Auto
admitted an available source under the playback preferences, with no more
specific selection reason recorded. The message is localized. The reason is
separate from `rememberedChoice`.

## Switching by bitrate

Send a session command with the current source and seek generations and
either a `pathId` or a positive integer `maxBitrate` in bits per second.
For example:

```json
{
  "kind": "switch",
  "sourceGeneration": 1,
  "seekGeneration": 1,
  "maxBitrate": 8000000,
  "atSeconds": 120
}
```

For a client that opts into adaptive HLS, the bitrate form opens a master
whose variants fit the requested peak and the viewer, server and upload
ceilings. When the request is below the lowest policy-eligible rendition,
Ether uses the lowest policy-eligible encode. The highest fitting rendition is listed first.
The player can switch up and down inside the capped set. `prepare-fallback`
offers a capped master while leaving the selected path in place. A speed-driven
source down-failover can also tighten the active master's `maxBitrate`.
Reload the master when an updated plan lowers that value.

For other clients, the bitrate form selects the highest allowed fixed
rendition within the cap. If no rendition fits, the command fails. A
successful switch advances the source and seek generations. `atSeconds`
is the absolute title position. If omitted, Ether uses the session's
current position for either form. Prepared playback can retain its
timeline origin.

## Adaptive HLS

A Vela client can set `client.features.adaptiveHLS: true` when starting a
session. Check `features.adaptiveHLS.available` in the server capabilities
to discover support. When the selected HLS path has `adaptive: true`, give
its `url` directly to Media3's HLS media source or to AVPlayer. When Ether
primes an encode, the path includes `initialRenditionId`, the matching entry's
`id` in `qualities` after the path's quality limits apply. Use it as an
opening hint and leave native adaptive track selection enabled. The field
is optional and is omitted when the path has no matching primed encode.
Explicit path switches remain available for manual quality choices. Let the
player handle bandwidth changes within the master. Eligible original files
keep their direct-play primary. For an opted-in client, Ether also offers an
`adaptive-hls` path with `readiness: "on-demand"` and no URL until started by
`switch`, `prepare-fallback`, `tracks`, or server handoff. An offered adaptive
path keeps `adaptive: true` with `readiness: "on-demand"` and no URL while
another path is selected, or carries `adaptiveUnavailable: {reason, message}`
when decisions already prevent a switching set. When the adaptive path itself
is unavailable, Ether omits it from `paths` while another path is selected.
A later availability check can restore it as an on-demand option. Use
`switch` with the offered `pathId` to switch to Automatic.

`features.adaptiveHLS.serverHandoff` advertises Ether's automatic handoff.
The playback plan, including plans in SSE events, carries
`serverHandoff: "pending"` while the selected original is eligible. Clients
can defer their own bandwidth-driven step-down while this field is pending.
When Ether switches the path, the plan carries `serverHandoff: "completed"`
with new source and seek generations. A failed attempt publishes
`serverHandoff: "failed"` so the client can try its own recovery. A manual path or version switch
clears completion. The handoff master lists the lowest rendition first and
includes the full compatible ladder allowed by the viewer, server and
upload ceilings. The measured rate triggers the handoff, and the player
can climb using its own bandwidth estimate.

The handoff uses the current title position. Ether
prefers fresh client throughput and can also measure bytes delivered by
the file GETs. It waits for 15 seconds of buffering or a second buffering
episode within 30 seconds and requires delivery below 90% of the source
bitrate. Server measurements must span at least 15 seconds. Changing
source or seek generation resets the evidence.

The master uses one muxed audio track across its variants. Every variant has
its own media playlist and, for fMP4, its own initialization segment. Ether
uses one segment timeline and forces transcode cuts at that timeline's
boundaries. A remux can share the master when Ether can establish its
keyframe grid and the opening GOPs have no leading pictures. Ether checks
this before publishing the timeline using the available index and bounded
packet probes. If copy alignment cannot be established, Ether builds an
encoded timeline with the largest compatible picture its bitrate and
transcode budgets allow. Each rendition keeps its CODECS declaration for
the lifetime of the stream. The automatic variants use the same video
codec family, dynamic range, frame rate, and audio selection. If fewer
than two variants qualify on an active master, the path has no `adaptive` flag. An opted-in HLS path without adaptive quality carries
`adaptiveUnavailable: {reason, message}`. The reason is a stable code and
the message is localized. The viewer and upload ceilings apply when the
stream is opened. Variant playlists can be read without starting an encoder. The
first initialization or media GET selects a rung. An idle encoder releases
its slot and already published segments remain available.

For the selected adaptive path, the playback plan carries a `ladder` array
in the order of the master's `EXT-X-STREAM-INF` entries. It reflects that
URL's bitrate limit and opening order, including the SDR fallback when
the master lists one.

```json
{
  "ladder": [
    {"height": 720, "bandwidth": 4000000, "copy": false, "speed": 3.1},
    {"height": 1080, "bandwidth": 8000000, "copy": false, "speed": 2.4}
  ]
}
```

`height` is in pixels and `bandwidth` is the peak bitrate in bits per second.
`speed` is the estimated encode speed for this source and rendition. At
`1.0`, encoding produces one second of video per second. Ether uses the
same speed evidence when deciding whether a rendition can join the ladder.
An unknown estimate omits `speed`. A rendition that copies or remuxes the
video carries `copy: true` and omits `speed`. Vela masters also carry the
estimate as a numeric `X-ETHER-SPEED` attribute on the matching
`EXT-X-STREAM-INF` line when speed is known.

After measuring startup, a client can send
`POST /vela/v0/sessions/{session}/warm` with `{"height": 1080}` or
`{"variant": 1}`. Use the same authentication and device identity as the
other session endpoints. The variant index is zero-based in the latest plan's
`ladder`. A height selects the first matching entry in that order. Send
exactly one selector. An idempotency key is optional.

A `202` with `{"warming": true}` means Ether accepted the hint and queued
the warm. Use the rendition's regular media requests to switch. An explicit
hint can skip the automatic cooldown and replace an automatic warm for a
different rendition. Ether first checks that the requested warm is needed and
allowed, then waits for the old warm to release its encoder slot and checks
again before starting the replacement. Foreground media requests still control
which rendition plays.

A `202` with `{"warming": false, "reason": "..."}` means Ether skipped the hint.
The reason can be `adaptive_unavailable`, `variant_unavailable`,
`warm_not_needed` (for a copy, the active rendition, or a range that needs no
warm), or `warm_unavailable`. With `warm_unavailable`, Ether also returns a
`detail` token identifying the guard that refused the warm.

| Detail | What blocked the warm |
| --- | --- |
| `command_busy` | Another session command is running. |
| `adaptive_inactive` | Adaptive warming is unavailable in the transcode session. |
| `live_input`, `archive_input`, `speculative` | This input or session type cannot warm another rendition. |
| `quality_pinned` | Playback quality is fixed. |
| `short_media` | The media is too short for adjacent warming. |
| `source_limited` | Playback is constrained by a source bitrate limit. |
| `plan_not_ready` | The transcode plan or segment count is unavailable. |
| `unsupported_container` | The output format does not support adjacent warming. |
| `paused`, `stopped` | The session is paused or the session or encoder has stopped. |
| `input_failed`, `recovering` | The input failed or playback is recovering. |
| `skip_probing` | Ether is looking for a playable segment past a gap. |
| `rung_switch_pending` | A foreground rendition change or pending start owns the encoder. |
| `starting` | An encoder launch is in progress. |
| `no_current_run` | There is no active encoder run to warm alongside. |
| `rtx_active` | RTX processing is active. |
| `drain_not_ready` | Encoder cleanup is still pending, or the wait for a replaced warm ended before cleanup completed. |
| `handoff` | A playback handoff is in progress. |
| `warm_in_flight` | Another warm is in progress and this request cannot replace it. |
| `cpu_high` | CPU usage exceeds the limit for warming. |
| `transcoding_off` | Video transcoding is disabled. |
| `no_slot` | Ether could not acquire a spare transcode slot. |
| `encoder_busy` | The session encoder could not reserve work. |

The automatic warm guard also uses `cooldown` when a warm was queued too
recently. Explicit hints bypass that guard. Ether logs each refused hint
at DEBUG and logs a WARN when a session reaches five consecutive refusals.
An accepted hint resets the session's count.

Jellyfin and Emby clients can request this master with
`EnableAdaptiveBitrateStreaming=true` on PlaybackInfo or their session's
`master.m3u8` request.

## Bitmap subtitle windows

The optional `client.imageSubtitleWindowFormats` field is an array of
`"pgs"` (Blu-ray bitmap subtitles) and `"vobsub"` (DVD bitmap subtitles).
Ether offers external subtitle windows only for formats in this array.
For example, `{"client":{"imageSubtitleWindowFormats":["pgs"]}}` enables
PGS windows. An empty array, `"imageSubtitleWindowFormats":[]`, disables
both types of windows.

Declare formats the player can render from inside the original file in
`client.subtitleFormats`. For example, a client that declares `"pgs"` there
and sends an empty window array can use the embedded PGS track on Direct Play.
When Ether converts the stream, it burns the selected PGS track into the video
if conversion and burn-in are allowed.

When a client omits the window field, Ether keeps a selected bitmap subtitle
embedded during Direct Play if the client lists its format in
`client.subtitleFormats`. Other selections need burn-in. DVB subtitles have
no window format.

A supported track is offered separately from the video with the same source
track ID, language, forced flag and default flag. For example:

```json
{
  "id": "7",
  "streamIndex": 7,
  "kind": "subtitle",
  "codec": "pgs",
  "language": "eng",
  "name": "",
  "forced": true,
  "default": false,
  "delivery": {
    "kind": "external",
    "format": "pgs",
    "url": "/sessions/media/s/g/subtitles/7.pgs?source=src-example",
    "canBurnIn": true
  }
}
```

GET `delivery.url` for the listing. The grant and source revision are part of
the URL. Keep them intact and replace the listing when the plan reports a new
source. Reading the listing starts no extraction.

```json
{
  "format": "pgs",
  "trackId": "7",
  "language": "eng",
  "forced": true,
  "default": false,
  "width": 1920,
  "height": 1080,
  "canvasSource": "subtitle",
  "windowDurationMs": 30000,
  "durationMs": 6458000,
  "windowCount": 216,
  "windowUrlTemplate": "/sessions/media/s/g/subtitles/7.pgs?source=src-example&window={window}",
  "extension": "sup",
  "contentType": "application/octet-stream",
  "timestampOffsetMs": 0
}
```

`width` and `height` describe the subtitle composition when the probe or
a bounded index lookup supplies that information. `canvasSource: "video"` identifies the provisional source
video dimensions. Each PGS composition includes the authored dimensions and
takes precedence when it arrives. VobSub uses a subtitle-only Matroska
(`.mks`, `video/x-matroska`) so DVD packets and the authored palette travel
together in one response.

Replace `{window}` with `floor(titlePositionMs / windowDurationMs)`. Window
`n` covers `[n × windowDurationMs, (n+1) × windowDurationMs)`, clamped at the
end of a known title. A zero window count means the duration is unknown.
For an HLS player, add `path.timelineOriginSeconds` to the player's
playlist-relative clock before choosing the window. Bitmap timestamps use
the normalized source clock across seeks.
PGS uses a wrapping unsigned 90 kHz clock. Add `timestampOffsetMs` to bitmap
timestamps expressed in milliseconds to get title time. That offset is zero
for a single title and negative for a title that starts later in a combined
file. Never add the HLS origin to bitmap timestamps.

A response may contain preroll needed to reconstruct a display set at the
window start. Decode it in timestamp order and render the composition active
at the current position. A response with `Link: <...>; rel=prev` refers to
earlier decoder state that can still affect the requested window. On a random
seek without cached decoder state, follow those links until one ends, then
replay the results oldest to newest. A link may refer to a negative index for
preroll before a title in a combined file. Deduplicate overlapping packets by
timestamp and bytes. A `rel=next` link points to the next window, which can
contain the clear for a display set active at the end of this window. Keep the
active composition until a clear, a replacement, or the end of the title. A
JSON empty response advances the window without clearing an active cue.
Clients can request the next one or two windows ahead of playback. Ether
extracts only requested windows.

| HTTP | Content type | Body |
| --- | --- | --- |
| 200 | Listed binary type | SUP or MKS bytes |
| 200 | `application/json` | `{"status":"empty","window":12}` |
| 202 | `application/json` | `{"status":"pending","window":12}`, with `Retry-After: 1` |
| 502 | `application/json` | `{"status":"error","code":"subtitle_window_unavailable","window":12,"message":"This subtitle window could not be loaded."}` |

The first request may wait for extraction. Concurrent requests for the same
window and requests made while extraction capacity is occupied get the retry
hint. A PGS request that reaches its extraction deadline also gets the retry
hint and can request the same window again. Invalid indices return 400 and old
or unauthorized grants return 404.

When `canBurnIn` is present and true, the client can explicitly request the
existing fallback:

```json
{"kind":"tracks","subtitleTrackId":"7","burnImageSubtitles":true}
```

The plan then describes the selected track as `kind: "burn-in"`. A burn-in
delivery with `canRenderExternally: true` can return to window delivery by
reselecting the same track with `burnImageSubtitles: false` or by omitting the
field. Include the current command generation fields as usual. Selecting a
window track on a path playing without burned subtitles changes the selected
track and seek generation without restarting video. Starting or stopping
burn-in restarts delivery at the current playback position in the same session.

[Bitmap subtitle OpenAPI](vela-bitmap-subtitles.openapi.yaml)
