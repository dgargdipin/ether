package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// Ranking bridges the resolver to installed hosted hot-path plugins.
type RankingManager interface {
	HotReady(string) (plugins.HotRuntime, bool)
	RecordRanking(context.Context, string, plugins.RankingReport)
}
type Ranking struct {
	Manager  RankingManager
	Registry *extend.Registry
}

func (a Ranking) NewResolve(ctx context.Context, caps core.ClientCaps) resolver.RankingSession {
	return &rankingSession{ctx: ctx, manager: a.Manager, registry: a.Registry, caps: caps, presence: map[string]rankingPresence{}, runtimes: map[string]*rankingRuntime{}, matches: map[string]bool{}, reports: map[string]*plugins.RankingReport{}}
}

type rankingRuntime struct {
	hot           plugins.HotRuntime
	conditionTime time.Duration
	// stopped is set once the plugin left a Keep resolve without its
	// answer. The resolve cannot settle after that, so it is not asked
	// again in this resolve.
	stopped bool
}

// rankingPresence is how a resolve finds a ranking plugin. For Keep a
// plugin that cannot run for this resolve and will not later (absent,
// shadow, no such hook) is not applicable; one still loading is a gap that
// closes; a tunnel plugin is never run (Keep opens no tunnels).
type rankingPresence uint8

const (
	rankingReady rankingPresence = iota
	rankingAbsent
	rankingLoading
	rankingTunnel
)

// rankingModes is the optional part of a RankingManager that tells why a
// runtime is not offered.
type rankingModes interface {
	HotShadow(string) bool
	HotTunnel(context.Context, string) (bool, error)
}

var _ rankingModes = (*plugins.Manager)(nil)

// stop leaves the plugin out of the rest of a Keep resolve. Play keeps
// asking: each answer still orders what it plays.
func (s *rankingSession) stop(rt *rankingRuntime) {
	core.NoteKeepEvidenceGap(s.ctx)
	if core.KeepWork(s.ctx) {
		rt.stopped = true
	}
}

type rankingSession struct {
	ctx      context.Context
	manager  RankingManager
	registry *extend.Registry
	caps     core.ClientCaps
	presence map[string]rankingPresence
	runtimes map[string]*rankingRuntime
	matches  map[string]bool
	reports  map[string]*plugins.RankingReport
}

func (s *rankingSession) report(id string) *plugins.RankingReport {
	r := s.reports[id]
	if r == nil {
		r = &plugins.RankingReport{}
		s.reports[id] = r
	}
	return r
}

// Close hands each plugin's outcome to its health: a ranking step left out
// for running past its budget is shown to the owner, not dropped silently.
func (s *rankingSession) Close() {
	if core.KeepWork(s.ctx) {
		return
	}
	for id, r := range s.reports {
		s.manager.RecordRanking(context.WithoutCancel(s.ctx), id, *r)
	}
	clear(s.reports)
}
func splitHotID(id string) (string, string, bool) {
	s, ok := strings.CutPrefix(id, "plugin:")
	if !ok {
		return "", "", false
	}
	p, k, ok := strings.Cut(s, "/")
	return p, k, ok && p != "" && k != "" && !strings.Contains(k, "/")
}
func (s *rankingSession) runtime(id string) (*rankingRuntime, rankingPresence) {
	if p, ok := s.presence[id]; ok {
		return s.runtimes[id], p
	}
	rt, p := s.load(id)
	s.runtimes[id], s.presence[id] = rt, p
	return rt, p
}

