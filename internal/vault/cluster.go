package vault

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
)

// FramePeer exchanges sealed frames with a specific live member.
type FramePeer func(context.Context, string, Key, []byte) ([]byte, error)

type clusteredStore struct {
	ReplicaStore
	node    clusterbus.Node
	peer    FramePeer
	iv      *clusterbus.Invalidator
	mu      sync.Mutex
	pending map[Key]struct{}
	wake    chan struct{}
}

var (
	_ Capper         = (*clusteredStore)(nil)
	_ SearchCounter  = (*clusteredStore)(nil)
	_ PageLister     = (*clusteredStore)(nil)
	_ RejectedForget = (*clusteredStore)(nil)
	_ HealthReset    = (*clusteredStore)(nil)
)

func WithCluster(ctx context.Context, local ReplicaStore, node clusterbus.Node, peer FramePeer, log *slog.Logger) (Store, func()) {
	ctx, cancel := context.WithCancel(ctx)
	s := &clusteredStore{ReplicaStore: local, node: node, peer: peer, pending: make(map[Key]struct{}), wake: make(chan struct{}, 1)}
	s.iv = clusterbus.NewInvalidator(node, "vault", log, func(context.Context, []string, bool) { local.DropCache() })
	if peer == nil || node == nil {
		return s, func() { cancel(); s.iv.Close() }
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
				s.mu.Lock()
				batch := s.pending
				s.pending = make(map[Key]struct{})
				s.mu.Unlock()
				for k := range batch {
					if ctx.Err() != nil {
						return
					}
					call, end := context.WithTimeout(ctx, 10*time.Second)
					s.push(call, k)
					end()
				}
			}
		}
	}()
	return s, func() { cancel(); <-done; s.iv.Close() }
}

func (s *clusteredStore) push(ctx context.Context, k Key) {
	live, err := s.node.LiveNodes(ctx)
	if err != nil {
		return
	}
	holders, err := s.Holders(ctx, k)
	if err != nil {
		return
	}
	for _, id := range holders {
		if id != s.node.NodeID() && live[id] {
			return
		}
	}
	frame, err := s.ReadFrame(ctx, k)
	if err != nil {
		return
	}
	for id, up := range live {
		if up && id != s.node.NodeID() {
			if _, err = s.peer(ctx, id, k, frame); err == nil {
				return
			}
		}
	}
}

func (s *clusteredStore) Put(ctx context.Context, r PutRequest) (Key, error) {
	k, err := s.ReplicaStore.Put(ctx, r)
	if err == nil {
		s.queuePush(k)
	}
	return k, err
}

func (s *clusteredStore) SetLayout(ctx context.Context, k Key, layout Layout) error {
	err := s.ReplicaStore.SetLayout(ctx, k, layout)
	if err == nil {
		s.queuePush(k)
		s.iv.Notify(string(k))
	}
	return err
}

func (s *clusteredStore) queuePush(k Key) {
	if s.peer == nil || s.node == nil {
		return
	}
	s.mu.Lock()
	s.pending[k] = struct{}{}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *clusteredStore) SetCapBytes(n int64) {
	if c, ok := s.ReplicaStore.(Capper); ok {
		c.SetCapBytes(n)
	}
}

func (s *clusteredStore) StaleDead(ctx context.Context, after Key, limit int) ([]Entry, error) {
	if l, ok := s.ReplicaStore.(StaleHealth); ok {
		return l.StaleDead(ctx, after, limit)
	}
	return nil, nil
}

func (s *clusteredStore) SetProviderScope(scope string) {
	if h, ok := s.ReplicaStore.(HealthScope); ok {
		h.SetProviderScope(scope)
	}
}

func (s *clusteredStore) MarkCheckedHealth(ctx context.Context, k Key, h Health, scope string) (bool, error) {
	hs, ok := s.ReplicaStore.(HealthScope)
	if !ok {
		return true, s.MarkHealth(ctx, k, h)
	}
	stored, err := hs.MarkCheckedHealth(ctx, k, h, scope)
	if err == nil && stored {
		s.iv.Notify(string(k))
	}
	return stored, err
}

func (s *clusteredStore) MarkHealthyRead(ctx context.Context, k Key) (bool, error) {
	hs, ok := s.ReplicaStore.(HealthScope)
	if !ok {
		return true, s.MarkHealth(ctx, k, HealthOK)
	}
	stored, err := hs.MarkHealthyRead(ctx, k)
	if err == nil && stored {
		s.iv.Notify(string(k))
	}
	return stored, err
}

