# Recommendation row parity

Ether has one saved row page for Home and one for each library Recommended
tab. An unsaved page starts with explicit starter rows and Ether’s picks off.
`personalize.PreviewPage` is the reference. For the same viewer, device class,
and time, a frontend must keep the visible row identities and their order. A
protocol projection may omit only the capabilities listed below.

`TestRecommendationRowParityAcrossFrontends` saves a non-default Home page
(removed automatic rows, pins outside producer order, and a two-row limit), a
viewer override, and a Movies Recommended page. It compares Plex, Vela, Silo,
Jellyfin, and Emby with the console preview, and verifies Stremio's documented
flattening. Vela exposes the saved row ID directly; the protocols that expose
only native hub/folder identifiers are matched through the unique saved row
title and ordered contents. The test is unit-level and performs no network I/O.

## Rendering paths

| Frontend | Home paths | Library Recommended paths | Row projection |
| --- | --- | --- | --- |
| Plex, including Plex Web/Desktop, iOS/Apple TV, Android/Android TV, Roku, Samsung/LG, and Plex-for-Kodi clients | `/hubs`, `/hubs/promoted`, scoped `/hubs/promoted?contentDirectoryID=…&pinnedContentDirectoryID=…`, `/hubs/continueWatching`, `/hubs/continueWatching/items`, `/hubs/home/continueWatching`, and identifier-filtered `/hubs`/`/hubs/items` | `/hubs/sections/{id}` and the single-library form of `/hubs/promoted?contentDirectoryID={id}` | `internal/frontends/plex/handlers_hubs.go`, `home_sections.go`, and `home_layout.go` apply the saved page after all rendered candidates exist. Infuse Direct Mode uses the collection-shelf conversion in `hubs_collection_shelves.go`. |
| Jellyfin and Emby, including Swiftfin, Findroid, Streamyfin, and Infuse's MediaBrowser mode | Personalized virtual folders in `/UserViews`; their cards through `/Items/Latest?ParentId=…`, `/Items?ParentId=…`, and the recommendations/suggestions endpoints. Native `/UserItems/Resume`, `/Users/{id}/Items/Resume`, `/Shows/NextUp`, and per-library `/Items/Latest` supply client-owned section kinds. | `/Movies/Recommendations?ParentId={library}` or `/Shows/Recommendations?ParentId={library}`; `/Items/Suggestions?ParentId={library}` consumes the same arranged rows | `internal/frontends/mediabrowser/personal_home.go` reads `Experience.Rows` for Home or `PlacementLibrary`, keeps compatible rows in page order, and does not let always-present Now Available rows consume the optional-row count. |
| Vela | `/vela/v0/bootstrap`, `/vela/v0/rows`, and `/vela/v0/rows/{snapshot}` | `/vela/v0/libraries/{id}/rows` (internally `placement=library&libraryId={id}`) | `internal/frontends/vela/catalog.go` lists row snapshots in arranged order. Stable `key` is the saved page row ID where one exists. |
| Silo | `/api/v2/home/sections`, `/api/v2/home/layout`, and `/api/v2/home/sections/{id}/items` | `/api/v2/library/{library}/sections`, `/layout`, and `/sections/{id}/items` | `internal/frontends/silo/layout.go` and `browse.go` project arranged rows without reordering them. |
| Stremio | Manifest catalogs `ether-continue`, `ether-recent`, and `ether-recommendations` | Published library catalogs are browse catalogs, not Recommended pages | `internal/frontends/stremio/catalog.go` flattens compatible Home recommendation rows in page order because Stremio catalogs have no row container. |
| DLNA, WebDAV, M3U, and Xtream | No Home row surface | No Recommended row surface | These protocols expose trees, files, playlists, or channel groups rather than recommendation rows. Kodi is covered through its Plex client path (PM4K/Plex-for-Kodi), not a separate Ether frontend. |

## Things Ether cannot control

- **Plex online/Discover rows.** Plex Web and other official apps may merge
  Discover or other online rows obtained from `plex.tv`. Those rows never pass
  through Ether's `/hubs` handlers, so Ether cannot order or hide them. The
  parity contract covers the rows in Ether's server response.
- **A Plex account's pinned-library selection and order.** Plex clients send
  `contentDirectoryID` and `pinnedContentDirectoryID`. Combined Home requests
  use the saved order across all requested libraries. Apple TV, iOS,
  Android, Android TV, and Fire TV requests for one directory in a shared pin
  list get the ordered
  Home rows from the first accessible pinned library, with empty results
  for the other directories in that list. Library Recommended remains a
  separate page. Pins do not decide which Home rows or Continue Watching
  titles Plex Web, desktop, mobile, Apple TV, Android TV and Fire TV
  receive; only an unscoped one-row-per-library row follows them. Continue
  Watching for a single directory without a pin list is Home only in Plex
  Web and desktop; elsewhere it stays with that library until the app's
  requests have been seen. Roku and the smart TV apps still follow the pins.
  An app may send nothing to a server with no pinned
  library (Plex Web does this), so at least one Ether library must stay
  pinned there. When a client requests Continue Watching separately, it owns
  where that row is displayed.
- **Landscape cards in Plex Web and desktop.** Their shared web client
  removes the `coverArt` image during normalization. Ether supplies the
  landscape artwork in `thumb` on those clients and leaves card proportions
  to the client. The native landscape hint uses `Meta.DisplayImage` and
  `Image[type=coverArt]`.
- **Client-owned MediaBrowser sections.** Jellyfin/Emby apps render Continue
  Watching, Next Up, Latest, and Live TV using their native endpoints and local
  Home-section preferences. Ether controls their viewer-specific contents and
  publishes every compatible custom row in preview order, but cannot interleave
  an arbitrary custom row between native client sections. Ether’s configured
  Home publishes only the Designer shelves in Emby HomeSections and excludes
  native library Latest shelves in Jellyfin’s viewer configuration. Direct
  library activity requests still supply data for library browsing.
  Plugin-document rows have no Jellyfin/Emby wire shape.
- **Collection-shelf-only clients.** Infuse Direct Mode cannot draw every Plex
  hub kind. Ether converts compatible title/collection rows to stable promoted
  collection shelves; Live TV guide rows and plugin-document surfaces are not
  representable there.
- **Stremio row boundaries and library Recommended pages.** Stremio's protocol
  exposes catalogs, not shelves. Ether's `ether-recommendations` catalog keeps
  compatible Home title order after flattening, but row identity/boundaries and
  a per-library Recommended tab cannot be expressed.
- **User-side layout overrides in clients.** Jellyfin/Emby `OrderedViews`, Home
  section settings, and similar local client controls can hide or reorder what
  the client draws after Ether responds. Ether sends the Designer’s Home
  arrangement to clients that read the server’s Home settings.

The corresponding evidence is executable in
`internal/app/recommendation_row_parity_test.go`,
`internal/frontends/plex/saved_recommendations_test.go`, and
`internal/frontends/plex/hubs_collection_shelves_test.go`.
