package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Coverage says how much of an account one Keep reading walked. The zero
// value grants no authority.
type Coverage uint8

const (
	// CoverageUnsupported: the provider has no listing Keep can read. No
	// request was made.
	CoverageUnsupported Coverage = iota
	// CoverageFailed: nothing usable was read (refusal, lookup or transport
	// failure, no account identity, clock error).
	CoverageFailed
	// CoveragePartial: the rows are positive evidence; what is missing
	// proves nothing.
	CoveragePartial
	// CoverageComplete: the walk the provider offers finished cleanly.
	CoverageComplete
)

// ItemKind separates provider namespaces: a torrent id and a queue id are
// never compared. The zero value is no kind.
type ItemKind uint8

const (
	ObservedTorrent ItemKind = iota + 1
	ObservedQueue            // TorBox: an entry of the queue, not yet a torrent
)

// ObservedState is a row's provider state. The zero value is Unknown.
type ObservedState uint8

const (
	// ObservedUnknown: a state Ether does not recognize. With a valid id and
	// hash it blocks a decision about that hash only.
	ObservedUnknown ObservedState = iota
	ObservedTransfer
	ObservedAwaitSelection // Real-Debrid waiting_files_selection
	// ObservedFinished: the provider reports completion. It asserts nothing
	// about usability, ownership or deletion rights.
	ObservedFinished
	ObservedFailed
)

// ObservedItem is one identifiable row of a Keep account reading.
type ObservedItem struct {
	Kind  ItemKind
	ID    string
	Hash  string // lowercase 40-hex v1 info hash
	State ObservedState
}

// Observation is one Keep reading of one account. Rows hold every row with
// a usable id and a v1 hash, failed and unknown ones included; only a row whose identity cannot be read
// (a missing or corrupt hash, an unusable id, an id seen twice in its
// namespace, the row cap) makes the reading incomplete, and a valid v2-only
// hash is skipped. Zero values grant no authority: CanShowPresence and
// CanProveAbsence are false for the zero Observation.
type Observation struct {
	refresh          func(context.Context) KeepInventory
	ProviderID, Kind string
	// AccountFP is Keep's user fingerprint; CredentialFP the credential
	// fingerprint a Keep add's receipt names.
	AccountFP, CredentialFP string
	// At is the caller's clock, read before the first provider request of
	// the reading. Zero when the caller supplied no clock.
	At       time.Time
	Coverage Coverage
	// Absence: the provider's listing can prove that an item is not held,
	// when the walk was complete.
	Absence bool
	Rows    []ObservedItem
	Err     error // the original error, retry time included
	Current func() bool
	Files   func(context.Context, string, string) ([]KeepFile, error)
	// QueueRead: TorBox's queue was read cleanly and every queue row was
	// identified and admitted. Only then may a queue entry's absence suggest
	// a promotion. Always false when Coverage is Failed.
	QueueRead bool
}

func (o Observation) identified() bool {
	return o.ProviderID != "" && o.Kind != "" && o.AccountFP != "" && o.CredentialFP != "" && !o.At.IsZero() && o.Current != nil && o.Current()
}

// CanShowPresence reports whether the rows may be used as positive
// evidence: a named, current account read at a known time.
func (o Observation) CanShowPresence() bool {
	return o.identified() && (o.Coverage == CoveragePartial || o.Coverage == CoverageComplete)
}

// CanProveAbsence reports whether a hash missing from Rows is not held:
// only after a complete, error-free walk of a listing that can prove it.
// An Unknown row still blocks a decision about its own hash.
func (o Observation) CanProveAbsence() bool {
	return o.identified() && o.Coverage == CoverageComplete && o.Absence && o.Err == nil
}

// keepPolicy is what Keep may read from a provider kind. Every kind in
// config.DebridKinds has an entry; a kind without one (plugins, a new
// kind) is Unsupported and gets no request.
type keepPolicy struct{ lists, absence bool }

var keepPolicies = map[string]keepPolicy{
	config.DebridRealDebrid: {lists: true, absence: true},
	config.DebridAllDebrid:  {lists: true, absence: true},
	config.DebridTorrin:     {lists: true, absence: true},
	// Presence only until their walks are shown stable.
	config.DebridTorBox:     {lists: true},
	config.DebridDebridLink: {lists: true},
	// A rolling history: never proof that an item is gone.
	config.DebridOffcloud: {lists: true},
	// No listing by hash.
	config.DebridPremiumize: {},
	config.DebridDebridge:   {},
	config.DebridEasyDebrid: {},
	config.DebridDebrider:   {},
}

// keepLists reports whether p is an adapter Observation.list can walk.
func keepLists(p Provider) bool {
	switch p.(type) {
	case *realDebrid, *allDebrid, *torBox, *debridLink, *offcloud, *torrin:
		return true
	}
	return false
}

// ObserveKeepAccounts reads every active account once for Keep, in
// priority order, on the kept background lane, refusing during explicit
// Play; the listing writes nothing Play reads. clock is read after those
// refusals and before the slot and the first provider request of each
// reading; its error ends that reading before any request. A nil clock
// leaves At zero (no authority). Errors are the provider path's own,
// pauses included: the breaker's own check refuses a paused account. Files
// reads details on the same lane with the same refusals; it writes nothing
// Play reads either.
func (s *Service) ObserveKeepAccounts(ctx context.Context, clock func(context.Context) (time.Time, error)) []Observation {
	var out []Observation
	listed := 0
	for _, e := range s.active() {
		cfg := e.config()
		o := Observation{ProviderID: cfg.ID, Kind: cfg.Kind, CredentialFP: e.accountFP()}
		policy := keepPolicies[cfg.Kind] // no entry: the zero policy, no listing
		if !policy.lists || !keepLists(e.p) {
			o.Err = ErrUnsupported
			out = append(out, o)
			continue
		}
		if listed >= 16 || ctx.Err() != nil {
			return append(out, Observation{Coverage: CoverageFailed, Err: ErrListIncomplete})
		}
		listed++
		out = append(out, s.observeKeepAccount(ctx, e, cfg, clock))
	}
	return out
}

