# Security design

This document records security boundaries and requirements for Ether's
multi-app support. It is not a completed security certification. See the
[architecture status](docs/apps.md) and [upgrade
runbook](docs/acceptance/upgrade.md) for implementation and deployment
limits. Final broker adoption requires another security and documentation pass.

## Threat model

The owner console, viewer portal, protocol listeners (Plex, Jellyfin, Emby,
Silo, Stremio, files and discovery), media handlers and cluster transport are
separate trust boundaries. Remote clients, forwarded headers, identifiers,
playlist inputs and paired devices are untrusted. A restricted viewer may be
malicious; a valid login does not authorize another viewer's library, device,
playback session or surface. External provider account credentials and database
access are privileged. Compromised cluster hosts and database administrators
are outside the capability-isolation guarantee.

### Surfaces and owner operations

Only the authenticated owner console performs claim, initial setup, membership
and listener configuration. Protocol setup/status responses describe a configured
server and must not become alternate claim or setup APIs. The public viewer
portal issues viewer credentials and approves devices; it does not grant owner
configuration authority. Local-owner installations require no Plex claim.
Owner-console network admission uses `identity.ClientNet`, including configured
trusted proxy networks, before console authentication. LAN admission alone is
not proof of ownership. Mutating console endpoints retain their authentication
and request-origin protections.

### Credentials, grants and cross-surface replay

Plex account credentials remain in the Plex authentication domain. Surface
credentials are random, hashed in persistent storage, expiring and revocable;
resolution binds the exact surface and checks current active membership. Device
credentials also bind the stored device rather than trusting a caller's device
header. A Jellyfin grant must fail on Emby, Silo, Plex and the console, even when
the same viewer is linked to each. Refresh credentials rotate and must not be
accepted as access tokens. Revocation, account deactivation and owner-role
changes must take effect from shared state rather than stale node caches.
A stable GUID, rating key, compact Silo file ID or handle digest is an identifier,
not authorization; resolve through viewer policy before returning metadata or
opening media. Namespace separation prevents cross-kind collisions.

### Quick Connect

The short displayed code is an approval locator, never a bearer credential.
The independent random polling secret is stored hashed. Pending approvals bind
surface and device, expire, and are atomically consumed once when issuing a
grant. Approval requires a signed-in viewer and may issue only that viewer's
identity. Initiation, approval, status/details and redemption are rate limited
before verification using shared database buckets for client IP and identity or
secret. Malformed requests and database failures fail closed; switching nodes,
handles or surface must not reset per-IP budgets. Keep polling and password
budgets separate so normal polling does not exhaust password login capacity.

### Proxy trust

`identity.ClientNet` is the common address/trust classifier. Only loopback and
explicit configured proxy peers may supply forwarding headers. Untrusted peers
cannot turn themselves into LAN clients with `Forwarded`, `X-Forwarded-For` or
`X-Real-IP`. Malformed chains fail closed; a public client cannot hide behind a
private prefix. Use the same result for rate-limit identity, LAN admission and
protocol remote policy. Direct-peer-only gates for isolated diagnostic sockets
are distinct from forwarded-client authorization. Reverse proxies must replace
client-supplied forwarding headers, and trusted CIDRs must be narrowly scoped.

### Playback authorization

`auth.Service.Accept` returns the same user and error as `Authenticate` plus
an acceptance receipt minted inside the branch that accepted the credential.
Receipts are opaque: formatting and JSON do not reveal credential digests.
`ReceiptCurrent` rechecks that receipt against local revocation. Personal-token
positive entries still expire at CacheTTL and may be served until StaleTTL
only for the stale fallback that was actually taken. Synced server tokens are
not limited by those TTLs. Delegation receipts die with the delegation row.
A stream grant authorizes GET and HEAD media only.

