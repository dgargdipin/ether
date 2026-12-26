package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const restartHLSWindow = 5 * time.Minute

func init() {
	frontend.RegisterMigration("plex_restart_hls", 1, `
CREATE TABLE plex_restart_hls (
	id TEXT PRIMARY KEY,
	viewer_id BIGINT NOT NULL,
	client_id TEXT NOT NULL,
	item BIGINT NOT NULL,
	saved_at BIGINT NOT NULL,
	binding TEXT NOT NULL
);
CREATE INDEX plex_restart_hls_client ON plex_restart_hls(viewer_id,client_id,item,saved_at);
`)
}

type restartHLSWork struct {
	started  time.Time
	preserve atomic.Bool
	mu       sync.Mutex
	closed   bool
	active   map[string]bool
	wg       sync.WaitGroup
}

func (w *restartHLSWork) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.wg.Wait()
}

type restartHLSBinding struct {
	ID, PlaybackID, ClientID, PlayID string
	SourceRevision                   string
	StreamToken, ReadToken           string
	ViewerID                         int64
	Item                             frontend.RatingKey
	Caps                             frontend.ClientCaps
	Options                          frontend.DecideOptions
	Subtitle                         int
	Offset                           time.Duration
	Request                          frontend.HLSRequest
}

func (s *Server) saveRestartHLS(ctx context.Context, e *transcodeEntry, hs frontend.HLSSession, req frontend.HLSRequest) {
	db := s.runtimeDB()
	generation, ok := hs.(frontend.HLSMediaGenerationSource)
	if db == nil || s.clusterNode() != nil || e.localOnly || !ok || e.clientID == "" || req.ReleaseID == "" || req.LiveInput {
		return
	}
	req.InputURL, req.InputHeaders = "", nil
	req.Decision = e.decision
	req.MediaGeneration = generation.HLSMediaGeneration()
	if req.MediaGeneration == "" {
		return
	}
	binding := restartHLSBinding{
		ID: e.id, PlaybackID: e.playbackID, ClientID: e.clientID, PlayID: e.playID,
		StreamToken: e.streamToken, ReadToken: s.readCaps.token(e.id),
		ViewerID: e.userID, Item: e.key, Caps: e.caps, Options: e.opts,
		Subtitle: e.subtitle, Offset: e.offset, Request: req,
	}
	if pb := s.playback(); pb != nil {
		if ps, ok := pb.Session(e.playID); ok {
			binding.SourceRevision = frontend.PlaybackSourceRevision(ps)
		}
	}
	if binding.SourceRevision == "" {
		return
	}
	raw, err := json.Marshal(binding)
	if err != nil || len(raw) > 256<<10 {
		return
	}
	_, err = db.ExecContext(ctx, `INSERT INTO plex_restart_hls(id,viewer_id,client_id,item,saved_at,binding)
		VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET viewer_id=excluded.viewer_id,
		client_id=excluded.client_id,item=excluded.item,saved_at=excluded.saved_at,binding=excluded.binding`,
		e.id, e.userID, e.clientID, int64(e.key), s.now().UnixMilli(), string(raw))
	if err != nil {
		s.log.Warn("save HLS restart binding", "session", e.id, "err", err)
	}
}

func (s *Server) deleteRestartHLS(id string) {
	if db := s.runtimeDB(); db != nil && s.clusterNode() == nil && !s.restartHLS.preserve.Load() {
		ctx, cancel := context.WithTimeout(s.ctx, time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, `DELETE FROM plex_restart_hls WHERE id=?`, id); err != nil && ctx.Err() == nil {
			s.log.Warn("remove HLS restart binding", "session", id, "err", err)
		}
	}
}

