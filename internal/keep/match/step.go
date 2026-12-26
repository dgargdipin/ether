// Package match matches kept titles and optionally requests one add.
package match

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Sources supplies the catalogue, resolver.SearchForKeep and debrid.KeepInventories.
// Always supply RemovalStarted. With Add, supply the installation ID, Claim
// and Download from the inverse of the server's cached-only setting.
// MemberHealth reads existing evidence for one exact member, never samples articles.
type Sources struct {
	ResumeSelection   func(context.Context, string, debrid.KeepResume) error
	Add               func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error)
	Claim             func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error)
	RemovalStarted    func(context.Context, string, string, string) (bool, error)
	InstallID         string
	Download          func() bool
	Store             *keep.Store
	Vault             vault.Store
	Title             func(context.Context, core.RatingKey) (*core.Title, error)
	Search            func(context.Context, *core.Title, string) ([]core.Release, error)
	Inventories       func(context.Context) []debrid.KeepInventory
	UsenetFingerprint string
	MemberHealth      func(context.Context, vault.Key, vault.Member) (vault.Health, time.Time)
}

// LeaderPass uses the runner's fenced store for dispatch and selection.
func (s Sources) LeaderPass(store *keep.Store) runner.Step {
	s.Store = store
	return s.NewPass()
}

// NewPass returns one sequential step for the runner's five-minute window.
func (s Sources) NewPass() runner.Step {
	return s.newPass()
}

func (s Sources) newPass() *pass {
	invalid := s.Store == nil || s.Title == nil || s.Search == nil || s.RemovalStarted == nil || s.Add != nil && (s.Claim == nil || s.InstallID == "")
	return &pass{invalid: invalid, Sources: s, results: make(map[request]decision), details: make(map[itemKey][]debrid.KeepFile)}
}

type request struct {
	title           core.RatingKey
	profile, choice string
	picked          bool
}
type pass struct {
	Sources
	invalid                  bool
	reload                   map[string]bool
	loaded                   bool
	readAt                   time.Time
	accounts                 []debrid.KeepInventory
	results                  map[request]decision
	details                  map[itemKey][]debrid.KeepFile
	detailBytes, resultBytes int
}

