// Package problems notices things going wrong, groups related signals into
// one problem, keeps the evidence (log excerpts and a timeline), explains it
// in plain words with a recommended fix, and resolves it when the thing
// recovers.
//
// Detection runs off the domain event bus on its own goroutine: it is never
// on a request path. Every event costs keyed work only (a map lookup and an
// indexed row), never a scan that grows with the library. Storage is bounded:
// timeline rows and saved log lines are capped per problem, and resolved
// problems are kept for Retention.
package problems

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/events"
)

// Severity values.
const (
	Critical = "critical"
	Warning  = "warning"
	Info     = "info"
)

// Status values.
const (
	StatusOpen     = "open"
	StatusResolved = "resolved"
	StatusMuted    = "muted"
)

// Timeline entry kinds.
const (
	KindOccurrence = "occurrence"
	KindEvent      = "event"
	KindAction     = "action"
	KindRecovery   = "recovery"
)

// Bounds.
const (
	// Retention keeps resolved problems this long.
	Retention = 90 * 24 * time.Hour
	// MaxProblems caps stored problems; the oldest resolved ones go first.
	MaxProblems = 5000
	// MaxTimeline caps timeline rows per problem. The first row is kept.
	MaxTimeline = 200
	// MaxLogLines caps saved log lines per problem.
	MaxLogLines = 400
	// MaxLogLinesPerStep caps saved log lines under one timeline step.
	MaxLogLinesPerStep = 30
	// FocusFor is how long extra detail stays on for a repeated problem.
	FocusFor = 24 * time.Hour
	// logsBefore and logsAfter frame the log excerpt around an occurrence.
	logsBefore = 30 * time.Second
	logsAfter  = 10 * time.Second
	maxRefs    = 50
	maxPending = 2048
)

// Subject is what a problem is about: an indexer, a device, a channel.
type Subject struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Affected counts who and what a problem touched.
type Affected struct {
	Viewers int `json:"viewers"`
	Devices int `json:"devices"`
	Plays   int `json:"plays"`
}

// Summary is one row of the Problems list.
type Summary struct {
	Client *diagnostics.ClientCaptureInfo `json:"client,omitempty"`
	ID     string                         `json:"id"`
	// Ref is the short reference the console shows ("P-12"). It never
	// reaches a player.
	Ref      string `json:"ref,omitempty"`
	Type     string `json:"type"`
	Severity string `json:"severity"`
	Status   string `json:"status"`
	Headline string `json:"headline"`
	// HeadlineKey and HeadlineParams let the console show the headline in
	// the owner's language; Headline is the English.
	HeadlineKey    string         `json:"headlineKey,omitempty"`
	HeadlineParams map[string]any `json:"headlineParams,omitempty"`
	Subject        Subject        `json:"subject"`
	Affected       Affected       `json:"affected"`
	Occurrences    int            `json:"occurrences"`
	// CameBack counts how often the problem recurred after it was resolved.
	CameBack   int        `json:"cameBack,omitempty"`
	FirstSeen  time.Time  `json:"firstSeen"`
	LastSeen   time.Time  `json:"lastSeen"`
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
}

// Line is one line of problem copy: the English and the key and
// parameters the console translates it from.
type Line struct {
	Label       string         `json:"label"`
	LabelKey    string         `json:"labelKey,omitempty"`
	LabelParams map[string]any `json:"labelParams,omitempty"`
}

// Fix is one recommended step. A "link" opens a console page; an "action"
// is POSTed to Href (an owner API path) and the problem is refreshed.
type Fix struct {
	Line
	Href   string `json:"href"`
	Kind   string `json:"kind"`
	Action string `json:"action,omitempty"`
}

// Ref names a viewer or device.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// TitleRef names a title.
type TitleRef struct {
	Key   string `json:"key"`
	Title string `json:"title"`
}

// AffectedDetail lists who and what was affected (each list is capped).
type AffectedDetail struct {
	Viewers []Ref      `json:"viewers"`
	Devices []Ref      `json:"devices"`
	Titles  []TitleRef `json:"titles"`
}

// LogLine is one saved log record.
type LogLine struct {
	At       time.Time         `json:"at"`
	Level    string            `json:"level"`
	Msg      string            `json:"msg"`
	Attrs    map[string]string `json:"attrs"`
	Category string            `json:"-"`
}

// TimelineEntry is one step in a problem's history.
type TimelineEntry struct {
	At      time.Time         `json:"at"`
	Kind    string            `json:"kind"`
	Text    string            `json:"text"`
	TextKey string            `json:"textKey,omitempty"`
	Count   int               `json:"count,omitempty"`
	Detail  map[string]string `json:"detail,omitempty"`
	Logs    []LogLine         `json:"logs,omitempty"`
}