func (s *rankingSession) load(id string) (*rankingRuntime, rankingPresence) {
	if s.manager == nil {
		return nil, rankingAbsent
	}
	// Only Keep tells apart why a runtime is not offered. Playback ranks
	// without it whatever the reason, so it skips the lookups.
	modes, _ := s.manager.(rankingModes)
	if !core.KeepWork(s.ctx) {
		modes = nil
	}
	if modes != nil && modes.HotShadow(id) {
		return nil, rankingAbsent // never offered, so never run
	}
	if modes != nil {
		switch tunnel, err := modes.HotTunnel(s.ctx, id); {
		case err != nil:
			return nil, rankingLoading // unknown for now; a later pass asks again
		case tunnel:
			return nil, rankingTunnel
		}
	}
	hot, ok := s.manager.HotReady(id)
	if !ok {
		return nil, rankingLoading
	}
	return &rankingRuntime{hot: hot}, rankingReady
}
func (s *rankingSession) declared(kind extend.Kind, step, owner string) bool {
	if s.registry == nil {
		return false
	}
	d, ok := s.registry.Get(kind, step)
	return ok && d.Owner == owner
}
func (s *rankingSession) Rank(step string, config json.RawMessage, releases []core.Release, verified []bool) []int64 {
	// A step that is not declared, not validly configured or has no
	// ranking hook never runs: every resolve ranks without it.
	id, _, ok := splitHotID(step)
	if !ok || !s.declared(extend.KindRankingStep, step, id) {
		return nil
	}
	desc, _ := s.registry.Get(extend.KindRankingStep, step)
	if err := resolver.ValidateStepConfig(desc.Meta, config); err != nil {
		return nil
	}
	if len(config) == 0 {
		config = json.RawMessage(`{}`)
	}
	rt, presence := s.runtime(id)
	switch {
	case presence == rankingTunnel:
		core.NoteKeepPolicy(s.ctx, core.KeepCoverageTunnelRanking)
		return nil
	case presence == rankingLoading:
		core.NoteKeepEvidenceGap(s.ctx)
		return nil
	case rt == nil || !rt.hot.HasRankKey():
		return nil
	case rt.stopped:
		core.NoteKeepEvidenceGap(s.ctx)
		return nil
	}
	facts := make([]plugins.CandidateFacts, len(releases))
	for i, r := range releases {
		v := i < len(verified) && verified[i]
		facts[i] = candidateFacts(r, s.caps, v)
	}
	keys, out, err := rt.hot.RankBatch(s.ctx, facts, config)
	slow := out.Slow
	if (err != nil || (out.Status != "" && out.Status != "ok")) && slow == 0 {
		slow = len(releases)
	}
	r := s.report(id)
	r.Slow += slow
	if err != nil || (out.Status != "" && out.Status != "ok") || out.Slow > 0 || len(keys) != len(releases) {
		// A partial ranking would order releases by whichever candidates
		// the plugin reached, so the whole step is left out. Running out of
		// time is the owner's to see; what finished is memoized, so the
		// next resolve of these releases usually completes.
		if slow > 0 && (err == nil || out.Timeout()) {
			r.Skipped++
		}
		s.stop(rt)
		return nil
	}
	r.Ranked++
	return keys
}
func (s *rankingSession) Match(rel core.Release, cond core.ReleaseCondition, verified bool) (bool, bool) {
	// An undeclared field is unknown and a plugin without a condition hook
	// does not match, for every resolve alike.
	id, key, ok := splitHotID(cond.Field)
	if !ok || !s.declared(extend.KindRuleField, cond.Field, id) {
		return false, false
	}
	rt, presence := s.runtime(id)
	switch {
	case presence == rankingTunnel:
		// Unknown fails safe: rules that require or reject on it both
		// refuse the release, so Keep never admits one that the condition
		// could exclude for playback.
		core.NoteKeepPolicy(s.ctx, core.KeepCoverageTunnelCondition)
		return false, false
	case presence == rankingLoading:
		core.NoteKeepEvidenceGap(s.ctx)
		return false, true
	case rt == nil || !rt.hot.HasCondMatch():
		return false, true
	case rt.stopped:
		core.NoteKeepEvidenceGap(s.ctx)
		return false, true
	}
	value, _ := json.Marshal(cond.Value)
	if cond.Operator == "range" {
		value, _ = json.Marshal(map[string]float64{"min": cond.Min, "max": cond.Max})
	}
	memo := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", id, key, rel.ID, cond.Operator, value)
	if v, ok := s.matches[memo]; ok {
		return v, true
	}
	remain := rt.hot.Budgets().PerBatch - rt.conditionTime
	if remain <= 0 {
		s.report(id).Slow++
		s.stop(rt)
		return false, true
	}
	ctx, cancel := context.WithTimeout(s.ctx, remain)
	start := time.Now()
	matched, out, err := rt.hot.CondMatch(ctx, candidateFacts(rel, s.caps, verified), cond.Operator, value)
	cancel()
	rt.conditionTime += time.Since(start)
	if err != nil || (out.Status != "" && out.Status != "ok") || out.Slow > 0 {
		s.report(id).Slow += max(1, out.Slow)
		s.stop(rt)
		return false, true
	}
	s.matches[memo] = matched
	return matched, true
}
func candidateFacts(r core.Release, caps core.ClientCaps, verified bool) plugins.CandidateFacts {
	info := r.Info
	protocol := "usenet"
	if r.Protocol == core.ProtocolTorrent {
		protocol = "torrent"
	} else if r.Protocol == core.ProtocolHTTP {
		protocol = "direct"
	}
	source := "other"
	switch info.Source {
	case core.SourceRemux:
		source = "remux"
	case core.SourceBluRay:
		source = "disc"
	case core.SourceWEBDL, core.SourceWEBRip:
		source = "web"
	}
	res := ""
	if info.Height > 0 {
		res = fmt.Sprintf("%dp", info.Height)
	}
	var hdr, audio, clientHDR []string
	if info.DolbyVision {
		hdr = append(hdr, "dolby_vision")
	}
	if info.HDR10 {
		hdr = append(hdr, "hdr10")
	}
	if info.AudioCodec != "" {
		audio = append(audio, info.AudioCodec)
	}
	if info.Atmos {
		audio = append(audio, "atmos")
	}
	if caps.DolbyVision {
		clientHDR = append(clientHDR, "dolby_vision")
	}
	if caps.HDR10 {
		clientHDR = append(clientHDR, "hdr10")
	}
	return plugins.CandidateFacts{ReleaseID: r.ID, Name: r.Name, Size: r.Size, Protocol: protocol, SourceClass: source, Indexer: r.Indexer, Resolution: res, HDR: hdr, VideoCodec: info.VideoCodec, AudioCodecs: audio, AudioChannels: info.Channels, Languages: info.Languages, Subtitles: info.SubtitleLanguages, ReleaseType: string(info.Source), Group: info.Group, Cached: len(r.DebridCached) > 0, Verified: verified, ClientCaps: plugins.ClientCaps{MaxHeight: caps.MaxHeight, HDR: clientHDR, Codecs: caps.VideoCodecs}}
}
