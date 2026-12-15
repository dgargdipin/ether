# Releasing Ether

## Rolling betas

Merge finished changes into `beta`. In `release-notes/unreleased.md`, append one
plain-words bullet per merged change, ending with `(#123, thanks @contributor)`.
Include the bullet in the same push as the change when possible. The train
moves the bullets covered by the release into `release-notes/<tag>.md` and
keeps their section headings. Later bullets stay in Unreleased under their
section headings. When a hand-written draft already exists for the tag, the
train appends the covered bullets under a final “Also in this beta” section.
If there are no bullets for the release, it uses recent merge subjects.

The coordinator schedules this command on mac-studio about every eight hours,
using the Play gate's JSON file:

```sh
go run ./scripts/beta-train --play-gate /path/to/play-result.json
```

Add `--dry-run` to see the decisions and proposed notes. The JSON holds `sha`,
`version`, `passed`, `finishedAt` (RFC 3339) and `details`. The coordinator's
Git and GitHub credentials must be able to push to `beta`, create beta tags,
and approve the `release-publish` environment. Schedule a single train run at
a time. If it exits after pushing a tag, the next run resumes that release.
A failed release workflow needs attention before the next beta can publish.

The train takes the newest commit on `origin/beta` with successful push CI
that is covered by the last Play pass. The certification matrix must also pass
at that commit. New beta pushes cancel superseded runs. When Play or green
push CI is still pending for all new commits, the train tries again on its
next scheduled run. The release workflow also requires green push CI for the
tagged SHA.

`release-notes/beta-version` sets the target minor, starting at `v0.4.0`.
Each series starts at `-beta.1`. Once that minor has a stable release, the train
moves to the next minor. The annotated tag points to the verified commit and
carries the same notes as the separate notes commit on `beta`. The train
approves the beta's `release-publish` deployment using the coordinator's
GitHub credentials.

Servers with Beta and automatic updates enabled can update after the server
has been idle, at any hour. Stable keeps its scheduled window, which defaults
to 03:00–06:00. Production stays on Stable.

## Final release

With owner approval, bring the accepted `beta` changes into `main`. Write
`release-notes/vX.Y.0.md` before tagging, run the certification gate for
`vX.Y.0`, and wait for successful push CI on the exact release commit.
Tag that commit `vX.Y.0`. Review the built release and approve
`release-publish` in GitHub Actions with the owner's approval. Update
`release-notes/beta-version` on `beta` for the next minor.