func (s *clusteredStore) MarkCheckedHealthIfUnchanged(ctx context.Context, observed Entry, h Health, scope string) (bool, error) {
	hs, ok := s.ReplicaStore.(HealthScope)
	if !ok {
		return s.MarkHealthIfUnchanged(ctx, observed, h)
	}
	stored, err := hs.MarkCheckedHealthIfUnchanged(ctx, observed, h, scope)
	if err == nil && stored {
		s.iv.Notify(string(observed.Key))
	}
	return stored, err
}

func (s *clusteredStore) SearchAvoided(ctx context.Context, k Key) error {
	if c, ok := s.ReplicaStore.(SearchCounter); ok {
		return c.SearchAvoided(ctx, k)
	}
	return ErrNotImplemented
}

func (s *clusteredStore) ByAliases(ctx context.Context, aliases []Alias) (Known, bool, error) {
	if l, ok := s.ReplicaStore.(AliasOutcomes); ok {
		return l.ByAliases(ctx, aliases)
	}
	return Known{}, false, nil
}

func (s *clusteredStore) AddAliases(ctx context.Context, k Key, aliases []Alias) error {
	if l, ok := s.ReplicaStore.(AliasOutcomes); ok {
		return l.AddAliases(ctx, k, aliases)
	}
	return nil
}

// RejectedRecord reads this node's copy only: rejected frames are not
// copied between nodes.
func (s *clusteredStore) RejectedRecord(ctx context.Context, k Key) (*Record, error) {
	if l, ok := s.ReplicaStore.(AliasOutcomes); ok {
		return l.RejectedRecord(ctx, k)
	}
	return nil, ErrPayloadMissing
}

