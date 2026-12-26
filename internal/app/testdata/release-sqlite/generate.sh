#!/bin/sh
# Freeze the SQLite database a release created, through the release's own
# code: build the tag's migrations (every package its ether binary links),
# open a new database with them, and keep it compacted and compressed,
# receipts, seeded rows and planner statistics included.
#
# A later build cannot replay a release's migrations itself: migrations are
# sometimes edited after release. The upgrade guardrail starts from these.
#
# Run from the repository root, with sqlite3 on PATH:
#
#	internal/app/testdata/release-sqlite/generate.sh v0.4.0 v0.4.1
set -eu
fixture=internal/app/testdata/release-sqlite
scratch=$(mktemp -d "${TMPDIR:-/tmp}/release-sqlite.XXXXXX")
trap 'rm -rf "$scratch"' EXIT HUP INT TERM
for tag in "$@"; do
	commit=$(git rev-parse "$tag^{commit}")
	tree="$scratch/$tag"
	mkdir -p "$tree"
	git archive "$commit" | tar -x -C "$tree"
	mkdir -p "$tree/cmd/fixturedump"
	cat >"$tree/cmd/fixturedump/main.go" <<'GO'
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	_ "github.com/braedonsaunders/ether/internal/app"
	_ "github.com/braedonsaunders/ether/internal/config"
	_ "github.com/braedonsaunders/ether/internal/logfile"
	_ "github.com/braedonsaunders/ether/internal/logredact"
	_ "github.com/braedonsaunders/ether/internal/notify"
	_ "github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/store"
	_ "github.com/braedonsaunders/ether/internal/updater"
)

func main() {
	db, _, err := store.OpenWith(context.Background(), store.Options{DataDir: os.Args[1], Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	db.Close()
}
GO
	(cd "$tree" && go build -o "$scratch/fixturedump" ./cmd/fixturedump)
	mkdir -p "$scratch/data-$tag"
	"$scratch/fixturedump" "$scratch/data-$tag"
	sqlite3 "$scratch/data-$tag/ether.db" "PRAGMA wal_checkpoint(TRUNCATE); VACUUM INTO '$scratch/$tag.db'" >/dev/null
	gzip -9 -n -c "$scratch/$tag.db" >"$fixture/$tag.db.gz"
	echo "wrote $fixture/$tag.db.gz ($commit)"
done
