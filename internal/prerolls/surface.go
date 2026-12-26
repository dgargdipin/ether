package prerolls

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Active implements core.Prerolls: whether any pre-roll is enabled and
// ready on this node.
func (s *Service) Active(ctx context.Context) bool {
	all, err := s.loadReady(ctx)
	if err != nil {
		return false
	}
	for _, p := range all {
		if s.localReady(p) {
			return true
		}
	}
	return false
}

// Pick implements core.Prerolls: it chooses at most one pre-roll for a
// play. Nothing is recorded until Started.
func (s *Service) Pick(ctx context.Context, req core.PrerollRequest) (core.PrerollClip, bool) {
	if req.Feature == nil || req.Resume {
		return core.PrerollClip{}, false
	}
	all, err := s.loadReady(ctx)
	if err != nil {
		s.log.Debug("pre-roll list", "err", err)
		return core.PrerollClip{}, false
	}
	live := all[:0:0]
	for _, p := range all {
		if s.localReady(p) {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return core.PrerollClip{}, false
	}
	if req.At.IsZero() {
		req.At = s.now()
	}
	dec := s.evaluate(ctx, req, live, s.Selection(ctx), false)
	if dec.winner == nil {
		return core.PrerollClip{}, false
	}
	clip := s.clipOf(*dec.winner)
	if req.Viewer != nil {
		key, err := s.newAttempt(ctx, req, dec.winner.seq)
		if err != nil {
			s.log.Warn("save pre-roll selection", "err", err)
			return core.PrerollClip{}, false
		}
		clip.AttemptKey = key
	}
	return clip, true
}

func featureTitle(t *core.Title) string {
	if t == nil {
		return ""
	}
	if t.Type == core.TypeEpisode && t.ShowTitle != "" {
		return t.ShowTitle + " · S" + strconv.Itoa(t.Season) + "E" + strconv.Itoa(t.Episode) + " · " + t.Title
	}
	return t.Title
}

// clipOf describes a ready pre-roll from stored data only: the stream
// description stored with its converted file, so clients see an analyzed
// item (#1691). It never probes the file.
func (s *Service) clipOf(p Preroll) core.PrerollClip {
	return core.PrerollClip{
		Key: p.Key(), Name: p.Name, Path: s.artifact(p, ".mp4"),
		Duration: time.Duration(p.Video.DurationMs) * time.Millisecond,
		Width:    p.Video.Width, Height: p.Video.Height, BitrateKbps: p.bitrate, Size: p.sizeBytes,
		Order: p.Order, UpdatedAt: p.UpdatedAt, Info: decodeClipMedia(p.media),
	}
}

func (s *Service) localReady(p Preroll) bool {
	return p.Video.State == StateReady && fileExists(s.artifact(p, ".mp4"))
}

func (s *Service) readyBySeq(ctx context.Context, seq int64) (Preroll, bool) {
	if seq <= 0 {
		return Preroll{}, false
	}
	p, err := s.bySeq(ctx, seq)
	return p, err == nil && s.localReady(p)
}

// Clip implements core.Prerolls. A disabled pre-roll already queued for a
// play still plays; a deleted or reconverting one does not.
func (s *Service) Clip(ctx context.Context, key core.RatingKey) (core.PrerollClip, bool) {
	p, ok := s.readyBySeq(ctx, s.clipSeq(ctx, key))
	if !ok {
		return core.PrerollClip{}, false
	}
	clip := s.clipOf(p)
	if key.PrerollAttemptID() != 0 {
		clip.AttemptKey = key
	}
	return clip, true
}

// Thumb implements core.Prerolls.
func (s *Service) Thumb(ctx context.Context, key core.RatingKey) (string, bool) {
	p, ok := s.readyBySeq(ctx, s.clipSeq(ctx, key))
	if !ok {
		return "", false
	}
	if !p.thumbReady {
		return "", false
	}
	path := s.artifact(p, ".jpg")
	return path, fileExists(path)
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// SimulateInput is the simulator request.
type SimulateInput struct {
	ViewerID  int64  `json:"viewerId"`
	RatingKey string `json:"ratingKey"`
	Device    string `json:"device"`
	Away      bool   `json:"away"`
	Resume    bool   `json:"resume"`
	At        string `json:"at"`
	// Client optionally names the app, to explain unsupported apps.
	Client string `json:"client,omitempty"`
}

// Simulate explains which pre-roll a play would get, through the same
// rules as playback, without recording anything.
func (s *Service) Simulate(ctx context.Context, in SimulateInput) (Decision, error) {
	key, err := core.ParseRatingKey(strings.TrimSpace(in.RatingKey))
	if err != nil || (key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) {
		return Decision{}, invalid("ratingKey", "choose a movie or an episode")
	}
	if s.title == nil {
		return Decision{}, invalid("ratingKey", "the catalogue is unavailable")
	}
	feature, err := s.title(ctx, key)
	if err != nil || feature == nil {
		return Decision{}, invalid("ratingKey", "that title was not found")
	}
	var viewer *core.User
	if in.ViewerID > 0 {
		if s.viewer == nil {
			return Decision{}, invalid("viewerId", "viewers are unavailable")
		}
		if viewer, err = s.viewer(ctx, in.ViewerID); err != nil || viewer == nil {
			return Decision{}, invalid("viewerId", "that viewer was not found")
		}
	}
	at := s.now()
	if v := strings.TrimSpace(in.At); v != "" {
		if at, err = time.Parse(time.RFC3339, v); err != nil {
			return Decision{}, invalid("at", "use an RFC 3339 time")
		}
	}
	switch in.Device {
	case "", core.DeviceTV, core.DeviceMobile, core.DeviceDesktop, core.DeviceWeb:
	default:
		return Decision{}, invalid("device", "use tv, mobile, desktop or web")
	}
	all, err := s.loadAll(ctx)
	if err != nil {
		return Decision{}, err
	}
	return s.evaluate(ctx, core.PrerollRequest{
		Viewer: viewer, Device: in.Device, Away: in.Away, Feature: feature, Resume: in.Resume, Client: in.Client, At: at,
	}, all, s.Selection(ctx), true), nil
}

// Files returns a pre-roll's converted video and thumbnail paths ("" when
// absent) for the owner preview.
func (s *Service) Files(ctx context.Context, id string) (string, string, error) {
	p, err := s.byID(ctx, id)
	if err != nil {
		return "", "", err
	}
	if !s.localReady(p) {
		return "", "", nil
	}
	video, thumb := s.artifact(p, ".mp4"), s.artifact(p, ".jpg")
	if !p.thumbReady || !fileExists(thumb) {
		thumb = ""
	}
	return video, thumb, nil
}
