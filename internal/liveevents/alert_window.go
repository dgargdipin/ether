package liveevents

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// AlertWindowLeadTime opens an alert window 15 minutes before scheduled start (A7).
	AlertWindowLeadTime = 15 * time.Minute
	// DefaultScheduleFetchInterval enforces at most 1 schedule discovery fetch per feed per hour (A7).
	DefaultScheduleFetchInterval = time.Hour
	// DefaultMinAlertPollInterval enforces the >= 10s live poll floor (A1/A7).
	DefaultMinAlertPollInterval = 15 * time.Second
	// DefaultMaxAlertWindowDuration bounds an alert window even if a feed stops updating.
	DefaultMaxAlertWindowDuration = 8 * time.Hour

	scheduleLookbackWindow  = 4 * time.Hour
	scheduleLookaheadWindow = 24 * time.Hour
)

// FeedPollResult is the response from a plugin live feed fetch (A1).
type FeedPollResult struct {
	Events      []core.LiveEvent
	NextPollSec int
	NextPollAt  time.Time
}

// AlertFeedPoller fetches schedule and active-window event updates from a
// plugin feed. Production wires W255's hub/plugin client; tests supply fakes.
type AlertFeedPoller interface {
	FetchSchedule(ctx context.Context, pluginID, feedID string, from, to time.Time) (FeedPollResult, error)
	PollEvents(ctx context.Context, pluginID, feedID string, eventIDs []string) (FeedPollResult, error)
}

type feedKey struct {
	pluginID string
	feedID   string
}

type trackedAlertWindow struct {
	event       core.LiveEvent
	feed        feedKey
	start       time.Time
	windowStart time.Time
	windowEnd   time.Time
}

type feedScheduleState struct {
	schedule          map[string]core.LiveEvent
	undatedStarts     map[string]time.Time
	matchedFavorites  []ParsedEntityKey
	nextScheduleAt    time.Time
	lastPoll          time.Time
	nextPollAt        time.Time
	consecutiveErrors int
}

// AlertSchedulerOptions configures the A7 bounded alert-window scheduler.
type AlertSchedulerOptions struct {
	Favorites FavoriteEntitiesReader
	Poller    AlertFeedPoller
	Engine    *AlertEngine
	// SeedScheduleEvent establishes silent discovery baselines for callers
	// that deliver accepted transitions separately.
	SeedScheduleEvent func(core.LiveEvent)
	Now               func() time.Time
	ScheduleInterval  time.Duration
	MinPollInterval   time.Duration
	MaxWindowAge      time.Duration
}

// AlertScheduler performs bounded background alert polling ONLY inside open
// alert windows ([event.Start - 15m, final whistle]), discovered via at most
// one schedule fetch per watched feed per hour while any viewer has entity
// favourites. When no viewer has favourites, it performs zero fetches and
// sleeps idle until NotifyFavoritesChanged is signaled.
type AlertScheduler struct {
	favorites         FavoriteEntitiesReader
	poller            AlertFeedPoller
	engine            *AlertEngine
	seedScheduleEvent func(core.LiveEvent)
	now               func() time.Time
	scheduleInterval  time.Duration
	minPollInterval   time.Duration
	maxWindowAge      time.Duration

	wakeCh chan struct{}

	mu      sync.Mutex
	feeds   map[feedKey]*feedScheduleState
	windows map[string]*trackedAlertWindow
}

