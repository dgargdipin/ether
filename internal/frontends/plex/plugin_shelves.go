package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

const (
	pluginShelfMaxConcurrentReads    = 4
	pluginShelfReadTimeout           = 12 * time.Second
	pluginShelfFallbackAfter         = 3 * time.Second
	pluginShelfLastGoodTTL           = time.Minute
	pluginShelfLastGoodMaxEntries    = 16
	pluginShelfLastGoodMaxEntryBytes = 512 << 10
)

type pluginShelfSnapshot struct {
	rows    []frontend.Row
	expires time.Time
}

type pluginShelfSnapshots struct {
	mu      sync.Mutex
	entries map[string]pluginShelfSnapshot
}

func (c *pluginShelfSnapshots) store(key string, snapshot pluginShelfSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(snapshot.rows) == 0 {
		delete(c.entries, key)
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]pluginShelfSnapshot)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= pluginShelfLastGoodMaxEntries {
		var oldest string
		for k, entry := range c.entries {
			if oldest == "" || entry.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = snapshot
}

type pluginShelfRead struct {
	done   chan struct{}
	result frontend.PluginShelfRows
	err    error
}

// Share only source rows. Each response still applies its own page size,
// visibility and metadata rendering.
func (s *Server) readPluginShelfRows(ctx context.Context, pr *Request, sec Section, reader frontend.PluginLibraryRowsReader, candidates []string) (frontend.PluginShelfRows, bool, error) {
	rev, known, err := s.homeRevision(ctx, pr.User)
	if err != nil {
		return frontend.PluginShelfRows{}, false, err
	}
	dev := plexDevice(pr)
	scope := s.shelfScopeHash(pr, rev)
	hard, soft := s.homeStamps(pr, rev)
	key := fmt.Sprintf("%s/%d/%q/%q/%d/%q", scope, sec.ID, dev.ID, hard.authorization, hard.kindSync, soft)
	var snapshot pluginShelfSnapshot
	if known && len(candidates) > 0 {
		s.pluginShelfLastGood.mu.Lock()
		snapshot = s.pluginShelfLastGood.entries[key]
		s.pluginShelfLastGood.mu.Unlock()
	}
	canFallback := slices.ContainsFunc(snapshot.rows, func(row frontend.Row) bool { return matchHubID(row.ID, candidates) }) &&
		s.now().Before(snapshot.expires)
	read, err := s.startPluginShelfRead(ctx, key, func(work context.Context) (frontend.PluginShelfRows, error) {
		result, err := reader.PluginLibraryRows(s.exp().NoProviderWait(work), pr.User, dev, sec.IDString(), "")
		if err == nil {
			err = work.Err()
		}
		if known {
			switch {
			case err == nil && !result.ScanTruncated:
				retained := retainPluginShelfRows(result.Rows)
				s.pluginShelfLastGood.store(key, pluginShelfSnapshot{rows: retained, expires: s.now().Add(pluginShelfLastGoodTTL)})
			case err != nil && pluginShelfErrorStatus(err) != http.StatusServiceUnavailable:
				s.pluginShelfLastGood.store(key, pluginShelfSnapshot{})
			}
		}
		return result, err
	})
	if err != nil {
		if errors.Is(err, frontend.ErrNotAvailable) && canFallback && ctx.Err() == nil {
			return frontend.PluginShelfRows{Rows: snapshot.rows}, true, nil
		}
		return frontend.PluginShelfRows{}, false, err
	}
	var fallback <-chan time.Time
	if canFallback {
		timer := time.NewTimer(pluginShelfFallbackAfter)
		defer timer.Stop()
		fallback = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return frontend.PluginShelfRows{}, false, ctx.Err()
		case <-fallback:
			fallback = nil
			if ctx.Err() == nil && s.now().Before(snapshot.expires) {
				return frontend.PluginShelfRows{Rows: snapshot.rows}, true, nil
			}
		case <-read.done:
			if err := ctx.Err(); err != nil {
				return frontend.PluginShelfRows{}, false, err
			}
			if read.err == nil {
				return read.result, false, nil
			}
			if fallback != nil && s.now().Before(snapshot.expires) &&
				pluginShelfErrorStatus(read.err) == http.StatusServiceUnavailable {
				s.log.Warn("using last plugin shelf rows", "section", sec.ID, "err", read.err)
				return frontend.PluginShelfRows{Rows: snapshot.rows}, true, nil
			}
			return frontend.PluginShelfRows{}, false, read.err
		}
	}
}

