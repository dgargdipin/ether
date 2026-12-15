package onair

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

const defaultLinkCacheBytes = 2 << 30

// LinkClipInput describes a dynamic link-backed reel clip stored without media bytes.
type LinkClipInput struct {
	ID          string
	Name        string
	Source      string
	Attribution string
	DurationMS  int64
	Tags        []string
}

type linkEntry struct {
	Path        string
	Size        int64
	Duration    time.Duration
	LastAired   time.Time
	Pin         time.Time
	Title       string
	Attribution string
	channels    map[string]bool
}

type linkCacheMeta struct {
	DurationMS    int64  `json:"durationMs"`
	LastAiredUnix int64  `json:"lastAiredUnix"`
	Title         string `json:"title,omitempty"`
	Attribution   string `json:"attribution,omitempty"`
}

type reelClipMeta struct {
	Source        string
	Link          bool
	LoudnessMatch bool
	TrimSilence   bool
}

func linkAssetDigest(source string) string {
	sum := sha256.Sum256([]byte("link:" + source))
	return hex.EncodeToString(sum[:])
}

func linkCacheKey(source string, w, h int, loudness, trim bool) string {
	raw := fmt.Sprintf("linkclip:v1\x00%s\x00%dx%d:%t:%t", source, w, h, loudness, trim)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *Service) now() time.Time {
	if s.o.Now != nil {
		return s.o.Now()
	}
	return time.Now()
}

func (s *Service) linkDir() string {
	return filepath.Join(s.o.Dir, "links")
}

func (s *Service) linkKeyForMeta(m reelClipMeta) string {
	w, h := s.workingSize()
	return linkCacheKey(m.Source, w, h, m.LoudnessMatch, m.TrimSilence)
}

func (s *Service) notifyReelsChanged(ctx context.Context) {
	if s.o.ReelsChanged != nil {
		s.o.ReelsChanged(ctx)
	}
}

func clipMeta(r Reel, c ReelClip) reelClipMeta {
	return reelClipMeta{Source: c.Source, Link: c.Link, LoudnessMatch: r.LoudnessMatch, TrimSilence: r.TrimSilence}
}

func (s *Service) syncReelClipIndex(r Reel) {
	index := make(map[string]reelClipMeta, len(r.Clips))
	for _, c := range r.Clips {
		index[c.ID] = clipMeta(r, c)
	}
	s.mu.Lock()
	s.reelClipIndex[r.ID] = index
	s.mu.Unlock()
}

func (s *Service) dropReelClipIndex(reelID string) {
	s.mu.Lock()
	delete(s.reelClipIndex, reelID)
	s.mu.Unlock()
}

func (s *Service) lookupReelClipMeta(reelID, clipID string) (reelClipMeta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.reelClipIndex[reelID][clipID]
	return m, ok
}

func (s *Service) indexReelClip(r Reel, c ReelClip) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reelClipIndex[r.ID] == nil {
		s.reelClipIndex[r.ID] = map[string]reelClipMeta{}
	}
	s.reelClipIndex[r.ID][c.ID] = clipMeta(r, c)
}

