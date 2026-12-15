# Native debrid providers

A hosted source plugin may declare `debrid_provider` and
`ether.contributes.source.class: "debrid"`. Its account belongs in secret settings,
read with `ether.secret.get`. It registers automatically with the native debrid
pipeline while enabled; disabling or removing the plugin unregisters it.

The host sends JSON POST requests to these routes:

| Route under `/ether/debrid/` | Request | Response |
| --- | --- | --- |
| `check` | `{hashes: string[]}` | `{cached: Record<string, boolean>}` |
| `find` | `{infoHash}` | `{torrentId}` |
| `acquire` | `{infoHash, magnet, torrentId, cachedOnly}` | `{torrentId, ready, added, files: [{id, path, size, link?}]}` |
| `link` | `{torrentId, fileId, path, link, magnet, infoHash, size}` | `{url, size, expires?}` |
| `remove` | `{torrentId}` | `{}` |
| `account` | `{}` | `{user, premium, expires?}` |

Times are RFC3339. File sizes are bytes. `added` must be true only when this
request created the provider torrent. The host selects the movie or episode
from `files`; it never sends executable selection callbacks to a plugin.
Unready acquisitions become cache misses. Cleanup only applies to newly added
torrents when the caller's removal policy permits it. A cached-only service may
return HTTP 501 for `find` and `remove`.

HTTP 401/403 means invalid credentials, 404/410 gone, 409 not cached, 429 rate
limited, and 501 unsupported. Other failures use a generic provider error.
Plugin links must be public HTTP(S) URLs; both link validation and every network
dial/redirect use the guarded transport. Native retry, cache, limiter and file
selection behavior applies. Plugin providers currently run after configured
built-in providers at priority 1000; source-card display order does not change
that priority.

Provide `/ether/health` with `status: "attention"` and a useful `reason` when
credentials are absent. `/ether/test` should verify the account and return
`{ok, message}` without exposing credentials or signed URLs. Offline installation
checks cannot establish that a paid account works; test it after setup.

## Cache hints

A source or integration plugin that knows which torrents a debrid service
already holds may declare `debrid_cache_hints`. It needs no contribution block
and no debrid account of its own. Ether sends Play hints to
`POST /ether/debrid/hints` only when source preparation checks the shortlist
for one of two starts: Vela's playback request and Silo's playback start,
including one that names a version (not a queued next item). No other trigger
sends Play hints: not Jellyfin or Emby
clients (some send `IsPlayback` true for queue prefetches, so a `PlaybackInfo`
does not prove a Play), not Plex clients, a lazy stream fetch or file probe,
WebDAV, Stremio or Xtream, a detail page, a console search, a warm-up or
prefetch, a download, the next episode or a queue advance, a version switch
during playback, failover to another release or a background check. It is not
called either when the lead torrent is already known cached, in memory or by
an account's remembered answer.

```json
{"candidates": [
  {"infoHash": "0123456789abcdef0123456789abcdef01234567", "private": false, "providerKinds": ["realdebrid", "torbox"]},
  {"infoHash": "89abcdef0123456789abcdef0123456789abcdef", "private": true, "providerKinds": ["realdebrid"]}
]}
```

The request lists at most the 12 torrents preparation looks at. For each hash,
`providerKinds` names the enabled debrid services (`realdebrid`, `torbox`, `torrin`,
`alldebrid`, `premiumize`, `debridlink`, `offcloud`, or `plugin:<id>` for a
plugin provider) with an account that has no answer of its own for that hash,
neither a recent check nor an answer the account remembers from an add;
hashes every service has answered are left out. `private` is true when any
copy of the torrent comes from a private tracker, also one Ether has recorded
as private (see the search ask below). A plugin that sends hashes to
an outside service decides what it sends there: leave private hashes out unless
the owner opted in.

```json
{"cached": {"0123456789abcdef0123456789abcdef01234567": ["realdebrid"]}}
```

List only the hashes and kinds known to be cached. Ether keeps only the pairs it
asked about and treats them like an add-on's cached marker: a hint in memory for
30 minutes that never replaces an account's own answer, and an account with a
hint is tried before the others when the torrent is added. A miss, an error or a
missing hash writes nothing. One 500 ms deadline, started before Ether reads
what it knows, covers every hint plugin together; a plugin whose instances are
all busy is skipped, and an answer after the deadline is ignored. A timeout, on
that deadline or on the route's own, does not count against the plugin's health.
Answer from what the plugin already knows or can learn at once, and never wait
for a rate limiter on this route.

### At search time

A plugin may declare `debrid_cache_hints_search`, on its own or beside
`debrid_cache_hints`, to be asked on the same route with the same request and
answer when Ether gathers a title's torrent search results. Ether selects a
plugin for Play hints only when its manifest declares `debrid_cache_hints` alone
among the two hint capabilities. The owner approves `debrid_cache_hints_search`
when installing the plugin or updating to a version that adds it.

Ether asks once per search for a title, when the search completes: the queries
for the title's other episode numbering and its season packs belong to the same
search, and results streaming in while indexers answer are never asked about. A controlled fan-out with `FirstResults`, a
positive `MinResults` or a positive `WaitTimeout` does not ask, even when every
indexer answers early. A search a viewer started (Play, a detail page, a
rescue after nothing played) or the owner started in the console asks; a
warm-up or background availability search asks only when its background
allowance enforces a quota and pays for each plugin's ask first; feed polls,
capability fetches and indexer tests never ask. A search answered from Ether's
search cache (its results are reused for hours, hints last 30 minutes) asks
again under the limits below, and reads nothing when every search hint plugin
was asked about the title too recently. When a search finishes, Ether may ask
about the eligible hashes it received even if an indexer failed or the
cache-check window expired. When Play starts on a playable result before every
indexer answered, that search asks nothing.

The search ask is best effort and runs in the background: no search, Play or
page waits for it. The search that triggers it is ranked with the hints Ether
already has, so its own response may not carry this ask's marks; a later read
of the same results (the search cache, the detail page's next refresh, Play or
a failover) sees them. Ether runs two such asks at a time and holds at most 16
more, one per title; when they are all taken, a new ask is skipped and nothing
is reserved for it, so a later search for that title asks again.

The request lists at most 100 torrents, in the order the search found them.
Search hints omit hashes with a private copy in the results, including
fallbacks. After reading the account answers, Ether checks each remaining hash
once more and omits any recorded as private. The plugins receive the same
filtered list, with `private` false for every entry. A hash recorded as private
after its check may still reach a plugin, even if that plugin's call has not
started. The record is kept in memory and holds at most 200,000 hashes, the
oldest forgotten first. It starts empty after a restart and fills again as cached
answers, the library and pins are read; a cached answer not read since the
restart and a forgotten hash give no protection. `providerKinds` works as
above, and a lead already known cached does not stop the ask. Reads, plugin
calls and writes share two seconds from the moment the ask starts. Each plugin's grant further caps its own call.
The plugin's unit budget for this call follows its deadline (10,000 units per
second, within the granted budget). For this ask `X-Ether-Deadline` carries
milliseconds. Positives are kept exactly as above, and an answer after the
deadline is ignored.

Ether asks a plugin about one title (and episode) at most once in 30 minutes,
whatever the answer or a timeout, starts at most one such ask per plugin every 5
seconds and never two at once. A plugin already asking or asked too recently is
skipped, not queued, and asked about the title on a later search. A busy hosted
lane or instance pool refuses immediately. A saturated remote tunnel waits for a
slot until the call deadline.