func (s *clusteredStore) Get(ctx context.Context, k Key) (*Record, error) {
	r, err := s.ReplicaStore.Get(ctx, k)
	if !errors.Is(err, ErrPayloadMissing) || s.peer == nil || s.node == nil {
		return r, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	holders, e := s.Holders(ctx, k)
	if e != nil {
		return nil, e
	}
	for _, id := range holders {
		if id == s.node.NodeID() {
			continue
		}
		frame, e := s.peer(ctx, id, k, nil)
		if e == nil && s.InstallFrame(ctx, k, frame) == nil {
			return s.ReplicaStore.Get(ctx, k)
		}
	}
	return nil, ErrPayloadMissing
}

func (s *clusteredStore) MarkHealth(ctx context.Context, k Key, h Health) error {
	if l, ok := s.ReplicaStore.(*library); ok { // a guarded write changes nothing to announce
		stored, err := l.markHealthStored(ctx, k, h)
		if stored {
			s.iv.Notify(string(k))
		}
		return err
	}
	err := s.ReplicaStore.MarkHealth(ctx, k, h)
	if err == nil {
		s.iv.Notify(string(k))
	}
	return err
}

func (s *clusteredStore) MarkHealthIfUnchanged(ctx context.Context, observed Entry, h Health) (bool, error) {
	writer, ok := s.ReplicaStore.(ObservedHealthWriter)
	if !ok {
		err := s.MarkHealth(ctx, observed.Key, h)
		return err == nil, err
	}
	changed, err := writer.MarkHealthIfUnchanged(ctx, observed, h)
	if changed {
		s.iv.Notify(string(observed.Key))
	}
	return changed, err
}

func (s *clusteredStore) Purge(ctx context.Context, k Key) error {
	err := s.ReplicaStore.Purge(ctx, k)
	if err == nil {
		s.iv.Notify(string(k))
	}
	return err
}

func (s *clusteredStore) MigrateDir(ctx context.Context, dir string) error {
	if m, ok := s.ReplicaStore.(Migrator); ok {
		return m.MigrateDir(ctx, dir)
	}
	return ErrNotImplemented
}

func (s *clusteredStore) MarkChosen(ctx context.Context, k Key, fp string) error {
	if m, ok := s.ReplicaStore.(Chooser); ok {
		return m.MarkChosen(ctx, k, fp)
	}
	return ErrNotImplemented
}

func (s *clusteredStore) List(ctx context.Context, q string, kind Kind, health *Health, limit int, cursor string) ([]Entry, error) {
	type lister interface {
		List(context.Context, string, Kind, *Health, int, string) ([]Entry, error)
	}
	if l, ok := s.ReplicaStore.(lister); ok {
		return l.List(ctx, q, kind, health, limit, cursor)
	}
	return nil, ErrNotImplemented
}

func (s *clusteredStore) ListLibraryTitles(ctx context.Context, q ListQuery) (ListPageResult, error) {
	if lister, ok := s.ReplicaStore.(LibraryTitleLister); ok {
		return lister.ListLibraryTitles(ctx, q)
	}
	return ListPageResult{}, ErrNotImplemented
}

func (s *clusteredStore) ListLibraryReleases(ctx context.Context, title, cursor string, limit int) (ListPageResult, error) {
	if lister, ok := s.ReplicaStore.(LibraryTitleLister); ok {
		return lister.ListLibraryReleases(ctx, title, cursor, limit)
	}
	return ListPageResult{}, ErrNotImplemented
}

func (s *clusteredStore) SetLibrarySourceNames(ctx context.Context, names map[string]string) error {
	if writer, ok := s.ReplicaStore.(interface {
		SetLibrarySourceNames(context.Context, map[string]string) error
	}); ok {
		return writer.SetLibrarySourceNames(ctx, names)
	}
	return ErrNotImplemented
}

func (s *clusteredStore) SetLibraryTitle(ctx context.Context, key Key, title core.RatingKey, name string) error {
	if writer, ok := s.ReplicaStore.(interface {
		SetLibraryTitle(context.Context, Key, core.RatingKey, string) error
	}); ok {
		return writer.SetLibraryTitle(ctx, key, title, name)
	}
	return ErrNotImplemented
}

func (s *clusteredStore) ListPage(ctx context.Context, q ListQuery) (ListPageResult, error) {
	if l, ok := s.ReplicaStore.(PageLister); ok {
		return l.ListPage(ctx, q)
	}
	return ListPageResult{}, ErrNotImplemented
}

func (s *clusteredStore) Tracks(ctx context.Context, key Key, season, episode int) (core.MediaInfo, bool, error) {
	if ts, ok := s.ReplicaStore.(TrackStore); ok {
		return ts.Tracks(ctx, key, season, episode)
	}
	return core.MediaInfo{}, false, nil
}

func (s *clusteredStore) ReadVersionSourcePage(ctx context.Context, requests []core.SearchRequest) (VersionSourcePage, error) {
	if reader, ok := s.ReplicaStore.(VersionSourcePageReader); ok {
		return reader.ReadVersionSourcePage(ctx, requests)
	}
	return nil, nil
}

func (s *clusteredStore) TracksMany(ctx context.Context, targets []TrackTarget) (map[TrackTarget]core.MediaInfo, error) {
	if ts, ok := s.ReplicaStore.(BatchTrackStore); ok {
		return ts.TracksMany(ctx, targets)
	}
	return nil, ErrNotImplemented
}

func (s *clusteredStore) SetTracks(ctx context.Context, key Key, season, episode int, info core.MediaInfo) error {
	if ts, ok := s.ReplicaStore.(TrackStore); ok {
		err := ts.SetTracks(ctx, key, season, episode, info)
		if err == nil {
			s.iv.Notify(string(key))
		}
		return err
	}
	return ErrNotImplemented
}

func (s *clusteredStore) KeysFor(ctx context.Context, releases []core.Release) (map[string]Key, error) {
	if ar, ok := s.ReplicaStore.(AliasResolver); ok {
		return ar.KeysFor(ctx, releases)
	}
	return nil, ErrNotImplemented
}

func (s *clusteredStore) Hold(ids ...string) func() {
	if h, ok := s.ReplicaStore.(Holder); ok {
		return h.Hold(ids...)
	}
	return func() {}
}

func (s *clusteredStore) ClaimRecheck(ctx context.Context, node string, hold, pace time.Duration) (bool, time.Duration, error) {
	if l, ok := s.ReplicaStore.(RecheckLease); ok {
		return l.ClaimRecheck(ctx, node, hold, pace)
	}
	return true, 0, nil
}

func (s *clusteredStore) StampRecheck(ctx context.Context, node string, hold time.Duration) (bool, error) {
	if l, ok := s.ReplicaStore.(RecheckLease); ok {
		return l.StampRecheck(ctx, node, hold)
	}
	return true, nil
}

func (s *clusteredStore) ReleaseRecheck(ctx context.Context, node string) error {
	if l, ok := s.ReplicaStore.(RecheckLease); ok {
		return l.ReleaseRecheck(ctx, node)
	}
	return nil
}

func (s *clusteredStore) ForgetRejected(ctx context.Context, releaseID string) ([]ForgottenRecord, error) {
	f, ok := s.ReplicaStore.(RejectedForget)
	if !ok {
		return nil, nil
	}
	out, err := f.ForgetRejected(ctx, releaseID)
	for _, r := range out {
		s.iv.Notify(string(r.Key))
	}
	return out, err
}

func (s *clusteredStore) ResetReleaseHealth(ctx context.Context, releaseID string) ([]Key, error) {
	r, ok := s.ReplicaStore.(HealthReset)
	if !ok {
		return nil, nil
	}
	keys, err := r.ResetReleaseHealth(ctx, releaseID)
	if err != nil {
		return nil, err
	}
	// The store returns the keys changed by both alias and vault ID matches.
	for _, k := range keys {
		s.iv.Notify(string(k))
	}
	return keys, nil
}
