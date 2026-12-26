# Silo API coverage

Server baseline [Silo main at 2df1b4b77de5860c89f1e114c1b13bc5fcc5f88e](https://github.com/Silo-Server/silo-server/tree/2df1b4b77de5860c89f1e114c1b13bc5fcc5f88e). Native sources [Apple at b4da090b80b92ed06a2b740404a21bd28b6b8622](https://github.com/Silo-Server/silo-apple/tree/b4da090b80b92ed06a2b740404a21bd28b6b8622) and [Android at cb588a39f6e9d8cb28f998d01c93e1854a7e44d1](https://github.com/Silo-Server/silo-android/tree/cb588a39f6e9d8cb28f998d01c93e1854a7e44d1).

The matrix compares method and normalized path in Ether’s mounted Silo adapter against the upstream OpenAPI artifact, media registrations and operational probes. Implemented means the mounted handler provides the operation’s primary behavior. Partial includes known behavioral gaps, disabled capabilities and route families where full parity is unverified. Missing means no matching mounted operation. Route use summarizes the upstream operation and adds app-specific observations for [S1](silo-s1.md), [S3](silo-s3.md), and [S4](silo-s4.md). Admin operations are included because the upstream web client ships an admin console. Internal node APIs and Jellyfin compatibility routes use separate protocols.

1027 operations. 35 implemented, 84 partial, 908 missing.

## account

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/account/identities` | Missing | List account identities |  |
| `POST /api/v2/account/identities/link-complete` | Missing | Complete account identity link |  |
| `POST /api/v2/account/identities/link-credentials` | Missing | Link account identity with credentials |  |
| `POST /api/v2/account/identities/link-network` | Missing | Link account identity with network |  |
| `POST /api/v2/account/identities/link-start` | Missing | Start account identity link |  |
| `POST /api/v2/account/identities/link-ticket` | Missing | Create account identity link ticket |  |
| `DELETE /api/v2/account/identities/{id}` | Missing | Delete account identity |  |
| `GET /api/v2/account/me` | Implemented | Read current user | Acting account identity. |
| `POST /api/v2/account/password` | Missing | Change password |  |
| `GET /api/v2/account/password/capability` | Missing | Read account password capability |  |

## api-keys

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/api-keys` | Missing | List personal api keys |  |
| `POST /api/v2/api-keys` | Missing | Create personal api key |  |
| `GET /api/v2/api-keys/scopes` | Missing | Read personal api key scopes |  |
| `DELETE /api/v2/api-keys/{id}` | Missing | Revoke personal api key |  |

## artwork

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/artwork/{key}` | Missing | Read artwork |  |
| `HEAD /api/v2/artwork/{key}` | Missing | Head artwork |  |

## audio-prefs

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `DELETE /api/v2/audio-prefs/{series_id}` | Implemented | Delete audio preference |  |
| `GET /api/v2/audio-prefs/{series_id}` | Implemented | Read audio preference |  |
| `PUT /api/v2/audio-prefs/{series_id}` | Implemented | Update audio preference |  |

## auth

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/auth/demo` | Missing | Demo login |  |
| `GET /api/v2/auth/demo/capability` | Missing | Read demo login capability |  |
| `GET /api/v2/auth/device` | Missing | Read device login |  |
| `POST /api/v2/auth/device/approve` | Missing | Approve device login |  |
| `POST /api/v2/auth/device/approve-handoff` | Missing | Approve device handoff |  |
| `POST /api/v2/auth/device/cancel` | Missing | Cancel device login |  |
| `GET /api/v2/auth/device/capability` | Partial | Read device login capability | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/device/deny` | Missing | Deny device login |  |
| `POST /api/v2/auth/device/poll` | Partial | Poll device login | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/device/start` | Partial | Start device login | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/auth/external-sign-in/capabilities` | Partial | Read external sign in capabilities | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/impersonation/end` | Missing | End impersonation |  |
| `POST /api/v2/auth/login` | Partial | Login | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/logout` | Partial | Logout | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/network/{id}/sign-in` | Missing | Sign in with network identity |  |
| `GET /api/v2/auth/oauth/callback` | Missing | Finish stable o auth callback |  |
| `GET /api/v2/auth/oauth/capabilities` | Partial | Read o auth handshake capabilities | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/oauth/complete` | Missing | Complete o auth login |  |
| `GET /api/v2/auth/oauth/{install_id}/callback` | Missing | Finish o auth callback |  |
| `POST /api/v2/auth/oauth/{install_id}/init` | Missing | Init o auth login |  |
| `GET /api/v2/auth/oauth/{install_id}/native/start` | Missing | Start native o auth login |  |
| `GET /api/v2/auth/oauth/{install_id}/start` | Missing | Start o auth login |  |
| `GET /api/v2/auth/password-policy` | Missing | Read password policy |  |
| `POST /api/v2/auth/plugin-launch` | Missing | Create plugin launch |  |
| `GET /api/v2/auth/provider-logout` | Missing | Read provider logout |  |
| `GET /api/v2/auth/providers` | Partial | List auth providers | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/auth/refresh` | Partial | Refresh session | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/auth/sessions` | Missing | List sessions |  |
| `GET /api/v2/auth/sessions/capabilities` | Missing | Read login session capabilities |  |
| `DELETE /api/v2/auth/sessions/{id}` | Missing | Delete session |  |
| `POST /api/v2/auth/setup` | Missing | Setup server |  |
| `GET /api/v2/auth/signup` | Implemented | Sign-in and setup decide whether to show Create Account | Reports `enabled: false`. The Ether owner manages accounts. |
| `POST /api/v2/auth/signup` | Missing | Signup |  |

## autoscan

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/autoscan/capabilities` | Missing | Read autoscan delivery capabilities |  |
| `POST /api/v2/autoscan/webhooks/{token}` | Missing | Receive autoscan webhook |  |

## branding

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/branding/assets/{kind}` | Missing | Read branding asset |  |
| `HEAD /api/v2/branding/assets/{kind}` | Missing | Head branding asset |  |

## calendar

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/calendar` | Partial | Calendar weeks and Following, Trending and All in web and native apps | Timed episode timestamps are sorted and grouped in the viewer’s time zone. The mirror still supplies date-only data for most episodes. Network schedule ingestion remains open. |

## capabilities

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/capabilities/direct-connections` | Missing | Read direct connections capability |  |
| `GET /api/v2/capabilities/downloads` | Missing | Read download capability |  |
| `GET /api/v2/capabilities/ebooks` | Missing | Read ebook capability |  |
| `GET /api/v2/capabilities/metadata-ai` | Partial | Read metadata ai capability | Returns unsupported. |
| `GET /api/v2/capabilities/not-interested` | Partial | Read not interested capability | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/capabilities/password-reset` | Implemented | Sign-in decides whether to show Forgot Password | Public capability reports `unsupported`. |
| `GET /api/v2/capabilities/personal-lists` | Missing | Read personal list capability |  |
| `GET /api/v2/capabilities/profile-export` | Missing | Read profile export capability |  |
| `GET /api/v2/capabilities/ratings` | Missing | Read ratings capability |  |
| `GET /api/v2/capabilities/title-allowances` | Missing | Read title allowance capability |  |
| `GET /api/v2/capabilities/trailers` | Missing | Read trailers capability |  |

## catalog

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/catalog` | Partial | Apple and Android library grids, search and source browsing | Indexed video queries, rule groups, sorting, continuations and title-letter seeks. Large unscoped windows, literary work grouping and some overlays stay unavailable. |
| `GET /api/v2/catalog/audiobook-groups` | Missing | List audiobook groups |  |
| `GET /api/v2/catalog/box-sets` | Missing | Search catalog box sets |  |
| `GET /api/v2/catalog/box-sets/{id}` | Missing | Read catalog box set |  |
| `GET /api/v2/catalog/filters` | Partial | Web and native filter menus in library browse | Viewer-scoped indexed genres, studios, countries, content ratings and language when indexed or cached. Technical, plugin and non-query source vocabularies remain open. |
| `GET /api/v2/catalog/filters/search` | Partial | Web and Android facet typeahead | Prefix matches and ranked counts over the shared bounded facet vocabulary. Values outside that vocabulary remain unavailable. |
| `GET /api/v2/catalog/items/{id}` | Partial | Read catalog item | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/catalog/items/{id}/box-set` | Missing | Read catalog item box set |  |
| `GET /api/v2/catalog/items/{id}/collections` | Missing | List catalog item collections | Item detail’s membership rail. Distinct from opening a collection’s items. |
| `GET /api/v2/catalog/items/{id}/episodes` | Missing | List catalog item episodes |  |
| `GET /api/v2/catalog/items/{id}/manga-files` | Missing | List catalog item manga files |  |
| `GET /api/v2/catalog/items/{id}/themes/{theme_id}/audio` | Missing | Read theme song audio |  |
| `HEAD /api/v2/catalog/items/{id}/themes/{theme_id}/audio` | Missing | Head theme song audio |  |
| `POST /api/v2/catalog/items/{id}/themes/{theme_id}/playback` | Missing | Create theme song playback |  |
| `GET /api/v2/catalog/items/{id}/title-allowances` | Missing | List title allowance profiles |  |
| `POST /api/v2/catalog/items/{id}/trailers/refresh` | Missing | Refresh catalog item trailers |  |
| `POST /api/v2/catalog/items/{id}/translate-description` | Missing | Translate catalog item description |  |
| `GET /api/v2/catalog/items/{id}/versions` | Partial | List catalog item versions | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/catalog/letters` | Partial | Alphabetical jump bars on web, Apple and Android | Positions and contiguous runs in title order. Release and profile visibility apply before counting. Large rule combinations without an indexed count and plugin letter indexes remain open. |
| `GET /api/v2/catalog/people` | Partial | List people | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/catalog/people/{id}` | Partial | Read person | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/catalog/people/{id}/refresh` | Missing | Refresh person |  |
| `POST /api/v2/catalog/query` | Partial | Web browse/search and native structured filters | Shares the GET read pipeline for supported boolean rules, sorting and paging. Complete upstream rule coverage, insertion fencing, collection overlays and literary work grouping remain open. |
| `GET /api/v2/catalog/search/capabilities` | Partial | Read catalog search capabilities | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/catalog/series/{id}/seasons` | Partial | List series seasons | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/catalog/series/{id}/seasons/{num}` | Missing | Read series season |  |
| `GET /api/v2/catalog/series/{id}/seasons/{num}/episodes` | Partial | List season episodes | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/catalog/themes/capabilities` | Missing | Read theme songs capability |  |
| `GET /api/v2/catalog/works/{work_id}` | Missing | Read literary work |  |

## collections

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/collections` | Partial | Personal collection picker, profile collections and item actions | Profile-owned visible collections with an optional keyset cursor extension. The pinned clients still request a single envelope. Contains-item, sharing and writes remain open. |
| `POST /api/v2/collections` | Missing | Create collection |  |
| `GET /api/v2/collections/capabilities` | Implemented | Read collection capabilities | Collection read availability. Optional operations are disabled in the capability document. |
| `POST /api/v2/collections/groups` | Missing | Create collection group |  |
| `GET /api/v2/collections/groups/order` | Missing | Read collection groups order |  |
| `PUT /api/v2/collections/groups/order` | Missing | Reorder collection groups |  |
| `DELETE /api/v2/collections/groups/{id}` | Missing | Delete collection group |  |
| `GET /api/v2/collections/groups/{id}` | Missing | Read collection group |  |
| `PATCH /api/v2/collections/groups/{id}` | Missing | Update collection group |  |
| `POST /api/v2/collections/import/mdblist` | Missing | Import mdb list collection |  |
| `GET /api/v2/collections/import/mdblist/mine` | Missing | List my mdb list lists |  |
| `GET /api/v2/collections/import/mdblist/search` | Missing | Search mdb list lists |  |
| `GET /api/v2/collections/import/mdblist/top` | Missing | List top mdb list lists |  |
| `POST /api/v2/collections/import/tmdb` | Missing | Import tmdb collection |  |
| `POST /api/v2/collections/import/tmdb-list` | Missing | Import tmdb list collection |  |
| `GET /api/v2/collections/order` | Missing | Read collection order |  |
| `PUT /api/v2/collections/order` | Missing | Reorder collections |  |
| `POST /api/v2/collections/preview` | Missing | Preview collection |  |
| `GET /api/v2/collections/server` | Partial | Web and native server collection lists | Published collections across accessible libraries with optional per-library cursor paging. Counts on incomplete pages can be estimates. The pinned clients still request a single envelope. |
| `DELETE /api/v2/collections/sort-preference` | Missing | Clear collection sort preference |  |
| `PUT /api/v2/collections/sort-preference` | Missing | Save collection sort preference |  |
| `GET /api/v2/collections/templates` | Missing | List collection templates |  |
| `DELETE /api/v2/collections/{id}` | Missing | Delete collection |  |
| `GET /api/v2/collections/{id}` | Partial | Read collection | Read-only metadata with strong ETag. Editor mutations and complete editor metadata remain open. |
| `PATCH /api/v2/collections/{id}` | Missing | Update collection |  |
| `DELETE /api/v2/collections/{id}/image` | Missing | Delete collection image |  |
| `GET /api/v2/collections/{id}/items` | Partial | Read collection items | Visible membership page. Ether has no per-member added timestamp for computed membership. |
| `GET /api/v2/collections/{id}/items/order` | Missing | Read collection items order |  |
| `PUT /api/v2/collections/{id}/items/order` | Missing | Reorder collection items |  |
| `DELETE /api/v2/collections/{id}/items/{item_id}` | Missing | Remove collection item |  |
| `PUT /api/v2/collections/{id}/items/{item_id}` | Missing | Add collection item |  |
| `PUT /api/v2/collections/{id}/poster` | Missing | Upload collection poster |  |
| `POST /api/v2/collections/{id}/sync` | Missing | Sync collection |  |

## compat

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/compat/connect-info` | Missing | Read compat connect info |  |

## devices

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/devices` | Missing | List devices |  |
| `POST /api/v2/devices/push/apple` | Missing | Register apple push device |  |
| `GET /api/v2/devices/push/apple/capabilities` | Missing | Read apple push registration capabilities |  |
| `POST /api/v2/devices/push/apple/reset` | Missing | Reset apple push installation |  |
| `POST /api/v2/devices/push/apple/retire` | Missing | Retire apple push installation |  |
| `DELETE /api/v2/devices/{device_id}` | Missing | Forget device |  |
| `PATCH /api/v2/devices/{device_id}` | Missing | Update device |  |
| `DELETE /api/v2/devices/{device_id}/settings` | Missing | Clear device settings |  |

## diagnostics

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/diagnostics/capabilities` | Missing | Read diagnostics capabilities |  |
| `POST /api/v2/diagnostics/reports` | Missing | Upload diagnostics report |  |
| `POST /api/v2/diagnostics/reports/uploads` | Missing | Create diagnostics upload |  |
| `DELETE /api/v2/diagnostics/reports/uploads/{upload_id}` | Missing | Abort diagnostics upload |  |
| `PUT /api/v2/diagnostics/reports/uploads/{upload_id}/chunks/{chunk_index}` | Missing | Save diagnostics upload chunk |  |
| `POST /api/v2/diagnostics/reports/uploads/{upload_id}/complete` | Missing | Complete diagnostics upload |  |

## direct-connections

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `DELETE /api/v2/direct-connections/enrollment` | Missing | Withdraw direct connection device |  |
| `POST /api/v2/direct-connections/enrollment` | Missing | Enroll direct connection device |  |
| `GET /api/v2/direct-connections/netmap` | Missing | Read direct connection netmap |  |
| `POST /api/v2/direct-connections/registration` | Missing | Register direct connection peer |  |
| `GET /api/v2/direct-connections/signal` | Missing | Connect direct connection signal |  |

## direct-download

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/direct-download` | Missing | Read direct download |  |
| `HEAD /api/v2/direct-download` | Missing | Head direct download |  |
| `POST /api/v2/direct-download/links` | Missing | Create direct download link |  |

## direct-download-proxy

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/direct-download-proxy` | Missing | Read direct download proxy |  |
| `HEAD /api/v2/direct-download-proxy` | Missing | Head direct download proxy |  |

## docs

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/docs` | Missing | Read api docs |  |
| `HEAD /api/v2/docs` | Missing | Head api docs |  |
| `GET /api/v2/docs/init.js` | Missing | Read api docs initializer |  |
| `HEAD /api/v2/docs/init.js` | Missing | Head api docs initializer |  |
| `GET /api/v2/docs/swagger-ui-bundle.js` | Missing | Read api docs script |  |
| `HEAD /api/v2/docs/swagger-ui-bundle.js` | Missing | Head api docs script |  |
| `GET /api/v2/docs/swagger-ui-bundle.js.LICENSE.txt` | Missing | Read api docs script licenses |  |
| `HEAD /api/v2/docs/swagger-ui-bundle.js.LICENSE.txt` | Missing | Head api docs script licenses |  |
| `GET /api/v2/docs/swagger-ui.css` | Missing | Read api docs stylesheet |  |
| `HEAD /api/v2/docs/swagger-ui.css` | Missing | Head api docs stylesheet |  |

## downloads

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/downloads` | Missing | List downloads |  |
| `POST /api/v2/downloads` | Missing | Create downloads |  |
| `GET /api/v2/downloads/batches/{batch_id}/manifests` | Missing | List download batch manifests |  |
| `GET /api/v2/downloads/subscriptions` | Missing | List download subscriptions |  |
| `POST /api/v2/downloads/subscriptions` | Missing | Create download subscription |  |
| `POST /api/v2/downloads/subscriptions/sync` | Missing | Sync download subscription |  |
| `DELETE /api/v2/downloads/subscriptions/{id}` | Missing | Delete download subscription |  |
| `GET /api/v2/downloads/subscriptions/{id}` | Missing | Read download subscription |  |
| `PATCH /api/v2/downloads/subscriptions/{id}` | Missing | Update download subscription |  |
| `DELETE /api/v2/downloads/{id}` | Missing | Delete download |  |
| `PATCH /api/v2/downloads/{id}` | Missing | Report download status |  |
| `GET /api/v2/downloads/{id}/artwork/{kind}` | Missing | Read download artwork |  |
| `GET /api/v2/downloads/{id}/file` | Missing | Download file |  |
| `HEAD /api/v2/downloads/{id}/file` | Missing | Head download file |  |
| `GET /api/v2/downloads/{id}/file-proxy` | Missing | Download file via proxy |  |
| `HEAD /api/v2/downloads/{id}/file-proxy` | Missing | Head download file via proxy |  |
| `GET /api/v2/downloads/{id}/manifest` | Missing | Read download manifest |  |
| `POST /api/v2/downloads/{id}/prepare` | Missing | Prepare download again |  |
| `GET /api/v2/downloads/{id}/subtitles/{ref}` | Missing | Read download subtitle |  |

## ebooks

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/ebooks/{content_id}/annotations` | Missing | List ebook annotations |  |
| `POST /api/v2/ebooks/{content_id}/annotations` | Missing | Create ebook annotation |  |
| `DELETE /api/v2/ebooks/{content_id}/annotations/{annotation_id}` | Missing | Delete ebook annotation |  |
| `PATCH /api/v2/ebooks/{content_id}/annotations/{annotation_id}` | Missing | Update ebook annotation |  |
| `GET /api/v2/ebooks/{content_id}/files/{file_id}/read` | Missing | Read ebook file |  |
| `HEAD /api/v2/ebooks/{content_id}/files/{file_id}/read` | Missing | Head ebook file |  |
| `GET /api/v2/ebooks/{content_id}/progress` | Missing | Read ebook progress |  |
| `PUT /api/v2/ebooks/{content_id}/progress` | Missing | Save ebook progress |  |
| `GET /api/v2/ebooks/{content_id}/reader-config` | Missing | Read ebook reader config |  |
| `PUT /api/v2/ebooks/{content_id}/reader-config` | Missing | Save ebook reader config |  |

## events

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/events/capabilities` | Partial | Realtime clients discover subscription protocol and channels | Advertises user state, catalog and notifications when tickets and events are available. |
| `GET /api/v2/events/ws` | Partial | Web event client subscribes for catalog, progress and notification changes | Accepts notifications subscriptions and sends recent viewer episode alerts and live `notification.created` frames with the `episode.aired` payload type. Inbox sync, read state and upstream-only channels remain open. |
| `POST /api/v2/events/ws-ticket` | Partial | Create events socket ticket | Registered. Full upstream behavior and optional fields have not been verified. |

## favorites

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/favorites` | Implemented | List favorites |  |
| `DELETE /api/v2/favorites/{item_id}` | Implemented | Delete favorite |  |
| `GET /api/v2/favorites/{item_id}` | Implemented | Read favorite |  |
| `PUT /api/v2/favorites/{item_id}` | Implemented | Add favorite |  |
| `GET /api/v2/favorites/{item_id}/membership` | Missing | Read favorite membership |  |

## history

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/history` | Missing | List history |  |
| `POST /api/v2/history/remove` | Missing | Remove history entries |  |

## history-imports

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/history-imports/capability` | Missing | Read history import capability |  |
| `POST /api/v2/history-imports/emby-connect/login` | Missing | Login emby connect |  |
| `POST /api/v2/history-imports/plex/auth/check` | Missing | Check plex pin |  |
| `POST /api/v2/history-imports/plex/auth/pin` | Missing | Create plex pin |  |
| `GET /api/v2/history-imports/runs` | Missing | List history import runs |  |
| `POST /api/v2/history-imports/runs` | Missing | Create history import run |  |
| `GET /api/v2/history-imports/runs/{id}` | Missing | Read history import run |  |
| `GET /api/v2/history-imports/sources` | Missing | List history import sources |  |

## home

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/home/capabilities` | Implemented | Read home capabilities |  |
| `DELETE /api/v2/home/dismissals/{surface}/{item_id}` | Missing | Undismiss home item |  |
| `PUT /api/v2/home/dismissals/{surface}/{item_id}` | Partial | Dismiss home item | Removes the movie or the episode's show from Continue Watching and Next Up through the viewer's continue-watching removal; resume state is kept. A card another device has played past removes nothing. |
| `GET /api/v2/home/layout` | Partial | Read home layout | Uses Ether Home layout and shared viewer row visibility. |
| `GET /api/v2/home/sections` | Partial | List home sections | Populated Home rows from Ether’s layout, including shared viewer visibility. |
| `GET /api/v2/home/sections/{id}/items` | Implemented | Read home section items |  |

## images

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/images/capabilities` | Partial | Read image capabilities | Registered. Full upstream behavior and optional fields have not been verified. |

## invitations

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/invitations/accept` | Missing | Accept invitation link |  |
| `GET /api/v2/invitations/capabilities` | Missing | Read invitation capabilities |  |
| `POST /api/v2/invitations/lookup` | Missing | Lookup invitation link |  |
| `GET /api/v2/invitations/{token}` | Missing | Lookup invitation |  |
| `POST /api/v2/invitations/{token}/accept` | Missing | Accept invitation |  |

## issues

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/issues` | Missing | List issue reports |  |
| `POST /api/v2/issues` | Missing | Create issue report |  |
| `GET /api/v2/issues/status` | Missing | Read issue status |  |
| `DELETE /api/v2/issues/{id}` | Missing | Withdraw issue report |  |
| `GET /api/v2/issues/{id}` | Missing | Read issue report |  |
| `POST /api/v2/issues/{id}/comments` | Missing | Add issue report comment |  |
| `POST /api/v2/issues/{id}/reopen` | Missing | Reopen issue report |  |
| `POST /api/v2/issues/{id}/resolve` | Missing | Resolve issue report |  |

## item-posters

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/item-posters/{content_id}` | Missing | Read item poster |  |

## libraries

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/libraries` | Missing | List libraries |  |
| `POST /api/v2/libraries` | Missing | Create library |  |
| `GET /api/v2/libraries/capabilities` | Missing | Read library capabilities |  |
| `GET /api/v2/libraries/metadata-match-queue` | Missing | List metadata match queues |  |
| `GET /api/v2/libraries/provider-defaults` | Missing | Read library provider defaults |  |
| `GET /api/v2/libraries/realtime-monitoring` | Missing | Read library realtime monitoring |  |
| `POST /api/v2/libraries/reorder` | Missing | Reorder libraries |  |
| `GET /api/v2/libraries/roots` | Missing | List library roots |  |
| `DELETE /api/v2/libraries/roots/override` | Missing | Delete root override |  |
| `PUT /api/v2/libraries/roots/override` | Missing | Save root override |  |
| `GET /api/v2/libraries/skipped-roots` | Missing | List skipped roots |  |
| `GET /api/v2/libraries/stale-ids` | Missing | List stale ids |  |
| `POST /api/v2/libraries/stale-ids/{content_id}/rematch` | Missing | Rematch stale id |  |
| `GET /api/v2/libraries/unmatched-items` | Missing | List unmatched items |  |
| `DELETE /api/v2/libraries/unmatched-items/{content_id}/ignore` | Missing | Unignore unmatched item |  |
| `PUT /api/v2/libraries/unmatched-items/{content_id}/ignore` | Missing | Ignore unmatched item |  |
| `DELETE /api/v2/libraries/{id}` | Missing | Delete library |  |
| `PATCH /api/v2/libraries/{id}` | Missing | Update library |  |
| `POST /api/v2/libraries/{id}/check-mount` | Missing | Check library mount |  |
| `POST /api/v2/libraries/{id}/confirm-empty-root-cleanup` | Missing | Confirm empty root cleanup |  |
| `GET /api/v2/libraries/{id}/metadata-match-queue` | Missing | Read metadata match queue |  |
| `POST /api/v2/libraries/{id}/metadata-match-queue/cancel` | Missing | Cancel metadata match queue |  |
| `POST /api/v2/libraries/{id}/metadata-match-queue/retry` | Missing | Retry metadata match queue |  |
| `DELETE /api/v2/libraries/{id}/poster` | Missing | Delete library poster |  |
| `PUT /api/v2/libraries/{id}/poster` | Missing | Upload library poster |  |
| `GET /api/v2/libraries/{id}/providers` | Missing | Read library providers |  |
| `PUT /api/v2/libraries/{id}/providers` | Missing | Save library providers |  |
| `POST /api/v2/libraries/{id}/refresh-metadata` | Missing | Refresh library metadata |  |

## library

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/library/{id}/collections` | Partial | Library Collections tab in web, Apple and Android | Existing Ether collection folders drive groups and placement within the page. Optional cursor paging and signed artwork. The pinned clients still request a single envelope, and personal opt-in placement remains open. |
| `GET /api/v2/library/{id}/collections/{collection_id}/items` | Partial | Read library collection items | Library collection cards. Cursor positions follow Ether’s collection member order. |
| `GET /api/v2/library/{id}/layout` | Partial | Read library layout | Uses the active Ether library layout and shared viewer row visibility. |
| `GET /api/v2/library/{id}/sections` | Partial | List library sections | Populated library rows from Ether’s layout, including shared viewer visibility. |
| `GET /api/v2/library/{id}/sections/{section_id}/items` | Partial | Read library section items | Reads rows from the active library layout. |
| `GET /api/v2/library/{id}/user-collections` | Partial | List library user collections | Returns the empty placement list. Ether has no equivalent per-library syndication flag. |

## library-jobs

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/library-jobs/{job_id}` | Missing | Read library job |  |
| `POST /api/v2/library-jobs/{job_id}/cancel` | Missing | Cancel library job |  |

## library-playback-prefs

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/library-playback-prefs` | Missing | List library playback preferences |  |
| `DELETE /api/v2/library-playback-prefs/{library_id}` | Missing | Delete library playback preference |  |
| `PATCH /api/v2/library-playback-prefs/{library_id}` | Missing | Update library playback preference |  |

## markers

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/markers/files/{file_id}` | Missing | Read file markers |  |
| `PUT /api/v2/markers/files/{file_id}` | Missing | Save file markers |  |
| `DELETE /api/v2/markers/files/{file_id}/{segment}` | Missing | Clear file marker segment |  |
| `GET /api/v2/markers/items/{item_id}` | Missing | Read item markers |  |
| `PUT /api/v2/markers/items/{item_id}` | Missing | Save item markers |  |

## network-access

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/network-access/capabilities` | Missing | Read network access capabilities |  |

## not-interested

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/not-interested` | Implemented | List not interested |  |
| `DELETE /api/v2/not-interested/{item_id}` | Implemented | Unmark not interested |  |
| `GET /api/v2/not-interested/{item_id}` | Implemented | Read not interested |  |
| `PUT /api/v2/not-interested/{item_id}` | Implemented | Mark not interested |  |

## notifications

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/notifications` | Missing | List notifications |  |
| `GET /api/v2/notifications/capabilities` | Missing | Read notification capabilities |  |
| `DELETE /api/v2/notifications/discord-link` | Missing | Unlink notification discord |  |
| `GET /api/v2/notifications/discord-preferences` | Missing | Read notification discord preferences |  |
| `PUT /api/v2/notifications/discord-preferences` | Missing | Update notification discord preferences |  |
| `GET /api/v2/notifications/discord/link/callback` | Missing | Complete notification discord link |  |
| `POST /api/v2/notifications/discord/link/init` | Missing | Begin notification discord link |  |
| `GET /api/v2/notifications/email-preferences` | Missing | Read notification email preferences |  |
| `PUT /api/v2/notifications/email-preferences` | Missing | Update notification email preferences |  |
| `DELETE /api/v2/notifications/email-preferences/address` | Missing | Clear notification email address |  |
| `PUT /api/v2/notifications/email-preferences/address` | Missing | Request notification email verification |  |
| `GET /api/v2/notifications/email-preferences/address/capabilities` | Missing | Read notification email verification capabilities |  |
| `GET /api/v2/notifications/email/unsubscribe` | Missing | Unsubscribe notification email |  |
| `POST /api/v2/notifications/email/unsubscribe` | Missing | Unsubscribe notification email one click |  |
| `GET /api/v2/notifications/email/verify` | Missing | Verify notification email address |  |
| `GET /api/v2/notifications/plugin-channels` | Missing | List notification plugin channels |  |
| `GET /api/v2/notifications/plugin-destinations` | Missing | List notification plugin destinations |  |
| `POST /api/v2/notifications/plugin-destinations` | Missing | Create notification plugin destination |  |
| `DELETE /api/v2/notifications/plugin-destinations/{id}` | Missing | Delete notification plugin destination |  |
| `PUT /api/v2/notifications/plugin-destinations/{id}` | Missing | Update notification plugin destination |  |
| `POST /api/v2/notifications/plugin-destinations/{id}/test` | Missing | Test notification plugin destination |  |
| `GET /api/v2/notifications/preferences` | Missing | Read notification preferences |  |
| `PUT /api/v2/notifications/preferences` | Missing | Update notification preferences |  |
| `GET /api/v2/notifications/push/apple/display/{delivery_id}` | Missing | Read notification apple push display |  |
| `POST /api/v2/notifications/push/devices` | Missing | Register push device |  |
| `GET /api/v2/notifications/push/devices/capabilities` | Missing | Read push registration capabilities |  |
| `DELETE /api/v2/notifications/push/devices/{device_id}` | Missing | Unregister push device |  |
| `POST /api/v2/notifications/push/devices/{device_id}/retire` | Missing | Retire push device |  |
| `POST /api/v2/notifications/read-all` | Missing | Mark notifications read |  |
| `GET /api/v2/notifications/series` | Missing | List notification series |  |
| `POST /api/v2/notifications/series/mute` | Missing | Mute many notification series |  |
| `POST /api/v2/notifications/series/unmute` | Missing | Unmute many notification series |  |
| `DELETE /api/v2/notifications/series/{series_id}/mute` | Missing | Unmute notification series |  |
| `PUT /api/v2/notifications/series/{series_id}/mute` | Missing | Mute notification series |  |
| `GET /api/v2/notifications/sync` | Missing | Sync notifications |  |
| `GET /api/v2/notifications/unread-count` | Missing | Read notification unread count |  |
| `GET /api/v2/notifications/web-push/subscriptions` | Missing | List notification web push subscriptions |  |
| `POST /api/v2/notifications/web-push/subscriptions` | Missing | Subscribe notification web push |  |
| `DELETE /api/v2/notifications/web-push/subscriptions/{id}` | Missing | Delete notification web push subscription |  |
| `POST /api/v2/notifications/web-push/unsubscribe` | Missing | Unsubscribe notification web push |  |
| `GET /api/v2/notifications/webhooks` | Missing | List notification webhooks |  |
| `POST /api/v2/notifications/webhooks` | Missing | Create notification webhook |  |
| `DELETE /api/v2/notifications/webhooks/{id}` | Missing | Delete notification webhook |  |
| `PUT /api/v2/notifications/webhooks/{id}` | Missing | Update notification webhook |  |
| `POST /api/v2/notifications/webhooks/{id}/rotate-secret` | Missing | Rotate notification webhook secret |  |
| `POST /api/v2/notifications/webhooks/{id}/test` | Missing | Test notification webhook |  |
| `GET /api/v2/notifications/{id}` | Missing | Read notification |  |
| `POST /api/v2/notifications/{id}/read` | Missing | Mark notification read |  |

## onboarding

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/onboarding/capabilities` | Missing | Read onboarding capabilities |  |
| `GET /api/v2/onboarding/flow` | Missing | Read onboarding flow |  |
| `PUT /api/v2/onboarding/progress` | Missing | Update onboarding progress |  |
| `GET /api/v2/onboarding/state` | Missing | Read onboarding state |  |

## openapi.json

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/openapi.json` | Partial | Read open api document | Ether publishes its own route inventory. Schema definitions are still pending. |

## overlay-images

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/overlay-images/{ref}` | Missing | Read overlay image |  |
| `HEAD /api/v2/overlay-images/{ref}` | Missing | Head overlay image |  |

## password-resets

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/password-resets` | Missing | Request password reset |  |
| `POST /api/v2/password-resets/complete` | Missing | Complete password reset link |  |
| `POST /api/v2/password-resets/lookup` | Missing | Lookup password reset link |  |
| `GET /api/v2/password-resets/{token}` | Missing | Lookup password reset |  |
| `POST /api/v2/password-resets/{token}/complete` | Missing | Complete password reset |  |

## playback

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/playback/bandwidth-probe` | Partial | Web, Apple and Android time a binary download before Auto playback or during Test Speed | Serves bounded random bytes on the regular media path with per-viewer and per-node limits. Direct transport and proxy receipts remain open. |
| `POST /api/v2/playback/bandwidth-probe/results` | Partial | Web, Apple and Android save speed-test readings | Stores the latest measurement for the authenticated viewer, device and observed network path in existing preferences. No direct receipts or learned-limit interactions. |
| `GET /api/v2/playback/capabilities` | Partial | Players discover playback protocol, deliveries and speed-test support | Advertises `connection_speed_v1` and the same-origin probe URL when the measurement path is configured. Buffering-quality learning remains unadvertised. |
| `GET /api/v2/playback/connection` | Partial | Web, Apple and Android read the current route and saved speed | Reports local or remote, a current speed reading and its Auto budget when available, and a null learned limit. |
| `DELETE /api/v2/playback/connection/learned-limit` | Missing | Reset playback learned limit |  |
| `POST /api/v2/playback/route-events` | Partial | Report playback route event | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/playback/sessions/control/capabilities` | Partial | Read playback control socket capabilities | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/playback/sessions/{session_id}/control/ws` | Partial | Connect playback control socket | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/playback/sessions/{session_id}/control/ws-ticket` | Partial | Create playback control socket ticket | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/playback/start` | Partial | Start playback and receive a delivery plan | Auto starts use a valid client speed estimate in the shared playback capability builder. Replan and learned-limit parity remain open. |
| `GET /api/v2/playback/transcode/{session_id}/master.m3u8` | Missing | Read playback manifest |  |
| `HEAD /api/v2/playback/transcode/{session_id}/master.m3u8` | Missing | Head playback manifest |  |
| `GET /api/v2/playback/transcode/{session_id}/segment/{name}` | Missing | Read playback segment |  |
| `DELETE /api/v2/playback/{session_id}` | Partial | Stop playback | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/playback/{session_id}/progress` | Partial | Update playback progress | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/playback/{session_id}/replan` | Partial | Replan playback | Registered. Full upstream behavior and optional fields have not been verified. |

## plugin-content

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/plugin-content/capabilities` | Missing | Read plugin content capabilities |  |

## policy

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/policy/capability` | Missing | Read policy capability |  |

## probes

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v1/health` | Implemented | Unauthenticated legacy connection probe |  |
| `GET /api/v1/ready` | Missing | Operational readiness probe |  |

## profile

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/profile/export` | Missing | Export profile |  |
| `POST /api/v2/profile/import` | Missing | Import profile |  |
| `DELETE /api/v2/profile/sections` | Missing | Reset profile section overrides |  |
| `GET /api/v2/profile/sections` | Missing | List profile section overrides |  |
| `PUT /api/v2/profile/sections` | Missing | Replace profile section overrides |  |
| `GET /api/v2/profile/sections/baseline` | Missing | Read profile section baseline |  |
| `GET /api/v2/profile/sections/flags` | Missing | Read profile section flags |  |
| `GET /api/v2/profile/sections/settings` | Missing | Read profile section settings |  |

## profiles

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/profiles` | Partial | Apple, Android and web discover the signed-in profile and gate Add or Switch Profile | The signed-in Ether viewer is the single primary profile. `max_profiles: 1` and `has_pin: false` reflect the owner-managed account model. |
| `POST /api/v2/profiles` | Partial | Household profile creation | Returns the profile ceiling conflict for authenticated callers. Onboard a separate Ether account through the owner. |
| `GET /api/v2/profiles/household/sessions` | Missing | List household sessions |  |
| `DELETE /api/v2/profiles/{id}` | Missing | Delete profile |  |
| `PATCH /api/v2/profiles/{id}` | Partial | Update profile and playback preferences | Supported profile properties only. PIN changes return a structured capability error. |
| `GET /api/v2/profiles/{id}/allowed-collections` | Missing | List allowed collections |  |
| `DELETE /api/v2/profiles/{id}/allowed-collections/{collection_id}` | Missing | Disallow collection |  |
| `PUT /api/v2/profiles/{id}/allowed-collections/{collection_id}` | Missing | Allow collection |  |
| `GET /api/v2/profiles/{id}/allowed-titles` | Missing | List allowed titles |  |
| `POST /api/v2/profiles/{id}/allowed-titles/copy-collection` | Missing | Allow collection titles |  |
| `DELETE /api/v2/profiles/{id}/allowed-titles/{item_id}` | Missing | Disallow title |  |
| `PUT /api/v2/profiles/{id}/allowed-titles/{item_id}` | Missing | Allow title |  |
| `DELETE /api/v2/profiles/{id}/avatar` | Missing | Delete profile avatar |  |
| `PUT /api/v2/profiles/{id}/avatar` | Missing | Upload profile avatar |  |
| `POST /api/v2/profiles/{id}/verify-pin` | Partial | Client unlocks a PIN-protected profile before selection | The current account has no Silo profile PIN and receives a structured unsupported response. Other viewer IDs return 404. |

## progress

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/progress` | Missing | List progress |  |
| `GET /api/v2/progress/capabilities` | Missing | Read progress capabilities |  |
| `DELETE /api/v2/progress/{media_item_id}/position` | Missing | Clear resume position |  |

## ratings

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/ratings` | Missing | List ratings |  |
| `DELETE /api/v2/ratings/{item_id}` | Missing | Delete rating |  |
| `GET /api/v2/ratings/{item_id}` | Missing | Read rating |  |
| `PUT /api/v2/ratings/{item_id}` | Missing | Save rating |  |

## recommendations

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/recommendations/because-watched/{item_id}` | Missing | List because watched |  |
| `GET /api/v2/recommendations/discover` | Partial | Read discover | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/recommendations/for-you/main` | Missing | Read for you main |  |
| `GET /api/v2/recommendations/for-you/rows` | Missing | List for you rows |  |
| `GET /api/v2/recommendations/popular` | Missing | List popular |  |
| `GET /api/v2/recommendations/recently-added` | Missing | List recently added |  |
| `GET /api/v2/recommendations/section/{kind}` | Missing | Read recommendation section |  |
| `GET /api/v2/recommendations/similar-users` | Missing | List similar users liked |  |
| `GET /api/v2/recommendations/similar/{item_id}` | Partial | List similar | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/recommendations/taste-profile` | Missing | Read taste profile |  |
| `POST /api/v2/recommendations/taste-seed` | Missing | Create taste seed |  |
| `GET /api/v2/recommendations/taste-seed/items` | Missing | List taste seed items |  |
| `GET /api/v2/recommendations/watch-tonight` | Missing | Read watch tonight |  |
| `GET /api/v2/recommendations/watch-tonight/cards` | Missing | List watch tonight cards |  |

## requests

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/requests` | Missing | Create request |  |
| `GET /api/v2/requests/detail/{media_type}/{tmdb_id}` | Missing | Read request media detail |  |
| `GET /api/v2/requests/discover` | Missing | List discover sections |  |
| `GET /api/v2/requests/discover/browse/genre/{slug}` | Missing | Browse discover genre |  |
| `GET /api/v2/requests/discover/browse/network/{slug}` | Missing | Browse discover network |  |
| `GET /api/v2/requests/discover/browse/studio/{slug}` | Missing | Browse discover studio |  |
| `GET /api/v2/requests/discover/genres` | Missing | List discover genres |  |
| `GET /api/v2/requests/discover/networks` | Missing | List discover networks |  |
| `GET /api/v2/requests/discover/rows/{row_id}` | Missing | Read discover row |  |
| `GET /api/v2/requests/discover/studios` | Missing | List discover studios |  |
| `GET /api/v2/requests/discover/{section}` | Missing | Read discover section |  |
| `DELETE /api/v2/requests/follows/{media_type}/{tmdb_id}` | Missing | Unfollow request media |  |
| `PUT /api/v2/requests/follows/{media_type}/{tmdb_id}` | Missing | Follow request media |  |
| `GET /api/v2/requests/mine` | Missing | List my requests |  |
| `GET /api/v2/requests/search` | Missing | Search request media |  |
| `GET /api/v2/requests/status` | Partial | Read request status | Request actions are disabled. |
| `DELETE /api/v2/requests/{id}` | Missing | Remove failed request |  |
| `GET /api/v2/requests/{id}` | Missing | Read request |  |
| `POST /api/v2/requests/{id}/cancel` | Missing | Cancel request |  |

## scan

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/scan` | Missing | Start library scan |  |
| `POST /api/v2/scan/cancel` | Missing | Cancel library scans |  |
| `GET /api/v2/scan/capabilities` | Missing | Read scan capabilities |  |

## sections

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/sections/recipes` | Missing | List section recipes |  |
| `GET /api/v2/sections/recipes/{type}/candidates` | Missing | List section recipe candidates |  |
| `GET /api/v2/sections/seasonal-themes` | Missing | List seasonal themes |  |

## settings

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/settings/contract` | Partial | Read settings contract | Ether’s settings subset at manifest revision 24. |
| `GET /api/v2/settings/contract/capabilities` | Partial | Read settings contract capabilities | Settings discovery. Unsupported operations remain disabled. |
| `DELETE /api/v2/settings/device/subtitle-appearance` | Missing | Delete subtitle appearance device override |  |
| `PUT /api/v2/settings/device/subtitle-appearance` | Missing | Update subtitle appearance device override |  |
| `GET /api/v2/settings/overlay-config` | Partial | Read overlay config | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/settings/plugins` | Missing | List plugin settings |  |
| `GET /api/v2/settings/plugins/{installation_id}` | Missing | Read plugin settings |  |
| `PUT /api/v2/settings/plugins/{installation_id}` | Missing | Update plugin settings |  |
| `GET /api/v2/settings/subtitle-appearance/effective` | Missing | Read effective subtitle appearance |  |
| `GET /api/v2/settings/values` | Missing | List setting values |  |
| `GET /api/v2/settings/values/effective` | Partial | List effective settings | Effective values for Ether-supported settings keys. |
| `POST /api/v2/settings/values/effective` | Missing | Resolve effective settings |  |
| `PUT /api/v2/settings/values/nav.shortcuts/item` | Missing | Update navigation shortcut |  |
| `DELETE /api/v2/settings/values/{key}` | Partial | Delete setting value | Delete Ether-supported keys. Layout hide/pin settings remain unimplemented. |
| `GET /api/v2/settings/values/{key}` | Missing | Read setting value |  |
| `PUT /api/v2/settings/values/{key}` | Partial | Update setting value | Write Ether-supported keys. Layout hide/pin settings remain unimplemented. |

## shuffles

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/shuffles` | Missing | Create shuffle |  |
| `GET /api/v2/shuffles/capabilities` | Partial | Read shuffle capability | Returns unsupported. |
| `DELETE /api/v2/shuffles/{shuffle_id}` | Missing | Delete shuffle |  |
| `GET /api/v2/shuffles/{shuffle_id}` | Missing | Read shuffle |  |
| `POST /api/v2/shuffles/{shuffle_id}/advance` | Missing | Advance shuffle |  |
| `POST /api/v2/shuffles/{shuffle_id}/skip` | Missing | Skip shuffle item |  |

## stream

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/stream/{session_id}` | Implemented | Read playback media |  |
| `HEAD /api/v2/stream/{session_id}` | Implemented | Head playback media |  |
| `GET /api/v2/stream/{session_id}/subtitles/{track}` | Missing | Read playback subtitle |  |
| `HEAD /api/v2/stream/{session_id}/subtitles/{track}` | Missing | Head playback subtitle |  |
| `GET /api/v2/stream/{session_id}/subtitles/{track}/fonts` | Missing | Read playback subtitle fonts |  |

## subtitle-prefs

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `DELETE /api/v2/subtitle-prefs/{series_id}` | Implemented | Delete subtitle preference |  |
| `GET /api/v2/subtitle-prefs/{series_id}` | Implemented | Read subtitle preference |  |
| `PUT /api/v2/subtitle-prefs/{series_id}` | Implemented | Update subtitle preference |  |

## subtitles

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/subtitles/ai/jobs` | Missing | List subtitle ai jobs |  |
| `GET /api/v2/subtitles/ai/jobs/{job_id}` | Missing | Read subtitle ai job |  |
| `POST /api/v2/subtitles/ai/jobs/{job_id}/cancel` | Missing | Cancel subtitle ai job |  |
| `GET /api/v2/subtitles/ai/quota` | Missing | Read subtitle ai quota |  |
| `GET /api/v2/subtitles/ai/status` | Partial | Read subtitle ai status | Returns unsupported. |
| `POST /api/v2/subtitles/ai/translate` | Missing | Create subtitle ai job |  |
| `POST /api/v2/subtitles/detect-language` | Missing | Detect subtitle language |  |
| `POST /api/v2/subtitles/download` | Partial | Download subtitle | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/subtitles/providers/status` | Partial | Read subtitle provider status | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/subtitles/search` | Partial | Search subtitles | Registered. Full upstream behavior and optional fields have not been verified. |
| `DELETE /api/v2/subtitles/stored/{id}` | Missing | Delete stored subtitle |  |
| `GET /api/v2/subtitles/stored/{id}/metadata` | Missing | Read viewer subtitle metadata |  |
| `GET /api/v2/subtitles/stored/{id}/sync` | Missing | Read stored subtitle sync |  |
| `POST /api/v2/subtitles/stored/{id}/sync` | Missing | Sync stored subtitle |  |
| `PUT /api/v2/subtitles/stored/{id}/timing` | Missing | Save stored subtitle timing |  |
| `GET /api/v2/subtitles/sync/status` | Missing | Read subtitle sync status |  |
| `POST /api/v2/subtitles/upload` | Missing | Upload subtitle |  |
| `GET /api/v2/subtitles/{media_file_id}` | Missing | List stored subtitles |  |
| `GET /api/v2/subtitles/{media_file_id}/sync` | Missing | List subtitle sync |  |
| `GET /api/v2/subtitles/{media_file_id}/sync/{key}` | Missing | Read subtitle sync |  |
| `POST /api/v2/subtitles/{media_file_id}/sync/{key}` | Missing | Start subtitle sync |  |
| `PUT /api/v2/subtitles/{media_file_id}/sync/{key}/timing` | Missing | Save subtitle timing |  |

## sync

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `POST /api/v2/sync/progress` | Missing | Sync progress |  |
| `GET /api/v2/sync/progress/capabilities` | Missing | Read progress bootstrap capabilities |  |
| `POST /api/v2/sync/progress/snapshots` | Missing | Create progress bootstrap snapshot |  |
| `GET /api/v2/sync/progress/snapshots/{snapshot_id}` | Missing | Read progress bootstrap snapshot |  |

## system

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/system/connections` | Partial | Clients discover server identity and offered reconnect addresses | Returns the stable server identity, default route and the configured Silo published address when present. Provider routes and local TLS pins remain open. |
| `GET /api/v2/system/identity` | Implemented | Read server identity | Server identity and reconnect verification. |
| `GET /api/v2/system/info` | Implemented | Read system info | API-major handshake and build identity. OpenAPI digest describes the mounted Ether surface. |
| `GET /api/v2/system/setup` | Implemented | Read setup status | Reports an already configured Ether server. |

## theme

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/theme/branding` | Implemented | Read branding |  |
| `GET /api/v2/theme/capabilities` | Missing | Read branding capabilities |  |

## user

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/user/libraries` | Implemented | List user libraries | Viewer-visible library navigation. |
| `GET /api/v2/user/libraries/capabilities` | Missing | Read user library capabilities |  |

## watch

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/watch/{id}` | Implemented | Read watch state |  |
| `GET /api/v2/watch/{id}/trickplay` | Missing | Read watch trickplay |  |

## watch-providers

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/watch-providers` | Missing | List watch providers |  |
| `POST /api/v2/watch-providers/{provider}/auth/api-key` | Missing | Connect watch provider api key |  |
| `POST /api/v2/watch-providers/{provider}/auth/device-code` | Missing | Start watch provider device auth |  |
| `POST /api/v2/watch-providers/{provider}/auth/poll` | Missing | Poll watch provider device auth |  |
| `DELETE /api/v2/watch-providers/{provider}/connection` | Missing | Delete watch provider connection |  |
| `GET /api/v2/watch-providers/{provider}/connection` | Missing | Read watch provider connection |  |
| `PATCH /api/v2/watch-providers/{provider}/connection` | Missing | Update watch provider connection |  |
| `GET /api/v2/watch-providers/{provider}/connection/settings` | Missing | Read watch provider settings |  |
| `POST /api/v2/watch-providers/{provider}/sync` | Missing | Trigger watch provider sync |  |
| `GET /api/v2/watch-providers/{provider}/sync-runs` | Missing | List watch provider sync runs |  |

## watch-together

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/watch-together/capabilities` | Partial | Read watch together capabilities | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/watch-together/join` | Partial | Join watch together room | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/watch-together/rooms` | Partial | Create watch together room | Registered. Full upstream behavior and optional fields have not been verified. |
| `DELETE /api/v2/watch-together/rooms/{room_id}` | Partial | Close watch together room | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/watch-together/rooms/{room_id}` | Partial | Read watch together room | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/watch-together/rooms/{room_id}/member-state` | Missing | Query watch together member state |  |
| `GET /api/v2/watch-together/rooms/{room_id}/picker` | Missing | Read watch together room picker |  |
| `POST /api/v2/watch-together/rooms/{room_id}/playback/start` | Partial | Start watch together room playback | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/watch-together/rooms/{room_id}/playback/stop` | Partial | Stop watch together room playback | Registered. Full upstream behavior and optional fields have not been verified. |
| `PATCH /api/v2/watch-together/rooms/{room_id}/policy` | Partial | Update watch together room policy | Registered. Full upstream behavior and optional fields have not been verified. |
| `PUT /api/v2/watch-together/rooms/{room_id}/selection` | Partial | Select watch together room item | Registered. Full upstream behavior and optional fields have not been verified. |
| `PATCH /api/v2/watch-together/rooms/{room_id}/selection-mode` | Missing | Update watch together room selection mode |  |
| `POST /api/v2/watch-together/rooms/{room_id}/source-fallback` | Missing | Fallback watch together source |  |
| `PUT /api/v2/watch-together/rooms/{room_id}/staged-selection` | Partial | Stage watch together room item | Registered. Full upstream behavior and optional fields have not been verified. |
| `GET /api/v2/watch-together/rooms/{room_id}/suggestions` | Missing | List watch together suggestions |  |
| `POST /api/v2/watch-together/rooms/{room_id}/suggestions` | Missing | Create watch together suggestion |  |
| `POST /api/v2/watch-together/rooms/{room_id}/suggestions/promote` | Missing | Promote watch together suggestion |  |
| `DELETE /api/v2/watch-together/rooms/{room_id}/suggestions/{suggestion_id}` | Missing | Delete watch together suggestion |  |
| `DELETE /api/v2/watch-together/rooms/{room_id}/suggestions/{suggestion_id}/vote` | Missing | Unvote watch together suggestion |  |
| `POST /api/v2/watch-together/rooms/{room_id}/suggestions/{suggestion_id}/vote` | Missing | Vote watch together suggestion |  |
| `GET /api/v2/watch-together/rooms/{room_id}/ws` | Partial | Connect watch together socket | Registered. Full upstream behavior and optional fields have not been verified. |
| `POST /api/v2/watch-together/rooms/{room_id}/ws-ticket` | Partial | Create watch together socket ticket | Registered. Full upstream behavior and optional fields have not been verified. |

## watched

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `DELETE /api/v2/watched/{id}` | Implemented | Unmark watched |  |
| `POST /api/v2/watched/{id}` | Implemented | Mark watched |  |

## watchlist

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/watchlist` | Implemented | List watchlist |  |
| `GET /api/v2/watchlist/titles` | Missing | List watchlist titles |  |
| `DELETE /api/v2/watchlist/titles/{media_type}/{tmdb_id}` | Missing | Delete watchlist title |  |
| `PUT /api/v2/watchlist/titles/{media_type}/{tmdb_id}` | Missing | Add watchlist title |  |
| `DELETE /api/v2/watchlist/{item_id}` | Implemented | Delete watchlist entry |  |
| `GET /api/v2/watchlist/{item_id}` | Implemented | Read watchlist entry |  |
| `PUT /api/v2/watchlist/{item_id}` | Implemented | Add to watchlist |  |
| `GET /api/v2/watchlist/{item_id}/membership` | Missing | Read watchlist membership |  |

## webhook-sync

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/webhook-sync/capabilities` | Missing | Read webhook receiver capabilities |  |
| `GET /api/v2/webhook-sync/connections` | Missing | List webhook connections |  |
| `POST /api/v2/webhook-sync/connections` | Missing | Create webhook connection |  |
| `DELETE /api/v2/webhook-sync/connections/{id}` | Missing | Delete webhook connection |  |
| `PUT /api/v2/webhook-sync/connections/{id}` | Missing | Update webhook connection |  |
| `GET /api/v2/webhook-sync/connections/{id}/events` | Missing | List webhook events |  |
| `GET /api/v2/webhook-sync/connections/{id}/profile-mappings` | Missing | Read webhook mappings |  |
| `PUT /api/v2/webhook-sync/connections/{id}/profile-mappings` | Missing | Update webhook mappings |  |
| `POST /api/v2/webhook-sync/connections/{id}/webhook/rotate` | Missing | Rotate webhook connection |  |
| `POST /api/v2/webhook-sync/webhooks/{secret}` | Missing | Receive external webhook |  |

## admin

| Operation | Coverage | Upstream use | Ether behavior |
| --- | --- | --- | --- |
| `GET /api/v2/admin/access-groups` | Missing | List admin access groups |  |
| `POST /api/v2/admin/access-groups` | Missing | Create admin access group |  |
| `DELETE /api/v2/admin/access-groups/{id}` | Missing | Delete admin access group |  |
| `GET /api/v2/admin/access-groups/{id}` | Missing | Read admin access group |  |
| `PUT /api/v2/admin/access-groups/{id}` | Missing | Update admin access group |  |
| `GET /api/v2/admin/ai/capabilities` | Missing | Read admin ai capabilities |  |
| `GET /api/v2/admin/ai/chatgpt` | Missing | Read admin chat gpt connection |  |
| `DELETE /api/v2/admin/ai/chatgpt/accounts/{client_id}` | Missing | Disconnect admin chat gpt account |  |
| `POST /api/v2/admin/ai/chatgpt/accounts/{client_id}/select` | Missing | Select admin chat gpt account |  |
| `POST /api/v2/admin/ai/chatgpt/login` | Missing | Start admin chat gpt login |  |
| `POST /api/v2/admin/ai/chatgpt/login/complete` | Missing | Complete admin chat gpt login |  |
| `GET /api/v2/admin/ai/chatgpt/models` | Missing | List admin chat gpt models |  |
| `GET /api/v2/admin/ai/providers` | Missing | List admin ai providers |  |
| `POST /api/v2/admin/ai/providers` | Missing | Create admin ai provider |  |
| `POST /api/v2/admin/ai/providers/check` | Missing | Check admin ai provider |  |
| `DELETE /api/v2/admin/ai/providers/{id}` | Missing | Delete admin ai provider |  |
| `PATCH /api/v2/admin/ai/providers/{id}` | Missing | Update admin ai provider |  |
| `GET /api/v2/admin/ai/providers/{id}/models` | Missing | List admin ai provider models |  |
| `GET /api/v2/admin/api-keys` | Missing | List admin api keys |  |
| `POST /api/v2/admin/api-keys` | Missing | Create admin api key |  |
| `GET /api/v2/admin/api-keys/capabilities` | Missing | Read admin api key capabilities |  |
| `DELETE /api/v2/admin/api-keys/{id}` | Missing | Delete admin api key |  |
| `GET /api/v2/admin/api-keys/{id}` | Missing | Read admin api key |  |
| `PUT /api/v2/admin/api-keys/{id}/tier` | Missing | Update admin api key tier |  |
| `GET /api/v2/admin/autoscan/connections` | Missing | List admin autoscan connections |  |
| `POST /api/v2/admin/autoscan/connections` | Missing | Create admin autoscan connection |  |
| `POST /api/v2/admin/autoscan/connections/test` | Missing | Test admin autoscan connection |  |
| `DELETE /api/v2/admin/autoscan/connections/{id}` | Missing | Delete admin autoscan connection |  |
| `PUT /api/v2/admin/autoscan/connections/{id}` | Missing | Update admin autoscan connection |  |
| `GET /api/v2/admin/autoscan/events` | Missing | List admin autoscan events |  |
| `GET /api/v2/admin/autoscan/scan-source-plugins` | Missing | List admin autoscan available sources |  |
| `GET /api/v2/admin/autoscan/scans` | Missing | List admin autoscan scans |  |
| `GET /api/v2/admin/autoscan/settings` | Missing | Read admin autoscan settings |  |
| `PUT /api/v2/admin/autoscan/settings` | Missing | Update admin autoscan settings |  |
| `GET /api/v2/admin/autoscan/sources` | Missing | List admin autoscan sources |  |
| `POST /api/v2/admin/autoscan/sources` | Missing | Create admin autoscan source |  |
| `DELETE /api/v2/admin/autoscan/sources/{id}` | Missing | Delete admin autoscan source |  |
| `PUT /api/v2/admin/autoscan/sources/{id}` | Missing | Update admin autoscan source |  |
| `GET /api/v2/admin/autoscan/sources/{id}/rewrite-suggestions` | Missing | Read admin autoscan rewrite suggestions |  |
| `DELETE /api/v2/admin/autoscan/sources/{id}/webhook` | Missing | Delete admin autoscan source webhook |  |
| `POST /api/v2/admin/autoscan/sources/{id}/webhook` | Missing | Create admin autoscan source webhook |  |
| `POST /api/v2/admin/autoscan/sources/{id}/webhook/rotate` | Missing | Rotate admin autoscan source webhook |  |
| `GET /api/v2/admin/autoscan/status` | Missing | Read admin autoscan status |  |
| `POST /api/v2/admin/autoscan/trigger` | Missing | Trigger admin autoscan |  |
| `GET /api/v2/admin/backups` | Missing | List admin backups |  |
| `POST /api/v2/admin/backups` | Missing | Start admin backup |  |
| `GET /api/v2/admin/backups/capabilities` | Missing | Read admin backup capabilities |  |
| `POST /api/v2/admin/backups/s3/acknowledge-key` | Missing | Acknowledge admin backup key |  |
| `POST /api/v2/admin/backups/s3/test` | Missing | Test admin backup s3 |  |
| `GET /api/v2/admin/backups/uploads` | Missing | List admin backup uploads |  |
| `POST /api/v2/admin/backups/uploads` | Missing | Create admin backup upload |  |
| `DELETE /api/v2/admin/backups/uploads/{upload_id}` | Missing | Delete admin backup upload |  |
| `POST /api/v2/admin/backups/uploads/{upload_id}/complete` | Missing | Complete admin backup upload |  |
| `PUT /api/v2/admin/backups/uploads/{upload_id}/parts/{part}` | Missing | Save admin backup upload part |  |
| `POST /api/v2/admin/backups/uploads/{upload_id}/restore` | Missing | Start admin backup upload restore |  |
| `GET /api/v2/admin/backups/uploads/{upload_id}/restore-set` | Missing | Read admin backup upload restore set |  |
| `DELETE /api/v2/admin/backups/{id}` | Missing | Delete admin backup |  |
| `POST /api/v2/admin/backups/{id}/download-links` | Missing | Create admin backup download links |  |
| `GET /api/v2/admin/backups/{id}/objects/{name}` | Missing | Download admin backup object |  |
| `POST /api/v2/admin/backups/{id}/restore` | Missing | Start admin backup restore |  |
| `GET /api/v2/admin/backups/{id}/restore-set` | Missing | Read admin backup restore set |  |
| `DELETE /api/v2/admin/branding/assets/{kind}` | Missing | Delete admin branding asset |  |
| `POST /api/v2/admin/branding/assets/{kind}` | Missing | Upload admin branding asset |  |
| `GET /api/v2/admin/catalog/capabilities` | Missing | Read admin catalog capabilities |  |
| `POST /api/v2/admin/catalog/export` | Missing | Export admin catalog |  |
| `POST /api/v2/admin/catalog/export-jobs` | Missing | Create catalog export job |  |
| `POST /api/v2/admin/catalog/export-jobs/{id}/publish` | Missing | Publish catalog export job |  |
| `POST /api/v2/admin/catalog/import` | Missing | Import admin catalog |  |
| `POST /api/v2/admin/catalog/import-jobs` | Missing | Create catalog import job |  |
| `GET /api/v2/admin/catalog/import-sources` | Missing | List catalog import sources |  |
| `GET /api/v2/admin/catalog/items` | Missing | List admin catalog items |  |
| `GET /api/v2/admin/catalog/local-import-sources` | Missing | List local catalog import sources |  |
| `GET /api/v2/admin/catalog/search/status` | Missing | Read admin catalog search status |  |
| `GET /api/v2/admin/collection-groups/{group_id}/collections/order` | Missing | Read admin group collection order |  |
| `PUT /api/v2/admin/collection-groups/{group_id}/collections/order` | Missing | Move and reorder admin group collections |  |
| `DELETE /api/v2/admin/collection-groups/{id}` | Missing | Delete admin collection group |  |
| `GET /api/v2/admin/collection-groups/{id}` | Missing | Read admin collection group |  |
| `PATCH /api/v2/admin/collection-groups/{id}` | Missing | Update admin collection group |  |
| `GET /api/v2/admin/collection-jobs/{job_id}` | Missing | Read admin collection job |  |
| `GET /api/v2/admin/collections` | Missing | List admin collections |  |
| `POST /api/v2/admin/collections` | Missing | Create admin collection |  |
| `GET /api/v2/admin/collections/capabilities` | Missing | Read admin collection capabilities |  |
| `POST /api/v2/admin/collections/import/mdblist` | Missing | Import admin mdb list |  |
| `POST /api/v2/admin/collections/import/tmdb` | Missing | Import admin tmdb |  |
| `POST /api/v2/admin/collections/import/tmdb-list` | Missing | Import admin tmdb list |  |
| `GET /api/v2/admin/collections/mdblist/lists` | Missing | List admin mdb list lists |  |
| `GET /api/v2/admin/collections/order` | Missing | Read admin collection order |  |
| `PUT /api/v2/admin/collections/order` | Missing | Reorder admin collections |  |
| `POST /api/v2/admin/collections/preview` | Missing | Preview admin collection |  |
| `GET /api/v2/admin/collections/template-bundles` | Missing | List admin collection template bundles |  |
| `POST /api/v2/admin/collections/template-bundles/{bundle_id}/apply` | Missing | Apply admin collection template bundle |  |
| `POST /api/v2/admin/collections/template-bundles/{bundle_id}/apply-job` | Missing | Start admin collection template bundle job |  |
| `GET /api/v2/admin/collections/templates` | Missing | List admin collection templates |  |
| `DELETE /api/v2/admin/collections/{id}` | Missing | Delete admin collection |  |
| `GET /api/v2/admin/collections/{id}` | Missing | Read admin collection |  |
| `PATCH /api/v2/admin/collections/{id}` | Missing | Update admin collection |  |
| `PUT /api/v2/admin/collections/{id}/backdrop` | Missing | Upload admin collection backdrop |  |
| `DELETE /api/v2/admin/collections/{id}/image` | Missing | Delete admin collection image |  |
| `GET /api/v2/admin/collections/{id}/items` | Missing | Read admin collection items |  |
| `GET /api/v2/admin/collections/{id}/items/order` | Missing | Read admin collection items order |  |
| `PUT /api/v2/admin/collections/{id}/items/order` | Missing | Reorder admin collection items |  |
| `DELETE /api/v2/admin/collections/{id}/items/{item_id}` | Missing | Remove admin collection item |  |
| `PUT /api/v2/admin/collections/{id}/items/{item_id}` | Missing | Add admin collection item |  |
| `PUT /api/v2/admin/collections/{id}/poster` | Missing | Upload admin collection poster |  |
| `GET /api/v2/admin/collections/{id}/sections` | Missing | List admin collection sections |  |
| `POST /api/v2/admin/collections/{id}/sync` | Missing | Sync admin collection |  |
| `GET /api/v2/admin/dashboard/capabilities` | Missing | Read admin dashboard capabilities |  |
| `DELETE /api/v2/admin/dashboard/layout` | Missing | Reset admin dashboard layout |  |
| `GET /api/v2/admin/dashboard/layout` | Missing | Read admin dashboard layout |  |
| `PUT /api/v2/admin/dashboard/layout` | Missing | Save admin dashboard layout |  |
| `GET /api/v2/admin/devices` | Missing | List admin devices |  |
| `GET /api/v2/admin/devices/capabilities` | Missing | Read admin device capabilities |  |
| `GET /api/v2/admin/devices/{user_id}/{device_id}` | Missing | Read admin device |  |
| `DELETE /api/v2/admin/devices/{user_id}/{device_id}/connections/{connection_id}/learned-limit` | Missing | Reset admin device learned limit |  |
| `GET /api/v2/admin/diagnostics/reports` | Missing | List admin diagnostic reports |  |
| `DELETE /api/v2/admin/diagnostics/reports/{id}` | Missing | Delete admin diagnostic report |  |
| `GET /api/v2/admin/diagnostics/reports/{id}` | Missing | Read admin diagnostic report |  |
| `GET /api/v2/admin/diagnostics/reports/{id}/download` | Missing | Download admin diagnostic report |  |
| `GET /api/v2/admin/direct-connections/capabilities` | Missing | Read admin direct connections capabilities |  |
| `GET /api/v2/admin/direct-connections/peers` | Missing | List admin direct connection peers |  |
| `GET /api/v2/admin/direct-connections/status` | Missing | Read admin direct connections status |  |
| `GET /api/v2/admin/downloads/devices` | Missing | List admin download devices |  |
| `GET /api/v2/admin/downloads/entries` | Missing | List admin download entries |  |
| `GET /api/v2/admin/downloads/preparations` | Missing | List admin download preparations |  |
| `POST /api/v2/admin/downloads/preparations/cancel` | Missing | Cancel admin download preparations |  |
| `GET /api/v2/admin/downloads/preparations/capabilities` | Missing | Read admin download preparation capabilities |  |
| `POST /api/v2/admin/downloads/preparations/pause` | Missing | Pause admin download preparations |  |
| `POST /api/v2/admin/downloads/preparations/resume` | Missing | Resume admin download preparations |  |
| `POST /api/v2/admin/downloads/revoke` | Missing | Revoke admin downloads |  |
| `GET /api/v2/admin/downloads/storage` | Missing | Read admin download storage |  |
| `GET /api/v2/admin/downloads/storage/capabilities` | Missing | Read admin download storage capabilities |  |
| `GET /api/v2/admin/downloads/storage/events` | Missing | List admin download storage events |  |
| `GET /api/v2/admin/downloads/storage/files` | Missing | List admin download storage files |  |
| `POST /api/v2/admin/downloads/storage/files/delete` | Missing | Delete admin download storage files |  |
| `POST /api/v2/admin/downloads/storage/locations/{location}/cleanup` | Missing | Clean up admin download storage location |  |
| `POST /api/v2/admin/downloads/storage/locations/{location}/untracked/delete` | Missing | Delete admin download storage untracked files |  |
| `POST /api/v2/admin/email/test` | Missing | Send admin test email |  |
| `POST /api/v2/admin/files/{fileId}/contribute` | Missing | Contribute admin file markers |  |
| `GET /api/v2/admin/files/{fileId}/contributions` | Missing | List admin file marker contributions |  |
| `GET /api/v2/admin/filesystem/browse` | Missing | Browse admin filesystem |  |
| `GET /api/v2/admin/history-import-sources` | Missing | List admin history import sources |  |
| `POST /api/v2/admin/history-import-sources` | Missing | Create admin history import source |  |
| `DELETE /api/v2/admin/history-import-sources/{id}` | Missing | Delete admin history import source |  |
| `GET /api/v2/admin/history-import-sources/{id}` | Missing | Read admin history import source |  |
| `PUT /api/v2/admin/history-import-sources/{id}` | Missing | Update admin history import source |  |
| `GET /api/v2/admin/history-imports/capabilities` | Missing | Read admin history import capabilities |  |
| `GET /api/v2/admin/history-imports/mappings` | Missing | List admin history import mappings |  |
| `POST /api/v2/admin/history-imports/mappings` | Missing | Create admin history import mapping |  |
| `DELETE /api/v2/admin/history-imports/mappings/{id}` | Missing | Delete admin history import mapping |  |
| `GET /api/v2/admin/history-imports/mappings/{id}` | Missing | Read admin history import mapping |  |
| `PUT /api/v2/admin/history-imports/mappings/{id}` | Missing | Update admin history import mapping |  |
| `POST /api/v2/admin/history-imports/mappings/{id}/run` | Missing | Create admin history import run |  |
| `POST /api/v2/admin/history-imports/plex/login` | Missing | Login admin history import plex |  |
| `GET /api/v2/admin/history-imports/runs` | Missing | List admin history import runs |  |
| `GET /api/v2/admin/history-imports/runs/{id}` | Missing | Read admin history import run |  |
| `POST /api/v2/admin/history-imports/runs/{id}/cancel` | Missing | Cancel admin history import run |  |
| `POST /api/v2/admin/history-imports/sources/{id}/bulk-run` | Missing | Bulk create admin history import runs |  |
| `DELETE /api/v2/admin/history-imports/sources/{id}/token` | Missing | Clear admin history import token |  |
| `PUT /api/v2/admin/history-imports/sources/{id}/token` | Missing | Save admin history import token |  |
| `GET /api/v2/admin/history-imports/sources/{id}/users` | Missing | List admin history import external users |  |
| `GET /api/v2/admin/insights/activity` | Missing | Read admin insights activity |  |
| `GET /api/v2/admin/insights/bandwidth` | Missing | Read admin insights bandwidth |  |
| `GET /api/v2/admin/insights/capabilities` | Missing | Read admin insights capabilities |  |
| `GET /api/v2/admin/insights/devices` | Missing | Read admin insights devices |  |
| `GET /api/v2/admin/insights/library` | Missing | Read admin insights library |  |
| `GET /api/v2/admin/insights/people` | Missing | Read admin insights people |  |
| `GET /api/v2/admin/insights/titles` | Missing | Read admin insights titles |  |
| `GET /api/v2/admin/insights/titles/{content_id}` | Missing | Read admin insights title |  |
| `GET /api/v2/admin/invitations` | Missing | List admin invitations |  |
| `POST /api/v2/admin/invitations` | Missing | Create admin invitation |  |
| `GET /api/v2/admin/invitations/capabilities` | Missing | Read admin invitation capabilities |  |
| `DELETE /api/v2/admin/invitations/{id}` | Missing | Revoke admin invitation |  |
| `GET /api/v2/admin/invitations/{id}` | Missing | Read admin invitation |  |
| `POST /api/v2/admin/invitations/{id}/resend` | Missing | Resend admin invitation |  |
| `GET /api/v2/admin/invite-codes` | Missing | List admin invite codes |  |
| `POST /api/v2/admin/invite-codes` | Missing | Create admin invite code |  |
| `GET /api/v2/admin/invite-codes/capabilities` | Missing | Read admin invite code capabilities |  |
| `DELETE /api/v2/admin/invite-codes/{id}` | Missing | Delete admin invite code |  |
| `PUT /api/v2/admin/invite-codes/{id}` | Missing | Update admin invite code |  |
| `POST /api/v2/admin/invite-codes/{id}/top-up` | Missing | Top up admin invite code |  |
| `GET /api/v2/admin/ips` | Missing | List admin ip users |  |
| `GET /api/v2/admin/issue-settings` | Missing | Read admin issue settings |  |
| `PATCH /api/v2/admin/issue-settings` | Missing | Update admin issue settings |  |
| `GET /api/v2/admin/issue-trackers` | Missing | List issue tracker connections |  |
| `POST /api/v2/admin/issue-trackers` | Missing | Create issue tracker connection |  |
| `GET /api/v2/admin/issue-trackers/available` | Missing | List available issue trackers |  |
| `DELETE /api/v2/admin/issue-trackers/{id}` | Missing | Delete issue tracker connection |  |
| `GET /api/v2/admin/issue-trackers/{id}` | Missing | Read issue tracker connection |  |
| `PATCH /api/v2/admin/issue-trackers/{id}` | Missing | Update issue tracker connection |  |
| `POST /api/v2/admin/issue-trackers/{id}/test` | Missing | Test issue tracker connection |  |
| `GET /api/v2/admin/issues` | Missing | List admin issues |  |
| `GET /api/v2/admin/issues/counts` | Missing | Read admin issue counts |  |
| `DELETE /api/v2/admin/issues/{id}` | Missing | Delete admin issue |  |
| `GET /api/v2/admin/issues/{id}` | Missing | Read admin issue |  |
| `PATCH /api/v2/admin/issues/{id}` | Missing | Update admin issue |  |
| `POST /api/v2/admin/issues/{id}/forward` | Missing | Forward admin issue |  |
| `POST /api/v2/admin/issues/{id}/replies` | Missing | Reply admin issue |  |
| `GET /api/v2/admin/items/{id}/custom-seasons` | Missing | Read admin custom seasons |  |
| `PUT /api/v2/admin/items/{id}/custom-seasons` | Missing | Save admin custom seasons |  |
| `POST /api/v2/admin/items/{id}/custom-seasons/posters` | Missing | Upload admin custom season poster |  |
| `GET /api/v2/admin/items/{id}/episode-order` | Missing | Read admin episode order |  |
| `PUT /api/v2/admin/items/{id}/episode-order` | Missing | Save admin episode order |  |
| `GET /api/v2/admin/items/{id}/files` | Missing | List admin item files |  |
| `GET /api/v2/admin/items/{id}/images` | Missing | List admin item images |  |
| `POST /api/v2/admin/items/{id}/images/apply` | Missing | Apply admin item image |  |
| `POST /api/v2/admin/items/{id}/images/upload` | Missing | Upload admin item image |  |
| `POST /api/v2/admin/items/{id}/match/apply` | Missing | Apply admin item match |  |
| `GET /api/v2/admin/items/{id}/match/hints` | Missing | Read admin item match hints |  |
| `POST /api/v2/admin/items/{id}/match/search` | Missing | Search admin item matches |  |
| `POST /api/v2/admin/items/{id}/merge` | Missing | Merge admin item |  |
| `PATCH /api/v2/admin/items/{id}/metadata` | Missing | Update admin item metadata |  |
| `POST /api/v2/admin/items/{id}/metadata-translation` | Missing | Translate admin item metadata |  |
| `GET /api/v2/admin/items/{id}/metadata-translation/jobs` | Missing | List admin metadata translation jobs |  |
| `POST /api/v2/admin/items/{id}/metadata-translation/jobs/{job_id}/cancel` | Missing | Cancel admin metadata translation |  |
| `POST /api/v2/admin/items/{id}/redetect-intro` | Missing | Redetect admin episode intro |  |
| `POST /api/v2/admin/items/{id}/redetect-markers` | Missing | Redetect admin item markers |  |
| `POST /api/v2/admin/items/{id}/refresh-markers` | Missing | Refresh admin episode markers |  |
| `POST /api/v2/admin/items/{id}/refresh-metadata` | Missing | Refresh admin item metadata |  |
| `POST /api/v2/admin/items/{id}/split` | Missing | Split admin item |  |
| `GET /api/v2/admin/items/{id}/trickplay` | Missing | Read admin item trickplay |  |
| `POST /api/v2/admin/items/{id}/trickplay/regenerate` | Missing | Regenerate admin item trickplay |  |
| `PATCH /api/v2/admin/jellyfin-compat/settings` | Missing | Update admin jellyfin compat settings |  |
| `GET /api/v2/admin/jellyfin-compat/status` | Missing | Read admin jellyfin compat status |  |
| `POST /api/v2/admin/jellyfin-compat/web/install` | Missing | Install admin jellyfin compat web |  |
| `POST /api/v2/admin/jellyfin-compat/web/remove` | Missing | Remove admin jellyfin compat web |  |
| `GET /api/v2/admin/jobs` | Missing | List admin jobs |  |
| `GET /api/v2/admin/jobs/capabilities` | Missing | Read admin job capabilities |  |
| `GET /api/v2/admin/jobs/{id}` | Missing | Read admin job |  |
| `GET /api/v2/admin/jobs/{id}/artifact` | Missing | Download admin job artifact |  |
| `POST /api/v2/admin/jobs/{id}/cancel` | Missing | Cancel admin job |  |
| `GET /api/v2/admin/libraries/{library_id}/collection-groups` | Missing | List admin collection groups |  |
| `POST /api/v2/admin/libraries/{library_id}/collection-groups` | Missing | Create admin collection group |  |
| `GET /api/v2/admin/libraries/{library_id}/collection-groups/order` | Missing | Read admin collection group order |  |
| `PUT /api/v2/admin/libraries/{library_id}/collection-groups/order` | Missing | Reorder admin collection groups |  |
| `POST /api/v2/admin/libraries/{library_id}/metadata-translation` | Missing | Translate library metadata |  |
| `GET /api/v2/admin/libraries/{library_id}/metadata-translation/jobs` | Missing | List library metadata translation jobs |  |
| `POST /api/v2/admin/libraries/{library_id}/metadata-translation/jobs/{job_id}/cancel` | Missing | Cancel library metadata translation |  |
| `GET /api/v2/admin/literary-works/items/{content_id}/candidates` | Missing | List admin literary candidates |  |
| `POST /api/v2/admin/literary-works/link` | Missing | Link admin literary items |  |
| `POST /api/v2/admin/literary-works/matches/confirm` | Missing | Confirm admin literary match |  |
| `POST /api/v2/admin/literary-works/matches/ignore` | Missing | Ignore admin literary match |  |
| `DELETE /api/v2/admin/literary-works/{work_id}/items/{content_id}` | Missing | Unlink admin literary item |  |
| `GET /api/v2/admin/logs/app` | Missing | List admin operational logs |  |
| `GET /api/v2/admin/logs/audit` | Missing | List admin audit logs |  |
| `GET /api/v2/admin/logs/ws` | Missing | Connect admin logs socket |  |
| `POST /api/v2/admin/logs/ws-ticket` | Missing | Create admin logs socket ticket |  |
| `GET /api/v2/admin/logs/ws/capabilities` | Missing | Read admin logs socket capabilities |  |
| `GET /api/v2/admin/markers/capabilities` | Missing | Read admin marker capabilities |  |
| `GET /api/v2/admin/markers/files/{fileId}/history` | Missing | List admin file marker history |  |
| `GET /api/v2/admin/markers/history` | Missing | List admin marker history |  |
| `GET /api/v2/admin/markers/items/{id}/history` | Missing | List admin item marker history |  |
| `GET /api/v2/admin/markers/providers` | Missing | List admin marker providers |  |
| `PUT /api/v2/admin/markers/providers/{provider}` | Missing | Update admin marker provider |  |
| `POST /api/v2/admin/markers/providers/{provider}/validate` | Missing | Validate admin marker provider |  |
| `POST /api/v2/admin/network-access/{provider}/connect` | Missing | Connect network access |  |
| `POST /api/v2/admin/network-access/{provider}/disconnect` | Missing | Disconnect network access |  |
| `GET /api/v2/admin/network-access/{provider}/status` | Missing | Read admin network access status |  |
| `GET /api/v2/admin/node-sessions` | Missing | List admin node sessions |  |
| `GET /api/v2/admin/nodes` | Missing | List admin nodes |  |
| `POST /api/v2/admin/nodes` | Missing | Create admin node |  |
| `GET /api/v2/admin/nodes/capabilities` | Missing | Read admin node capabilities |  |
| `POST /api/v2/admin/nodes/force-reload` | Missing | Force reload admin nodes |  |
| `GET /api/v2/admin/nodes/summary` | Missing | List admin node summaries |  |
| `DELETE /api/v2/admin/nodes/{id}` | Missing | Delete admin node |  |
| `PUT /api/v2/admin/nodes/{id}` | Missing | Update admin node |  |
| `POST /api/v2/admin/nodes/{id}/check` | Missing | Check admin node |  |
| `POST /api/v2/admin/nodes/{id}/drain` | Missing | Drain admin node |  |
| `POST /api/v2/admin/nodes/{id}/force-reload` | Missing | Force reload admin node |  |
| `POST /api/v2/admin/nodes/{id}/key` | Missing | Issue admin node key |  |
| `POST /api/v2/admin/nodes/{id}/reprobe` | Missing | Reprobe admin node |  |
| `POST /api/v2/admin/nodes/{id}/resume` | Missing | Resume admin node |  |
| `POST /api/v2/admin/notifications/discord/test` | Missing | Test admin discord notification |  |
| `POST /api/v2/admin/notifications/push/apple/test` | Missing | Test admin apple push notification |  |
| `POST /api/v2/admin/notifications/push/fcm/test` | Missing | Test admin android push notification |  |
| `DELETE /api/v2/admin/notifications/push/relay` | Missing | Clear admin notification relay |  |
| `POST /api/v2/admin/notifications/push/relay/register` | Missing | Register admin notification relay |  |
| `GET /api/v2/admin/notifications/server-channels` | Missing | List admin notification server channels |  |
| `POST /api/v2/admin/notifications/server-channels` | Missing | Create admin notification server channel |  |
| `DELETE /api/v2/admin/notifications/server-channels/{id}` | Missing | Delete admin notification server channel |  |
| `PUT /api/v2/admin/notifications/server-channels/{id}` | Missing | Update admin notification server channel |  |
| `POST /api/v2/admin/notifications/server-channels/{id}/rotate-secret` | Missing | Rotate admin notification server channel secret |  |
| `POST /api/v2/admin/notifications/server-channels/{id}/test` | Missing | Test admin notification server channel |  |
| `POST /api/v2/admin/overlay-images` | Missing | Upload admin overlay image |  |
| `DELETE /api/v2/admin/overlay-images/{ref}` | Missing | Delete admin overlay image |  |
| `PATCH /api/v2/admin/people/{id}` | Missing | Update admin person |  |
| `POST /api/v2/admin/people/{id}/refresh` | Missing | Refresh admin person |  |
| `GET /api/v2/admin/playback-history` | Missing | List admin playback history |  |
| `GET /api/v2/admin/playback-history/capabilities` | Missing | Read admin playback history capabilities |  |
| `GET /api/v2/admin/playback-history/{session_id}` | Missing | Read admin playback history entry |  |
| `GET /api/v2/admin/playback-routing/capabilities` | Missing | Read admin playback routing capabilities |  |
| `GET /api/v2/admin/plugins/capabilities` | Missing | Read admin plugin capabilities |  |
| `GET /api/v2/admin/plugins/catalog` | Missing | List admin plugin catalog |  |
| `GET /api/v2/admin/plugins/catalog-settings` | Missing | Read admin plugin catalog settings |  |
| `PUT /api/v2/admin/plugins/catalog-settings` | Missing | Update admin plugin catalog settings |  |
| `GET /api/v2/admin/plugins/catalog-status` | Missing | Read admin plugin catalog status |  |
| `GET /api/v2/admin/plugins/installations` | Missing | List admin plugin installations |  |
| `POST /api/v2/admin/plugins/installations` | Missing | Create admin plugin installation |  |
| `DELETE /api/v2/admin/plugins/installations/{id}` | Missing | Delete admin plugin installation |  |
| `PUT /api/v2/admin/plugins/installations/{id}` | Missing | Update admin plugin installation |  |
| `PUT /api/v2/admin/plugins/installations/{id}/auth-binding` | Missing | Update admin plugin auth binding |  |
| `POST /api/v2/admin/plugins/installations/{id}/auth-binding/test` | Missing | Test admin plugin auth binding |  |
| `PUT /api/v2/admin/plugins/installations/{id}/config` | Missing | Update admin plugin installation config |  |
| `POST /api/v2/admin/plugins/installations/{id}/config/test` | Missing | Test admin plugin installation config |  |
| `POST /api/v2/admin/plugins/installations/{id}/restart` | Missing | Restart admin plugin installation |  |
| `PUT /api/v2/admin/plugins/installations/{id}/task-bindings/{capability_id}` | Missing | Update admin plugin task binding |  |
| `POST /api/v2/admin/plugins/installations/{id}/update` | Missing | Apply admin plugin update |  |
| `GET /api/v2/admin/plugins/provisioning-status` | Missing | List admin plugin provisioning status |  |
| `GET /api/v2/admin/plugins/repositories` | Missing | List admin plugin repositories |  |
| `POST /api/v2/admin/plugins/repositories` | Missing | Create admin plugin repository |  |
| `DELETE /api/v2/admin/plugins/repositories/{id}` | Missing | Delete admin plugin repository |  |
| `PUT /api/v2/admin/plugins/repositories/{id}` | Missing | Update admin plugin repository |  |
| `POST /api/v2/admin/plugins/uploads` | Missing | Upload admin plugin installation |  |
| `POST /api/v2/admin/plugins/uploads/chunked` | Missing | Create admin plugin upload |  |
| `DELETE /api/v2/admin/plugins/uploads/chunked/{upload_id}` | Missing | Cancel admin plugin upload |  |
| `PUT /api/v2/admin/plugins/uploads/chunked/{upload_id}/chunks/{chunk_index}` | Missing | Save admin plugin upload chunk |  |
| `POST /api/v2/admin/plugins/uploads/chunked/{upload_id}/complete` | Missing | Complete admin plugin upload |  |
| `GET /api/v2/admin/policy/decisions` | Missing | List admin policy decisions |  |
| `GET /api/v2/admin/policy/decisions/{id}` | Missing | Read admin policy decision |  |
| `GET /api/v2/admin/policy/documents` | Missing | List admin policy documents |  |
| `POST /api/v2/admin/policy/documents` | Missing | Create admin policy document |  |
| `DELETE /api/v2/admin/policy/documents/{id}` | Missing | Delete admin policy document |  |
| `GET /api/v2/admin/policy/documents/{id}` | Missing | Read admin policy document |  |
| `PATCH /api/v2/admin/policy/documents/{id}` | Missing | Save admin policy enabled |  |
| `PUT /api/v2/admin/policy/documents/{id}/active-version` | Missing | Activate admin policy version |  |
| `GET /api/v2/admin/policy/documents/{id}/versions` | Missing | List admin policy versions |  |
| `POST /api/v2/admin/policy/documents/{id}/versions` | Missing | Create admin policy version |  |
| `GET /api/v2/admin/policy/documents/{id}/versions/{version}` | Missing | Read admin policy version |  |
| `POST /api/v2/admin/policy/simulate` | Missing | Simulate admin policy |  |
| `POST /api/v2/admin/policy/validate` | Missing | Validate admin policy |  |
| `GET /api/v2/admin/policy/vendor` | Missing | List admin policy vendor |  |
| `GET /api/v2/admin/rate-limits/config` | Missing | Read admin rate limit config |  |
| `PATCH /api/v2/admin/rate-limits/config` | Missing | Update admin rate limit config |  |
| `GET /api/v2/admin/rate-limits/status` | Missing | Read admin rate limit status |  |
| `GET /api/v2/admin/rating-sources` | Missing | List admin rating sources |  |
| `GET /api/v2/admin/rating-sources/capabilities` | Missing | Read admin rating source capabilities |  |
| `POST /api/v2/admin/recommendations/embeddings/reset` | Missing | Reset admin recommendation embeddings |  |
| `GET /api/v2/admin/recommendations/status` | Missing | Read admin recommendations status |  |
| `POST /api/v2/admin/recommendations/trigger/cowatch` | Missing | Trigger admin recommendation cowatch |  |
| `POST /api/v2/admin/recommendations/trigger/embeddings` | Missing | Trigger admin recommendation embeddings |  |
| `POST /api/v2/admin/recommendations/trigger/recommendations` | Missing | Trigger admin recommendation refresh |  |
| `POST /api/v2/admin/recommendations/trigger/taste-profiles` | Missing | Trigger admin recommendation taste profiles |  |
| `DELETE /api/v2/admin/request-discover/layout` | Missing | Reset request discover layout |  |
| `GET /api/v2/admin/request-discover/layout` | Missing | Read request discover layout |  |
| `PUT /api/v2/admin/request-discover/layout` | Missing | Update request discover layout |  |
| `POST /api/v2/admin/request-discover/preview` | Missing | Preview request discover row |  |
| `GET /api/v2/admin/request-discover/watch-providers` | Missing | List request watch providers |  |
| `GET /api/v2/admin/request-groups/{group_id}/limit` | Missing | Read admin request group limit |  |
| `PUT /api/v2/admin/request-groups/{group_id}/limit` | Missing | Update admin request group limit |  |
| `GET /api/v2/admin/request-integrations` | Missing | List request integrations |  |
| `POST /api/v2/admin/request-integrations` | Missing | Create request integration |  |
| `DELETE /api/v2/admin/request-integrations/{id}` | Missing | Delete request integration |  |
| `GET /api/v2/admin/request-integrations/{id}` | Missing | Read request integration |  |
| `PUT /api/v2/admin/request-integrations/{id}` | Missing | Update request integration |  |
| `POST /api/v2/admin/request-integrations/{id}/options` | Missing | Load request integration options |  |
| `GET /api/v2/admin/request-routes` | Missing | List request routes |  |
| `POST /api/v2/admin/request-routes` | Missing | Create request route |  |
| `POST /api/v2/admin/request-routes/order` | Missing | Reorder request routes |  |
| `POST /api/v2/admin/request-routes/preview` | Missing | Preview request route |  |
| `GET /api/v2/admin/request-routes/titles` | Missing | Search request route titles |  |
| `DELETE /api/v2/admin/request-routes/{id}` | Missing | Delete request route |  |
| `GET /api/v2/admin/request-routes/{id}` | Missing | Read request route |  |
| `PUT /api/v2/admin/request-routes/{id}` | Missing | Update request route |  |
| `GET /api/v2/admin/request-routing` | Missing | Read request routing |  |
| `PUT /api/v2/admin/request-routing` | Missing | Update request routing |  |
| `GET /api/v2/admin/request-settings` | Missing | Read admin request settings |  |
| `PUT /api/v2/admin/request-settings` | Missing | Update admin request settings |  |
| `GET /api/v2/admin/request-users/{user_id}/limit` | Missing | Read admin request user limit |  |
| `PUT /api/v2/admin/request-users/{user_id}/limit` | Missing | Update admin request user limit |  |
| `GET /api/v2/admin/request-users/{user_id}/usage` | Missing | Read admin request user usage |  |
| `GET /api/v2/admin/requests` | Missing | List admin requests |  |
| `GET /api/v2/admin/requests/capabilities` | Missing | Read admin request capabilities |  |
| `GET /api/v2/admin/requests/counts` | Missing | Read admin request counts |  |
| `POST /api/v2/admin/requests/{id}/approve` | Missing | Admin approve request |  |
| `POST /api/v2/admin/requests/{id}/cancel` | Missing | Admin cancel request |  |
| `POST /api/v2/admin/requests/{id}/decline` | Missing | Admin decline request |  |
| `GET /api/v2/admin/requests/{id}/events` | Missing | List admin request events |  |
| `GET /api/v2/admin/requests/{id}/poster` | Missing | Read admin request poster |  |
| `POST /api/v2/admin/requests/{id}/retry` | Missing | Admin retry request |  |
| `GET /api/v2/admin/sections` | Missing | List admin sections |  |
| `POST /api/v2/admin/sections` | Missing | Create admin section |  |
| `POST /api/v2/admin/sections/bulk` | Missing | Bulk create admin sections |  |
| `GET /api/v2/admin/sections/capabilities` | Missing | Read admin section capabilities |  |
| `PUT /api/v2/admin/sections/defaults` | Missing | Restore admin sections |  |
| `GET /api/v2/admin/sections/order` | Missing | Read admin section order |  |
| `PUT /api/v2/admin/sections/order` | Missing | Reorder admin sections |  |
| `POST /api/v2/admin/sections/preview` | Missing | Preview admin section |  |
| `DELETE /api/v2/admin/sections/{id}` | Missing | Delete admin section |  |
| `GET /api/v2/admin/sections/{id}` | Missing | Read admin section |  |
| `PATCH /api/v2/admin/sections/{id}` | Missing | Update admin section |  |
| `POST /api/v2/admin/server/restart` | Missing | Request admin server restart |  |
| `GET /api/v2/admin/server/status` | Missing | Read admin server status |  |
| `GET /api/v2/admin/sessions` | Missing | List admin playback sessions |  |
| `GET /api/v2/admin/sessions/capabilities` | Missing | Read admin playback session capabilities |  |
| `GET /api/v2/admin/sessions/command-capabilities` | Missing | Read admin playback command capabilities |  |
| `GET /api/v2/admin/sessions/summary` | Missing | Read admin playback summary |  |
| `POST /api/v2/admin/sessions/{session_id}/message` | Missing | Message admin playback session |  |
| `POST /api/v2/admin/sessions/{session_id}/pause` | Missing | Pause admin playback session |  |
| `POST /api/v2/admin/sessions/{session_id}/resume` | Missing | Resume admin playback session |  |
| `POST /api/v2/admin/sessions/{session_id}/stop` | Missing | Stop admin playback session |  |
| `POST /api/v2/admin/sessions/{session_id}/terminate` | Missing | Terminate admin playback session |  |
| `GET /api/v2/admin/settings` | Missing | Read admin stored settings |  |
| `PUT /api/v2/admin/settings` | Missing | Update admin settings |  |
| `POST /api/v2/admin/settings/check/{kind}` | Missing | Check admin settings connection |  |
| `GET /api/v2/admin/settings/effective` | Missing | Read admin effective settings |  |
| `GET /api/v2/admin/settings/restart-keys` | Missing | Read admin restart keys |  |
| `GET /api/v2/admin/settings/sensitive-status` | Missing | Read admin sensitive settings status |  |
| `GET /api/v2/admin/settings/{key}` | Missing | Read admin setting |  |
| `PUT /api/v2/admin/settings/{key}` | Missing | Update admin setting |  |
| `GET /api/v2/admin/sign-in/local-password-off/accounts` | Missing | List admin local password off accounts |  |
| `GET /api/v2/admin/stats` | Missing | Read admin dashboard stats |  |
| `GET /api/v2/admin/stats/api-clients` | Missing | Read admin dashboard api clients |  |
| `GET /api/v2/admin/stats/api-clients/{session_id}/endpoints` | Missing | Read admin dashboard api client endpoints |  |
| `GET /api/v2/admin/stats/downloads` | Missing | Read admin dashboard downloads stats |  |
| `GET /api/v2/admin/stats/playback-activity` | Missing | Read admin dashboard playback activity |  |
| `GET /api/v2/admin/stats/timeseries` | Missing | Read admin dashboard timeseries |  |
| `GET /api/v2/admin/stats/top-activity` | Missing | Read admin dashboard top activity |  |
| `POST /api/v2/admin/storage-transitions` | Missing | Create admin storage transition |  |
| `GET /api/v2/admin/storage-transitions/capabilities` | Missing | Read admin storage transition capabilities |  |
| `GET /api/v2/admin/storage-transitions/source-health` | Missing | Read admin storage transition source health |  |
| `GET /api/v2/admin/stream-telemetry/parity` | Missing | Read admin stream telemetry parity |  |
| `GET /api/v2/admin/subtitle-providers` | Missing | List admin subtitle providers |  |
| `GET /api/v2/admin/subtitle-providers/{provider}` | Missing | Read admin subtitle provider configuration |  |
| `PUT /api/v2/admin/subtitle-providers/{provider}` | Missing | Update admin subtitle provider configuration |  |
| `POST /api/v2/admin/subtitle-providers/{provider}/test` | Missing | Test admin subtitle provider |  |
| `GET /api/v2/admin/subtitles` | Missing | List admin stored subtitles |  |
| `DELETE /api/v2/admin/subtitles/{id}` | Missing | Delete admin stored subtitle |  |
| `GET /api/v2/admin/subtitles/{id}` | Missing | Read admin subtitle metadata |  |
| `PATCH /api/v2/admin/subtitles/{id}` | Missing | Update admin subtitle metadata |  |
| `GET /api/v2/admin/subtitles/{id}/download` | Missing | Download admin stored subtitle |  |
| `GET /api/v2/admin/system/build` | Missing | Read admin build info |  |
| `GET /api/v2/admin/system/hw-accel` | Missing | Read admin hardware acceleration |  |
| `GET /api/v2/admin/system/resources` | Missing | Read admin system resources |  |
| `GET /api/v2/admin/system/resources/capabilities` | Missing | Read admin resource capabilities |  |
| `GET /api/v2/admin/tasks` | Missing | List admin tasks |  |
| `GET /api/v2/admin/tasks/{key}` | Missing | Read admin task |  |
| `POST /api/v2/admin/tasks/{key}/cancel` | Missing | Cancel admin task |  |
| `GET /api/v2/admin/tasks/{key}/history` | Missing | List admin task history |  |
| `GET /api/v2/admin/tasks/{key}/metrics` | Missing | Read admin task metrics |  |
| `POST /api/v2/admin/tasks/{key}/run` | Missing | Run admin task |  |
| `GET /api/v2/admin/tasks/{key}/triggers` | Missing | Read admin task schedule |  |
| `PUT /api/v2/admin/tasks/{key}/triggers` | Missing | Update admin task schedule |  |
| `GET /api/v2/admin/trickplay/libraries` | Missing | List admin trickplay libraries |  |
| `GET /api/v2/admin/unmatched` | Missing | List admin unmatched files |  |
| `GET /api/v2/admin/users` | Missing | List admin users |  |
| `POST /api/v2/admin/users` | Missing | Create admin user |  |
| `GET /api/v2/admin/users/capabilities` | Missing | Read admin account capabilities |  |
| `GET /api/v2/admin/users/policy-defaults` | Missing | Read admin user policy defaults |  |
| `DELETE /api/v2/admin/users/{id}` | Missing | Delete admin user |  |
| `GET /api/v2/admin/users/{id}` | Missing | Read admin user |  |
| `PUT /api/v2/admin/users/{id}` | Missing | Update admin user |  |
| `GET /api/v2/admin/users/{id}/api-keys` | Missing | List admin user api keys |  |
| `GET /api/v2/admin/users/{id}/devices` | Missing | List admin user devices |  |
| `GET /api/v2/admin/users/{id}/download-subscriptions` | Missing | List admin user download subscriptions |  |
| `GET /api/v2/admin/users/{id}/downloads` | Missing | List admin user downloads |  |
| `GET /api/v2/admin/users/{id}/downloads/summary` | Missing | Read admin user download summary |  |
| `GET /api/v2/admin/users/{id}/identities` | Missing | List admin user identities |  |
| `POST /api/v2/admin/users/{id}/identities` | Missing | Create admin user identity |  |
| `DELETE /api/v2/admin/users/{id}/identities/{identity_id}` | Missing | Delete admin user identity |  |
| `POST /api/v2/admin/users/{id}/impersonate` | Missing | Impersonate admin user |  |
| `GET /api/v2/admin/users/{id}/ips` | Missing | List admin user i ps |  |
| `POST /api/v2/admin/users/{id}/password-reset` | Missing | Create admin user password reset |  |
| `GET /api/v2/admin/users/{id}/profiles` | Missing | List admin user profiles |  |
| `POST /api/v2/admin/users/{id}/profiles` | Missing | Create admin user profile |  |
| `DELETE /api/v2/admin/users/{id}/profiles/{profile_id}` | Missing | Delete admin user profile |  |
| `GET /api/v2/admin/users/{id}/profiles/{profile_id}` | Missing | Read admin user profile |  |
| `PATCH /api/v2/admin/users/{id}/profiles/{profile_id}` | Missing | Update admin user profile |  |
| `DELETE /api/v2/admin/users/{id}/profiles/{profile_id}/sections` | Missing | Reset admin user profile section overrides |  |
| `GET /api/v2/admin/users/{id}/profiles/{profile_id}/sections` | Missing | List admin user profile section overrides |  |
| `PUT /api/v2/admin/users/{id}/profiles/{profile_id}/sections` | Missing | Replace admin user profile section overrides |  |
| `GET /api/v2/admin/users/{id}/profiles/{profile_id}/sections/settings` | Missing | Read admin user profile section settings |  |
| `GET /api/v2/admin/users/{id}/settings/values` | Missing | List admin user setting values |  |
| `DELETE /api/v2/admin/users/{id}/settings/values/{key}` | Missing | Delete admin user setting value |  |
| `PUT /api/v2/admin/users/{id}/settings/values/{key}` | Missing | Save admin user setting value |  |
| `POST /api/v2/admin/users/{id}/transfer-ownership` | Missing | Transfer admin user ownership |  |
| `GET /api/v2/admin/users/{id}/watch-summary` | Missing | Read admin user watch summary |  |
| `DELETE /api/v2/admin/users/{user_id}/login-sessions` | Missing | Delete admin user login sessions |  |
| `GET /api/v2/admin/users/{user_id}/login-sessions` | Missing | List admin user login sessions |  |
| `DELETE /api/v2/admin/users/{user_id}/login-sessions/{session_id}` | Missing | Delete admin user login session |  |
