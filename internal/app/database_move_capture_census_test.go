package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// captureCensus is what viewers saw while an online move's change capture
// went on.
type captureCensus struct {
	scale string
	// during counts rounds after installation; installing counts rounds
	// during installation, after the gate starts recording new writes.
	requests, failed, during, installing int
	firstFailure                         string
	// schemaBefore and schemaAfter are the database's schema version
	// around the install: equal, no connection reloads the schema.
	schemaBefore, schemaAfter int64
	// inTurn counts connections that installed the capture inside a write
	// turn, any origin's.
	inTurn int64
	// origins is the census across the install; baseline the same
	// requests' census before the move.
	origins, baseline []store.CensusOrigin
}

// TestDatabaseMoveCaptureCensus is the capture's interaction gate: a
// viewer asks for Home and a title's metadata again and again while an
// online move prepares its target and turns its change capture on, at 1x
// and 10x. The capture changes no schema other connections read (the
// schema version stays, so no connection reloads its schema), no request
// installs it in its own turn, and no request waits for a connection or a
// writer's turn. Counts only: nothing here measures time.
func TestDatabaseMoveCaptureCensus(t *testing.T) {
	if censusBackend(t) != "sqlite" {
		t.Skip("the change capture is SQLite's")
	}
	settle := censusMinutes(t, dbCensusSettleEnv, 10)
	var report bytes.Buffer
	var failures []string
	for _, scale := range censusScales {
		t.Run(scale.name, func(t *testing.T) {
			c := runCaptureCensus(t, scale, settle, moveTarget(t))
			writeCaptureCensus(&report, c)
			failures = append(failures, captureCensusFailures(c)...)
		})
	}
	writeCensusFailures(&report, failures)
	t.Log("\n" + report.String())
	if path := os.Getenv(dbCensusReportEnv); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.Write(report.Bytes())
			f.Close()
		}
		if err != nil {
			t.Error(err)
		}
	}
	for _, f := range failures {
		t.Error(f)
	}
}

// captureCensusBaselineRounds is how many rounds the comparison runs;
// captureCensusRounds how many run with the capture on.
const captureCensusBaselineRounds, captureCensusRounds = 5, 5

var errCaptureCensusStop = errors.New("the capture census stops the move at its first chunk")