// Join an existing read before checking capacity. Distinct keys fail fast
// under load so disconnected callers cannot leave a queue of detached reads.
func (s *Server) startPluginShelfRead(ctx context.Context, key string, load func(context.Context) (frontend.PluginShelfRows, error)) (*pluginShelfRead, error) {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.pluginShelvesClosed {
		return nil, frontend.ErrNotAvailable
	}
	if read := s.pluginShelfReads[key]; read != nil {
		return read, nil
	}
	if len(s.pluginShelfReads) >= pluginShelfMaxConcurrentReads {
		return nil, frontend.ErrNotAvailable
	}
	read := &pluginShelfRead{done: make(chan struct{})}
	if s.pluginShelfReads == nil {
		s.pluginShelfReads = make(map[string]*pluginShelfRead)
	}
	s.pluginShelfReads[key] = read
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		work, cancel := context.WithTimeout(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pluginShelfReadTimeout)
		defer cancel()
		stop := context.AfterFunc(s.ctx, cancel)
		defer stop()
		work = reqmemo.With(frontend.WithFreshRequestMemo(work))
		read.result, read.err = load(work)

		s.pluginShelfReadsMu.Lock()
		delete(s.pluginShelfReads, key)
		close(read.done)
		s.pluginShelfReadsMu.Unlock()
	}()
	return read, nil
}

func retainPluginShelfRows(rows []frontend.Row) []frontend.Row {
	var retained []frontend.Row
	budget := pluginShelfLastGoodMaxEntryBytes
	for _, row := range rows {
		items := pluginShelfTitles(row)
		if len(items) == 0 {
			continue
		}
		// Allow for spare capacity in the retained row slice. Copy the item
		// slice so a short shelf cannot hold a larger producer buffer alive.
		budget -= 2*int(reflect.TypeFor[frontend.Row]().Size()) + len(row.ID) + len(row.Title)
		budget -= len(items) * int(reflect.TypeFor[frontend.Title]().Size())
		for i := 0; i < len(items) && budget >= 0; i++ {
			chargeShelfFields(reflect.ValueOf(&items[i]).Elem(), &budget)
		}
		if budget < 0 {
			return nil
		}
		retained = append(retained, frontend.Row{ID: row.ID, Title: row.Title, TitleMessage: row.TitleMessage, Items: slices.Clone(items)})
	}
	return retained
}

// Charge the referenced fields in the title, including metadata omitted by
// its JSON representation. Inline storage is charged by the parent.
func chargeShelfFields(v reflect.Value, budget *int) {
	switch v.Kind() {
	case reflect.String:
		*budget -= v.Len()
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return // time values share their location data
		}
		for i := 0; i < v.NumField() && *budget >= 0; i++ {
			chargeShelfFields(v.Field(i), budget)
		}
	case reflect.Slice:
		*budget -= v.Cap() * int(v.Type().Elem().Size())
		v = v.Slice(0, v.Cap())
		for i := 0; i < v.Len() && *budget >= 0; i++ {
			chargeShelfFields(v.Index(i), budget)
		}
	case reflect.Map:
		// Allow for bucket overhead as well as the inline keys and values.
		*budget -= v.Len() * (int(v.Type().Key().Size()+v.Type().Elem().Size()) + 32)
		for it := v.MapRange(); *budget >= 0 && it.Next(); {
			chargeShelfFields(it.Key(), budget)
			chargeShelfFields(it.Value(), budget)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			*budget -= int(v.Type().Elem().Size())
			chargeShelfFields(v.Elem(), budget)
		}
	}
}

// Surface rows have a dedicated renderer and never become shelf item hubs.
func pluginShelfTitles(row frontend.Row) []frontend.Title {
	if row.Layout.Present.Surface != nil {
		return nil
	}
	if len(row.Items) > 0 {
		return row.Items
	}
	var items []frontend.Title
	for _, entry := range row.Entries {
		if entry.Title != nil {
			items = append(items, *entry.Title)
		}
	}
	return items
}
