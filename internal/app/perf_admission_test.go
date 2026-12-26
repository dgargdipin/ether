package app

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// These are the three operations of playback.registry.admit for a pending
// stream. A session heartbeat uses the same upsert, so SQL alone is insufficient.
const (
	admissionLockSQL  = "select pg_advisory_xact_lock (cast (? as bigint))"
	admissionReadSQL  = "select id, node_id, user_id, client_id, grp, kind, started_at from playback_live_sessions where node_id <> ? and updated_at >= ?"
	admissionWriteSQL = "insert into playback_live_sessions (id, node_id, user_id, client_id, grp, kind, data, started_at, updated_at) " +
		"values (?, ?, ?, ?, ?, ?, ?, ?, ?) on conflict (id) do update set node_id = excluded.node_id, user_id = excluded.user_id, " +
		"client_id = excluded.client_id, grp = excluded.grp, kind = excluded.kind, data = excluded.data, started_at = excluded.started_at, updated_at = excluded.updated_at"
)

func sweepAdmissionEvidence(stats []store.StatementStat, fingerprints []string) bool {
	var locked bool
	var reader, writer string
	for i, sql := range fingerprints {
		s := stats[i]
		if s.Count != 1 || len(s.Args) != 1 {
			continue
		}
		args := s.Args[0]
		switch sql {
		case admissionLockSQL:
			locked = len(args) == 1 && args[0] == store.LockHash("playback:admit")
		case admissionReadSQL:
			if len(args) == 2 {
				reader, _ = args[0].(string)
			}
		case admissionWriteSQL:
			if len(args) == 9 && args[5] == "pending" {
				id, _ := args[0].(string)
				node, _ := args[1].(string)
				if strings.HasPrefix(id, "pending/"+node+"/") {
					writer = node
				}
			}
		}
	}
	return locked && reader != "" && reader == writer
}

func TestSweepStreamAdmissionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, kind, node, id, lock string
		want                       bool
	}{
		{"claim", "pending", "a", "pending/a/1/c/3", "playback:admit", true},
		{"session heartbeat", "session", "a", "pending/a/1/c/3", "playback:admit", false},
		{"different node", "pending", "b", "pending/b/1/c/3", "playback:admit", false},
		{"different ID", "pending", "a", "session/a/1/c/3", "playback:admit", false},
		{"other lock", "pending", "a", "pending/a/1/c/3", "other", false},
	} {
		stats := []store.StatementStat{
			{SQL: "SELECT pg_advisory_xact_lock(CAST($1 AS BIGINT))", Count: 1, Args: [][]any{{store.LockHash(tc.lock)}}},
			{SQL: "SELECT id,node_id,user_id,client_id,grp,kind,started_at FROM playback_live_sessions WHERE node_id<>$1 AND updated_at>=$2", Count: 1, Args: [][]any{{"a", int64(0)}}},
			{SQL: admissionWriteSQL, Count: 1, Args: [][]any{{tc.id, tc.node, int64(1), "c", "", tc.kind, "", int64(0), int64(1)}}},
		}
		sql := make([]string, len(stats))
		for i, s := range stats {
			sql[i], _ = store.FingerprintStatement(s.SQL, store.Postgres)
		}
		if got := sweepAdmissionEvidence(stats, sql); got != tc.want {
			t.Errorf("%s: got %t, fingerprints %v", tc.name, got, sql)
		}
		for i := range stats {
			args := stats[i].Args
			stats[i].Args = nil
			if sweepAdmissionEvidence(stats, sql) {
				t.Errorf("%s: accepted missing arguments for statement %d", tc.name, i)
			}
			stats[i].Args = args
		}
	}
}
