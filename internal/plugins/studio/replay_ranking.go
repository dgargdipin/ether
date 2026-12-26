package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// RankingReplayReport summarizes the before/after impact of a plugin ranking
// step or rule condition across recorded resolver_history traces.
type RankingReplayReport struct {
	Mode         string `json:"mode"` // "ranking_step" or "rule_condition"
	StepKey      string `json:"stepKey,omitempty"`
	ConditionKey string `json:"conditionKey,omitempty"`
	// PreferScore is the score a replayed Prefer rule condition gives a
	// matching release (rule_condition mode).
	PreferScore         int                `json:"preferScore,omitempty"`
	TracesLoaded        int                `json:"tracesLoaded"`
	TracesEvaluated     int                `json:"tracesEvaluated"`
	CandidatesEvaluated int                `json:"candidatesEvaluated"`
	ChangedCount        int                `json:"changedCount"`
	UnchangedCount      int                `json:"unchangedCount"`
	Changed             []ChangedPick      `json:"changed"`
	Timings             RankingTimings     `json:"timings"`
	Budget              RankingBudgetStats `json:"budget"`
}

// ChangedPick records one title whose winning release changed when the plugin
// step or condition was active.
type ChangedPick struct {
	HistoryID         int64  `json:"historyId"`
	TitleKey          string `json:"titleKey"`
	TitleName         string `json:"titleName"`
	Profile           string `json:"profile,omitempty"`
	BeforeReleaseID   string `json:"beforeReleaseId"`
	BeforeReleaseName string `json:"beforeReleaseName"`
	AfterReleaseID    string `json:"afterReleaseId"`
	AfterReleaseName  string `json:"afterReleaseName"`
	BeforePluginKey   int64  `json:"beforePluginKey"`
	AfterPluginKey    int64  `json:"afterPluginKey"`
}

// RankingTimings reports wall-clock and hot-path execution times.
type RankingTimings struct {
	TotalMS        int64 `json:"totalMs"`
	PluginUS       int64 `json:"pluginUs"`
	AvgBatchUS     int64 `json:"avgBatchUs"`
	MaxBatchUS     int64 `json:"maxBatchUs"`
	AvgCandidateUS int64 `json:"avgCandidateUs"`
}

// RankingBudgetStats reports hot-path governance units, slow candidates, and
// memo hits across the replay run.
type RankingBudgetStats struct {
	TotalUnits          int64   `json:"totalUnits"`
	MaxBatchUnits       int64   `json:"maxBatchUnits"`
	SlowCandidates      int     `json:"slowCandidates"`
	MemoHits            int     `json:"memoHits"`
	Timeouts            int     `json:"timeouts"`
	Traps               int     `json:"traps"`
	PerCandidateLimitMS float64 `json:"perCandidateLimitMs"`
	BatchLimitMS        float64 `json:"batchLimitMs"`
}

type historyRow struct {
	id          int64
	resolvedAt  int64
	ratingKey   int64
	titleName   string
	profileName string
	releaseID   string
	releaseName string
	pinned      bool
	trace       resolver.Trace
}

