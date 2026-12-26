# Vela Live TV channels

`GET /vela/v0/live/channels` lists the authenticated viewer's channels in lineup
order. The regular `limit` defaults to 50 and is capped at 100.

When Live TV is available to the viewer, the capabilities document (including
`bootstrap.capabilities`) advertises
`features.liveLineupBatch: {"available": true, "maxLimit": 2048}`. Clients can
request `GET /vela/v0/live/channels?compact=1&limit=2048` to read up to 2,048
channels at once. In compact mode, `limit` defaults to 50 when absent, invalid
or nonpositive. Values above 2,048 are capped at 2,048. When the capability
is absent or unavailable, clients can use the legacy channel pages.

Both modes use the same Channel v0 fields:

| Field | Wire type and meaning |
| --- | --- |
| `id` | String channel ID, also used by the guide and playback routes. |
| `number` | String display number. |
| `name` | String display name. |
| `kind` | String channel kind, such as `"iptv"` or `"virtual"`. |
| `favorite` | Boolean viewer favorite state. |
| `rating` | String channel rating, which may be empty. |
| `artwork` | Array of image objects with string `id`, `kind`, and `tag` and a `sizes` array. Each size has numeric `width` and `height` and a server-relative signed `url`. |
| `archiveDays` | Optional positive integer catch-up retention in days. |
| `group` | Optional string provider group. Omitted when empty. |
| `guides` | Optional array of owner guide tab memberships, each with string `id` and `name`. May be empty. |

Both modes return `items` and a `continuation` of `"exhausted"` or `"more"`.
For `"more"`, send the opaque `nextCursor` as `cursor` on the same route with
the same mode, effective limit, and viewer and device context. Expired or
mismatched cursors and changed lineup snapshots return HTTP 409 with code
`cursor_expired`. Restart at the first page in that case. Both modes return
channel metadata only. Use the guide endpoints for programme data.

## Recording from the guide

When recording is supported, the signed-in viewer's capabilities include
`features.liveRecording`. Read `available` before offering recording. The
`rules` and `bodylessDelete` flags describe the v2 wire support.

```json
{
  "features": {
    "liveRecording": {
      "available": true,
      "series": true,
      "version": 2,
      "rules": true,
      "bodylessDelete": true
    }
  }
}
```

Guide programme rows, including the rows in the bulk window, carry
`seriesEligible`. A film has `false`. Ether can match a series by its name
when the guide has no episode title or number.

```json
{"id":"news-1796767200000","episodeTitle":"","episodeNumber":0,"seriesEligible":true}
```

The legacy `POST /vela/v0/live/recordings` accepts
`{"programmeId":"news-1796767200000","idempotencyKey":"once-1"}` and returns
`{"recording":{...}}`. With `"series":true` it returns `{"rule":{...}}`.
Use that path when the v2 `rules` flag is absent.

`POST /vela/v0/live/recording-rules` accepts the following request.

```json
{"programmeId":"news-1796767200000","idempotencyKey":"series-1"}
```

The HTTP 200 response includes the rule and, when the planner picked the
selected airing, the persisted recording with its current status.

```json
{
  "rule": {"id":"rule-1","name":"News at ten","programmeId":"news-1796767200000"},
  "recording": {
    "id":"job-1",
    "ruleId":"rule-1",
    "programmeId":"news-1796767200000",
    "channelId":"news",
    "name":"News at ten",
    "start":"2026-12-08T22:00:00Z",
    "end":"2026-12-08T23:00:00Z",
    "status":"scheduled"
  }
}
```

When the planner leaves out the selected airing, the response contains
`outcome` in place of `recording`.

```json
{"rule":{"id":"rule-1","name":"News at ten","programmeId":"news-1796767200000"},"outcome":"already_recorded"}
```

Other outcomes include `cancelled` for a previously cancelled airing and
`not_selected` when the planner uses another airing or otherwise leaves
the selected airing out. A successful retry with the same key and request
replays the original result within the 24-hour replay window. Read
`GET /vela/v0/live/recordings?from=…&until=…` to see current status.

Both delete routes accept an empty body with the header shown below.
Clients can continue sending a JSON body with `idempotencyKey`.

```http
DELETE /vela/v0/live/recordings/job-1
Idempotency-Key: cancel-1

DELETE /vela/v0/live/recording-rules/rule-1
Idempotency-Key: delete-rule-1
```

A successful delete returns HTTP 200 with `{"accepted":true}`. Ether checks
current recording permission before replaying that response. With a new key,
a repeat delete succeeds if Ether still knows the resource belonged to the
viewer or the viewer is the server owner. Unknown IDs and IDs outside the
viewer's access return HTTP 404. A recording running on another server
returns HTTP 409 with `recording_elsewhere`.

HTTP 400 codes include `invalid_window` for an invalid recordings range,
`invalid_request` for a missing programme ID, and `recording_refused` for a
scheduling refusal such as requesting a series rule for a film. The new
rule route uses `programme_ended` when the selected airing has ended.