func (s *Service) observeKeepAccount(ctx context.Context, e *entry, cfg config.DebridProvider, clock func(context.Context) (time.Time, error)) Observation {
	o := Observation{ProviderID: cfg.ID, Kind: cfg.Kind, CredentialFP: e.accountFP(), Absence: keepPolicies[cfg.Kind].absence}
	o.refresh = func(ctx context.Context) KeepInventory { return s.observeKeepAccount(ctx, e, cfg, nil).inventory() }
	current := func() bool { return s.entryByID(cfg.ID) == e }
	o.Current = current
	read := func(ctx context.Context, fn func(context.Context) error) error {
		return s.readForKeep(ctx, e, current, fn)
	}
	started := false
	switch {
	case !current() || core.ExplicitPlay(ctx):
		o.Err = ErrListIncomplete // refused before the clock is read
	case clock != nil:
		o.At, o.Err = clock(ctx)
	}
	if o.Err == nil {
		o.Err = read(ctx, func(ctx context.Context) error {
			account, err := readProviderAccount(ctx, e.p, cfg.APIKey)
			if err != nil {
				return err
			}
			o.AccountFP = account.KeepFingerprint(cfg, nil)
			if o.AccountFP == "" {
				return ErrListIncomplete
			}
			started = true
			err = o.list(ctx, e.p)
			scrubProviderError(ctx, &err, cfg.APIKey)
			if slices.ContainsFunc(o.Rows, func(row ObservedItem) bool {
				return providerCredentialEcho(cfg.APIKey, row.ID) || providerCredentialEcho(cfg.APIKey, row.Hash)
			}) {
				o.Rows = nil
				return errProviderCredentialEcho
			}
			return err
		})
	}
	switch {
	case o.Err == nil:
		o.Coverage = CoverageComplete
	case started && (len(o.Rows) > 0 || errors.Is(o.Err, ErrListIncomplete) || IsListLookupDeferred(o.Err)):
		o.Coverage = CoveragePartial
	default:
		o.Coverage = CoverageFailed
		o.QueueRead = false
	}
	o.Files = func(ctx context.Context, hash, id string) (files []KeepFile, err error) {
		err = read(ctx, func(ctx context.Context) error {
			var err error
			files, err = keepFiles(ctx, e.p, hash, id)
			scrubProviderError(ctx, &err, cfg.APIKey)
			if slices.ContainsFunc(files, func(f KeepFile) bool {
				return providerCredentialEcho(cfg.APIKey, f.Path)
			}) {
				files = nil
				return errProviderCredentialEcho
			}
			return err
		})
		return
	}
	return o
}

// readForKeep runs fn on e under a Keep reading's refusals (e no longer
// current, explicit Play, the breaker's pause, a busy account), on the kept
// background lane, within 20 s.
func (s *Service) readForKeep(ctx context.Context, e *entry, current func() bool, fn func(context.Context) error) error {
	if !current() || core.ExplicitPlay(ctx) {
		return ErrListIncomplete
	}
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), 20*time.Second)
	defer cancel()
	if err := e.blocked(s.now()); err != nil {
		return err
	}
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	return e.withCooldown(fn(ctx))
}

const keepQueuedPrefix = "queued:"

// inventory is the matcher's view. It omits failed rows (the matcher would
// probe their details), keeps the account-level error for an Unknown row,
// and spells a queue id "queued:<id>".
func (o Observation) inventory() KeepInventory {
	inv := KeepInventory{Refresh: o.refresh, ProviderID: o.ProviderID, Kind: o.Kind, Fingerprint: o.AccountFP, CredentialFP: o.CredentialFP,
		Items: make(map[string][]KeepItem), Err: o.Err, Current: o.Current, Files: o.Files}
	for _, r := range o.Rows {
		switch r.State {
		case ObservedFailed:
			continue
		case ObservedUnknown:
			if inv.Err == nil {
				inv.Err = ErrListIncomplete
			}
			continue
		}
		id := r.ID
		if r.Kind == ObservedQueue {
			id = keepQueuedPrefix + id
		}
		inv.Items[r.Hash] = append(inv.Items[r.Hash], KeepItem{id, r.State != ObservedFinished})
	}
	return inv
}

// adStatusLastError is the last of AllDebrid's documented error codes (5-15).
const adStatusLastError = 15

// reKeepNumericID is an exact AllDebrid or TorBox id: a positive decimal integer
// written exactly (no sign, leading zero, fraction or exponent), compared as
// text and never rounded through a float. The id cap bounds its length.
var reKeepNumericID = regexp.MustCompile(`^[1-9][0-9]*$`)

// keepADMagnets decodes AllDebrid's listing for Keep only (Play's decoder
// is unchanged): an empty account is proved only by an explicit [];
// a missing, null or {} magnets field is an incomplete read.
func keepADMagnets(raw json.RawMessage) ([]adListed, error) {
	rows, err := decodeADMagnetList(raw, true)
	if err != nil || len(rows) > 0 {
		return rows, err
	}
	// The decoder accepted it with no rows: an array here can only be [].
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
	}
	if json.Unmarshal(raw, &wrap) != nil || !bytes.HasPrefix(bytes.TrimSpace(wrap.Magnets), []byte("[")) {
		return nil, ErrListIncomplete
	}
	return nil, nil
}
