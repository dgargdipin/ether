package keep

import "time"

// Kind is the state a kept title shows: Ready, Not held yet, or Needs you.
type Kind uint8

const (
	Ready Kind = iota + 1
	NotHeld
	NeedsYou
)

// Detail says what is happening while a title is not held yet.
type Detail uint8

const (
	NoDetail       Detail = iota
	Looking               // searching or adding
	LookingAnother        // the chosen release was lost or failed: finding another
	Downloading           // an uncached release is downloading on an account
	Waiting               // behind a Play, a paused account or provider pacing
	NotReleased           // nothing to find yet
)

// Need is the one reason a title needs the owner.
type Need uint8

const (
	NoNeed                Need = iota
	NeedNothingAdded           // every acceptable release was tried or the cap was reached
	NeedGoneFromAccount        // the chosen release left the account and nothing is putting it back
	NeedAccountFullPaused      // waited on a full or paused account past the bound on waits
	NeedPinUnavailable         // the title's pinned release cannot be had
	NeedRemovedRepeatedly      // lost again and again: automatic put-back stopped
)

// State is a kept title's state: Detail is set for NotHeld, Need for
// NeedsYou, neither for Ready.
type State struct {
	Kind   Kind
	Detail Detail
	Need   Need
}

var (
	kindNames   = [...]string{"", "ready", "not-held", "needs-you"}
	detailNames = [...]string{"", "looking", "looking-another", "downloading", "waiting", "not-released"}
	needNames   = [...]string{"", "nothing-added", "gone-from-account", "account-full-or-paused", "pin-unavailable", "removed-repeatedly"}
)

// String is the stored and logged form: "ready", "not-held/looking",
// "needs-you/gone-from-account".
func (s State) String() string {
	name := func(names []string, i int) string {
		if i < len(names) {
			return names[i]
		}
		return "unknown"
	}
	switch s.Kind {
	case NotHeld:
		return name(kindNames[:], int(s.Kind)) + "/" + name(detailNames[:], int(s.Detail))
	case NeedsYou:
		return name(kindNames[:], int(s.Kind)) + "/" + name(needNames[:], int(s.Need))
	}
	return name(kindNames[:], int(s.Kind))
}

// RouteStatus is what the last account reads said about one route.
type RouteStatus string

const (
	RoutePresent RouteStatus = "present" // listed on the account, or served at once
	RouteCached  RouteStatus = "cached"  // a service without items says it can serve it
	RoutePending RouteStatus = "pending" // added, still downloading
	RouteGone    RouteStatus = "gone"    // absent from two complete reads: lost
)

// JobOutcome is the latest word from the keep's job.
type JobOutcome string

const (
	JobNone           JobOutcome = ""                // no job, or it finished
	JobLooking        JobOutcome = "looking"         // searching or adding
	JobLookingAnother JobOutcome = "looking-another" // replacing a lost or failed release
	JobDownloading    JobOutcome = "downloading"     // left an uncached release downloading
	JobWaiting        JobOutcome = "waiting"         // a wait: behind a Play, paused account, pacing
	JobWaitedTooLong  JobOutcome = "waited-too-long" // the wait outlasted its bound
	JobExhausted      JobOutcome = "exhausted"       // nothing could be added
	JobUnreleased     JobOutcome = "unreleased"      // the title is not out yet
)

var jobOutcomes = []JobOutcome{JobNone, JobLooking, JobLookingAnother, JobDownloading, JobWaiting, JobWaitedTooLong, JobExhausted, JobUnreleased}

// Pin is the title's pin as the keep sees it.
type Pin uint8

const (
	PinNone        Pin = iota // no pin
	PinHeld                   // a pin that resolves
	PinUnavailable            // a strict pin whose release cannot be had
)

// Loss rules: the third loss of a kept release within the window stops
// automatic put-back and asks the owner.
const (
	RepeatedLosses = 3
	LossWindow     = 30 * 24 * time.Hour
)

// FileRoute describes a single route for the bound file. A selection
// from another route cannot supply coverage for this one.
type FileRoute struct {
	Status RouteStatus
	Covers bool
}

// Input is everything State reads. Routes are the bound hold's routes
// (empty when nothing is bound); Losses is LossesWithin's count.
type Input struct {
	Bound   bool
	Routes  []FileRoute
	Job     JobOutcome
	Pin     Pin
	Payload bool // the release's payload (torrent descriptor or NZB) is stored
	Losses  int
}

// held is the routes taken together.
type held uint8

const (
	heldNone      held = iota // no route recorded
	heldPresent               // some route present or cached
	heldPending               // only downloading
	heldGone                  // every route lost
	heldUncovered             // no known selection includes this file
)

var heldNames = [...]string{"none", "present", "pending", "gone", "uncovered"}

func (h held) String() string { return heldNames[h] }

// routesHeld takes the routes together. A single miss preserves the
// previous status, including a pending download.
func routesHeld(routes []FileRoute) held {
	if len(routes) == 0 {
		return heldNone
	}
	result := heldGone
	for _, r := range routes {
		if r.Status == RouteGone {
			continue
		}
		if result == heldGone {
			result = heldUncovered
		}
		if !r.Covers {
			continue
		}
		switch r.Status {
		case RoutePresent, RouteCached:
			return heldPresent
		case RoutePending:
			result = heldPending
		}
	}
	return result
}

// view is Input with the routes taken together: the whole of what the
// rules read.
type view struct {
	bound   bool
	held    held
	job     JobOutcome
	pin     Pin
	payload bool
	losses  int
}

// StateOf is a kept title's state. It is pure: no clock, no I/O.
func StateOf(in Input) State {
	return decide(view{bound: in.Bound, held: routesHeld(in.Routes), job: in.Job, pin: in.Pin, payload: in.Payload, losses: in.Losses})
}

// decide applies the rules in order; the first that matches wins.
func decide(v view) State {
	needs := func(n Need) State { return State{Kind: NeedsYou, Need: n} }
	notHeld := func(d Detail) State { return State{Kind: NotHeld, Detail: d} }
	lost := v.bound && v.held == heldGone
	switch {
	// A strict pin comes first: the keep cannot hold anything else.
	case v.pin == PinUnavailable:
		return needs(NeedPinUnavailable)
	// Bound, on an account, payload stored: plays without a search.
	case v.bound && v.held == heldPresent && v.payload:
		return State{Kind: Ready}
	case v.job == JobExhausted:
		return needs(NeedNothingAdded)
	case v.job == JobWaitedTooLong:
		return needs(NeedAccountFullPaused)
	case v.job == JobNone && (lost || !v.bound) && v.losses >= RepeatedLosses:
		return needs(NeedRemovedRepeatedly)
	case lost && v.job == JobNone:
		return needs(NeedGoneFromAccount)
	case v.job == JobUnreleased && !v.bound:
		return notHeld(NotReleased)
	case v.job == JobDownloading, v.held == heldPending:
		return notHeld(Downloading)
	case v.job == JobWaiting:
		return notHeld(Waiting)
	case v.job == JobLookingAnother, lost:
		return notHeld(LookingAnother)
	}
	return notHeld(Looking)
}

// LossesWithin counts the losses inside the window ending at now.
func LossesWithin(losses []time.Time, now time.Time) int {
	n := 0
	for _, at := range losses {
		if !at.After(now) && now.Sub(at) < LossWindow {
			n++
		}
	}
	return n
}
