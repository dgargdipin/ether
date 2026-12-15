package lane

import (
	"runtime"
	"sync/atomic"
	"time"
)

// Site is one place a gate decides today. Every site reports its own
// answer with Shadow.
type Site uint8

const (
	SiteCallAdd           Site = iota // debrid call(): add, select, Debridge stream
	SitePacedAdd                      // debrid pacedCall: paced add
	SiteAcquireAdd                    // debrid acquireOn: no account item known
	SiteAcquireCached                 // debrid acquireOn: cached acquire without an item
	SiteAcquireReadd                  // debrid acquireOn: re-add after the item is gone
	SiteADAcquire                     // AllDebrid Acquire without an id
	SiteRDFindOther                   // Real-Debrid findOther, standing in for an add
	SiteRDFind                        // Real-Debrid Find: full list read
	SiteRDFindSince                   // Real-Debrid deeper list page
	SiteADFind                        // AllDebrid Find: list read
	SiteFindBackground                // TorBox and Debrid-Link shared background read
	SiteQueue                         // debrid QueueDownload
	SiteAcquireCachedOnly             // debrid acquireOn: uncached allowed
	SiteEntryAcquire                  // debrid account semaphore on a paced provider
	SiteReserve                       // debrid account pacer
	SiteRemembered                    // waiting on another caller's add of a hash
	SiteOnDemandOpen                  // add-on on-demand stream open
	SiteOnDemandRenew                 // add-on on-demand link renewal
	SiteListWarm                      // search-time account list warm
	SiteSeasonPack                    // extra season-pack search
	SiteHintsPlay                     // cache-hint plugins at Play
	SiteHintsSearch                   // cache-hint plugins after a search
	SiteShare                         // newznab speculative shares
	SiteCeiling                       // newznab background ceiling
	SitePace                          // newznab pacer class
	SiteCacheOnly                     // newznab cached-answers-only search
	SiteRescueClient                  // newznab client rescue
	SiteRescueManager                 // newznab manager rescue fan-out
	SiteGrab                          // newznab NZB grab
	SiteBurst                         // cardigann fallback burst
	numSites
)

var siteNames = [numSites]string{
	"debrid.call.add", "debrid.paced.add", "debrid.acquire.add", "debrid.acquire.cached",
	"debrid.acquire.readd", "debrid.ad.acquire", "debrid.rd.findother", "debrid.rd.find",
	"debrid.rd.findsince", "debrid.ad.find", "debrid.find.background", "debrid.queue",
	"debrid.acquire.cachedonly", "debrid.entry.acquire", "debrid.reserve", "debrid.remembered",
	"debrid.ondemand.open", "debrid.ondemand.renew", "debrid.listwarm", "debrid.seasonpack",
	"debrid.hints.play", "debrid.hints.search", "newznab.share", "newznab.ceiling", "newznab.pace",
	"newznab.cacheonly", "newznab.rescue.client", "newznab.rescue.manager", "newznab.grab",
	"cardigann.burst",
}

// siteChecks names the check each site makes today: the side of a
// difference the table is compared against.
var siteChecks = [numSites]string{
	"mayTrialAdd", "mayTrialAdd", "mayTrialAdd", "Premiumize cached check", "mayTrialAdd", "mayTrialAdd",
	"mayTrialAdd", "!lowPriority || mayTrialAdd", "!lowPriority || mayTrialAdd", "!lowPriority",
	"IsBackgroundCheck", "!IsBackgroundCheck", "!IsBackgroundCheck", "lowPriority", "lowPriority",
	"lowPriority", "OnDemandStreamsAllowed || OnDemandWarmGranted", "OnDemandStreamsAllowed",
	"!IsUnattendedSearch && purpose tag", "!SpeculativeIndexerWork", "explicitPlay",
	"CacheHintSearchPurpose", "usagePurpose", "backgroundSearch (caps override)", "backgroundSearch",
	"cacheOnlySearch", "!(SpeculativeIndexerWork || IsBackgroundCheck)", "!SpeculativeIndexerWork",
	"!backgroundSearch || SpeculativeGrabsAllowed", "!IsUnattendedSearch && !IsBackgroundCheck",
}

func (s Site) String() string { return nameOf(siteNames[:], s) }

