package app

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
)

const (
	arrRootsRetry   = time.Minute
	arrRootsRefresh = time.Hour
)

// arrReportedRoots wakes the background refresh for edited connections.
type arrReportedRoots struct {
	mu        sync.Mutex
	wake      chan struct{}
	requested map[string]bool
}

func (c *arrReportedRoots) request(source string) {
	c.mu.Lock()
	c.requested[source] = true
	c.mu.Unlock()
	c.signal()
}

func (c *arrReportedRoots) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func readArrRootPaths(ctx context.Context, row config.ArrIntegration) ([]string, error) {
	folders, err := collections.ReadArrRootFolders(ctx, row)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(folders))
	for _, folder := range folders {
		paths = append(paths, folder.Path)
	}
	return paths, nil
}

// Persist Arr's own paths even if this node cannot read or map them.
// An earlier fetch can finish after a more recent sync.
func (a *App) storeArrReportedRoots(ctx context.Context, row config.ArrIntegration, paths []string, started time.Time) error {
	if current, ok := a.arrConnection(row.ID); !ok || current.URL != row.URL || current.Kind != row.Kind || current.APIKey != row.APIKey {
		return nil
	}
	data, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(ctx, `INSERT INTO arr_reported_roots(connection_id,arr_url,kind,paths,observed_at) VALUES(?,?,?,?,?)
		ON CONFLICT(connection_id) DO UPDATE SET arr_url=excluded.arr_url,kind=excluded.kind,paths=excluded.paths,observed_at=excluded.observed_at
		WHERE arr_reported_roots.observed_at <= excluded.observed_at`,
		row.ID, row.URL, row.Kind, string(data), started.UnixNano())
	return err
}

func (a *App) runArrReportedRoots(ctx context.Context, cache *arrReportedRoots) {
	type attempt struct {
		url, kind, apiKey string
		next              time.Time
	}
	attempts := map[string]attempt{}
	timer := time.NewTimer(arrRootsRefresh)
	defer timer.Stop()

	for ctx.Err() == nil {
		cache.mu.Lock()
		requested := cache.requested
		cache.requested = make(map[string]bool)
		cache.mu.Unlock()

		connections := a.activeArrSources()
		for source := range attempts {
			if _, active := connections[source]; !active {
				delete(attempts, source)
			}
		}
		for source, row := range connections {
			if ctx.Err() != nil {
				return
			}
			last := attempts[source]
			if !requested[source] && last.url == row.URL && last.kind == row.Kind &&
				last.apiKey == row.APIKey && time.Now().Before(last.next) {
				continue
			}
			started := time.Now()
			fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			paths, err := readArrRootPaths(fetchCtx, row)
			if err == nil {
				err = a.storeArrReportedRoots(fetchCtx, row, paths, started)
				if err != nil && a.log != nil {
					a.log.Warn("could not save Arr root folders", "connection", row.ID, "err", err)
				}
			}
			cancel()
			interval := arrRootsRetry
			if err == nil {
				interval = arrRootsRefresh
			}
			attempts[source] = attempt{url: row.URL, kind: row.Kind, apiKey: row.APIKey, next: time.Now().Add(interval)}
		}

		wait := arrRootsRefresh
		for _, last := range attempts {
			wait = min(wait, time.Until(last.next))
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-cache.wake:
		}
	}
}
