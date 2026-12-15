package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// WarmExistingTorBoxLink refreshes a stored link using only its torrent and
// file IDs. Browsing cannot add a torrent, change providers or open media.
func (s *Service) WarmExistingTorBoxLink(ctx context.Context, payload []byte) {
	if s == nil || s.db == nil || !s.Config().DirectToClient {
		return
	}
	p, err := DecodePayload(payload)
	if err != nil || p.Kind != config.DebridTorBox || p.Zip != nil || p.OnReplayEdge || s.fresh(p) ||
		p.Key == "" || p.InfoHash == "" || p.TorrentID == "" || p.FileID == "" || p.Path == "" {
		return
	}
	var stored string
	if err := s.db.QueryRowContext(ctx, `SELECT payload FROM debrid_payloads WHERE release_key = ?`, p.Key).Scan(&stored); err != nil {
		return
	}
	old, err := DecodePayload([]byte(stored))
	if err != nil || s.fresh(old) || old.Key != p.Key || old.ReleaseID != p.ReleaseID || old.Kind != p.Kind || old.Provider != p.Provider || old.Zip != nil || old.OnReplayEdge ||
		old.InfoHash != p.InfoHash || old.TorrentID != p.TorrentID || old.FileID != p.FileID || old.Path != p.Path || old.Size != p.Size {
		return
	}
	e := s.entryByID(p.Provider)
	if e == nil || e.config().Kind != config.DebridTorBox || !s.probeProviderAllowed(p.Provider) || e.refusesHash(p.InfoHash) ||
		s.checkMediaPaused(p.Provider, old.URL) != nil || !e.sem.tryAcquire(1) {
		return
	}
	defer e.release()
	ctx = core.WithUnattendedSearch(ctx)
	if e.api != nil && e.api.answer(ctx, fileAnswerKey(old.InfoHash, old.Path, old.Size, old.FileID), e.api.now()).verdict == answerBlockedFile {
		return
	}
	started := time.Now()
	link, err := e.p.Link(ctx, old.handle())
	if err != nil || (link.Size > 0 && link.Size != old.Size) {
		return
	}
	dest, err := url.Parse(link.URL)
	if err != nil || dest.Scheme != "https" || dest.Host == "" || dest.User != nil {
		return
	}
	old.URL, old.Expires = link.URL, link.Expires
	if !s.fresh(old) || s.entryByID(p.Provider) != e || !s.Config().DirectToClient {
		return
	}
	// A foreground refresh or file change that landed during Link wins.
	res, err := s.db.ExecContext(ctx, `UPDATE debrid_payloads SET payload=?, updated_at=? WHERE release_key=? AND payload=?`,
		string(old.Encode()), s.now().Unix(), old.Key, stored)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			s.log.Info("warmed existing TorBox resume link", "release", old.ReleaseID, "provider", p.Provider, "elapsed", time.Since(started))
		}
	}
}

type quickTorrentDescriptorKey struct{}

const quickTorrentDescriptorBudget = 600 * time.Millisecond

// ErrTorrentDescriptorDeferred leaves an unresolved descriptor eligible for
// the ordinary validation budget if the quick automatic Play pass finds no source.
var ErrTorrentDescriptorDeferred = errors.New("torrent descriptor needs more time")

// WithQuickTorrentDescriptors limits only the indexer descriptor lookup.
// Provider acquisition and media health keep the caller's ordinary budgets.
func WithQuickTorrentDescriptors(ctx context.Context) context.Context {
	return context.WithValue(ctx, quickTorrentDescriptorKey{}, true)
}

func quickTorrentDescriptors(ctx context.Context) bool {
	return ctx.Value(quickTorrentDescriptorKey{}) != nil
}

// reusablePayload uses stable release and episode identities before a tracker
// lookup. Some indexers only return a detail URL; resolving that URL again must
// not hide a complete descriptor already persisted by an earlier play.
func (s *Service) reusablePayload(ctx context.Context, rel core.Release) (Payload, bool) {
	p, ok := s.storedPayload(ctx, payloadKey(rel))
	if !ok || p.ReleaseID != rel.ID || (p.Kind == config.DebridDebridge && !s.fresh(p)) {
		return Payload{}, false
	}
	e := s.entryByID(p.Provider)
	if e == nil || e.refusesHash(p.InfoHash) {
		return Payload{}, false
	}
	if pace := e.api; pace != nil {
		if pace.answer(ctx, answerKey{hash: p.InfoHash}, pace.now()).verdict == answerBlockedHash ||
			pace.answer(ctx, fileAnswerKey(p.InfoHash, p.Path, p.Size, p.FileID), pace.now()).verdict == answerBlockedFile {
			pace.noteRemembered()
			return Payload{}, false
		}
	}
	if s.checkMediaPaused(p.Provider, p.URL) != nil {
		return Payload{}, false
	}
	if hash := strings.ToLower(rel.InfoHash); hash != "" && hash != p.InfoHash {
		return Payload{}, false
	}
	if !fileIdentityMatches(File{Path: p.Path}, rel.Target) || !chosenFileMatchesTarget(p.Path, rel.Target) {
		return Payload{}, false
	}
	if p.isCompressedZip() && (rel.Target == nil || !rel.Target.AllowNonVideo) {
		return Payload{}, false
	}
	if !s.reusePlayTrial(ctx, p, false) {
		return Payload{}, false
	}
	p.Target = rel.Target
	return p, true
}

// fetchTorrent shares descriptor lookup and provider work across concurrent
// detail/Play requests. Work stays on the leading caller's goroutine/context;
// a cancelled leader releases waiters to retry rather than stranding a stream
// or starting an unowned background acquisition.
func (x *Indexer) fetchTorrent(ctx context.Context, rel core.Release) ([]byte, error) {
	if rel.ID == "" {
		return x.fetchTorrentOnce(ctx, rel)
	}
	key := payloadKey(rel) + "\x00" + strings.ToLower(rel.InfoHash) + "\x00" + rel.MagnetURL
	if lowPriority(ctx) {
		key += "\x00background"
	}
	if core.IsReleaseHealthCheck(ctx) {
		key += "\x00health"
	}
	if rel.InfoHash == "" && quickTorrentDescriptors(ctx) {
		key += "\x00quick-descriptor"
	}
	if rel.Target != nil {
		target, _ := json.Marshal(rel.Target)
		key += "\x00" + string(target)
	}
	data, err := x.flights.Do(ctx, key, func(ctx context.Context) ([]byte, error) {
		return x.fetchTorrentOnce(ctx, rel)
	})
	if p, decodeErr := DecodePayload(data); decodeErr == nil && !x.svc.reusePlayTrial(ctx, p, false) {
		return nil, ErrGone
	}
	return append([]byte(nil), data...), err
}
