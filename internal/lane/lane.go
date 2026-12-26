// Package lane names who a provider account or indexer request is for: a
// viewer's Play, preparation for a likely Play, an owner's ask, or
// background work. One lane is computed from the context markers callers
// already set, and one table (table.go) says what each lane may do at the
// debrid account gate and the indexer budgets.
//
// In this release the table decides one thing, the indexer pacer class
// (newznab paceClassFor), which reports the check it replaced with Shadow.
// Every other gate keeps its own check and reports its answer with Shadow,
// which counts agreement and logs where the table would have decided
// differently.
package lane

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// Lane is who a request is for.
type Lane uint8

const (
	Play           Lane = iota // a viewer pressed Play, or nothing says otherwise
	Prepare                    // a likely Play: warm-ups, detail pages, the next episode
	Ask                        // an owner's console search, release check or Test button
	Background                 // nobody is playing or about to play
	BackgroundKept             // background work for a kept title: reads only (no producer yet)
	KeepAdd                    // an admitted Keep add for a kept title (no producer yet)
	KeptPutBack                // an admitted Keep add putting back a lost kept item (no producer yet)
	numLanes
)

var laneNames = [numLanes]string{"play", "prepare", "ask", "background", "background-kept", "keep-add", "kept-put-back"}

func (l Lane) String() string { return nameOf(laneNames[:], l) }

func nameOf[T ~uint8](names []string, v T) string {
	if int(v) < len(names) {
		return names[v]
	}
	return "unknown"
}

// Marks are the context markers a Read saw, one bit each.
type Marks uint16

const (
	MarkBackgroundCheck Marks = 1 << iota // core.WithBackgroundBudget / WithQuotaBudget
	MarkAnalysis                          // background analysis, or a debrid analysis read
	MarkNextEpisode                       // core.WithNextEpisodePreparation
	MarkUnattended                        // core.WithUnattendedSearch itself
	MarkSpeculative                       // core.WithSpeculative, not yet promoted
	MarkExplicitPlay                      // core.WithExplicitPlay
	MarkHealthCheck                       // core.WithReleaseHealthCheck
	MarkStreamCheck                       // core.WithOnDemandStreamsForAvailability (owner setting)
	MarkNoStreams                         // core.WithoutOnDemandStreams
	MarkPromoted                          // a warm-up a Play took over (census only)
	MarkKeepAdd                           // core.WithKeepAdd: an owner's Keep press (no producer yet)
	MarkKeptBackground                    // core.WithKeptBackground (no producer yet)
	MarkKeepAdmitted                      // a Keep add the debrid admission let through (no producer yet)
	MarkKeepRestore                       // the admitted Keep add puts back a lost kept item
	numMarks            = iota
)

var markNames = [numMarks]string{"background-check", "analysis", "next-episode", "unattended", "speculative", "explicit-play", "health-check", "stream-check", "no-streams", "promoted", "keep-add", "kept-background", "keep-admitted", "keep-restore"}

// Purpose is the indexer purpose tag (core.IndexerPurpose) as a small value.
type Purpose uint8

const (
	PurposeOther Purpose = iota
	PurposeFeed
	PurposeAvailability
	PurposePlayback
	PurposeDetail
	PurposeWarmup
	PurposeRescue
	PurposeCaps
	PurposeTest
	PurposeConsole
	PurposeKeep
	numPurposes
)

var purposeNames = [numPurposes]string{
	core.IndexerPurposeOther, core.IndexerPurposeFeed, core.IndexerPurposeAvailability,
	core.IndexerPurposePlayback, core.IndexerPurposeDetail, core.IndexerPurposeWarmup,
	core.IndexerPurposeRescue, core.IndexerPurposeCaps, core.IndexerPurposeTest, core.IndexerPurposeConsole, core.IndexerPurposeKeep,
}

func (p Purpose) String() string {
	if p < numPurposes {
		return purposeNames[p]
	}
	return core.IndexerPurposeOther
}

func purposeOf(s string) Purpose {
	for i, name := range purposeNames {
		if name == s {
			return Purpose(i)
		}
	}
	return PurposeOther
}