func (s *Server) loadRestartHLS(ctx context.Context, id string, viewer int64, client string, item frontend.RatingKey, playback string) (restartHLSBinding, bool) {
	var binding restartHLSBinding
	db := s.runtimeDB()
	if db == nil || s.clusterNode() != nil || s.restartHLS.started.IsZero() || s.now().Sub(s.restartHLS.started) > restartHLSWindow {
		return binding, false
	}
	query := `SELECT binding FROM plex_restart_hls WHERE saved_at<? AND saved_at>=?`
	args := []any{s.restartHLS.started.UnixMilli(), s.restartHLS.started.Add(-24 * time.Hour).UnixMilli()}
	if id != "" {
		query += ` AND id=?`
		args = append(args, id)
	} else {
		query += ` AND viewer_id=? AND client_id=? AND item=?`
		args = append(args, viewer, client, int64(item))
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return binding, false
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var next restartHLSBinding
		if rows.Scan(&raw) != nil || len(raw) > 256<<10 || json.Unmarshal([]byte(raw), &next) != nil {
			return restartHLSBinding{}, false
		}
		if (id != "" && next.ID != id) || (viewer != 0 && next.ViewerID != viewer) ||
			(client != "" && next.ClientID != client) || (item != 0 && next.Item != item) ||
			(playback != "" && next.PlaybackID != "" && playback != next.PlaybackID) {
			continue
		}
		if binding.ID != "" {
			return restartHLSBinding{}, false
		}
		binding = next
	}
	return binding, rows.Err() == nil && binding.ID != "" && binding.ViewerID > 0 && binding.ClientID != "" &&
		binding.StreamToken != "" && binding.Request.ReleaseID != "" && binding.Request.MediaGeneration != "" &&
		binding.Request.SessionID == binding.ID
}

func (s *Server) readRestartableTranscode(r *http.Request, id string) (*transcodeEntry, bool) {
	if e, ok := s.transcodes.get(id); ok {
		return e, true
	}
	if mediaID, valid := strictPlexMediaID(r); !valid || mediaID != id {
		return nil, false
	}
	b, ok := s.loadRestartHLS(r.Context(), id, 0, "", 0, "")
	if !ok {
		return nil, false
	}
	if b.ReadToken != "" && readCapFrom(r) == b.ReadToken {
		s.readCaps.restore(b.ReadToken, b.ID, b.ClientID, b.ViewerID, b.Item)
	}
	return b.entry(), true
}

func (b restartHLSBinding) entry() *transcodeEntry {
	return &transcodeEntry{
		id: b.ID, playbackID: b.PlaybackID, clientID: b.ClientID, userID: b.ViewerID,
		playID: b.PlayID, key: b.Item, streamToken: b.StreamToken, caps: b.Caps, opts: b.Options,
		offset: b.Offset, subtitle: b.Subtitle, decision: b.Request.Decision, info: b.Request.Info, started: true,
		requested: playRequest{protocol: frontend.ProtocolHLS, key: b.Item, sessionID: b.ID, sourceRelease: b.Request.ReleaseID},
	}
}