// Problem is the full drawer view of one problem.
type Problem struct {
	Summary
	SummaryText    string          `json:"summary"`
	SummaryKey     string          `json:"summaryKey,omitempty"`
	SummaryParams  map[string]any  `json:"summaryParams,omitempty"`
	AlreadyDone    []Line          `json:"alreadyDone"`
	Fixes          []Fix           `json:"fixes"`
	AffectedDetail AffectedDetail  `json:"affectedDetail"`
	Timeline       []TimelineEntry `json:"timeline"`
	// Error is the latest technical error, as the source reported it.
	Error string `json:"error,omitempty"`
	// Related are other problems that touched the same titles or releases.
	Related []Summary `json:"related"`
}

// Counts are the tab totals.
type Counts struct {
	Open     int `json:"open"`
	Resolved int `json:"resolved"`
}

// Page is one page of the list.
type Page struct {
	Areas      []string  `json:"areas"`
	Items      []Summary `json:"items"`
	NextCursor string    `json:"nextCursor,omitempty"`
	Counts     Counts    `json:"counts"`
}

// Badge feeds the top-bar pill and the sidebar badge.
type Badge struct {
	Open     int `json:"open"`
	Critical int `json:"critical"`
}

// LogSource returns the in-memory log records between from and to that keep
// accepts, at most limit of them. The app passes the console's LogBuffer.
type LogSource func(from, to time.Time, limit int, keep func(LogLine) bool) []LogLine

// Action runs one fix the owner pressed. It starts the work and returns;
// the matching recovery event resolves the problem.
type Action struct {
	Run        func(ctx context.Context, subjectID string) error
	RunProblem func(ctx context.Context, problemID string) error
}

// Options wires the service.
type Options struct {
	DB  *sql.DB
	Bus *events.Bus
	// LocalNode skips events relayed from other cluster nodes; the node that
	// raised an event records it in the shared database.
	LocalNode string
	Logs      LogSource
	// Redactor returns a function that masks the exact secret values the
	// server stores (keys, passwords, tokens), for what leaves Ether: the
	// Ask Ether question and the support download. Nil masks none.
	Redactor func() func(string) string
	// Notify delivers "problem.opened" and "problem.resolved" notifications.
	Notify func(ctx context.Context, kind, title, message, link string)
	// Changed is called after any change (the console's problems.changed).
	Changed func()
	// Actions are the fixes Ether can run itself, by name.
	Actions map[string]Action
	// ResolveLibrarySyncName looks up the display name for a stored plugin label.
	ResolveLibrarySyncName  func(ctx context.Context, libraryID, label string) string
	ResolveLibrarySyncNames func(context.Context, []Subject) map[string]map[string]string
	// RunMarker is a file whose presence at start means the last run ended
	// without a clean stop. Empty skips the check.
	RunMarker string
	// Installation selects local shutdown advice using the service manager name.
	Installation string
	// Version is this build's version, kept in the run marker so the next
	// start can tell an update from other stops.
	Version     string
	ActivePlays func() []InterruptedPlay
	// BootID identifies the host's current boot, so the start check can tell
	// a host restart from an Ether crash. "" means the host can't say.
	// Defaults to the host's own boot identity.
	BootID func(context.Context) string
	Now    func() time.Time
	Logger *slog.Logger
}

// Service detects, stores and serves problems.
type Service struct {
	opts        Options
	db          *sql.DB
	log         *slog.Logger
	now         func() time.Time
	readBootIDs func(context.Context) (boot, session string)

	mu           sync.Mutex
	mutes        map[string]bool
	pending      map[string]pendingSignals
	playFailures map[string]Occurrence
	sourceHealth map[string]record
	focus        map[string]focusState
	// slowStarts holds the Plays reported as slow starts in the last
	// SlowStartWindow per device and title, so one Play counts once.
	slowStarts map[string][]slowStartPlay

	badge   atomic.Pointer[Badge]
	badgeAt atomic.Int64
	// recordMu serializes occurrences so two sources never open the same
	// problem twice.
	recordMu sync.Mutex
	// recoverable holds the open subjects of the recovery snapshot kinds,
	// read once on the first recovery (recover_snapshot.go); recordMu.
	recoverable map[string]bool
	snapshots   chan snapshotJob
	stop        context.CancelFunc
	wg          sync.WaitGroup
	started     bool
	sub         *events.Subscription

	// markerMu guards the run marker and the stop request it records.
	markerMu sync.Mutex
	marker   *runMarker
	stopping time.Time
}

type focusState struct {
	scopes []string
	until  time.Time
}

// New builds a service. Call Start to begin detection.
func New(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	readBootIDs := hostBootIDs
	if bootID := opts.BootID; bootID != nil {
		readBootIDs = func(ctx context.Context) (string, string) { return bootID(ctx), "" }
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Service{
		opts: opts, db: opts.DB, log: opts.Logger, now: opts.Now, readBootIDs: readBootIDs,
		mutes: map[string]bool{}, pending: map[string]pendingSignals{}, playFailures: map[string]Occurrence{}, focus: map[string]focusState{},
		snapshots: make(chan snapshotJob, 64),
	}
	s.badge.Store(&Badge{})
	return s
}

func key(typ, subjectID string) string { return typ + "\x00" + subjectID }
