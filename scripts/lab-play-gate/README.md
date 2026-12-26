# Lab real-play gate

Run the gate on the lab host as the lab operator. It uses Python 3, the installed
`lab` CLI, and the running Ether lab instance on port 32550. The command reads
the owner token from stdin and emits the result as JSON on stdout.

`LAB_PLEX_PROFILE` is required. It is the name of the Plex Home user the gate
picks when Plex asks who is watching. From another machine:

```sh
export LAB_GATE_SSH=user@lab.example
export LAB_PLEX_PROFILE='Lab Owner'
scp scripts/lab-play-gate/lab-play-gate "$LAB_GATE_SSH:/tmp/lab-play-gate"
ssh -T "$LAB_GATE_SSH" \
  "LAB_PLEX_PROFILE=$(printf %q "$LAB_PLEX_PROFILE") /tmp/lab-play-gate" \
  < path/to/lab-owner-token
```

Plex uses the lab's Movies and Local Test libraries on the Google TV Streamer
or Fire TV. Jellyfin prefers the Fire TV's existing lab account. The gate
excludes catalogue titles found in the last seven days of playback history and
prior gate runs. This measures coldness by recent playback. Each play has 60
seconds to reach playing in Ether. When the lab log records a Jellyfin
cinema-intro request, the gate leaves the intro sequence alone and starts
the 60-second clock at the feature request. The report records that lead-in
as `introSeconds`. A six-minute watchdog bounds an intro sequence that never
reaches the feature. The local play also checks the session's source.

The report is written atomically to `/srv/ether-lab/play-gate.json`. Each
completed invocation appends one report to `play-gate.history.jsonl` in the same
directory. Failed plays include the Activity timeline text when Ether recorded
one. A release coordinator should consume a fresh report for the intended full
commit SHA and require `passed: true`. The version comes from updater status.
Older lab versions without a commit field use the live service process's
embedded Git revision.

| Exit | Meaning |
| --- | --- |
| 0 | All required plays passed |
| 1 | At least one play failed |
| 2 | The gate could not complete, for example because the lab was unavailable or a device was busy |
