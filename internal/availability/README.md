# Availability monitoring

Ether observes recent releases and reuses successful resolver health checks. It
never removes catalogue/search results because evidence is missing. Movie dates
and episode air dates still use the catalogue's existing release eligibility;
quality, CAM acceptance, identities, blocklists and episode targeting use the
resolver's existing policies rather than a second rules engine.

## Owner controls

Sources → Availability provides monitoring, selective validation, participating
feeds, debrid participation, per-type release modes (`MovieMode`, `ShowMode`,
falling back to `Mode`), preference for checked recommendations and optional
newly available shelves. Monitoring and validation start disabled. Presentation
preferences start enabled and can benefit from ordinary playback observations.

Default daily background allowances (UTC, shared across nodes):

- Per indexer: 10% (Gentle 5%; Unlimited up to 100 − `reservePercent`) of its
  daily API limit: the owner's, else the one it reports (Newznab `apilimits`),
  else 1,000 (the strictest private tier), so 100 feed and search requests by
  default. The day's remaining head polls are reserved, so gap pages and title
  searches cannot starve the feeds; a feed whose allowance cannot fit 30-minute
  polls in half of it is polled less often. Requests to one indexer are at least
  `Deps.Pace` (3 s) apart.
- In total, the sum of those (or the owner's custom total).
- 100 validation API requests, 20 candidate checks and 20 descriptor grabs.
- 512 MiB of background data. An NNTP BODY read reserves the worst case for
  the provider's maximum article size before it goes out and settles to the
  bytes it actually moved when it returns (a body abandoned mid-transfer keeps
  the bound for what the provider may still send), so the allowance counts
  real traffic. A check another allowance refuses gives its check unit back.

An allowance of zero disables that work. Foreground requests still have their
normal account limits. Every feed page, provider API request and source read goes
through admission before network work. Ordinary playback does not use the
background allowance. Shared worker contexts retain the admission hook.

## Sticky release gate and followed seasons

Newznab/Torznab recent-release pages use an empty `t=search` request, following the
incremental model documented by [Radarr](https://wiki.servarr.com/radarr/faq#how-does-radarr-work).
Built-in sites list their latest page (a keywordless search, as Prowlarr does);
Stremio addons and plugin sources are search-only. One page describes up to 100
releases. Head polls default to every 30 minutes. A sync reads from the head
back to the previous head: one page usually, otherwise only the pages the gap
needs (at most `MaxPages` per sync), resuming an unfinished gap every minute
while its allowance has room. A first sync starts at the head; **catch-up**
(optional) also walks recent history. Failed requests do not advance the cursor.

Availability never sends its own title searches on a timer. Feeds are the
background source of new releases. Searches for a title reuse cached answers
(a viewer's Play, the owner's console) through `IndexerSearch`, with one
exception: **followed seasons**.

A regular season a viewer opened or played is followed for 30 days
(`availability_season_reveal.engaged_at`). Each reveal of it stores its next
look (`next_at`): the air time of its next episode still hidden for want of a
playable release, or, while an aired one is still hidden, when the season's
6-hour cooldown or the server-wide cap of 20 season searches an hour next
allows a search, until 4 days after that episode aired. The leader arms one
timer at the earliest `next_at`. A new schedule, a settings change or an
online upgrade can wake it to read that timestamp again. With nothing
scheduled it arms no timer. A look sends nothing when the feeds have
already opened the episode. Otherwise it sends one live season search
(`core.WithAdmittedBackgroundSearch`), admitted request by request through each
indexer's daily background allowance after its reserved head polls, and only
the primary query. This covers an episode a busy indexer posted inside a feed
gap the day's page allowance could not reach. A newly discovered release can
open the gate after passing the existing metered availability checks.

Once a title's gate (`availability_gate`, keyed by `(policy, rating_key)`) opens
under a policy fingerprint, it **never closes**: `Invalidate` retracts that
specific release's evidence in `availability_releases` and console evidence so
playback/search move on to alternative releases, and time passing never re-hides
the title. Only a policy, profile, or source-generation change starts a fresh
gate policy fingerprint.

Because opening is irreversible, movies and episodes share one strict rule:

- **Only verified playable evidence** opens `availability_gate`: a health-checked
  Usenet or direct release (`VerifyFeedCandidate`), a torrent confirmed cached on
  a configured debrid account (`CacheCheck`), or a stream resolved and verified
  during playback (`Observe`).
- **Unverified feed or search listings** — uncached torrents, private-tracker
  results without debrid cache confirmation, unresolved add-on links, or a
  `FeedCandidate` profile pass without verification — never open the gate.
  Profile-accepted candidates are queued in `availability_releases` for bounded
  background verification within the existing check allowances.

Matching scans local title identities and resolves episodes locally; it does not
call TMDB for every feed item. Conflicting identifiers and ambiguous title matches
are rejected. Once a regular season is in progress (at least one episode released
and at least one TMDB-listed episode still future-dated, or an aired one still
hidden), viewing the show, season, or episode or resolving an episode runs a
bounded season reveal (`RevealSeason`) over cached answers.
Unreleased TMDB-listed episodes are revealed via `catalog_episode_release` only on
verified evidence — a cached single-episode copy, a cached season pack whose file
list contains that episode, or a targeted health check — never from an unverified
search hit alone.

Library browse, rows, facets, episode counts and search evaluate the sticky gate
directly inside their existing SQL queries via an indexed `EXISTS` lookup on
`availability_gate(policy, rating_key)` combined with request-clock window
bounds — zero extra round trips, zero Go-side filtering of title lists, and zero
in-memory hidden-set recomputation. Durable release verdicts live in
`availability_verdicts` (pruned with feed items and capped at 60,000 rows) so
policy changes reuse or re-evaluate retained observations cleanly.

Recommendation priority and newly available shelves still require fresh (6-hour)
checked evidence (`verifiedKeys`), distinct from sticky browse visibility.

## Operations

The existing cluster leader runs one scheduler; cursors, sticky gate rows,
observations and atomic usage counters are durable in the shared database. Hot
settings are respected by admission. Checks pause while local playback is active.
Each cycle is bounded, cancellation propagates, transient outcomes back off, and
descriptors expire after 30 days with a hard retention cap of 30,000 observations.
Signed release locators are sealed using the config store; owner status never
exposes them.
