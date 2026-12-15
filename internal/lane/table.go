package lane

// Action is what a gate is deciding.
type Action uint8

const (
	// Debrid account gate.
	Add            Action = iota // a new account item, a file selection or a Debridge stream
	CachedAcquire                // cached content without an account item (Premiumize)
	Download                     // start an uncached download
	ListRead                     // read the account list over the network
	SharedListRead               // join or start the shared background list read
	ListWarm                     // warm account lists as a search runs
	Wait                         // queue at the account pacer (Waits) or yield (Yields)
	OnDemand                     // open or renew an add-on's on-demand stream
	PlayHints                    // ask cache-hint plugins at Play
	SearchHints                  // ask cache-hint plugins after a search
	SeasonPacks                  // an extra season-pack search with cache checks
	// Indexer budgets.
	Share      // the daily share a search is held to
	GrabShare  // the daily share a grab is held to
	Ceiling    // held to the background ceiling
	Pace       // indexer pacer class: foreground (Waits) or background (Yields)
	LiveSearch // send a live search rather than reuse answers
	Rescue     // a second-pass rescue search
	Grab       // download an NZB
	Burst      // a parallel fallback burst
	numActions
)

var actionNames = [numActions]string{
	"add", "cached-acquire", "download", "list-read", "shared-list-read", "list-warm", "wait",
	"on-demand", "play-hints", "search-hints", "season-packs",
	"share", "grab-share", "ceiling", "pace", "live-search", "rescue", "grab", "burst",
}

func (a Action) String() string { return nameOf(actionNames[:], a) }

// Class is the kind of provider behind a request.
type Class uint8

const (
	AddOnly         Class = iota // the add is the cache check: Real-Debrid, AllDebrid, Debrid-Link
	CacheChecked                 // a cache check, then an add: TorBox, Offcloud
	NoItem                       // serves cached content without an account item: Premiumize
	StreamProvision              // Debridge stream provisioning
	PluginProvider               // a plugin debrid provider
	Indexer                      // an indexer
	numClasses
)

var classNames = [numClasses]string{"add-only", "cache-checked", "no-item", "stream-provision", "plugin", "indexer"}

func (c Class) String() string { return nameOf(classNames[:], c) }

// Cell is a table entry. A conditional cell resolves against the Read.
type Cell uint8

const (
	unset Cell = iota // a cell the table forgot; the completeness test fails on it
	No
	Yes
	Waits
	Yields
	ShareNone   // no speculative share at this site
	ShareWarm   // the 10% warm-up share
	ShareDetail // the 15% detail-page share
	// Conditional cells.
	WhenLive        // Yes while the previous episode plays (Read.Live)
	WhenGranted     // Yes with the grant the site read (Read.Granted)
	WhenStreamGrant // Yes with a warm-up's granted stream or the owner's stream-check setting, never with no-streams
	UnlessNoStreams // Yes unless the caller forbids on-demand streams
	WhenBudgeted    // Yes for a background check (a budget hook)
	WhenDetail      // Yes for an attended detail page (Read.Detail)
	WhenExplicit    // Yes for an explicit Play
	UnlessCached    // Yes unless the site restricted the search to cached answers
	WhenPlaybackTag // Yes for the playback purpose tag
	WhenHintTag     // Yes for a purpose that asks hints, or a hint quota grant
	ShareByTag      // the share of the purpose tag: shares are purpose budgets
	numCells
)

var cellNames = [numCells]string{
	"unset", "no", "yes", "waits", "yields", "share-none", "share-warm", "share-detail",
	"when-live", "when-granted", "when-stream-grant", "unless-no-streams", "when-budgeted", "when-detail", "when-explicit", "unless-cached", "when-playback-tag", "when-hint-tag", "share-by-tag",
}

func (c Cell) String() string { return nameOf(cellNames[:], c) }

// Bool is a yes/no answer as a Cell.
func Bool(b bool) Cell {
	if b {
		return Yes
	}
	return No
}

// resolve turns a conditional cell into the answer for r.
func (c Cell) resolve(r Read) Cell {
	switch c {
	case WhenLive:
		return Bool(r.Live)
	case WhenGranted:
		return Bool(r.Granted)
	case WhenBudgeted:
		return Bool(r.Marks&MarkBackgroundCheck != 0)
	case WhenStreamGrant:
		return Bool(r.Marks&MarkNoStreams == 0 && (r.Granted || r.Marks&MarkStreamCheck != 0))
	case UnlessNoStreams:
		return Bool(r.Marks&MarkNoStreams == 0)
	case WhenDetail:
		return Bool(r.Detail)
	case WhenExplicit:
		return Bool(r.Marks&MarkExplicitPlay != 0)
	case UnlessCached:
		return Bool(!r.CachedOnly)
	case WhenPlaybackTag:
		return Bool(r.Purpose == PurposePlayback)
	case WhenHintTag:
		if r.CachedOnly {
			return No
		}
		switch r.Purpose {
		case PurposePlayback, PurposeDetail, PurposeConsole, PurposeRescue:
			return Yes
		}
		return Bool(r.Granted)
	case ShareByTag:
		return shareOfTag(r, false)
	}
	return c
}