// NewAlertScheduler creates a bounded A7 alert window scheduler.
func NewAlertScheduler(opts AlertSchedulerOptions) *AlertScheduler {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	schedInt := opts.ScheduleInterval
	if schedInt <= 0 {
		schedInt = DefaultScheduleFetchInterval
	}
	minPoll := opts.MinPollInterval
	if minPoll < 10*time.Second {
		minPoll = DefaultMinAlertPollInterval
	}
	maxWin := opts.MaxWindowAge
	if maxWin <= 0 {
		maxWin = DefaultMaxAlertWindowDuration
	}
	seed := opts.SeedScheduleEvent
	if seed == nil && opts.Engine != nil {
		seed = opts.Engine.SeedScheduleEvent
	}
	return &AlertScheduler{
		favorites:         opts.Favorites,
		poller:            opts.Poller,
		engine:            opts.Engine,
		seedScheduleEvent: seed,
		now:               nowFn,
		scheduleInterval:  schedInt,
		minPollInterval:   minPoll,
		maxWindowAge:      maxWin,
		wakeCh:            make(chan struct{}, 1),
		feeds:             make(map[feedKey]*feedScheduleState),
		windows:           make(map[string]*trackedAlertWindow),
	}
}

// NotifyFavoritesChanged wakes Run immediately when a viewer adds or removes
// an entity favourite so a newly added favourite discovers its schedule and a
// removed last favourite drops to zero idle polling immediately.
func (s *AlertScheduler) NotifyFavoritesChanged() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Run executes the scheduler loop until ctx is canceled. When no viewer has
// favourites, no timer is armed and the loop blocks purely on wakeCh/ctx.Done.
func (s *AlertScheduler) Run(ctx context.Context) {
	if s == nil {
		return
	}
	for {
		nextWake, hasWake, _ := s.Step(ctx)
		if !hasWake {
			select {
			case <-ctx.Done():
				return
			case <-s.wakeCh:
				continue
			}
		}
		delay := time.Until(nextWake)
		if s.now != nil {
			delay = nextWake.Sub(s.now())
		}
		if delay < 0 {
			delay = 0
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Step performs one synchronous scheduling pass at s.now() and returns the
// next wake time (hasWake == false when idle with zero favourites).
func (s *AlertScheduler) Step(ctx context.Context) (nextWake time.Time, hasWake bool, err error) {
	if s == nil || s.favorites == nil || s.poller == nil {
		return time.Time{}, false, nil
	}
	now := s.now()

	favs, err := s.favorites.ListEntityFavorites(ctx)
	if err != nil {
		return now.Add(s.minPollInterval), true, err
	}

	// Group valid favourites by feed. If no viewer has entity favourites, clear
	// tracked windows and return idle (zero background work).
	favsByFeed := make(map[feedKey][]ParsedEntityKey)
	for _, f := range favs {
		if f.ViewerID <= 0 {
			continue
		}
		pk, ok := ParseEntityKey(f.Key)
		if !ok {
			continue
		}
		fk := feedKey{pluginID: pk.PluginID, feedID: pk.Feed}
		favsByFeed[fk] = append(favsByFeed[fk], pk)
	}
	if len(favsByFeed) == 0 {
		s.mu.Lock()
		clear(s.windows)
		clear(s.feeds)
		s.mu.Unlock()
		return time.Time{}, false, nil
	}

	// Prune feeds/windows that no longer have any viewer favourite.
	s.mu.Lock()
	for fk := range s.feeds {
		if _, active := favsByFeed[fk]; !active {
			delete(s.feeds, fk)
		}
	}
	for id, w := range s.windows {
		if _, active := favsByFeed[w.feed]; !active || !now.Before(w.windowEnd) {
			delete(s.windows, id)
		}
	}
	s.mu.Unlock()

	// Sort feed keys for deterministic execution order.
	feedOrder := make([]feedKey, 0, len(favsByFeed))
	for fk := range favsByFeed {
		feedOrder = append(feedOrder, fk)
	}
	sort.Slice(feedOrder, func(i, j int) bool {
		if feedOrder[i].pluginID != feedOrder[j].pluginID {
			return feedOrder[i].pluginID < feedOrder[j].pluginID
		}
		return feedOrder[i].feedID < feedOrder[j].feedID
	})

	considerWake := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if !hasWake || t.Before(nextWake) {
			nextWake = t
			hasWake = true
		}
	}

	for _, fk := range feedOrder {
		feedFavs := favsByFeed[fk]
		st := s.feedState(fk)

		// 1. Schedule discovery: at most 1 fetch per feed per scheduleInterval (1h).
		refreshed := false
		if !now.Before(st.nextScheduleAt) {
			res, fetchErr := s.poller.FetchSchedule(ctx, fk.pluginID, fk.feedID, now.Add(-scheduleLookbackWindow), now.Add(scheduleLookaheadWindow))
			st.nextScheduleAt = now.Add(s.scheduleInterval)
			if fetchErr != nil && res.NextPollAt.After(now) {
				st.nextScheduleAt = res.NextPollAt
			}
			if fetchErr == nil {
				st.replaceSchedule(res.Events)
				refreshed = true
			}
		}
		// A favorites change can open a window from the last schedule without
		// spending another discovery request.
		if refreshed || !slices.Equal(st.matchedFavorites, feedFavs) {
			s.ingestSchedule(ctx, fk, feedFavs, favs, st, now)
			st.matchedFavorites = feedFavs
		}
		considerWake(st.nextScheduleAt)

		// 2. Active window check: poll ONLY events inside [start - 15m, final].
		openIDs, earliestUpcoming := s.openAndUpcomingForFeed(fk, now)
		if len(openIDs) == 0 {
			considerWake(earliestUpcoming)
			continue
		}

		// Respect poll backoff for this feed.
		s.mu.Lock()
		due := st.nextPollAt.IsZero() || !now.Before(st.nextPollAt)
		scheduledNext := st.nextPollAt
		s.mu.Unlock()
		if !due {
			considerWake(earliestUpcoming)
			considerWake(scheduledNext)
			continue
		}

		res, pollErr := s.poller.PollEvents(ctx, fk.pluginID, fk.feedID, openIDs)
		pollInterval := max(s.minPollInterval, effectivePollInterval(FeedInfo{}, res.NextPollSec))
		s.mu.Lock()
		if pollErr != nil {
			st.consecutiveErrors++
			pollInterval = max(s.minPollInterval, errorBackoff(s.minPollInterval, st.consecutiveErrors, 0))
		} else {
			st.consecutiveErrors = 0
		}
		st.lastPoll = now
		st.nextPollAt = res.NextPollAt
		if st.nextPollAt.IsZero() {
			st.nextPollAt = s.now().Add(pollInterval)
		}
		scheduledNext = st.nextPollAt
		s.mu.Unlock()

		if pollErr == nil {
			s.ingestPollEvents(ctx, fk, st, feedFavs, favs, res.Events, now)
		}

		// Re-check whether any windows remain open after processing poll updates
		// (for example, if the final whistle just blew, stop polling immediately).
		remainingOpen, nextUpcoming := s.openAndUpcomingForFeed(fk, now)
		if len(remainingOpen) > 0 {
			considerWake(scheduledNext)
		}
		considerWake(nextUpcoming)
	}

	return nextWake, hasWake, nil
}

func (s *AlertScheduler) feedState(fk feedKey) *feedScheduleState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.feeds[fk]
	if !ok {
		st = &feedScheduleState{schedule: make(map[string]core.LiveEvent), undatedStarts: make(map[string]time.Time)}
		s.feeds[fk] = st
	}
	return st
}

func (st *feedScheduleState) replaceSchedule(events []core.LiveEvent) {
	schedule := make(map[string]core.LiveEvent, len(events))
	for _, ev := range events {
		if ev.ID == "" {
			continue
		}
		if previous := st.schedule[ev.ID]; IsStaleUpdate(previous.UpdatedAt, ev.UpdatedAt) {
			ev = previous
		}
		schedule[ev.ID] = ev
	}
	for id := range st.undatedStarts {
		if _, present := schedule[id]; !present {
			delete(st.undatedStarts, id)
		}
	}
	st.schedule = schedule
}

func matchesAnyFavorite(ev core.LiveEvent, favorites []ParsedEntityKey) bool {
	for _, key := range favorites {
		if EventMatchesEntityKey(ev, key) {
			return true
		}
	}
	return false
}

func (s *AlertScheduler) ingestSchedule(
	ctx context.Context,
	fk feedKey,
	feedFavs []ParsedEntityKey,
	allFavs []EntityFavorite,
	st *feedScheduleState,
	now time.Time,
) {
	var matchingLive []core.LiveEvent
	s.mu.Lock()
	for id, w := range s.windows {
		if w.feed == fk && !matchesAnyFavorite(w.event, feedFavs) {
			delete(s.windows, id)
		}
	}
	for _, ev := range st.schedule {
		s.updateWindowLocked(fk, st, feedFavs, ev, now)
		if !matchesAnyFavorite(ev, feedFavs) {
			continue
		}
		if ev.Status.State == core.LiveEventStateIn && s.engine != nil {
			matchingLive = append(matchingLive, ev)
		} else if s.seedScheduleEvent != nil {
			s.seedScheduleEvent(ev)
		}
	}
	s.mu.Unlock()

	if len(matchingLive) > 0 {
		_ = s.engine.ProcessEventsWithFavorites(ctx, matchingLive, allFavs)
	}
}

func (s *AlertScheduler) ingestPollEvents(ctx context.Context, fk feedKey, st *feedScheduleState, feedFavs []ParsedEntityKey, allFavs []EntityFavorite, polled []core.LiveEvent, now time.Time) {
	var updates []core.LiveEvent
	s.mu.Lock()
	for _, ev := range polled {
		w := s.windows[ev.ID]
		if w == nil || w.feed != fk || IsStaleUpdate(w.event.UpdatedAt, ev.UpdatedAt) {
			continue
		}
		if s.engine != nil && s.engine.hasNewerRevision(ev) {
			continue
		}
		st.schedule[ev.ID] = ev
		s.updateWindowLocked(fk, st, feedFavs, ev, now)
		if s.engine != nil {
			updates = append(updates, ev)
		}
	}
	s.mu.Unlock()
	if len(updates) > 0 {
		_ = s.engine.ProcessEventsWithFavorites(ctx, updates, allFavs)
	}
}

func (s *AlertScheduler) updateWindowLocked(fk feedKey, st *feedScheduleState, feedFavs []ParsedEntityKey, ev core.LiveEvent, now time.Time) {
	if w := s.windows[ev.ID]; w != nil && IsStaleUpdate(w.event.UpdatedAt, ev.UpdatedAt) {
		return
	}
	if isTerminalEventState(ev.Status.State) || !matchesAnyFavorite(ev, feedFavs) {
		delete(s.windows, ev.ID)
		return
	}
	start := parseEventTime(ev.Start)
	if start.IsZero() {
		start = st.undatedStarts[ev.ID]
		if start.IsZero() {
			start = now
			if w := s.windows[ev.ID]; w != nil {
				start = w.start
			}
			st.undatedStarts[ev.ID] = start
		}
	} else {
		delete(st.undatedStarts, ev.ID)
	}
	wEnd := start.Add(s.maxWindowAge)
	if !now.Before(wEnd) {
		delete(s.windows, ev.ID)
		return
	}
	s.windows[ev.ID] = &trackedAlertWindow{
		event: ev, feed: fk, start: start,
		windowStart: start.Add(-AlertWindowLeadTime),
		windowEnd:   wEnd,
	}
}

func (s *AlertScheduler) openAndUpcomingForFeed(fk feedKey, now time.Time) (openIDs []string, earliestUpcoming time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, w := range s.windows {
		if w.feed != fk {
			continue
		}
		if !now.Before(w.windowEnd) {
			delete(s.windows, id)
			continue
		}
		if !now.Before(w.windowStart) {
			openIDs = append(openIDs, id)
		} else if earliestUpcoming.IsZero() || w.windowStart.Before(earliestUpcoming) {
			earliestUpcoming = w.windowStart
		}
	}
	sort.Strings(openIDs)
	return openIDs, earliestUpcoming
}

// ActiveWindowCount reports the number of currently tracked upcoming or open
// alert windows (for diagnostics and tests).
func (s *AlertScheduler) ActiveWindowCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.windows)
}