func (r *Runner) replayRanking(ctx context.Context, target *resolvedTarget, params ReplayParams) (*RankingReplayReport, error) {
	start := time.Now()
	if target.wasmPlug == nil {
		return nil, errors.New("ranking replay requires a hosted plugin runtime")
	}

	isCondition := params.ConditionKey != "" || (!target.wasmPlug.HasRankKey() && target.wasmPlug.HasCondMatch())
	if isCondition {
		if !target.wasmPlug.HasCondMatch() {
			return nil, errors.New("plugin does not export cond_match")
		}
	} else {
		if !target.wasmPlug.HasRankKey() {
			return nil, errors.New("plugin does not export rank_key")
		}
	}

	limit := params.Limit
	if limit <= 0 {
		limit = DefaultRankingTraces
	}
	if limit > MaxRankingTraces {
		limit = MaxRankingTraces
	}

	rows, err := r.loadHistoryTraces(ctx, limit)
	if err != nil {
		return nil, err
	}

	stepKey := params.StepKey
	if target.manifest.Ether != nil {
		for _, rs := range target.manifest.Ether.Contributes.RankingSteps {
			if stepKey == "" || rs.Key == stepKey {
				stepKey = rs.Key
				break
			}
		}
	}
	if stepKey == "" {
		stepKey = "default"
	}
	condKey := params.ConditionKey
	if isCondition && condKey == "" && target.manifest.Ether != nil {
		if len(target.manifest.Ether.Contributes.RuleConditions) > 0 {
			condKey = target.manifest.Ether.Contributes.RuleConditions[0].Key
		} else {
			condKey = "default"
		}
	}

	pluginStepID := fmt.Sprintf("plugin:%s/%s", target.id, stepKey)
	if isCondition {
		pluginStepID = core.RuleFormatPrefix + fmt.Sprintf("plugin:%s/%s", target.id, condKey)
	}
	preferScore := defaultPreferScore
	if params.Score != nil {
		preferScore = *params.Score
	}

	mode := "ranking_step"
	if isCondition {
		mode = "rule_condition"
	}

	budgets := plugins.EffectiveBudgets(plugins.HotLimits(target.manifest))
	report := &RankingReplayReport{
		Mode:         mode,
		StepKey:      stepKey,
		ConditionKey: condKey,
		TracesLoaded: len(rows),
		Changed:      []ChangedPick{},
		Budget: RankingBudgetStats{
			PerCandidateLimitMS: float64(budgets.PerCandidate) / float64(time.Millisecond),
			BatchLimitMS:        float64(budgets.PerBatch) / float64(time.Millisecond),
		},
	}
	if isCondition {
		report.PreferScore = preferScore
	}

	operator := params.Operator
	if operator == "" {
		operator = "equals"
	}
	condAction := strings.ToLower(strings.TrimSpace(params.Action))
	if condAction == "" {
		condAction = "prefer"
	}

	var totalPluginDur time.Duration
	var maxBatchDur time.Duration
	var batchCount int64

	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			break
		}
		if row.pinned || row.trace.PinStatus == "used" || len(row.trace.Candidates) == 0 {
			continue
		}

		prof := r.resolveProfile(params.Profile, row.profileName)
		if row.trace.Limits != nil {
			if row.trace.Limits.ProfileMaxHeight > 0 {
				prof.MaxHeight = row.trace.Limits.ProfileMaxHeight
			}
			prof.AllowHDR = row.trace.Limits.AllowHDR
			prof.AllowDolbyVision = row.trace.Limits.AllowDolbyVision
		}

		policy, _ := releasepolicy.Compile(prof.ReleaseRules)
		eligible := buildReplayCandidates(row, prof, policy)
		if len(eligible) == 0 {
			continue
		}

		report.TracesEvaluated++
		report.CandidatesEvaluated += len(eligible)

		wasmCands := make([]wasm.Candidate, len(eligible))
		for i, c := range eligible {
			rawFacts, _ := json.Marshal(c.facts)
			wasmCands[i] = wasm.Candidate{
				ReleaseID: c.facts.ReleaseID,
				Facts:     rawFacts,
			}
		}

		scores := make([]int64, len(eligible))
		condMatched := make([]bool, len(eligible))

		if isCondition {
			var batchDur time.Duration
			var batchUnits int64
			batchCtx, cancel := context.WithTimeout(ctx, budgets.PerBatch)
			for i, wc := range wasmCands {
				matched, out, _ := target.wasmPlug.CondMatch(batchCtx, wc, operator, params.Value)
				condMatched[i] = matched
				if matched {
					scores[i] = 1
				}
				batchDur += out.Duration
				batchUnits += out.Units
				accumulateOutcome(&report.Budget, out)
			}
			cancel()
			totalPluginDur += batchDur
			batchCount++
			if batchDur > maxBatchDur {
				maxBatchDur = batchDur
			}
			if batchUnits > report.Budget.MaxBatchUnits {
				report.Budget.MaxBatchUnits = batchUnits
			}
		} else {
			cfgJSON := params.Config
			if len(cfgJSON) == 0 {
				cfgJSON = prof.PluginScores[pluginStepID]
			}
			if len(cfgJSON) == 0 {
				cfgJSON = json.RawMessage(`{}`)
			}
			gotScores, out, err := target.wasmPlug.RankBatch(ctx, wasmCands, cfgJSON)
			if err == nil && out.Status == wasm.StatusOK && out.SlowCandidates == 0 && len(gotScores) == len(eligible) {
				scores = gotScores
			}
			totalPluginDur += out.Duration
			batchCount++
			if out.Duration > maxBatchDur {
				maxBatchDur = out.Duration
			}
			if out.Units > report.Budget.MaxBatchUnits {
				report.Budget.MaxBatchUnits = out.Units
			}
			accumulateOutcome(&report.Budget, out)
		}

		for i := range eligible {
			eligible[i].pluginKey = scores[i]
			eligible[i].condMatch = condMatched[i]
		}

		beforeCands := rankReplayCandidates(slices.Clone(eligible), prof, "", 0, nil)

		afterCands := slices.Clone(eligible)
		if isCondition && (condAction == "require" || condAction == "avoid") {
			filtered := afterCands[:0]
			for _, c := range afterCands {
				if condAction == "require" && !c.condMatch {
					continue
				}
				if condAction == "avoid" && c.condMatch {
					continue
				}
				filtered = append(filtered, c)
			}
			afterCands = rankReplayCandidates(filtered, prof, "", 0, nil)
		} else {
			afterCands = rankReplayCandidates(afterCands, prof, pluginStepID, preferScore, nil)
		}

		var beforeWinner, afterWinner replayCandidate
		if len(beforeCands) > 0 {
			beforeWinner = beforeCands[0]
		}
		if len(afterCands) > 0 {
			afterWinner = afterCands[0]
		}

		if beforeWinner.rel.ID != afterWinner.rel.ID {
			report.ChangedCount++
			if len(report.Changed) < MaxChangedPreview {
				titleName := row.titleName
				if titleName == "" {
					titleName = row.trace.TitleName
				}
				report.Changed = append(report.Changed, ChangedPick{
					HistoryID:         row.id,
					TitleKey:          fmt.Sprintf("%d", row.ratingKey),
					TitleName:         titleName,
					Profile:           row.profileName,
					BeforeReleaseID:   beforeWinner.rel.ID,
					BeforeReleaseName: beforeWinner.rel.Name,
					AfterReleaseID:    afterWinner.rel.ID,
					AfterReleaseName:  afterWinner.rel.Name,
					BeforePluginKey:   beforeWinner.pluginKey,
					AfterPluginKey:    afterWinner.pluginKey,
				})
			}
		} else {
			report.UnchangedCount++
		}
	}

	report.Timings.TotalMS = time.Since(start).Milliseconds()
	report.Timings.PluginUS = totalPluginDur.Microseconds()
	if batchCount > 0 {
		report.Timings.AvgBatchUS = totalPluginDur.Microseconds() / batchCount
	}
	report.Timings.MaxBatchUS = maxBatchDur.Microseconds()
	if report.CandidatesEvaluated > 0 {
		report.Timings.AvgCandidateUS = totalPluginDur.Microseconds() / int64(report.CandidatesEvaluated)
	}

	return report, nil
}