// Only authenticated, ongoing playback requests can schedule a restart.
func (s *Server) queueRestartHLS(ctx context.Context, pr *Request, item frontend.RatingKey, id string, position time.Duration, media string) bool {
	if pr == nil || pr.User == nil || (media == "" && pr.ClientID == "") {
		return false
	}
	client, playback := pr.ClientID, pr.SessionID
	if media != "" && pr.Capability {
		// The media middleware already verified the stored grant or device-bound read token.
		client, playback = "", ""
	}
	b, ok := s.loadRestartHLS(ctx, id, pr.User.ID, client, item, playback)
	if !ok || (media != "" && !pr.Capability && pr.ClientID != b.ClientID) {
		return false
	}
	req := b.Request
	file := path.Base(media)
	if media != "" && file != "index.m3u8" && !strings.HasPrefix(file, "g-"+req.MediaGeneration+"-") {
		return false
	}
	if media == "" {
		if position < b.Offset || req.Info.Duration > 0 && position >= req.Info.Duration {
			return false
		}
		req.RestartPosition = max(position, time.Millisecond)
	} else if n, ok := segmentNumber(path.Base(media)); ok && n >= 0 {
		req.RestartSegment = &n
	}

	work := &s.restartHLS
	work.mu.Lock()
	defer work.mu.Unlock()
	if work.closed {
		return false
	}
	if work.active[b.ID] {
		return true
	}
	if len(work.active) >= 32 {
		return false
	}
	if work.active == nil {
		work.active = make(map[string]bool)
	}
	work.active[b.ID] = true
	work.wg.Add(1)
	request := *pr
	go func() {
		defer work.wg.Done()
		defer func() {
			work.mu.Lock()
			delete(work.active, b.ID)
			work.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(s.ctx, playbackAdmissionTimeout)
		defer cancel()
		s.restartPlexHLS(ctx, &request, b, req, position)
	}()
	return true
}

func (s *Server) restartPlexHLS(ctx context.Context, pr *Request, b restartHLSBinding, req frontend.HLSRequest, position time.Duration) {
	unlock, err := s.lockPlaybackOwner(ctx, b.ViewerID, b.ClientID)
	if err != nil {
		return
	}
	defer unlock()
	unlockEncoder, err := s.lockEncoder(ctx, b.ID)
	if err != nil {
		return
	}
	defer unlockEncoder()
	if _, owned := s.plexHLSSession(b.ID); owned || s.playbackOwners.Stale(b.ViewerID, b.ClientID, b.Item, b.PlaybackID) {
		return
	}
	if old, exists := s.transcodes.table.Get(b.ID); exists && (old.UserID != b.ViewerID ||
		old.ClientID != b.ClientID || old.Key != 0 && old.Key != b.Item || old.StreamToken != b.StreamToken) {
		return
	}
	if _, ok := s.loadRestartHLS(ctx, b.ID, b.ViewerID, b.ClientID, b.Item, b.PlaybackID); !ok {
		return
	}
	playback := s.playback()
	if playback == nil {
		return
	}
	user := s.activeViewer(ctx, b.ViewerID)
	if user == nil {
		return
	}
	if policy, ok := s.policy().(frontend.UserPolicySource); ok {
		user = policy.UserPolicy(user)
	}
	pr.User, pr.ClientID, pr.SessionID = user, b.ClientID, b.PlaybackID
	pr = mergeSessionProfile(pr, b.entry())
	owner := decisionOwner(pr)
	owner.Generation = b.ID
	if s.decisionArms.Stopped(ctx, owner, b.Item) {
		return
	}
	title, err := s.metadataTitle(ctx, pr, b.Item)
	if err != nil || !s.pluginAwarePlayable(ctx, user, title) {
		return
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(user, pr.ClientCaps(0).Remote, s.now()) {
		return
	}
	p := replayPlay(playRequest{key: b.Item, sessionID: b.ID}, b.entry())
	p.caps.Remote = pr.ClientCaps(0).Remote
	p.caps.RestartSourceID = b.PlayID
	s.stampViewerTranscoding(user, &p.caps)
	if limit, ok := s.policy().(frontend.BitrateAccessPolicy); ok {
		if kbps := limit.BitrateLimit(user); kbps > 0 && req.Decision.BitrateKbps > kbps {
			return
		}
	}
	if s.cfg().Transcode.VideoTranscodingOff() || p.caps.NoVideoTranscode {
		req.NoVideoTranscode = true
		if req.Decision.EncodesVideo(req.Info) {
			return
		}
	}
	ps, err := s.prepareForRelease(ctx, user, b.Item, p.caps, req.ReleaseID, true)
	if err != nil || ps == nil || ps.SourceReleaseID() != req.ReleaseID || frontend.PlaybackSourceRevision(ps) != b.SourceRevision {
		return
	}
	if _, err = s.publishBrokerPlayback(ctx, pr, p, ps); err != nil {
		return
	}
	entry := b.entry()
	entry.playID, entry.caps = ps.ID, p.caps
	s.transcodes.put(entry)
	req.InputURL = playback.InputURL(ps.ID)
	req.ResumeHint = 0
	if req.RestartPosition > 0 {
		req.RestartPosition = ps.SourcePosition(position)
	}
	hs, err := s.startPlexHLS(ctx, user, ps.ID, b.ID, req)
	if err != nil || hs == nil {
		s.transcodes.remove(b.ID)
		return
	}
	// Restoring an encoder can jump to the latest playhead.
	s.notePlexStartOffset(ps.ID, -1)
	s.playbackOwners.Bind(user.ID, b.ClientID, b.Item, b.PlaybackID, ps.ID, true, s.now())
	s.readCaps.restore(b.ReadToken, b.ID, b.ClientID, b.ViewerID, b.Item)
	s.bindTranscodeStarted(entry, liveSessionDecision(hs, req.Decision), b.Offset)
	s.notePlexEncoder(b.ID, frontend.StreamHLS, entry.decision, b.Offset)
	if req.RestartPosition > 0 {
		s.reportBrokerTimeline(frontend.WithTimelineStored(ctx), pr, b.Item, position, req.Info.Duration, "playing", b.ID)
	}
	s.saveRestartHLS(ctx, entry, hs, req)
}

// A suffix or multipart range does not identify a forward playback position.
func restartRangeStart(raw string) int64 {
	spec, ok := strings.CutPrefix(strings.TrimSpace(raw), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0
	}
	start, _, ok := strings.Cut(spec, "-")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return 0
	}
	return max(n, 0)
}