// AddLinkClip stores a link-backed clip on reelID without downloading media.
func (s *Service) AddLinkClip(ctx context.Context, reelID string, in LinkClipInput) (ReelClip, error) {
	if err := s.o.OperatorPolicy.Require(operatorpolicy.VideoEncode); err != nil {
		return ReelClip{}, err
	}
	raw := strings.TrimSpace(in.Source)
	u, err := url.Parse(raw)
	if len(raw) == 0 || len(raw) > 8192 || err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ReelClip{}, fmt.Errorf("invalid HTTP media link")
	}
	name := strings.TrimSpace(in.Name)
	if len(name) > 255 {
		return ReelClip{}, fmt.Errorf("name maximum 255 characters")
	}
	autoName := false
	if name == "" {
		name = defaultImportName(u)
		autoName = true
	}
	if in.DurationMS < 0 || in.DurationMS > int64((3*time.Minute)/time.Millisecond) {
		return ReelClip{}, fmt.Errorf("reel clip maximum 3 minutes")
	}
	var tags []string
	for _, tag := range in.Tags {
		if t := strings.TrimSpace(tag); t != "" {
			tags = append(tags, t)
		}
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = newID()
	}
	srcDigest := linkAssetDigest(raw)
	c := ReelClip{
		Source:       raw,
		Attribution:  strings.TrimSpace(in.Attribution),
		ID:           id,
		Name:         name,
		DurationMS:   in.DurationMS,
		DurationHint: &in.DurationMS,
		SourceDigest: srcDigest,
		Status:       "ready",
		Preview:      "/ether/api/onair/reels/" + reelID + "/clips/" + id + "/preview",
		Link:         true,
		Tags:         tags,
		AutoName:     autoName,
	}
	data, err := json.Marshal(c)
	if err != nil {
		return ReelClip{}, err
	}

	s.clipMu.Lock()
	r, err := s.reelSettings(ctx, reelID)
	if err != nil {
		s.clipMu.Unlock()
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotFound
		}
		return ReelClip{}, err
	}
	s.assetMu.Lock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.assetMu.Unlock()
		s.clipMu.Unlock()
		return ReelClip{}, err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT INTO onair_assets(digest,kind,name,mime,size,license,content,created_at,source,attribution,duration_ms,stored) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(digest) DO NOTHING",
		srcDigest, "reel", name, "text/uri-list", int64(0), strings.Join(tags, ","), []byte{}, s.now().Unix(), raw, c.Attribution, c.DurationMS, "link",
	)
	if err == nil {
		_, err = tx.ExecContext(ctx,
			"INSERT INTO onair_reel_clips(id,reel_id,name,duration_ms,source_digest,status,created_at,data) VALUES(?,?,?,?,?,'ready',?,?)",
			c.ID, reelID, c.Name, c.DurationMS, srcDigest, s.now().UnixNano(), string(data),
		)
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	s.assetMu.Unlock()
	if err != nil {
		s.clipMu.Unlock()
		return ReelClip{}, err
	}
	s.indexReelClip(r, c)
	s.clipMu.Unlock()
	_, _, c.Cached = s.PeekCachedReelClip(reelID, c.ID)
	s.notifyReelsChanged(ctx)
	return c, nil
}

// PeekCachedReelClip checks the in-memory link cache without touching LastAired,
// the database, disk, or network.
func (s *Service) PeekCachedReelClip(reelID, clipID string) (string, time.Duration, bool) {
	if s == nil || reelID == "" || clipID == "" {
		return "", 0, false
	}
	w, h := s.workingSize()
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.reelClipIndex[reelID][clipID]
	if !ok || !m.Link || m.Source == "" {
		return "", 0, false
	}
	key := linkCacheKey(m.Source, w, h, m.LoudnessMatch, m.TrimSilence)
	ent, ok := s.linkCache[key]
	if !ok {
		return "", 0, false
	}
	return ent.Path, ent.Duration, true
}

// CachedReelClip checks the file at open time and records use of linked media.
// Schedule lookups use ReelClipPath and PeekCachedReelClip to stay in memory.
func (s *Service) CachedReelClip(reelID, clipID string) (string, bool) {
	meta, ok := s.lookupReelClipMeta(reelID, clipID)
	if !ok {
		return "", false
	}
	if !meta.Link {
		path, ready := s.ReelClipPath(s.ctx, reelID, clipID)
		if !ready {
			return "", false
		}
		if _, err := nonemptyClipFile(path); err != nil {
			_, _ = s.requestLocalClip(s.ctx, clipRef{reelID, clipID}, false)
			return "", false
		}
		return path, true
	}
	s.clipMu.Lock()
	defer s.clipMu.Unlock()
	key := s.linkKeyForMeta(meta)
	ent, ok := s.checkedLinkCache(key)
	if !ok {
		return "", false
	}
	s.mu.Lock()
	if current, exists := s.linkCache[key]; exists {
		current.LastAired = s.now()
		s.linkCache[key] = current
	}
	s.mu.Unlock()
	return ent.Path, true
}

// checkedLinkCache is called with clipMu held so a stale stat cannot drop a
// replacement published while the file was checked.
func (s *Service) checkedLinkCache(key string) (linkEntry, bool) {
	s.mu.Lock()
	ent, ok := s.linkCache[key]
	s.mu.Unlock()
	if !ok {
		return linkEntry{}, false
	}
	if _, err := nonemptyClipFile(ent.Path); err != nil {
		s.mu.Lock()
		delete(s.linkCache, key)
		s.mu.Unlock()
		return linkEntry{}, false
	}
	return ent, true
}