func accumulateOutcome(b *RankingBudgetStats, out wasm.Outcome) {
	b.TotalUnits += out.Units
	b.SlowCandidates += out.SlowCandidates
	b.MemoHits += out.MemoHits
	if out.Status == wasm.StatusTimeout {
		b.Timeouts++
	}
	if out.Trap {
		b.Traps++
	}
}

func (r *Runner) loadHistoryTraces(ctx context.Context, limit int) ([]historyRow, error) {
	if r.deps.DB == nil {
		return nil, nil
	}
	rows, err := r.deps.DB.QueryContext(ctx,
		`SELECT id, resolved_at, rating_key, title_name, profile, release_id, release_name, pinned, trace
		 FROM resolver_history
		 WHERE background=0
		 ORDER BY resolved_at DESC, id DESC
		 LIMIT ?`, limit)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var out []historyRow
	for rows.Next() {
		var row historyRow
		var pinned int
		var rawTrace string
		if err := rows.Scan(&row.id, &row.resolvedAt, &row.ratingKey, &row.titleName, &row.profileName, &row.releaseID, &row.releaseName, &pinned, &rawTrace); err != nil {
			return nil, err
		}
		row.pinned = pinned == 1
		if rawTrace == "" {
			continue
		}
		if err := resolver.DecodeHistoryTrace(rawTrace, &row.trace); err != nil {
			continue
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (r *Runner) resolveProfile(override *core.QualityProfile, name string) core.QualityProfile {
	if override != nil {
		return *override
	}
	if r.deps.Profiles != nil {
		profiles := r.deps.Profiles()
		for _, p := range profiles {
			if name != "" && p.Name == name {
				return p
			}
		}
		if len(profiles) > 0 {
			return profiles[0]
		}
	}
	return config.DefaultQuality().Profiles[0]
}

type replayCandidate struct {
	rel        core.Release
	facts      plugins.CandidateFacts
	policy     releasepolicy.Result
	pluginKey  int64
	condMatch  bool
	langOK     bool
	langWanted bool
	verified   bool
	bandwidth  int
	starved    bool
	formats    int // the trace's custom format score (Servarr evaluation mode)
}

func buildReplayCandidates(row historyRow, prof core.QualityProfile, policy *releasepolicy.Policy) []replayCandidate {
	var out []replayCandidate
	for idx, ct := range row.trace.Candidates {
		if ct.Rejected {
			continue
		}
		if ct.HealthChecked && !ct.Healthy {
			continue
		}
		info := releaseparse.Parse(ct.Name)
		if ct.Height > 0 && info.Height == 0 {
			info.Height = ct.Height
		}
		relID := ct.ReleaseID
		if relID == "" {
			relID = fmt.Sprintf("cand-%d-%d", row.id, idx)
		}
		rel := core.Release{
			ID:      relID,
			Name:    ct.Name,
			Indexer: ct.Indexer,
			Size:    ct.Size,
			Score:   ct.Score,
			Info:    info,
		}
		var polRes releasepolicy.Result
		if ct.Preferences != nil {
			polRes = *ct.Preferences
		} else if policy != nil {
			polRes = policy.Evaluate(rel, releasepolicy.Context{})
		}
		if polRes.Rejected {
			continue
		}

		verified := (ct.HealthChecked && ct.Healthy) || strings.Contains(ct.CompatibilityReason, "recently verified playable")
		bandwidth := 1
		if strings.Contains(ct.CompatibilityReason, "larger than the client's connection carries") ||
			strings.Contains(ct.CompatibilityReason, "recent reads from") ||
			strings.Contains(ct.CompatibilityReason, "debrid account recently delivered") {
			bandwidth = -1
		}
		langOK := !strings.Contains(ct.CompatibilityReason, "ranked after releases in an accepted audio language")
		if langOK && len(prof.PreferredLanguages) > 0 && len(info.Languages) > 0 {
			langOK = replayMatchesAnyLang(info.Languages, prof.PreferredLanguages)
		}
		langWanted := langOK && len(prof.PreferredLanguages) > 0 && replayMatchesAnyLang(info.Languages, prof.PreferredLanguages)

		starved := strings.Contains(ct.CompatibilityReason, "ranked one resolution lower")

		formats := 0
		for _, m := range ct.CustomFormats {
			formats += m.Score
		}

		facts := buildCandidateFacts(rel, ct, row.trace.Limits, verified)
		out = append(out, replayCandidate{
			formats:    formats,
			rel:        rel,
			facts:      facts,
			policy:     polRes,
			langOK:     langOK,
			langWanted: langWanted,
			verified:   verified,
			bandwidth:  bandwidth,
			starved:    starved,
		})
	}
	return out
}

func buildCandidateFacts(rel core.Release, ct resolver.CandidateTrace, lim *resolver.TraceLimits, verified bool) plugins.CandidateFacts {
	info := rel.Info
	var hdr []string
	if info.DolbyVision {
		hdr = append(hdr, "dolby_vision")
	}
	if info.HDR10 {
		hdr = append(hdr, "hdr10")
	}
	var audioCodecs []string
	if info.AudioCodec != "" {
		audioCodecs = append(audioCodecs, info.AudioCodec)
	}
	if info.Atmos {
		audioCodecs = append(audioCodecs, "atmos")
	}
	protocol := "usenet"
	routeLower := strings.ToLower(ct.Route)
	if strings.Contains(routeLower, "debrid") || strings.Contains(routeLower, "torrent") {
		protocol = "torrent"
	} else if strings.Contains(routeLower, "direct") {
		protocol = "direct"
	}
	var clientCaps plugins.ClientCaps
	if lim != nil {
		clientCaps.MaxHeight = lim.ClientMaxHeight
		if clientCaps.MaxHeight == 0 {
			clientCaps.MaxHeight = lim.ProfileMaxHeight
		}
		if lim.AllowDolbyVision {
			clientCaps.HDR = append(clientCaps.HDR, "dolby_vision")
		}
		if lim.AllowHDR {
			clientCaps.HDR = append(clientCaps.HDR, "hdr10")
		}
	}
	return plugins.CandidateFacts{
		ReleaseID:     rel.ID,
		Name:          rel.Name,
		Size:          rel.Size,
		Protocol:      protocol,
		SourceClass:   classifySource(info.Source),
		Indexer:       rel.Indexer,
		Resolution:    resolutionString(info.Height),
		HDR:           hdr,
		VideoCodec:    info.VideoCodec,
		AudioCodecs:   audioCodecs,
		AudioChannels: info.Channels,
		Languages:     info.Languages,
		Subtitles:     info.SubtitleLanguages,
		ReleaseType:   string(info.Source),
		Group:         info.Group,
		Cached:        strings.Contains(routeLower, "cached"),
		Verified:      verified,
		ClientCaps:    clientCaps,
	}
}

func classifySource(s core.Source) string {
	switch s {
	case core.SourceRemux:
		return "remux"
	case core.SourceBluRay:
		return "disc"
	case core.SourceWEBDL, core.SourceWEBRip:
		return "web"
	default:
		return "other"
	}
}

func resolutionString(height int) string {
	if height <= 0 {
		return ""
	}
	tier := core.ResolutionTier(0, height)
	if tier >= 720 {
		return fmt.Sprintf("%dp", tier)
	}
	return fmt.Sprintf("%dp", height)
}

func replayMatchesAnyLang(have, want []string) bool {
	for _, h := range have {
		if strings.EqualFold(h, "multi") {
			return true
		}
		for _, w := range want {
			if langtag.Normalize(h) != "" && langtag.Normalize(h) == langtag.Normalize(w) {
				return true
			}
		}
	}
	return false
}

// rankReplayCandidates orders candidates as playback does. With a plugin
// ranking step, each candidate's plugin points join its custom format
// score; with a Prefer rule condition, a matching candidate gains
// preferScore.
func rankReplayCandidates(cands []replayCandidate, profile core.QualityProfile, pluginStep string, preferScore int, title *core.Title) []replayCandidate {
	ranked := make([]resolver.RankingCandidate, len(cands))
	for i, c := range cands {
		cf := c.formats
		keys := map[string]int64{}
		switch {
		case strings.HasPrefix(pluginStep, core.RuleFormatPrefix):
			if c.condMatch {
				cf += preferScore
			}
		case pluginStep != "":
			cf += int(max(min(c.pluginKey, maxPluginPoints), -maxPluginPoints))
			keys[pluginStep] = c.pluginKey
		}
		ranked[i] = resolver.RankingCandidate{Index: i, Release: c.rel, Policy: c.policy, Verified: c.verified, LanguageOK: c.langOK, LanguageWanted: c.langWanted, Starved: c.starved, Bandwidth: c.bandwidth, CustomFormatScore: cf, PluginKeys: keys}
	}
	resolver.SortRankingCandidates(ranked, profile, title)
	out := make([]replayCandidate, len(cands))
	for i, c := range ranked {
		out[i] = cands[c.Index]
	}
	return out
}

// maxPluginPoints matches what one plugin step may add during playback.
const maxPluginPoints = 100000

// defaultPreferScore is a replayed Prefer rule's score when the request sets
// none: above every built-in level of Ether's own profiles.
const defaultPreferScore = 50000
