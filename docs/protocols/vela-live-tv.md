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