Plex visible stream ids are broker bindings. `BindPlexStream` assigns the
existing positive id and does not authorize, so library metadata can bind
before a viewer is known. `ResolvePlexStream` reads it back. `OpenPlexSidecar`
returns an external sidecar reader only when the request acceptance, the
fenced viewer policy, the title lookup, and the stream binding agree. A
missing id is not found. A viewer who may not play is unauthorized. Subtitle
search offer ids are not bindings. A Plex client keeps the ids it was issued
for a playback session: when a probe or failover moves an issued id onto
another track, only that viewer and client's mapping changes, the title-wide
binding is not rewritten, and the broker still authorizes the id first. `ConfirmPlexAdmission` is the fenced check
a Plex plan uses in place of the cached allow.

Broker playback calls `safety.ConfirmPlayback` through `BrokerDeps.FreshPlay`
before it plans, opens, or returns media bytes. That read holds
`viewerpolicy.Fence` across the membership and safety rows. SQLite takes the
write lock explicitly. Restricted viewers fail closed when the store cannot
confirm the snapshot. Unrestricted viewers keep the cached decision if the
store is unavailable. Plex wire responses stay the same except where a
restricted viewer would otherwise see a stale allow.

Live playlists and DASH manifests carry `X-Ether-Stream-Token`, never the
account token that fetched the playlist. `sessions.GrantURL` strips account
query credentials before it appends a stream grant. Resume reuse stays bound
to the stored selection key, and a resume row, its keyframe index and its
probe commit in one transaction after the payload owner receipt is held.

Library deletion withdraws publication for new plans, plan replay, source
handles and lazy issuance. Admission reads current stored membership in a
published library allowed to the viewer; another matching library may still
authorize the title. Already admitted playback uses retained declarations and
local title facts, while current viewer safety, credentials and session fences
still apply. Plugin/library tombstones survive sync and restart; the owner's
Add Library action explicitly restores the selected kind with its original
identity and settings. Library deletion does not purge media or watch history.
All serving nodes must understand the tombstone schema before deletion is
enabled; older binaries do not enforce this publication boundary.

### Media URLs and manifests

Never emit Plex account tokens, surface login grants, passwords or refresh
credentials in media URLs, redirects, HLS or DASH output. Only playback-scoped
capabilities or random session paths may authorize media. Bind those capabilities
to viewer, surface, device, active session and lifetime; stop, revoke and viewer
policy changes must deny later segment, subtitle, image and range requests.
A URL copied to another protocol must not become an account credential. Query
credentials accepted from third-party clients are not echoed into generated URLs.
Do not log authentication headers, approval secrets or credential-bearing URLs.
Playlist writers escape XML attributes, bound output size through validated
session plans, and generate segment names instead of interpolating arbitrary
client strings into HLS lines. Native fuzz corpora exercise parser determinism,
namespace/codec round trips, output framing and XML attribute preservation.

### Cluster and mixed-version operation

Shared database checks and conditional updates arbitrate grants, revocation,
Quick Connect consumption and rate limits across nodes. A node cannot infer
permission from another node's unverified session ID. Broker forwarding needs
authenticated cluster transport, current generation/serving-node checks and
stop/failover fencing. Check cancellation before publishing issued identities.
Reject unknown capability versions and namespaces rather than falling back to
account-token authorization. Schema migration and rollback must preserve hash,
surface, expiry and revocation semantics. Old writers may bypass newer quotas
or fail to mirror renewal: mixed-version quota and lifetime guarantees require
separate upgrade evidence and are not established by current-writer tests.

### Review and acceptance limits

Plex wire behavior remains byte-identical; restricted-viewer policy leak fixes
are the sole approved exception. Security defects requiring another Plex wire
change need a maintainer's review before implementation. Fuzzing is bounded
and complements authorization regressions; it cannot prove absence of leaks.
The security audit receipt records concrete source paths, regression evidence,
remote stages and remaining mixed-version/lifecycle limitations. No production
or external account claim is part of this security validation.
