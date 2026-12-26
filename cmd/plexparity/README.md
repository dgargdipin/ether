# Plex parity harness

Run `cmd/plexparity/remote.sh BASELINE CANDIDATE` from the worktree. The
candidate may be a Git revision or a worktree path. The remote runner builds
both trees with test-only seams and runs the real components against copied,
offline fixture data. Exit 0 means no differences and complete coverage; 1
means a difference or an invalid fixture; 2 means no differences but
incomplete route coverage. It is a manual tool: no CI job runs it. CI runs
this package's tests, which hold the list of registered Plex GET routes.

Every difference counts, apart from the exact row swaps in
`baseline_nondeterminism.json` that the baseline also shows against itself.
Use the previous release as the baseline and explain each difference in review.
The lists of differences approved for the v0.2.58 to v0.3 move were removed
in v0.4.2; they matched only that baseline.

Live DASH manifests use a fixed test-only clock in both staged binaries. This
checks serialization under identical times; it does not test wall-clock
progression. Production builds retain the normal live clock and its tests.

Full runs exercise both the ordinary fixture and a second fixture that uses
deterministic synthetic viewer activity through the real APIs to train an
active learned reranker under the unchanged production holdout gate. This is
synthetic evidence, not real-user or device evidence. Focused diagnostic modes
run only their named fixture and return incomplete coverage.

The corpus covers every registered Plex GET route, including real offline IPTV
resource, relay and DASH media. A run with no differences and exit 2 means a
new route is uncovered and is not a parity verdict.
