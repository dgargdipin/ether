# Silo Calendar and Collections

## Why macOS showed Update required

Ether v0.3.27 returned a plain Go `404 page not found\n` for the unregistered `GET /api/v2/calendar`, `GET /api/v2/collections`, `GET /api/v2/collections/capabilities`, and `GET /api/v2/library/{id}/collections` routes. Apple’s API client interprets that exact status and body as an old server and produces `serverUpdateRequired`. Calendar calls its route directly. The profile’s Collections screen loads personal collections, and a library’s Collections tab calls its own library-scoped route. The optional collection-capability read can also hit the same 404, and its `IfSupported` wrapper suppresses that result on call sites that use the wrapper. [Apple API error mapping](https://github.com/Silo-Server/silo-apple/blob/b4da090b80b92ed06a2b740404a21bd28b6b8622/iosApp/iosApp/Networking/APIv2/APIv2Client.swift) · [Apple collection requests](https://github.com/Silo-Server/silo-apple/blob/b4da090b80b92ed06a2b740404a21bd28b6b8622/iosApp/iosApp/Networking/APIv2/APIv2Client%2BCollections.swift)

The global probe reads `GET /api/v2/system/info` and requires `api_major = 2`, which v0.3.27 already returned. The build identity `server_version = "Ether"` and the OpenAPI digest are diagnostic and cache identity fields. The API major remains 2 and the running build now supplies the diagnostic version. Ether’s `GET /api/v2/settings/contract/capabilities` reports `api_version: 1`, `manifest_revision: 24`, and an opaque `ether-settings-24-…` revision. Calendar and Collections do not consult those fields. The `links.capabilities` value is a prefix for domain documents. The upstream OpenAPI has no aggregate `GET /api/v2/capabilities` route. [Apple probe](https://github.com/Silo-Server/silo-apple/blob/b4da090b80b92ed06a2b740404a21bd28b6b8622/iosApp/iosApp/Networking/APIv2/APIv2Probe.swift) · [Upstream OpenAPI](https://github.com/Silo-Server/silo-server/blob/2df1b4b77de5860c89f1e114c1b13bc5fcc5f88e/contracts/api/v2/openapi.json)

Collection capabilities report read availability with optional operations disabled. The upstream flags `groups`, `login_sharing`, and `contains_item` control their corresponding client actions. The base Calendar and Collections reads have no feature-specific minimum server version. Unknown v2 paths now return a structured 404 so absent features no longer look like a legacy server. [Apple collection capability model](https://github.com/Silo-Server/silo-apple/blob/b4da090b80b92ed06a2b740404a21bd28b6b8622/iosApp/iosApp/Networking/APIv2/APIv2CollectionModels.swift)

This analysis traces the tagged Ether server code and the published native client code. The reported installed macOS build and its live HTTP traffic were unavailable for inspection. Apple publishes its iOS, tvOS and macOS client in one repository. Android phone and TV client code is also public. The upstream web client uses the same Calendar and Collection routes. [Apple](https://github.com/Silo-Server/silo-apple/tree/b4da090b80b92ed06a2b740404a21bd28b6b8622) · [Android](https://github.com/Silo-Server/silo-android/tree/cb588a39f6e9d8cb28f998d01c93e1854a7e44d1) · [Web Calendar request](https://github.com/Silo-Server/silo-server/blob/2df1b4b77de5860c89f1e114c1b13bc5fcc5f88e/web/src/hooks/queries/calendar.ts) · [Web Collections requests](https://github.com/Silo-Server/silo-server/blob/2df1b4b77de5860c89f1e114c1b13bc5fcc5f88e/web/src/hooks/queries/libraryCollections.ts)

## Scope of the adapter

- Calendar emits the v2 grouped event response. All uses the date window, Following uses per-profile favorites, watchlist and progress, and Trending uses the cached weekly charts. The mirror supplies date-only events and known home-release types. Timed network airings are absent from the mirror. Calendar work is capped per episode, premiere and movie branch.
- Collections reads reuse existing visible collection specs and members, movie franchise data, and signed artwork. Ether’s computed collections have no per-member creation time. The membership endpoint uses the collection creation time. Collection list responses are bounded. Grouping, sharing, poster editing, imports and Collection editor mutations remain out of scope.
- The catalog recognizes both `source=library_collection` and `source=user_collection`. Library permissions and content policy also apply to paged collection cards. The application uses this catalog path for opening the collection even when the collection’s own items endpoint exists.

## Gaps identified during the Calendar and Collections work

1. Home and library layout, section items and per-viewer hide/pin writes. The settings-key 422 and missing layout reads explain why hiding Recently Added has no effect. The layout integration now bridges those reads and writes to the shared row engine.
2. Catalog query/filter/letter/group/seek contracts. These affect ordinary navigation. Extend collection parity with user-defined placements, curated groups and stable collection-wide totals before claiming the full upstream editor contract.
3. Profile creation/PIN, connection and bandwidth probes, signup status and password-reset capability reads. These affect onboarding and reconnect.
4. Notifications on the events socket, recommendations contracts, and optional transfers and integrations. Keep each capability tied to its verified operation.
5. Remaining web administration and integration endpoints are listed in the [route matrix](silo-api-coverage.md).

## Release notes

- Added native Silo Calendar reads for Following, Trending and All.
- Added Silo collection browsing, detail, paged items and existing artwork for collections visible to the active profile.
- Unsupported Silo v2 paths now return a structured not-found response, avoiding misleading server-update prompts.
