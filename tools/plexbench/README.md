# plexbench

Developer tooling: simulates concurrent Plex clients (Direct Play range reads
or HLS) against a running Ether server and reports decision latency, TTFB,
seek latency, throughput, stalls and HTTP errors, with optional SLO checks and
baseline diffing.

```sh
go run ./tools/plexbench \
  -url https://ether.example.net \
  -token-file /path/to/plex.token \
  -section Movies \
  -concurrency 3 -duration 15s \
  -output plexbench-report.json
```

## Use a dedicated test account

plexbench sends `/:/timeline` updates (playing/stopped) for every simulated
stream, which **updates playback state** (resume position, watched status,
on-deck) for the account whose token you supply. Use a dedicated test account
and token, never a real user's.

## Safety and behaviour notes

- **Token scope.** The `X-Plex-Token` header is only sent to the configured
  `-url` origin. On a redirect to a different scheme, host or port the header
  is removed along with `Referer` and any `X-Plex-Token`/`token` query parameter.
- **Range verification.** A range read or seek only counts as successful when
  the server answers `206 Partial Content` with a valid `Content-Range`
  that covers the requested offsets, and the body length matches it. A
  shorter response is accepted only when the reported range reaches EOF.
- **Seek percentiles.** Summary p50/p95 use every successful seek across all
  streams. Seek TTFB ends at the first byte of the Direct Play range or HLS
  media segment. It includes the decision and playlist requests for HLS seeks.
  Full seek latency ends after draining the response. Only validated responses
  count. The
  per-stream JSON samples are `seekTtfbsMs` and `seekLatenciesMs`. Use
  `-max-seek-ttfb-p95-ms` to limit first-byte seek latency.
- **Baselines.** Refresh older baselines for comparable startup TTFB. Older
  reports timed arrival of the response headers. The seek TTFB delta appears
  when both reports include that metric.
- **Bounded discovery.** Movie discovery examines at most `-discover-limit`
  entries (default 20) using paged requests
  (`X-Plex-Container-Start`/`-Size`, up to 50 per page). Supply episode keys
  with `-rating-keys` for TV benchmarks.
