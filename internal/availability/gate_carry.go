package availability

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

type gateCarryReview struct {
	policy string
	cursor core.RatingKey
	next   time.Time
}

// discoveryGateKeys trusts current-policy openings and checks carried ones
// against local evidence before using them for the requested titles.
func (s *Service) discoveryGateKeys(ctx context.Context, input discoverySnapshot, keys []core.RatingKey, titles map[core.RatingKey]*core.Title) (map[core.RatingKey]bool, map[core.RatingKey]bool) {
	open := s.visibleGateKeys(ctx, input.gatePolicy, keys)
	current := s.gateKeys(ctx, "g.policy=? AND g.closed=0 AND ", []any{input.gatePolicy}, keys)
	var carried []core.RatingKey
	for key := range open {
		if !current[key] {
			carried = append(carried, key)
		}
	}
	rejected := map[core.RatingKey]bool{}
	for batch := range store.Chunks(carried, 500) {
		_, closed, err := s.evaluateCarriedGates(ctx, input, batch, titles)
		if err != nil {
			continue
		}
		for _, key := range closed {
			delete(open, key)
			rejected[key] = true
		}
	}
	return open, rejected
}

// reviewCarriedGates walks a small indexed batch per monitor cycle. Existing
// admissions stay visible until current local evidence establishes that none
// of a title's retained candidates qualify. Missing evidence, temporary
// failures, and accepted but unverified candidates leave the admission carried.
func (s *Service) reviewCarriedGates(ctx context.Context) (bool, error) {
	input := s.discoverySnapshot()
	policy := input.gatePolicy
	if s.carryReview.policy != policy {
		s.carryReview = gateCarryReview{policy: policy}
	}
	if input.now.Before(s.carryReview.next) {
		return false, nil
	}

	const batchSize = 16
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT g.rating_key FROM availability_gate g
 WHERE g.closed=0 AND g.rating_key>? AND NOT EXISTS (
 SELECT 1 FROM availability_gate current_gate WHERE current_gate.policy=? AND current_gate.rating_key=g.rating_key)
 ORDER BY g.rating_key LIMIT ?`, int64(s.carryReview.cursor), policy, batchSize)
	if err != nil {
		return false, err
	}
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return false, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(keys) == 0 {
		s.carryReview.cursor = 0
		s.carryReview.next = input.now.Add(time.Hour)
		return false, nil
	}

	ctx = offRequest(core.WithLocalResponse(ctx))
	titles, err := s.gateSeedTitles(ctx, keys, input.now)
	if err != nil {
		return false, err
	}
	openings, rejected, err := s.evaluateCarriedGates(ctx, input, keys, titles)
	if err != nil || s.currentGatePolicy() != policy {
		return false, err
	}
	var closed bool
	if len(openings) != 0 || len(rejected) != 0 {
		closed, err = s.publishCarryReview(ctx, input, openings, rejected)
		if err != nil {
			return false, err
		}
	}
	s.carryReview.cursor = keys[len(keys)-1]
	return closed, nil
}

func (s *Service) publishCarryReview(ctx context.Context, input discoverySnapshot, openings []gateOpening, rejected []core.RatingKey) (bool, error) {
	keys := make([]core.RatingKey, 0, len(openings))
	for _, opening := range openings {
		keys = append(keys, opening.key)
	}
	if err := s.recordPlayableEpisodes(ctx, keys, input.now); err != nil {
		return false, err
	}
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer finish()
	added, err := insertGateBatch(ctx, tx, input.gatePolicy, openings, input.now.Unix())
	if err != nil {
		return false, err
	}
	closed := false
	for _, key := range rejected {
		res, err := tx.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at,closed)
 VALUES(?,?,0,?,1) ON CONFLICT(policy,rating_key) DO NOTHING`, input.gatePolicy, int64(key), input.now.Unix())
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			closed = true
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if closed || added > 0 {
		s.gateChanged()
	}
	return closed, nil
}

func (s *Service) evaluateCarriedGates(ctx context.Context, input discoverySnapshot, keys []core.RatingKey, titles map[core.RatingKey]*core.Title) ([]gateOpening, []core.RatingKey, error) {
	feeds := input.sources.byID
	args := make([]any, 0, len(keys)+1)
	args = append(args, input.retentionCutoff().Unix())
	for _, key := range keys {
		args = append(args, int64(key))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,source_id,generation,payload,state,reason FROM availability_releases
 WHERE last_seen>=? AND rating_key IN (`+store.Placeholders(len(keys))+`)`, args...)
	if err != nil {
		return nil, nil, err
	}
	var pairs []feedPair
	var verifiedSources []string
	seen := make(map[core.RatingKey]bool)
	keep := make(map[core.RatingKey]bool)
	for rows.Next() {
		var key core.RatingKey
		var source, generation, payload, state, reason string
		if err := rows.Scan(&key, &source, &generation, &payload, &state, &reason); err != nil {
			rows.Close()
			return nil, nil, err
		}
		t := titles[key]
		if t == nil || t.Adult || !input.needsEvidence(*t) {
			continue
		}
		seen[key] = true
		f := feeds[source]
		if source != "probe" && (f.ID == "" || f.Generation != generation || !selected(input.availability.IndexerIDs, source)) {
			continue
		}
		r, err := s.decode(payload)
		if err != nil {
			keep[key] = true
			continue
		}
		r.Protocol = cmp.Or(r.Protocol, f.Protocol)
		if !input.usable(r.Protocol) {
			continue
		}
		// A successful user-initiated playback is still evidence for
		// an on-demand stream. The direct-link rule applies to speculative
		// admissions and should not undo real playback.
		if unverifiableHTTPStream(r, r.Protocol) && (state != "verified" || reason != playbackEvidenceReason) {
			continue
		}
		if r.Info.Title == "" && r.Name != "" {
			r.Info = releaseparse.Parse(r.Name)
		}
		pairs = append(pairs, feedPair{t: t, r: r})
		verifiedSource := ""
		if state == "verified" {
			verifiedSource = source
		}
		verifiedSources = append(verifiedSources, verifiedSource)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	rejected := make([]bool, len(pairs))
	accepted := s.judgeWithRejections(ctx, pairs, false, rejected)
	var openings []gateOpening
	for i, pair := range pairs {
		if accepted[i] && verifiedSources[i] != "" {
			openings = append(openings, gateOpening{key: pair.t.Key, source: verifiedSources[i]})
		}
		if !rejected[i] {
			keep[pair.t.Key] = true
		}
	}
	var closed []core.RatingKey
	for _, key := range keys {
		if seen[key] && !keep[key] {
			closed = append(closed, key)
		}
	}
	return openings, closed, ctx.Err()
}