func runCaptureCensus(t *testing.T, scale censusScale, settle time.Duration, target string) captureCensus {
	t.Helper()
	dir := t.TempDir()
	owner := prepareCensusDataDir(t, dir, "sqlite", scale, nil)
	withoutInternet(t)
	result := captureCensus{scale: scale.name}
	synctest.Test(t, func(t *testing.T) {
		s := startIdleServer(t, dir, owner)
		defer s.stop()
		s.idle(settle)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		metadata := captureCensusMetadataPath(t, s)
		if err := s.a.db.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&result.schemaBefore); err != nil {
			t.Fatal(err)
		}
		round := func() {
			for _, path := range []string{"/hubs", metadata} {
				status, body, err := s.get(path)
				result.requests++
				if err == nil && status != 200 {
					err = fmt.Errorf("status %d: %.200s", status, body)
				}
				if err != nil {
					result.failed++
					if result.firstFailure == "" {
						result.firstFailure = path + ": " + err.Error()
					}
				}
			}
		}
		// The same requests without a move, for comparison.
		round()
		baseline := store.StartCensus()
		for range captureCensusBaselineRounds {
			round()
		}
		baseline.Stop()
		result.baseline = baseline.Origins()
		census := store.StartCensus()
		defer census.Stop()
		inTurn := store.MoveCaptureInstallsInTurn(ctx, s.a.db)
		enough := make(chan struct{})
		mv, err := store.OpenOnlineMove(ctx, store.OnlineMoveOptions{
			Source: s.a.db, TargetURL: target, ChunkRows: 50,
			AfterCaptureArmed: func() {
				round()
				result.installing++
			},
			// The copy reads its first row only once the capture is on;
			// it waits there while viewers come with it on.
			AfterChunk: func(string, int64) error {
				select {
				case <-enough:
				case <-ctx.Done():
				}
				return errCaptureCensusStop
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mv.Close()
		ran := make(chan error, 1)
		go func() { ran <- mv.Run(ctx) }()
		for result.during < captureCensusRounds {
			select {
			case err := <-ran:
				t.Fatalf("the move stopped before viewers came with its capture on: %v", err)
			default:
			}
			round()
			result.during++
		}
		close(enough)
		if err := <-ran; !errors.Is(err, errCaptureCensusStop) {
			t.Fatalf("move: %v", err)
		}
		census.Stop()
		result.origins = census.Origins()
		result.inTurn = store.MoveCaptureInstallsInTurn(ctx, s.a.db) - inTurn
		if err := s.a.db.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&result.schemaAfter); err != nil {
			t.Fatal(err)
		}
		if err := mv.Abort(context.WithoutCancel(ctx)); err != nil {
			t.Fatal(err)
		}
	})
	return result
}

// captureCensusMetadataPath is a title's metadata path: the first item of
// the first library section.
func captureCensusMetadataPath(t *testing.T, s *idleServer) string {
	t.Helper()
	var sections struct {
		MediaContainer struct {
			Directory []struct{ Key string }
		}
	}
	status, body, err := s.get("/library/sections")
	if err != nil || status != 200 || json.Unmarshal(body, &sections) != nil || len(sections.MediaContainer.Directory) == 0 {
		t.Fatalf("library sections: %d %v %.200s", status, err, body)
	}
	for _, d := range sections.MediaContainer.Directory {
		var items struct {
			MediaContainer struct {
				Metadata []struct{ RatingKey string }
			}
		}
		status, body, err := s.get("/library/sections/" + d.Key + "/all?X-Plex-Container-Start=0&X-Plex-Container-Size=1")
		if err == nil && status == 200 && json.Unmarshal(body, &items) == nil && len(items.MediaContainer.Metadata) > 0 {
			return "/library/metadata/" + items.MediaContainer.Metadata[0].RatingKey
		}
	}
	t.Fatal("no title in any library section")
	return ""
}

func captureCensusFailures(c captureCensus) []string {
	at := "sqlite " + c.scale + " capture install"
	var failures []string
	if c.failed > 0 {
		failures = append(failures, fmt.Sprintf("%s: %d of %d viewer requests failed; first: %s", at, c.failed, c.requests, c.firstFailure))
	}
	if c.installing != 1 || c.during < captureCensusRounds {
		failures = append(failures, fmt.Sprintf("%s: viewer rounds during installation %d, after installation %d", at, c.installing, c.during))
	}
	if c.schemaAfter != c.schemaBefore {
		failures = append(failures, fmt.Sprintf("%s: the schema version moved %d -> %d: every connection reloads the schema", at, c.schemaBefore, c.schemaAfter))
	}
	for _, o := range c.origins {
		if !strings.HasPrefix(o.Origin, "http") {
			continue
		}
		if o.CaptureInstallsInTurn > 0 {
			failures = append(failures, fmt.Sprintf("%s: viewer origin %q installed the capture in %d of its write turns", at, o.Origin, o.CaptureInstallsInTurn))
		}
		if o.PoolWaits+o.WriterWaits > 0 {
			failures = append(failures, fmt.Sprintf("%s: viewer origin %q waited %d times for a connection and %d times for the writer", at, o.Origin, o.PoolWaits, o.WriterWaits))
		}
		if opens := captureCensusOpens(c.baseline, o.Origin); o.PoolOpens > opens {
			failures = append(failures, fmt.Sprintf("%s: viewer origin %q opened %d connections across the install, %d without a move", at, o.Origin, o.PoolOpens, opens))
		}
	}
	return failures
}

func captureCensusOpens(origins []store.CensusOrigin, origin string) int64 {
	for _, o := range origins {
		if o.Origin == origin {
			return o.PoolOpens
		}
	}
	return 0
}

func writeCaptureCensus(w *bytes.Buffer, c captureCensus) {
	fmt.Fprintf(w, "\n### Capture install census: sqlite %s\n\n", c.scale)
	fmt.Fprintf(w, "Viewer requests (Home, metadata): %d, failed %d. Rounds during installation: %d, after installation: %d (baseline %d rounds without a move). Schema version %d -> %d. Capture installs inside a write turn (any origin): %d.\n",
		c.requests, c.failed, c.installing, c.during, captureCensusBaselineRounds, c.schemaBefore, c.schemaAfter, c.inTurn)
	for _, part := range []struct {
		name    string
		origins []store.CensusOrigin
	}{{"across the install", c.origins}, {"baseline, no move", c.baseline}} {
		fmt.Fprintf(w, "\n%s:\n\n| Origin | Statements | Pool waits | Pool opens | Writer waits | Installs in turn | Writer turns fg/bg |\n|---|---:|---:|---:|---:|---:|---|\n", part.name)
		for _, o := range part.origins {
			if o.Statements == 0 && o.PoolWaits+o.PoolOpens+o.WriterWaits+o.CaptureInstallsInTurn == 0 {
				continue
			}
			fmt.Fprintf(w, "| %s | %d | %d | %d | %d | %d | %d/%d |\n", o.Origin, o.Statements, o.PoolWaits, o.PoolOpens, o.WriterWaits, o.CaptureInstallsInTurn, o.ForegroundTurns, o.BackgroundTurns)
		}
	}
}