// Shadow reports the answer a gate gave today (today) beside what the table
// says for r. It never blocks, takes no lock and touches no database: a
// match is one atomic add, except that a Play no marker vouches for is also
// counted and, when its key is due, has its caller's frames recorded; a
// difference is counted the same way. Either line goes to the logger
// goroutine (Run) without waiting, at most once an hour per distinct key.
// It never calls a predicate: the site passes the values it already
// computed.
func Shadow(site Site, r Read, a Action, c Class, today Cell) {
	if site >= numSites || r.Lane >= numLanes {
		return
	}
	table := Decide(r, a, c)
	if r.Lane == Play && !r.Marked {
		shadow.unmarked[site].Add(1)
		shadow.note(true, site, r, a, c, today, table)
	}
	if table == today {
		shadow.same[site][r.Lane].Add(1)
		return
	}
	shadow.differ[site][r.Lane].Add(1)
	shadow.note(false, site, r, a, c, today, table)
}

const (
	logEvery  = time.Hour
	slotCount = 1024 // distinct keys remembered for the hourly limit
	probes    = 8
	maxFrames = 8
)

// now is the clock behind the hourly limit; tests replace it.
var now = time.Now

var shadow = newRecorder()

type slot struct {
	key  atomic.Uint64
	due  atomic.Int64  // UnixNano before which the key stays quiet
	held atomic.Uint64 // repeats since the key's last line
}

type recorder struct {
	same, differ [numSites][numLanes]atomic.Uint64
	unmarked     [numSites]atomic.Uint64
	dropped      atomic.Uint64 // lines the logger had no room for
	overflow     atomic.Uint64 // keys beyond the fixed slot array
	slots        [slotCount]slot
	events       chan event
	running      atomic.Bool
}

func newRecorder() *recorder {
	return &recorder{events: make(chan event, 64)}
}

// event is one line for the logger: everything is a small value, the
// caller's stack is program counters only.
type event struct {
	unmarked     bool
	site         Site
	read         Read
	action       Action
	class        Class
	today, table Cell
	held         uint64
	frames       int
	pc           [maxFrames]uintptr
}

func packKey(unmarked bool, site Site, r Read, a Action, c Class, today, table Cell) uint64 {
	k := uint64(1)<<63 | uint64(table)<<1 | uint64(today)<<6 | uint64(c)<<11 | uint64(r.Purpose)<<14 |
		uint64(r.Marks)<<18 | uint64(r.Lane)<<29 | uint64(site)<<32 | uint64(a)<<37
	if unmarked {
		k |= 1
	}
	for i, on := range [...]bool{r.Live, r.Asked, r.Granted, r.CachedOnly} {
		if on {
			k |= 1 << (42 + i)
		}
	}
	return k
}

func (rc *recorder) slot(key uint64) *slot {
	h := key * 0x9e3779b97f4a7c15
	for i := range uint64(probes) {
		s := &rc.slots[(h>>54+i)%slotCount]
		switch k := s.key.Load(); {
		case k == key:
			return s
		case k == 0 && s.key.CompareAndSwap(0, key):
			return s
		case s.key.Load() == key:
			return s
		}
	}
	return nil
}

// note sends a line for the key when it is due. The caller's frames are
// read only after the key's hourly turn is claimed, so at most once per key
// per hour, whatever lock the caller holds. A full buffer seen before the
// claim leaves the turn unspent; a send that loses a race for the last
// place spends it.
func (rc *recorder) note(unmarked bool, site Site, r Read, a Action, c Class, today, table Cell) {
	s := rc.slot(packKey(unmarked, site, r, a, c, today, table))
	if s == nil {
		rc.overflow.Add(1)
		return
	}
	t := now().UnixNano()
	due := s.due.Load()
	if t >= due && len(rc.events) == cap(rc.events) {
		s.held.Add(1)
		rc.dropped.Add(1)
		return
	}
	if t < due || !s.due.CompareAndSwap(due, t+int64(logEvery)) {
		s.held.Add(1)
		return
	}
	ev := event{unmarked: unmarked, site: site, read: r, action: a, class: c, today: today, table: table, held: s.held.Swap(0)}
	ev.frames = runtime.Callers(3, ev.pc[:])
	select {
	case rc.events <- ev:
	default:
		s.held.Add(ev.held + 1)
		rc.dropped.Add(1)
	}
}

// Counts reports how many comparisons at site for lane l matched and
// differed so far.
func Counts(site Site, l Lane) (same, differ uint64) {
	if site >= numSites || l >= numLanes {
		return 0, 0
	}
	return shadow.same[site][l].Load(), shadow.differ[site][l].Load()
}

// Unmarked reports how many comparisons at site were a Play no marker
// vouched for.
func Unmarked(site Site) uint64 {
	if site >= numSites {
		return 0
	}
	return shadow.unmarked[site].Load()
}