type row = [numLanes]Cell

// addTable is the Add action by provider class. Today's behaviour, except
// rule 3 of the maintainer's decision: outside Play, Real-Debrid and
// AllDebrid allow no add an owner's ask could make ("Add now" does not
// exist yet). background-kept equals background in every cell.
var addTable = [numClasses]row{
	AddOnly:         {Play: Yes, Prepare: WhenLive, Ask: No, Background: No, BackgroundKept: No},
	CacheChecked:    {Play: Yes, Prepare: WhenLive, Ask: Yes, Background: No, BackgroundKept: No},
	NoItem:          {Play: Yes, Prepare: WhenLive, Ask: Yes, Background: No, BackgroundKept: No},
	StreamProvision: {Play: Yes, Prepare: WhenLive, Ask: Yes, Background: No, BackgroundKept: No},
	PluginProvider:  {Play: Yes, Prepare: WhenLive, Ask: Yes, Background: No, BackgroundKept: No},
	Indexer:         {Play: No, Prepare: No, Ask: No, Background: No, BackgroundKept: No},
}

// table is every other action; none depends on the provider class.
var table = [numActions]row{
	Add:            {}, // see addTable
	CachedAcquire:  {Play: Yes, Prepare: Yes, Ask: Yes, Background: Yes, BackgroundKept: Yes},
	Download:       {Play: Yes, Prepare: Yes, Ask: Yes, Background: No, BackgroundKept: No},
	ListRead:       {Play: Yes, Prepare: WhenLive, Ask: Yes, Background: No, BackgroundKept: No},
	SharedListRead: {Play: No, Prepare: No, Ask: No, Background: WhenBudgeted, BackgroundKept: WhenBudgeted},
	ListWarm:       {Play: WhenPlaybackTag, Prepare: WhenDetail, Ask: WhenPlaybackTag, Background: No, BackgroundKept: No},
	Wait:           {Play: Waits, Prepare: Yields, Ask: Waits, Background: Yields, BackgroundKept: Yields},
	OnDemand:       {Play: UnlessNoStreams, Prepare: WhenStreamGrant, Ask: UnlessNoStreams, Background: WhenStreamGrant, BackgroundKept: WhenStreamGrant},
	PlayHints:      {Play: WhenExplicit, Prepare: No, Ask: No, Background: No, BackgroundKept: No},
	SearchHints:    {Play: WhenHintTag, Prepare: WhenHintTag, Ask: WhenHintTag, Background: WhenHintTag, BackgroundKept: WhenHintTag},
	SeasonPacks:    {Play: Yes, Prepare: No, Ask: Yes, Background: No, BackgroundKept: No},
	Share:          {Play: ShareByTag, Prepare: ShareByTag, Ask: ShareByTag, Background: ShareByTag, BackgroundKept: ShareByTag},
	GrabShare:      {Play: ShareByTag, Prepare: ShareByTag, Ask: ShareByTag, Background: ShareByTag, BackgroundKept: ShareByTag},
	Ceiling:        {Play: No, Prepare: Yes, Ask: No, Background: Yes, BackgroundKept: Yes},
	Pace:           {Play: Waits, Prepare: Yields, Ask: Waits, Background: Yields, BackgroundKept: Yields},
	LiveSearch:     {Play: UnlessCached, Prepare: UnlessCached, Ask: UnlessCached, Background: UnlessCached, BackgroundKept: UnlessCached},
	Rescue:         {Play: UnlessCached, Prepare: No, Ask: UnlessCached, Background: No, BackgroundKept: No},
	Grab:           {Play: Yes, Prepare: WhenGranted, Ask: Yes, Background: WhenGranted, BackgroundKept: WhenGranted},
	Burst:          {Play: Yes, Prepare: WhenDetail, Ask: Yes, Background: No, BackgroundKept: No},
}

// Lookup returns the table's cell for lane l doing a on class c.
func Lookup(l Lane, a Action, c Class) Cell {
	if l >= numLanes || a >= numActions || c >= numClasses {
		return No
	}
	if a == Add {
		return addTable[c][l]
	}
	return table[a][l]
}

// shareOfTag is the speculative share of r's purpose tag: a detail page
// nobody waits on counts as a warm-up, an attended warm-up as playback, a
// speculative playback search as a warm-up; availability grabs share the
// warm-up allowance.
func shareOfTag(r Read, grab bool) Cell {
	unattended := r.Marks&(MarkUnattended|MarkSpeculative) != 0
	switch {
	case r.Purpose == PurposeDetail && unattended:
		return ShareWarm
	case r.Purpose == PurposeDetail:
		return ShareDetail
	case r.Purpose == PurposeWarmup && unattended:
		return ShareWarm
	case r.Purpose == PurposePlayback && r.Marks&MarkSpeculative != 0:
		return ShareWarm
	case r.Purpose == PurposeAvailability && grab:
		return ShareWarm
	}
	return ShareNone
}

// Decide is the table's answer for r, conditional cells resolved.
func Decide(r Read, a Action, c Class) Cell {
	cell := Lookup(r.Lane, a, c)
	if cell == ShareByTag {
		return shareOfTag(r, a == GrabShare)
	}
	return cell.resolve(r)
}