// ResolveReelClip triggers an on-demand background resolution for console preview.
func (s *Service) ResolveReelClip(ctx context.Context, reelID, clipID string) (ReelClip, error) {
	c, err := s.reelClip(ctx, reelID, clipID)
	if err == ErrNotFound {
		return s.importedReelClip(ctx, reelID, clipID)
	}
	if err != nil {
		return c, err
	}
	if !c.Link {
		return s.requestLocalClip(ctx, clipRef{reelID, clipID}, true)
	}
	return s.resolveLinkClip(ctx, reelID, c.ID)
}

type clipRef struct {
	reel string
	clip string
}

type linkDemand struct {
	manual   bool
	channels map[string]time.Time
}

// linkJob owns all demand and progress for one source and normalization plan.
// Progress is transient. Only terminal results are written to the clip rows.
type linkJob struct {
	key, source string
	plan        normalizationPlan
	demand      map[clipRef]linkDemand
	status      string
	progress    float64
	cancel      context.CancelFunc
	abandoned   bool
}

func (s *Service) applyLinkState(r Reel, c *ReelClip) {
	key := s.linkKeyForMeta(clipMeta(r, *c))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyLinkStateLocked(key, clipRef{r.ID, c.ID}, c)
}

func (s *Service) applyLinkStateLocked(key string, ref clipRef, c *ReelClip) {
	ent, cached := s.linkCache[key]
	c.Cached = cached
	if cached {
		c.playablePath = ent.Path
		c.Status, c.Error, c.Progress = "ready", "", 100
		if c.DurationHint == nil || *c.DurationHint == 0 {
			c.DurationMS = ent.Duration.Milliseconds()
		}
		return
	}
	if job := s.linkJobs[key]; job != nil && job.status != "" {
		if _, waiting := job.demand[ref]; waiting {
			c.Status, c.Error, c.Progress = job.status, "", job.progress
			return
		}
	}
	// Rows written before progress became transient may still contain it.
	if c.Status == "downloading" || c.Status == "converting" || c.Status == "queued" {
		c.Status, c.Error, c.Progress = "ready", "", 0
	}
}

