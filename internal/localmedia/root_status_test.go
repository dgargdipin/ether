package localmedia

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRunnerUnchangedOfflineRootDoesNotWrite(t *testing.T) {
	for name, nodeID := range map[string]string{"standalone": "", "node": "node-a"} {
		t.Run(name, func(t *testing.T) {
			const origin = "local files"
			ctx := perftrace.WithOrigin(t.Context(), origin)
			db := store.OpenTest(t)
			svc, err := New(db, Options{NodeID: nodeID})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			dir := filepath.Join(t.TempDir(), "library")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			root, err := svc.CreateRoot(ctx, 7, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			id := strconv.FormatInt(root.ID, 10)
			if nodeID != "" {
				// Record the same missing folder in standalone state first. The
				// node must still persist its own interrupted observation.
				legacy, err := New(db, Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer legacy.Close()
				runner := NewRunner(legacy, RunnerOptions{})
				_, err = runner.run(ctx, id, "", modeFull, false)
				runner.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			first := NewRunner(svc, RunnerOptions{})
			offline, err := first.run(ctx, id, "", modeFull, false)
			first.Close()
			if err != nil || offline.Status.Online || offline.Status.Reason == "" {
				t.Fatalf("initial scan of missing folder: %+v, %v", offline, err)
			}
			if nodeID != "" {
				var interrupted int
				err := db.QueryRowContext(ctx, `SELECT scan_interrupted FROM local_node_roots
					WHERE root_id=? AND node_id=? AND path=?`, root.ID, nodeID, root.Path).Scan(&interrupted)
				if err != nil || interrupted != 1 {
					t.Fatalf("node's own offline observation: interrupted=%d, %v", interrupted, err)
				}
			}

			// A new service and runner have no in-memory record of the first scan.
			restarted, err := New(db, Options{NodeID: nodeID})
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			runner := NewRunner(restarted, RunnerOptions{})
			defer runner.Close()
			census := store.StartCensus()
			defer census.Stop()
			for _, mode := range []scanMode{modeFull, modePoll, modePoll} {
				sum, err := runner.run(ctx, id, "", mode, false)
				if err != nil || sum.Status.Online || sum.Status.Reason != offline.Status.Reason {
					t.Fatalf("scan mode %d lost the offline observation: %+v, %v", mode, sum, err)
				}
			}
			census.Stop()
			origins := census.Origins()
			if len(origins) != 1 || origins[0].Origin != origin || origins[0].Reads == 0 ||
				origins[0].Writes != 0 || origins[0].Transactions() != 0 {
				t.Fatalf("unchanged offline folder scans must be read-only and attributed: %+v", origins)
			}

			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			sum, err := runner.PollOnce(ctx, id)
			if err != nil || !sum.Status.Online {
				t.Fatalf("poll after the folder returned: %+v, %v", sum, err)
			}
			got, err := restarted.GetRoot(ctx, root.ID)
			if err != nil || !got.Online || got.OfflineReason != "" || got.LastScanFinished.IsZero() {
				t.Fatalf("saved state after recovery: %+v, %v", got, err)
			}
		})
	}
}

func TestOfflineRootStatusKeepsScanFences(t *testing.T) {
	for name, nodeID := range map[string]string{"standalone": "", "node": "node-a"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			svc, err := New(db, Options{NodeID: nodeID})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			root, err := svc.CreateRoot(ctx, 7, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			online := RootStatus{Online: true, Device: "test-drive"}
			offline := RootStatus{Reason: "drive offline"}
			start := func() int64 {
				t.Helper()
				epoch, err := svc.applyRootStatus(ctx, root, online, true, 0)
				if err != nil || epoch == 0 {
					t.Fatalf("start scan: epoch %d, %v", epoch, err)
				}
				return epoch
			}
			first := start()
			if _, err := svc.applyRootStatus(ctx, root, offline, false, first); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.applyRootStatus(ctx, root, online, false, first); !errors.Is(err, ErrRootOffline) {
				t.Fatalf("interrupted scan could report online: %v", err)
			}
			second := start()
			if second <= first {
				t.Fatalf("recovered scan epoch %d is not newer than %d", second, first)
			}
			for _, reason := range []string{"drive offline", "folder missing"} {
				offline.Reason = reason
				if got, err := svc.applyRootStatus(ctx, root, offline, false, second); err != nil || got != second {
					t.Fatalf("record offline reason %q: epoch %d, %v", reason, got, err)
				}
			}
			got, err := svc.GetRoot(ctx, root.ID)
			if err != nil || got.Online || got.OfflineReason != offline.Reason {
				t.Fatalf("changed offline reason was not saved: %+v, %v", got, err)
			}
			if got, err := svc.applyRootStatus(ctx, root, offline, false, second); err != nil || got != second {
				t.Fatalf("unchanged offline report for current epoch: epoch %d, %v", got, err)
			}
			if _, err := svc.applyRootStatus(ctx, root, offline, false, first); !errors.Is(err, ErrRootOffline) {
				t.Fatalf("unchanged offline report for stale epoch: %v", err)
			}
			if err := svc.UpdateRootPath(ctx, root.ID, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.applyRootStatus(ctx, root, offline, false, 0); !errors.Is(err, ErrRootOffline) {
				t.Fatalf("offline report for stale binding: %v", err)
			}
		})
	}
}
