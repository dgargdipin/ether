package catalog_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
)

type readinessConn struct {
	trajStubConn
	reads, failures int
	pending         int64
	afterError      func()
}

func (c *readinessConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *readinessConn) Driver() driver.Driver                        { return nil }

func (c *readinessConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "SELECT pending FROM catalog_search_lexicon_progress") {
		return c.trajStubConn.QueryContext(ctx, query, args)
	}
	c.reads++
	if c.reads <= c.failures {
		if c.afterError != nil {
			c.afterError()
		}
		return nil, errIter
	}
	return &trajStubRows{cols: []string{"pending"}, data: [][]driver.Value{{c.pending}}}, nil
}

func TestStoredSearchReadyRetriesReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		pending  int64
		cancel   bool
		ready    bool
		wantErr  error
		reads    int
	}{
		{name: "transient", failures: 1, ready: true, reads: 2},
		{name: "persistent", failures: 2, wantErr: errIter, reads: 2},
		{name: "upgrade", pending: 1, reads: 1},
		{name: "cancelled", failures: 1, cancel: true, wantErr: context.Canceled, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn := &readinessConn{failures: tc.failures, pending: tc.pending}
			if tc.cancel {
				conn.afterError = cancel
			}
			db := sql.OpenDB(conn)
			defer db.Close()
			c, err := catalog.New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			ready, err := c.StoredSearchReady(ctx)
			if ready != tc.ready || !errors.Is(err, tc.wantErr) || conn.reads != tc.reads {
				t.Fatalf("ready=%t err=%v reads=%d, want ready=%t err=%v reads=%d", ready, err, conn.reads, tc.ready, tc.wantErr, tc.reads)
			}
			if !tc.cancel {
				conn.failures, conn.pending = 0, 0
				if ready, err := c.StoredSearchReady(ctx); !ready || err != nil {
					t.Fatalf("later readiness = %t, %v", ready, err)
				}
				if want := tc.reads + 1; !tc.ready && conn.reads != want || tc.ready && conn.reads != tc.reads {
					t.Fatalf("unexpected readiness reads after recheck: %d", conn.reads)
				}
			}
		})
	}
}