func (s *Service) resolveLinkClip(ctx context.Context, reelID, clipID string) (ReelClip, error) {
	s.clipMu.Lock()
	defer s.clipMu.Unlock()
	c, err := s.reelClip(ctx, reelID, clipID)
	if err != nil {
		return c, err
	}
	ref := clipRef{reelID, clipID}
	meta, ok := s.lookupReelClipMeta(ref.reel, ref.clip)
	if !ok || !meta.Link {
		return ReelClip{}, ErrNotFound
	}
	plan := s.clipPlan(meta.LoudnessMatch, meta.TrimSilence)
	key := plan.key(meta.Source)
	if ent, ok := s.checkedLinkCache(key); ok {
		s.mu.Lock()
		ent.LastAired = s.now()
		s.linkCache[key] = ent
		s.mu.Unlock()
		if applyLinkResult(&c, ent, "") {
			if err := s.setClip(ctx, reelID, c); err != nil {
				return c, err
			}
		}
		s.mu.Lock()
		s.applyLinkStateLocked(key, ref, &c)
		s.mu.Unlock()
		return c, nil
	}
	if err := s.o.OperatorPolicy.Require(operatorpolicy.VideoEncode); err != nil {
		return ReelClip{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failed, "link-"+key)
	if !s.wantLinkLocked(key, meta.Source, plan, ref, true, "", time.Time{}) {
		return ReelClip{}, fmt.Errorf("import queue full")
	}
	s.applyLinkStateLocked(key, ref, &c)
	return c, nil
}

func (s *Service) ensureReelClip(r core.ClipRequest) {
	s.clipMu.Lock()
	defer s.clipMu.Unlock()
	meta, ok := s.lookupReelClipMeta(r.ReelID, r.ReelClipID)
	if !ok || !meta.Link || meta.Source == "" {
		return
	}
	plan := s.clipPlan(meta.LoudnessMatch, meta.TrimSilence)
	key := plan.key(meta.Source)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ent, ok := s.linkCache[key]; ok {
		ent.Pin = now.Add(3 * time.Hour)
		if ent.channels == nil {
			ent.channels = map[string]bool{}
		}
		ent.channels[r.ChannelID] = true
		s.linkCache[key] = ent
		return
	}
	if !s.o.OperatorPolicy.Allows(operatorpolicy.VideoEncode) || now.Before(s.failed["link-"+key].retry) {
		return
	}
	s.wantLinkLocked(key, meta.Source, plan, clipRef{r.ReelID, r.ReelClipID}, false, r.ChannelID, r.Boundary)
}

func (s *Service) wantLinkLocked(key, source string, plan normalizationPlan, ref clipRef, manual bool, channel string, boundary time.Time) bool {
	job := s.linkJobs[key]
	if job == nil {
		job = &linkJob{key: key, source: source, plan: plan, demand: map[clipRef]linkDemand{}}
		if !s.queueLinkLocked(job) {
			return false
		}
	}
	demand := job.demand[ref]
	if manual {
		demand.manual = true
		if job.status == "" {
			job.status = "downloading"
		}
	} else {
		if demand.channels == nil {
			demand.channels = map[string]time.Time{}
		}
		if old, exists := demand.channels[channel]; !exists || boundary.IsZero() || (!old.IsZero() && boundary.After(old)) {
			demand.channels[channel] = boundary
		}
	}
	job.demand[ref] = demand
	return true
}

func (s *Service) queueLinkLocked(job *linkJob) bool {
	if s.ctx.Err() != nil || (s.o.Enabled != nil && !s.o.Enabled()) {
		return false
	}
	select {
	case s.importJobs <- renderJob{Hash: "link-" + job.key, link: job, download: true}:
		s.linkJobs[job.key] = job
		return true
	default:
		return false
	}
}

func (s *Service) cancelChannelLinksLocked(channelID string) {
	for key, ent := range s.linkCache {
		delete(ent.channels, channelID)
		if len(ent.channels) == 0 {
			ent.Pin = time.Time{}
			s.linkCache[key] = ent
		}
	}
	for _, job := range s.linkJobs {
		for ref, demand := range job.demand {
			delete(demand.channels, channelID)
			if !demand.manual && len(demand.channels) == 0 {
				delete(job.demand, ref)
			}
		}
		job.cancelIfAbandoned()
	}
}

func (s *Service) cancelLinkClip(reelID string, c ReelClip) {
	ref := clipRef{reelID, c.ID}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, job := range s.linkJobs {
		delete(job.demand, ref)
		job.cancelIfAbandoned()
	}
}

// Called with mu held so a consumer joining after cancellation is visible
// to finishLinkJob when it decides whether to retry.
func (j *linkJob) cancelIfAbandoned() {
	if len(j.demand) == 0 && j.cancel != nil {
		j.abandoned = true
		j.cancel()
	}
}

func (s *Service) runLinkJob(job *linkJob) {
	s.mu.Lock()
	now := s.now()
	for ref, demand := range job.demand {
		for channel, boundary := range demand.channels {
			if !boundary.IsZero() && !boundary.After(now) {
				delete(demand.channels, channel)
			}
		}
		if !demand.manual && len(demand.channels) == 0 {
			delete(job.demand, ref)
		}
	}
	if len(job.demand) == 0 {
		delete(s.linkJobs, job.key)
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Minute)
	job.cancel = cancel
	job.status = "downloading"
	s.mu.Unlock()
	defer cancel()

	ent, problem, err := s.renderLink(ctx, job)
	s.finishLinkJob(job, ent, problem, err)
}

func (s *Service) linkProgress(job *linkJob, status string, progress float64) {
	s.mu.Lock()
	job.status, job.progress = status, progress
	s.mu.Unlock()
}

func (s *Service) renderLink(ctx context.Context, job *linkJob) (linkEntry, string, error) {
	if err := s.o.OperatorPolicy.Require(operatorpolicy.VideoEncode); err != nil {
		return linkEntry{}, err.Error(), err
	}
	dl, err := s.downloadLinkMedia(ctx, job.source, func(pct float64) {
		s.linkProgress(job, "downloading", min(49, pct*0.5))
	})
	if err != nil {
		return linkEntry{}, err.Error(), err
	}
	defer dl.cleanup()

	if err := os.MkdirAll(s.linkDir(), 0o750); err != nil {
		return linkEntry{}, clipConversionProblem(err), err
	}
	s.linkProgress(job, "converting", 50)
	if s.o.Acquire != nil {
		convCtx, release, err := s.o.Acquire(ctx)
		if err != nil {
			return linkEntry{}, clipConversionProblem(err), err
		}
		defer release()
		ctx = convCtx
	}
	out := filepath.Join(s.linkDir(), job.key+".mp4")
	dur, err := s.normalizeClipFile(ctx, job.plan, "", dl.path, out, func(pct float64) {
		s.linkProgress(job, "converting", 50+min(49, pct*0.5))
	})
	if err != nil {
		return linkEntry{}, clipConversionProblem(err), err
	}
	st, err := nonemptyClipFile(out)
	if err != nil {
		_ = os.Remove(out)
		return linkEntry{}, clipConversionProblem(err), err
	}
	return linkEntry{Path: out, Size: st.Size(), Duration: dur, LastAired: s.now(), Title: dl.title, Attribution: dl.attribution}, "", nil
}

func (s *Service) finishLinkJob(job *linkJob, ent linkEntry, problem string, err error) {
	s.clipMu.Lock()
	s.mu.Lock()
	if len(job.demand) == 0 || s.ctx.Err() != nil {
		if ent.Path != "" {
			_ = os.Remove(ent.Path)
		}
		delete(s.linkJobs, job.key)
		s.mu.Unlock()
		s.clipMu.Unlock()
		return
	}
	if job.abandoned && errors.Is(err, context.Canceled) {
		// A new request may have joined while an abandoned attempt stopped.
		job.cancel, job.progress, job.abandoned = nil, 0, false
		if s.queueLinkLocked(job) {
			s.mu.Unlock()
			s.clipMu.Unlock()
			return
		}
	}
	refs := make([]clipRef, 0, len(job.demand))
	for ref := range job.demand {
		refs = append(refs, ref)
	}
	s.mu.Unlock()

	for _, ref := range refs {
		meta, ok := s.lookupReelClipMeta(ref.reel, ref.clip)
		if !ok || !meta.Link || s.linkKeyForMeta(meta) != job.key {
			continue
		}
		c, readErr := s.reelClip(s.ctx, ref.reel, ref.clip)
		if readErr != nil || !c.Link || c.Source != job.source {
			continue
		}
		if !applyLinkResult(&c, ent, problem) {
			continue
		}
		if writeErr := s.setClip(s.ctx, ref.reel, c); writeErr != nil && !errors.Is(writeErr, ErrNotFound) {
			s.o.Logger.Warn("could not save reel clip result", "clip", ref.clip, "error", writeErr)
		}
	}

	if err == nil {
		b, _ := json.Marshal(linkCacheMeta{DurationMS: ent.Duration.Milliseconds(), LastAiredUnix: ent.LastAired.Unix(), Title: ent.Title, Attribution: ent.Attribution})
		_ = os.WriteFile(filepath.Join(s.linkDir(), job.key+".json"), b, 0o640)
	} else {
		// Finish logging before removing the active job and exposing the clip error.
		s.linkFailLog.Fail(err, "source", job.source)
	}
	s.mu.Lock()
	delete(s.linkJobs, job.key)
	hash := "link-" + job.key
	if err == nil {
		delete(s.failed, hash)
		ent.channels = map[string]bool{}
		for _, demand := range job.demand {
			for channel := range demand.channels {
				ent.channels[channel] = true
			}
		}
		if len(ent.channels) > 0 {
			ent.Pin = ent.LastAired.Add(3 * time.Hour)
		}
		s.linkCache[job.key] = ent
		s.evictLinksLocked(job.key)
	} else {
		if s.failed == nil {
			s.failed = map[string]failure{}
		}
		f := s.failed[hash]
		f.delay = min(max(2*f.delay, 5*time.Second), 5*time.Minute)
		f.retry = s.now().Add(f.delay)
		s.failed[hash] = f
	}
	s.mu.Unlock()
	s.clipMu.Unlock()
	if err == nil {
		s.linkFailLog.OK()
		s.notifyReelsChanged(s.ctx)
	}
}

func applyLinkResult(c *ReelClip, ent linkEntry, problem string) bool {
	if problem != "" {
		c.Status, c.Error, c.Progress = "error", problem, 0
		return true
	}
	changed := c.Status != "ready" || c.Progress != 100 || c.Error != ""
	c.Status, c.Error, c.Progress = "ready", "", 100
	if c.AutoName && ent.Title != "" {
		c.Name, c.AutoName = ent.Title, false
		changed = true
	}
	if c.Attribution == "" && ent.Attribution != "" {
		c.Attribution = ent.Attribution
		changed = true
	}
	return changed
}

// Older versions also wrote measured durations to the clip row. The source
// asset still holds the original hint for the first clip using that URL.
func (s *Service) upgradeLinkDuration(reelID, clipID string) {
	c, err := s.reelClip(s.ctx, reelID, clipID)
	if err != nil || c.DurationHint != nil {
		return
	}
	var sourceHint int64
	err = s.db.QueryRowContext(s.ctx, "SELECT duration_ms FROM onair_assets WHERE digest=?", c.SourceDigest).Scan(&sourceHint)
	if err != nil {
		return
	}
	hint := c.DurationMS
	if c.Progress == 100 && sourceHint == 0 {
		hint = 0
	}
	c.DurationHint = &hint
	c.DurationMS = hint
	if err := s.setClip(s.ctx, reelID, c); err != nil {
		s.o.Logger.Warn("could not save reel clip duration hint", "clip", clipID, "error", err)
	}
}

func (s *Service) loadLinkCache() {
	dir := s.linkDir()
	es, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, v := range es {
		if !strings.HasSuffix(v.Name(), ".mp4") {
			continue
		}
		key := strings.TrimSuffix(v.Name(), ".mp4")
		if len(key) != 64 {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, key+".json"))
		var meta linkCacheMeta
		if err != nil || json.Unmarshal(b, &meta) != nil || meta.DurationMS <= 0 {
			continue
		}
		st, err := v.Info()
		if err != nil || st.Size() <= 0 {
			continue
		}
		lastAired := st.ModTime()
		if meta.LastAiredUnix > 0 {
			lastAired = time.Unix(meta.LastAiredUnix, 0)
		}
		s.mu.Lock()
		s.linkCache[key] = linkEntry{
			Path:        filepath.Join(dir, v.Name()),
			Size:        st.Size(),
			Duration:    time.Duration(meta.DurationMS) * time.Millisecond,
			LastAired:   lastAired,
			Title:       meta.Title,
			Attribution: meta.Attribution,
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.evictLinksLocked("")
	s.mu.Unlock()
}

func (s *Service) evictLinksLocked(keepKey string) {
	now := s.now()
	var total int64
	var unpinned []string
	var pinned []string
	for k, ent := range s.linkCache {
		if !ent.Pin.IsZero() && ent.Pin.Before(now) {
			ent.Pin = time.Time{}
			s.linkCache[k] = ent
		}
		total += ent.Size
		if k == keepKey {
			continue
		}
		if ent.Pin.IsZero() {
			unpinned = append(unpinned, k)
		} else {
			pinned = append(pinned, k)
		}
	}
	if total <= s.o.LinkCacheBytes {
		return
	}
	byOldest := func(keys []string) {
		sort.Slice(keys, func(i, j int) bool {
			return s.linkCache[keys[i]].LastAired.Before(s.linkCache[keys[j]].LastAired)
		})
	}
	drop := func(keys []string) {
		byOldest(keys)
		for _, k := range keys {
			if total <= s.o.LinkCacheBytes {
				return
			}
			ent := s.linkCache[k]
			if err := os.Remove(ent.Path); err == nil || errors.Is(err, os.ErrNotExist) {
				_ = os.Remove(filepath.Join(s.linkDir(), k+".json"))
				delete(s.linkCache, k)
				total -= ent.Size
			}
		}
	}
	drop(unpinned)
	if total > s.o.LinkCacheBytes {
		drop(pinned)
	}
}
