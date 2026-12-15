# Plugin screen navigation

A plugin with the `screens` capability can contribute document-backed screens
under `ether.contributes.screens`. A navigation screen opens the document at
`pages.index`. Omit `placement` to use the default `navigation`, or set it to
`hidden` to make the screen reachable only through a navigate action.

To use a library's navigation slot in Vela, set `libraryKind` to the key of one
of the same plugin's `ether.contributes.mediaKinds`. Each kind can be bound to
one screen, and that screen must use navigation placement. For example, a plugin
that declares the `recordings` kind can contribute:

```json
{
  "id": "recordings",
  "title": "Recordings",
  "placement": "navigation",
  "libraryKind": "recordings",
  "pages": {"index": "screens/recordings.json"}
}
```

When the kind has an active library that is published to Vela and visible to the
viewer, the screen entry in Vela bootstrap has a `library` property such as
`"library": "42"`. The value is the same decimal string as the library's `id`
in `GET /vela/v0/libraries`.

Vela clients that support library slots send `X-Vela-Screen-Renderer: 27` or
higher on bootstrap and every page of the library list. Ether returns both the
screen and the library for those clients. Vela opens the screen from the
library's navigation slot, using the viewer's existing order and hidden state.

For a library list request below renderer 27, Ether omits a library tab when
its screen is available to the viewer and has a compatible document. A library
list request without the header uses renderer 26 for this check because Vela
0.2.90 sends its renderer only on bootstrap and screen requests. The screen
provides the navigation entry, and the library remains available for cards,
direct browsing, title pages, search and launches.

If the library is missing, unpublished or inaccessible to the viewer, Ether
omits `library` and the screen remains a standalone navigation entry.

## Viewer-scoped history

A hosted plugin can use a `from: "plugin", scope: "viewer"` source to
show the current viewer's activity from that plugin. Declare
`ether.permissions.viewers.watch_history: "own_items"` and call
`ether.viewers.history(viewerId, limit, offset)`, using the authenticated
`X-Ether-Viewer` header on the screen source request. This revocable
permission requires no list of viewer grants. The call returns an array
whose entries have `id` (the kind's external item ID), `kind`, `level`, and
`watchedAt` (an RFC 3339 timestamp). Return a `$item` envelope using that
`kind` and `id` to project a viewer-authorized title card.

Each visible item appears once, ordered by the most recent player launch,
watch position or committed automatic resume checkpoint. Continue playing
uses the same order for client-launch titles. Loading a ticket for prefetch
and staging a checkpoint do not record activity. Client-launch activity is
only exposed through this scoped plugin history and Continue playing. It
does not write media watch positions, watched flags, or scrobble events.
Other watch-history permission levels and their response shape are unchanged.
## First-open catalogue preparation

An authenticated screen source may return an optional top-level
`job: "/ether/job/prepare-catalogue"` beside its `value` and
`nextRefreshSec`. A plugin management page can return the same fields
beside `spec` and `data`. Ether accepts a local job name beginning with a
lowercase letter, with up to 64 lowercase letters, digits, and hyphens.
The normal per-plugin action runner deduplicates the job route. A view request advances an existing queued job even while playback is active, with each step bounded to one minute. The runner enforces
its existing concurrency and execution limits. This hook runs on view reads,
not on installation or bootstrap. Keep the view useful during preparation
by returning an explicit loading state and a refresh interval.

An authenticated `scope: "viewer"` source may also use
`ether.kinds.browse(kind, query)` to page through a declared kind it owns.
For example, set `parentId` and pass the returned `nextCursor` to paginate
children through the same indexed, viewer-authorized library projection.

For a plugin route that lists Usenet release files or checks article
availability, use a short `timeoutMs` to keep the screen responsive. A Usenet
`release_files` route call to `sources.resolve` can also use `detach: true` to
start the listing without waiting. If the host returns `started: true`, show a
loading state and repeat the same host query on a subsequent refresh. These
options belong to the plugin handler's host call. The screen document still
uses the same source declaration. See [Source queries](plugin-kinds.md).

## Paged plugin sources

From renderer 28, a `from: "plugin"` source can be paged. Declare which page
param carries the cursor and which response keys hold the items and the next
cursor:

```json
{
  "params": { "after": { "type": "string" } },
  "sources": {
    "list": {
      "from": "plugin",
      "route": "system-games",
      "args": { "after": "{param.after}" },
      "paging": { "cursorParam": "after", "itemsKey": "items", "nextKey": "next" }
    }
  }
}
```

`cursorParam` must be a declared string param, and the source's `args` must
pass it as `{param.<cursorParam>}`. Each name uses the camelCase param rule.
Paging applies only to plugin sources. Return `items` as an array and `next` as
an opaque cursor, or omit `next` on the last page. When a grid bound to
`src.list.items` reaches its end, Vela re-runs only this source with the cursor
set and appends the new items. It stops when the cursor is missing or repeats.