// Read is one evaluation of a context's markers. It is a value: computing
// one allocates nothing and never calls the next-episode session check.
type Read struct {
	Lane    Lane
	Purpose Purpose
	Marks   Marks
	// Marked is a Play some marker vouches for (explicit Play, or a
	// playback or rescue purpose, a warm-up tag on promoted work; a bare
	// warm-up tag, as version prechecks set, is not). An unmarked Play is
	// counted by the census.
	Marked bool
	// Detail is an attended detail-page discovery (the 15% share),
	// whatever the lane.
	Detail bool
	// Live is the next-episode session check's answer and Asked whether
	// the site asked it. Only the site that already asked sets them.
	Live, Asked bool
	// Granted is a grant the site already read: an owner-enabled job's
	// grab grant, a warm-up's one on-demand stream, a hint quota.
	Granted bool
	// CachedOnly is a search the site restricted to cached answers.
	CachedOnly bool
	// KnownSourcesOnly means the indexer request cannot spend hits or grabs.
	KnownSourcesOnly bool
}

// Of reads ctx's core markers. Package-private markers (a debrid analysis
// read, a lane carried across a detached reader) are folded in by the
// package that owns them, through FromMarks. Sites call it after their own
// check, so a Play promoting a warm-up (or joining shared work) between
// the two can show as one false difference; the line prints the marks.
func Of(ctx context.Context) Read {
	var m Marks
	if core.IsBackgroundCheck(ctx) {
		m |= MarkBackgroundCheck
	}
	if core.IsBackgroundAnalysis(ctx) {
		m |= MarkAnalysis
	}
	if previous, _ := core.NextEpisodePreparation(ctx); previous != 0 {
		m |= MarkNextEpisode
	}
	if core.MarkedUnattended(ctx) {
		m |= MarkUnattended
	}
	if core.IsSpeculative(ctx) {
		m |= MarkSpeculative
	} else if core.SpeculativePromoted(ctx) {
		m |= MarkPromoted
	}
	if core.ExplicitPlay(ctx) {
		m |= MarkExplicitPlay
	}
	if core.IsReleaseHealthCheck(ctx) {
		m |= MarkHealthCheck
	}
	if core.MarkedOnDemandForAvailability(ctx) {
		m |= MarkStreamCheck
	}
	if core.MarkedWithoutOnDemand(ctx) {
		m |= MarkNoStreams
	}
	if core.KeepAdd(ctx) {
		m |= MarkKeepAdd
	}
	if core.KeptBackground(ctx) {
		m |= MarkKeptBackground
	}
	return FromMarks(m, purposeOf(core.IndexerPurpose(ctx)))
}

// FromMarks derives the lane. The first matching rule wins:
//
//  1. explicit playback with either keep mark is play, otherwise an
//     admitted Keep add is keep-add (kept-put-back when it restores),
//     otherwise kept-background work is background-kept;
//  2. a background check or analysis is background;
//  3. a feed or availability purpose is background;
//  4. speculative keep work is prepare, otherwise a keep add is ask
//     or play with an explicit Play mark;
//  5. next-episode preparation is prepare (adds only while the previous
//     episode plays: the site's Live);
//  6. unattended work is background;
//  7. a speculative warm-up or a detail page is prepare;
//  8. a console or Test purpose, or a release check, is ask;
//  9. anything else is play.
func FromMarks(m Marks, p Purpose) Read {
	r := Read{Purpose: p, Marks: m, Detail: p == PurposeDetail && m&(MarkUnattended|MarkSpeculative) == 0}
	switch {
	case m&MarkExplicitPlay != 0 && m&(MarkKeepAdd|MarkKeptBackground) != 0:
		r.Lane, r.Marked = Play, true
	case m&MarkKeepAdmitted != 0 && m&MarkKeepRestore != 0:
		r.Lane = KeptPutBack
	case m&MarkKeepAdmitted != 0:
		r.Lane = KeepAdd
	case m&MarkKeptBackground != 0:
		r.Lane = BackgroundKept
	case m&(MarkBackgroundCheck|MarkAnalysis) != 0, p == PurposeFeed, p == PurposeAvailability:
		r.Lane = Background
	case m&MarkKeepAdd != 0 && m&MarkSpeculative != 0:
		r.Lane = Prepare
	case m&MarkKeepAdd != 0:
		r.Lane = Ask
	case m&MarkNextEpisode != 0:
		r.Lane = Prepare
	case m&MarkUnattended != 0:
		r.Lane = Background
	case m&MarkSpeculative != 0:
		r.Lane = Prepare
	case p == PurposeDetail:
		r.Lane = Prepare
	case p == PurposeConsole, p == PurposeTest, m&MarkHealthCheck != 0:
		r.Lane = Ask
	default:
		r.Lane = Play
		r.Marked = m&MarkExplicitPlay != 0 || p == PurposePlayback || p == PurposeRescue ||
			p == PurposeWarmup && m&MarkPromoted != 0
	}
	return r
}

// WithLive records the next-episode check the site already made.
func (r Read) WithLive(live, asked bool) Read {
	r.Live, r.Asked = live && asked, asked
	return r
}