// Resume carries source identity across a wait. Next advances through the
// ordered detail probes when a large account needs multiple bounded reads.
type Resume struct {
	Version    int    `json:"v"`
	Source     string `json:"source"`
	Release    string `json:"release"`
	Next       int    `json:"next,omitempty"`
	Offset     int    `json:"offset,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
	Pending    bool   `json:"pending,omitempty"`
	Uncertain  bool   `json:"uncertain,omitempty"`
	Unverified bool   `json:"unverified,omitempty"`
	// ShareWaits counts consecutive passes that waited for a spent Keep
	// share; a complete search resets it.
	ShareWaits int `json:"share_waits,omitempty"`
}

func (r Resume) encode() string {
	if r == (Resume{}) {
		return ""
	}
	b, _ := json.Marshal(r)
	return string(b)
}

type decision struct {
	result     runner.Result
	candidates []core.Release // only for the current job, never cached
	hold       keep.Hold
	binding    keep.Binding
	routes     []keep.Route
	// private records how the durable torrent record was written. A
	// decision made as public is stale once the hash is seen private.
	private bool
	// capped marks a decision made on a share-limited search after
	// maxShareWaits: it is never cached for another job.
	capped bool
}

func (d decision) publish(ctx context.Context, tx *keep.Store, j keep.Job) error {
	if err := tx.Publish(ctx, j, d.hold, d.routes[0], d.binding); err != nil {
		return err
	}
	if len(d.routes) == 1 {
		return nil
	}
	h, err := tx.PutHold(ctx, d.hold)
	if err != nil {
		return err
	}
	for _, r := range d.routes[1:] {
		r.HoldID = h.ID
		if err := tx.PutRoute(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func current(accounts []debrid.KeepInventory) bool {
	for _, a := range accounts {
		if a.Current != nil && !a.Current() {
			return false
		}
	}
	return true
}

func (p *pass) Run(ctx context.Context, j keep.Job) (out runner.Result) {
	if p.invalid {
		return runner.Result{Err: runner.Permanent(errors.New("keep: incomplete matcher sources"))}
	}
	if core.ExplicitPlay(ctx) {
		return runner.Result{Err: core.ErrSourceUnavailable}
	}
	stepCtx, stop := context.WithTimeout(ctx, 90*time.Second)
	// Reads carry the read-only mark. AcquireForKeep supplies its own lane.
	ctx = core.WithIndexerPurpose(core.WithKeptBackground(stepCtx), core.IndexerPurposeKeep)
	defer stop()
	defer func() {
		if out.Settle != nil && stepCtx.Err() != nil {
			// The runner still checks its own context and lease. These
			// receipts need no publication or further provider evidence.
			switch out.Settle.Receipt.Outcome {
			case keep.ReceiptUnsent, keep.ReceiptRejected, keep.ReceiptFailed:
				return
			}
			out = runner.Result{Err: stepCtx.Err(), Release: out.Release}
		}
	}()
	k, err := p.Store.Get(ctx, j.KeepID)
	if errors.Is(err, keep.ErrNotFound) {
		return runner.Result{Err: runner.Permanent(err)}
	}
	if err != nil {
		return runner.Result{Err: err}
	}
	// The ordinary matcher treats a torrent waiting for selection as
	// downloading. Finish our own selection before that exit, using the
	// original target even if the release has left the search results.
	if p.Add != nil || p.ResumeSelection != nil {
		open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
		if err != nil {
			return runner.Result{Err: err}
		}
		for _, d := range open {
			if d.Unreadable {
				continue
			}
			if d.Private {
				core.NotePrivateHashes(ctx, []string{d.ContentKey})
			}
			if p.ResumeSelection != nil && j.Kind != keep.JobPutBack && j.Adds > 0 && d.JobID == j.ID && d.State == keep.DispatchResumeReady && d.Charged {
				return p.resume(stepCtx, j, d)
			}
		}
	}
	key := request{title: j.TitleKey, profile: k.Profile}
	var prior Resume
	picked := j.Reason == keep.ReasonPicked
	key.picked = picked
	if j.ResumeRelease != "" {
		if json.Unmarshal([]byte(j.ResumeRelease), &prior) != nil {
			prior = Resume{}
		}
	}
	if picked && (prior.Version != 1 || prior.Release == "" || prior.Source == "") {
		// Only a new pick or Clear can replace an unusable identity.
		return runner.Result{Err: runner.Permanent(core.ErrSourceUnavailable)}
	}
	if picked || prior.Prefix != "" {
		key.choice = j.ResumeRelease
	}
	if !current(p.accounts) {
		*p = *p.newPass()
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	d, ok := p.results[key]
	if ok && d.hold.Protocol == core.ProtocolUsenet && len(d.routes) > 0 && now.Sub(d.hold.VerifiedAt) >= memberFreshness {
		ok = false
	}
	if !ok {
		t, err := p.Title(ctx, j.TitleKey)
		if errors.Is(err, core.ErrNotFound) {
			return runner.Result{Err: runner.Permanent(err)}
		}
		if err != nil {
			return runner.Result{Err: err}
		}
		if t == nil || t.Key != j.TitleKey {
			// Missing from the catalogue: wait for a change, not a timer.
			return runner.Result{Err: runner.Permanent(core.ErrNotFound)}
		}
		if t.IsFutureRelease(now) {
			return runner.Result{Verdict: runner.Unreleased, ReleaseDate: t.Released}
		}
		mctx, coverage := core.WithSearchCoverage(ctx)
		d = p.match(mctx, t, k.Profile, prior, picked, now)
		// Keep's own refusals the search met, recorded with the verdict.
		d.result.Coverage = strings.Join(coverage.KeepCoverage(), ",")
		if ctx.Err() != nil {
			return runner.Result{Err: ctx.Err()}
		}
		if !current(p.accounts) {
			return runner.Result{Verdict: runner.AccountUnreadable}
		}
		if p.Add != nil && d.result.Verdict == runner.AwaitingAdd && j.Kind != keep.JobPutBack {
			return p.execute(stepCtx, j, t, d, now)
		}
		// Cache decisions, never raw search responses, account links or payloads.
		if d.candidates == nil && len(p.results) < 512 && d.result.Err == nil && !d.capped {
			cost := len(key.profile) + len(key.choice) + len(d.result.ResumeRelease) + len(d.hold.Name) + len(d.hold.ReleaseID)
			for _, r := range d.routes {
				for _, path := range r.Selection.Paths {
					cost += len(path) + 16
				}
			}
			for _, a := range d.result.Attempts {
				cost += len(a.ReleaseID) + 64
			}
			if cost+p.resultBytes <= 8<<20 {
				p.results[key] = d
				p.resultBytes += cost
			}
		}
	}
	r := d.result
	if p.Add != nil && len(j.Attempts) != 0 {
		r.Attempts = filterAttempts(r.Attempts, terminal(j))
	}
	if len(d.routes) > 0 {
		// Bridge the gap between verification and the durable binding. A cached
		// decision can outlive its first binding, for example after Unkeep.
		r.Release = vault.Hold(p.Vault, d.hold.VaultKey)
		if !p.verified(ctx, d) {
			r.Release()
			delete(p.results, key)
			resume := d.result.ResumeRelease
			if d.capped {
				resume = prior.encode() // the share is still spent: keep the count
			}
			return runner.Result{Err: vault.ErrPayloadMissing, ResumeRelease: resume}
		}
		if d.hold.Protocol == core.ProtocolTorrent {
			r.Settle, r.Err = p.adopt(ctx, j, d)
			if r.Err != nil {
				r.Verdict = runner.Retry
				return r
			}
			if r.Settle != nil {
				return r
			}
		}
		check := d.publicationCheck(p.accounts)
		r.Publish = func(ctx context.Context, tx *keep.Store, j keep.Job) error {
			if err := check(); err != nil {
				return err
			}
			return d.publish(ctx, tx, j)
		}
	}
	return r
}

func (p *pass) verified(ctx context.Context, d decision) bool {
	key := vault.Key(d.hold.VaultKey)
	rec, err := p.Vault.Get(ctx, key)
	return err == nil && rec != nil && rec.Key == key && (d.hold.Protocol != core.ProtocolTorrent || covers(rec, key, d.binding) && p.privacyHolds(ctx, d))
}

func (d decision) publicationCheck(accounts []debrid.KeepInventory) func() error {
	return func() error {
		if !current(accounts) || d.hold.Protocol == core.ProtocolTorrent && !d.private && core.PrivateHashSeen(d.hold.ContentKey) {
			return keep.ErrStale
		}
		return nil
	}
}

// privacyHolds rechecks a torrent decision, cached ones included, against
// the current vault entry and hash record before it is offered for
// publication: a dead copy is never bound, and a copy decided as public is
// redecided once anything marks it private.
func (p *pass) privacyHolds(ctx context.Context, d decision) bool {
	entry, err := p.Vault.Entry(ctx, vault.Key(d.hold.VaultKey))
	if err != nil || entry.Health == vault.HealthDead {
		return false
	}
	return d.private || !entry.Private && !core.PrivateHashSeen(d.hold.ContentKey)
}

const (
	maxCandidates = 128
	maxDetails    = 16
)

// maxShareWaits bounds the passes a title waits for a spent Keep share.
// After that many consecutive resets it settles on the sources it has.
const maxShareWaits = 3

func (p *pass) match(ctx context.Context, t *core.Title, profile string, prior Resume, picked bool, now time.Time) (d decision) {
	rows, searchErr := p.Search(ctx, t, profile)
	// A search that missed only gaps waits until the earliest one ends,
	// at most a day, spread a little so titles do not wake together.
	var gap *core.KeepGapError
	shareWait, capped := false, false
	if errors.As(searchErr, &gap) {
		if gap.Share && prior.ShareWaits >= maxShareWaits {
			searchErr = nil
			capped = true
		} else {
			wait := min(gap.Until.Sub(now), 24*time.Hour)
			if wait < 0 {
				wait = 0
			}
			wait += rand.N(min(wait/32, 5*time.Minute) + time.Second)
			searchErr = &core.KeepGapError{Until: now.Add(wait), Share: gap.Share, Err: gap.Err}
			shareWait = gap.Share
		}
	}
	if searchErr == nil && prior.ShareWaits > 0 {
		// A complete search ends a run of share waits, whatever it decides.
		defer func() {
			if d.result.ResumeRelease == "" {
				// Keep the cursor (or the pick) the pass left in place.
				cleared := prior
				cleared.ShareWaits = 0
				if cleared == (Resume{}) {
					cleared.Version = 1
				}
				d.result.ResumeRelease = cleared.encode()
			}
		}()
	}
	if capped {
		// The share is still spent. A pass that settles on the sources at
		// hand ends the run of waits above; one that retries or continues
		// keeps the count, so the next pass settles on them too.
		defer func() {
			d.capped = true
			if d.result.Err == nil && d.result.Verdict != runner.Retry {
				return
			}
			kept := prior
			if d.result.ResumeRelease != "" {
				kept = Resume{}
				if json.Unmarshal([]byte(d.result.ResumeRelease), &kept) != nil {
					kept = prior
				}
			}
			kept.ShareWaits = prior.ShareWaits
			d.result.ResumeRelease = kept.encode()
		}()
	}
	if picked {
		rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
			return prior.Version != 1 || r.ID != prior.Release || r.IndexerID != prior.Source
		})
	}
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
		// Private torrents match as Play would use them; Usenet is unchanged.
		return r.ID == "" || r.Protocol == core.ProtocolUsenet && r.Private || r.Protocol != core.ProtocolTorrent && r.Protocol != core.ProtocolUsenet
	})
	var best Resume
	if len(rows) != 0 {
		best = Resume{Version: 1, Source: rows[0].IndexerID, Release: rows[0].ID}
	}
	var attempts []keep.Attempt
	var issue error
	var pending, missing, unverified bool
	budget := probes{left: maxDetails, prefix: sha256.New()}
	// A cursor is a performance hint, never authority to reuse a match.
	// Reject it if the ordered candidates or account items have changed.
	start := 0
	if prior.Version == 1 && prior.Prefix != "" && prior.Offset >= 0 && prior.Offset < len(rows) && prior.Next >= 0 {
		start = prior.Offset
		budget.skip = prior.Next
		budget.want = prior.Prefix
		pending = prior.Pending
		missing = prior.Uncertain
		unverified = prior.Unverified
	}
	reset := func() decision {
		// Only a complete search can invalidate a previous cursor.
		r := runner.Result{Err: searchErr}
		if searchErr == nil {
			r.ResumeRelease = best.encode()
		} else if shareWait {
			// The cursor stays for the next complete search; the wait counts.
			waited := prior
			waited.ShareWaits++
			r.ResumeRelease = waited.encode()
		}
		return decision{result: r}
	}
	for i, r := range rows {
		if r.Protocol == core.ProtocolTorrent && (!p.loaded || len(p.reload) > 0) {
			if err := p.load(ctx, now); err != nil {
				return decision{result: runner.Result{Err: err}}
			}
		}
		budget.candidate(r, p.accounts)
		if i < start {
			continue
		}
		if i == start && budget.skip == 0 && budget.want != "" && budget.digest() != budget.want {
			return reset()
		}
		if i >= start+maxCandidates {
			best.Offset, best.Prefix = i, budget.digest()
			budget.exhausted = true
			break
		}
		if ctx.Err() != nil {
			return decision{result: runner.Result{Err: ctx.Err()}}
		}
		var d decision
		var outcome string
		var err error
		switch r.Protocol {
		case core.ProtocolTorrent:
			d, outcome, err = p.torrent(ctx, t, r, &budget, now)
		case core.ProtocolUsenet:
			d, outcome, err = p.usenet(ctx, t, r, now)
		default:
			continue
		}
		attempts = append(attempts, keep.Attempt{ReleaseID: r.ID, Outcome: outcome})
		if outcome == "matched" {
			if picked {
				d.binding.BoundBy = keep.BoundByPick
			}
			d.result = runner.Result{Verdict: runner.Matched, Attempts: attempts}
			return d
		}
		if outcome == "pending" {
			pending = true
		}
		if outcome == "health-unverified" || r.Protocol == core.ProtocolUsenet && outcome == "missing" {
			unverified = true
		} else if outcome == "missing" {
			missing = true
		}
		if err != nil {
			if outcome == "missing" {
				return decision{result: runner.Result{Attempts: attempts, Err: errors.Join(searchErr, issue, err)}}
			}
			issue = errors.Join(issue, err)
			// An incomplete account list still permits positive evidence. An
			// unread detail could itself be the higher ranked match.
			if budget.detailFailed {
				break
			}
		}
		if budget.invalid || budget.skip > 0 {
			return reset()
		}
		if budget.exhausted {
			best.Offset, best.Next, best.Prefix = i, budget.position, budget.digest()
			break
		}
	}
	result := runner.Result{Attempts: attempts}
	if issue != nil || searchErr != nil {
		result.Err = errors.Join(issue, searchErr)
		if issue != nil && !errors.Is(result.Err, core.ErrWaitingForSlot) && core.SourceRetryAt(result.Err).IsZero() {
			result.Verdict = runner.AccountUnreadable
		}
		if shareWait && issue == nil {
			waited := prior
			waited.ShareWaits++
			result.ResumeRelease = waited.encode()
		}
		return decision{result: result}
	}
	if budget.exhausted {
		best.Pending = pending
		best.Unverified = unverified
		best.Uncertain = missing
	}
	if budget.exhausted || prior.Prefix != "" {
		result.ResumeRelease = best.encode()
	}
	switch {
	case budget.exhausted:
		result.Verdict = runner.Retry
	case pending:
		result.Verdict = runner.Downloading
	case missing:
		result.Verdict = runner.Retry
	case unverified:
		result.Verdict = runner.Unverified
		result.ResumeRelease = best.encode()
	default:
		result.Verdict = runner.AwaitingAdd
		if p.Add != nil {
			d.candidates = rows
		}
		result.ResumeRelease = best.encode()
	}
	d.result = result
	return d
}

// A later match must see the changed account through all its aliases.
// Decisions can depend on a miss anywhere. Keep unrelated file details.
func (p *pass) changed(fp string) {
	clear(p.results)
	p.resultBytes = 0
	if p.reload == nil {
		p.reload = make(map[string]bool)
	}
	p.reload[fp] = true
	for k, files := range p.details {
		if k.fp == fp {
			delete(p.details, k)
			for _, f := range files {
				p.detailBytes -= len(f.Path) + 32
			}
		}
	}
}

func (p *pass) load(ctx context.Context, now time.Time) error {
	if !p.loaded && p.Inventories != nil {
		p.accounts = p.Inventories(ctx)
		p.readAt = now
	}
	for i, a := range p.accounts {
		if p.loaded && p.reload[a.Fingerprint] {
			if a.Refresh == nil {
				return debrid.ErrListIncomplete
			}
			a = a.Refresh(ctx)
			p.accounts[i] = a
		}
		if a.Files == nil && p.Add != nil && a.Err == nil {
			return debrid.ErrListIncomplete
		}
	}
	clear(p.reload)
	p.loaded = true
	return nil
}

type itemKey struct{ provider, fp, hash, id string }
type probes struct {
	left, skip, position             int
	exhausted, invalid, detailFailed bool
	prefix, items                    hash.Hash
	want                             string
}

func (b *probes) candidate(r core.Release, accounts []debrid.KeepInventory) {
	b.position = 0
	// Bind even a skipped release to all relevant inventory rows. Include
	// empty lists, pending downloads and partial reads, not just detail hits.
	b.items = sha256.New()
	enc := json.NewEncoder(b.prefix)
	hash := r.TorrentInfoHash()
	_ = enc.Encode([]string{r.IndexerID, r.ID, r.Protocol, hash, r.ContentID})
	if r.Protocol == core.ProtocolTorrent {
		for _, a := range accounts {
			_ = enc.Encode([]string{a.ProviderID, a.Fingerprint})
			_ = enc.Encode(a.Err != nil)
			_ = enc.Encode(a.Items[hash])
		}
	}
}

func (b *probes) note(k itemKey) {
	_ = json.NewEncoder(b.items).Encode([]string{k.provider, k.fp, k.hash, k.id})
}
func (b *probes) digest() string {
	data := b.prefix.Sum(nil)
	if b.position > 0 {
		data = b.items.Sum(data)
	}
	return hex.EncodeToString(data)
}

func (p *pass) files(ctx context.Context, a debrid.KeepInventory, hash, id string, b *probes) ([]debrid.KeepFile, error) {
	key := itemKey{a.ProviderID, a.Fingerprint, hash, id}
	if b.skip > 0 {
		b.skip--
		b.position++
		b.note(key)
		if b.skip == 0 && b.digest() != b.want {
			b.invalid = true
		}
		return nil, nil
	}
	if f, ok := p.details[key]; ok {
		b.note(key)
		b.position++
		return f, nil
	}
	if b.left == 0 {
		b.exhausted = true
		return nil, nil
	}
	b.note(key)
	b.position++
	b.left--
	if a.Files == nil {
		return nil, debrid.ErrListIncomplete
	}
	f, err := a.Files(ctx, hash, id)
	if err == nil && len(p.details) < 1024 {
		size := 0
		for _, file := range f {
			size += len(file.Path) + 32
		}
		if size+p.detailBytes <= 8<<20 {
			p.details[key] = f
			p.detailBytes += size
		}
	}
	return f, err
}

func torrentHash(hash string) bool {
	if len(hash) != 40 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func (p *pass) torrent(ctx context.Context, t *core.Title, r core.Release, b *probes, now time.Time) (decision, string, error) {
	hash := r.TorrentInfoHash()
	if !torrentHash(hash) {
		return decision{}, "no-hash", nil
	}
	var issue error
	var pending bool
	var d decision
	var payload []debrid.KeepFile
	for _, a := range p.accounts {
		if a.Err != nil {
			issue = errors.Join(issue, a.Err)
		}
		if a.Fingerprint == "" || a.ProviderID == "" {
			if issue == nil {
				issue = debrid.ErrListIncomplete
			}
			continue
		}
		for _, it := range a.Items[hash] {
			if ctx.Err() != nil {
				return decision{}, "unreadable", ctx.Err()
			}
			if it.Pending {
				pending = true
				continue
			}
			files, err := p.files(ctx, a, hash, it.ID, b)
			if b.exhausted || b.invalid {
				break
			}
			if err != nil {
				b.detailFailed = true
				issue = errors.Join(issue, err)
				continue
			}
			if d.addItem(t, r, a, it.ID, files, now) && len(d.routes) == 1 {
				payload = files
			}
		}
		if b.exhausted || b.invalid {
			break
		}
	}
	if len(d.routes) > 0 {
		err := p.describe(ctx, &d, r, payload, now)
		if errors.Is(err, vault.ErrDead) {
			return decision{}, "not-held", nil
		}
		if errors.Is(err, vault.ErrPayloadMissing) {
			return decision{}, "missing", nil
		}
		if err != nil {
			// A failed vault read is retryable and must not let a lower
			// ranked candidate bind in its place.
			return decision{}, "missing", err
		}
		return d, "matched", nil
	}
	if pending {
		return decision{}, "pending", issue
	}
	if issue != nil {
		return decision{}, "unreadable", issue
	}
	return decision{}, "not-held", nil
}

func (d *decision) addItem(t *core.Title, r core.Release, a debrid.KeepInventory, id string, files []debrid.KeepFile, now time.Time) bool {
	if len(files) == 0 {
		return false
	}
	choice, selection, ok := choose(t, r, files)
	if !ok {
		return false
	}
	if len(d.routes) == 0 {
		d.binding = keep.Binding{FilePath: choice.Path, FileSize: choice.Size, BoundBy: keep.BoundByMatch}
	}
	if choice.Path != d.binding.FilePath || choice.Size != d.binding.FileSize {
		return false
	}
	d.routes = append(d.routes, keep.Route{ProviderID: a.ProviderID, AccountFP: a.Fingerprint, ItemID: id, Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: selection, SeenAt: now})
	return true
}

func (p *pass) describe(ctx context.Context, d *decision, r core.Release, files []debrid.KeepFile, now time.Time) error {
	r.InfoHash = r.TorrentInfoHash()
	key, private, err := p.descriptor(ctx, r, files, d.binding)
	if err != nil {
		return err
	}
	d.private = private
	d.hold = keep.Hold{ReleaseID: r.ID, Protocol: core.ProtocolTorrent, ContentKey: r.InfoHash, Name: r.Name, Size: r.Size, VaultKey: string(key), VerifiedAt: now}
	return nil
}
