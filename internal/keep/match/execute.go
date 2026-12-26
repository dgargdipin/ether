package match

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

func terminal(j keep.Job) map[string]bool {
	spent := make(map[string]bool)
	for _, a := range j.Attempts {
		switch a.Outcome {
		case "refused", "failed", "not-arrived", "no-account":
			spent[a.ReleaseID] = true
		default:
			delete(spent, a.ReleaseID)
		}
	}
	return spent
}

// Continuation appends search notes after settlement. Never let a miss
// overwrite a terminal attempt or the receipt being settled now.
func filterAttempts(notes []keep.Attempt, spent map[string]bool) []keep.Attempt {
	return slices.DeleteFunc(slices.Clone(notes), func(a keep.Attempt) bool { return spent[a.ReleaseID] })
}

func (p *pass) execute(ctx context.Context, j keep.Job, t *core.Title, d decision, now time.Time) runner.Result {
	r := d.result
	spent := terminal(j)
	r.Attempts = filterAttempts(r.Attempts, spent)
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	if len(open) != 0 {
		// BeginDispatch admits at most one open add per title of a keep.
		o := open[0]
		if !o.Unreadable && o.JobID == j.ID && (o.State == keep.DispatchPending || o.State == keep.DispatchSelecting || o.State == keep.DispatchResumeReady) {
			r.Verdict = runner.Downloading
			return r
		}
		return runner.Result{Err: keep.ErrTitleAddOpen}
	}
	eligible := false
	i := slices.IndexFunc(d.candidates, func(rel core.Release) bool {
		if rel.Protocol != core.ProtocolTorrent || !torrentHash(rel.TorrentInfoHash()) {
			return false
		}
		eligible = true
		return !spent[rel.ID]
	})
	if i < 0 || j.Adds >= keep.MaxAdds {
		if eligible || j.Adds >= keep.MaxAdds {
			r.Verdict = runner.Exhausted
		}
		return r
	}
	rel := d.candidates[i]
	rel.InfoHash = rel.TorrentInfoHash()
	// Only a disabled or missing provider lets the next alias try.
	for _, a := range p.accounts {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < core.DebridProviderTimeout {
			r.Verdict, r.Err = runner.Retry, context.DeadlineExceeded
			return r
		}
		receipt, row, err := p.send(ctx, j, a, rel)
		// A sibling in this walk must see the new item and choose its own file.
		if receipt.Sent || receipt.Outcome == debrid.KeepReused || receipt.Outcome == debrid.KeepPending {
			p.changed(a.Fingerprint)
		}
		r.Verdict, r.Err = runner.Retry, err
		if row.ID != "" {
			r.Attempts = slices.DeleteFunc(r.Attempts, func(a keep.Attempt) bool { return a.ReleaseID == rel.ID })
			p.answer(ctx, j, t, a, rel, row.ID, receipt, now, &r)
			return r
		}
		switch {
		case errors.Is(err, debrid.ErrAddRefused):
			r.Attempts = slices.DeleteFunc(r.Attempts, func(a keep.Attempt) bool { return a.ReleaseID == rel.ID })
			r.Attempts = append(r.Attempts, keep.Attempt{ReleaseID: rel.ID, Outcome: "refused"})
			r.Verdict, r.Err = runner.Refused, nil
		case errors.Is(err, debrid.ErrKeepSendCap), errors.Is(err, keep.ErrSendsSpent):
			r.Verdict, r.Err = runner.Exhausted, nil
		case receipt.Outcome == debrid.KeepPending:
			r.Verdict = runner.Downloading
		case errors.Is(err, debrid.ErrKeepAddsOff), errors.Is(err, debrid.ErrNoProvider):
			r.Verdict, r.Err = runner.AwaitingAdd, nil
			continue
		}
		return r
	}
	return r
}

func (p *pass) send(ctx context.Context, j keep.Job, a debrid.KeepInventory, rel core.Release) (debrid.KeepReceipt, keep.Dispatch, error) {
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	var row keep.Dispatch
	private := rel.Private || core.PrivateHashSeen(rel.InfoHash)
	canDownload := func() bool {
		return !private && !core.PrivateHashSeen(rel.InfoHash) && p.Download != nil && p.Download()
	}
	q := debrid.KeepAdd{Purpose: debrid.KeepPurposeNew, Release: rel, Download: canDownload(), Sends: j.Adds}
	q.Authorize = func(ctx context.Context, req debrid.KeepDispatch) error {
		if !req.CachedOnly && !canDownload() {
			return keep.ErrStale
		}
		if req.CredentialFP != a.CredentialFP || !current(p.accounts) {
			return keep.ErrStale
		}
		var target string
		if rel.Target != nil {
			b, err := json.Marshal(rel.Target)
			if err != nil {
				return err
			}
			target = string(b)
		}
		var err error
		row, err = p.Store.BeginDispatch(ctx, keep.Dispatch{
			ProviderID: a.ProviderID, ProviderKind: a.Kind, AccountFP: a.Fingerprint, CredentialFP: req.CredentialFP,
			ContentKey: req.InfoHash, ReleaseID: rel.ID, ReleaseName: rel.Name, ReleaseSize: rel.Size, Private: private, Target: target,
			Purpose: req.Purpose, CachedOnly: req.CachedOnly, ClaimID: req.ClaimID, InstallID: p.InstallID,
			JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: j.OwnerNode,
		})
		return err
	}
	q.AuthorizeSelect = func(ctx context.Context, sel debrid.KeepSelection) error {
		return p.bindSelection(ctx, j, row.ID, sel)
	}
	receipt, err := p.Add(ctx, a.ProviderID, q)
	return receipt, row, err
}

func (p *pass) bindSelection(ctx context.Context, j keep.Job, id string, sel debrid.KeepSelection) error {
	// A renewal may have advanced the revision since the step started.
	live, err := p.Store.Job(ctx, j.ID)
	if err != nil {
		return err
	}
	if live.OwnerNode != j.OwnerNode || !current(p.accounts) {
		return keep.ErrStale
	}
	if err = p.Store.CheckLease(ctx, live); err != nil {
		return err
	}
	_, err = p.Store.BindSelection(ctx, id, sel.ItemID, sel.FileIDs)
	return err
}

func (p *pass) resume(ctx context.Context, j keep.Job, d keep.Dispatch) runner.Result {
	r := runner.Result{Coverage: j.Coverage}
	stop := func(reason string) runner.Result {
		slog.Warn("keep: selection stopped", "dispatch", d.ID, "reason", reason)
		if !runner.IsPermanent(r.Err) {
			r.Verdict = runner.Unverified
		}
		return r
	}
	switch {
	case d.InstallID != p.InstallID:
		return stop("another installation")
	case d.ProviderKind != config.DebridRealDebrid:
		return stop("unsupported provider")
	case d.SelectCount >= keep.MaxSelections:
		return stop("selections spent")
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: d.ReleaseID, Name: d.ReleaseName, InfoHash: d.ContentKey, Private: d.Private}
	if d.Target != "" {
		if err := json.Unmarshal([]byte(d.Target), &rel.Target); err != nil || rel.Target == nil {
			r.Err = runner.Permanent(errors.New("keep: invalid stored file target"))
			return stop("invalid stored file target")
		}
	}
	var sent bool
	r.Err = p.ResumeSelection(ctx, d.ProviderID, debrid.KeepResume{Sent: &sent,
		ClaimID: d.ClaimID, CredentialFP: d.CredentialFP, ItemID: d.ItemID, SelectCount: d.SelectCount, Release: rel,
		AllowDownload: p.Download,
		AuthorizeSelect: func(ctx context.Context, sel debrid.KeepSelection) error {
			return p.bindSelection(ctx, j, d.ID, sel)
		},
	})
	if sent && p.loaded {
		p.changed(d.AccountFP)
	}
	if reason := debrid.KeepSelectionStop(r.Err); reason != "" {
		return stop(reason)
	}
	if r.Err == nil {
		r.Verdict = runner.Downloading
	} else {
		if sent {
			r.Settle = &keep.Settlement{DispatchID: d.ID, RetryAt: core.SourceRetryAt(r.Err)}
		}
		if errors.Is(r.Err, debrid.ErrTransport) && (j.Outcome != keep.JobWaiting || j.WaitingSince.IsZero()) {
			slog.Warn("keep: retrying selection", "dispatch", d.ID, "reason", "provider transport failure")
		}
	}
	return r
}

func (p *pass) answer(ctx context.Context, j keep.Job, t *core.Title, a debrid.KeepInventory, rel core.Release, dispatchID string, rc debrid.KeepReceipt, now time.Time, r *runner.Result) {
	in := &keep.Settlement{
		DispatchID: dispatchID,
		Receipt: keep.Receipt{
			Outcome: keep.ReceiptOutcome(rc.Outcome), ItemID: rc.ItemID, QueueID: rc.QueueID,
			ClaimID: rc.ClaimID, Origin: keep.ClaimOrigin(rc.Origin), Proof: keep.ClaimProof(rc.Proof),
		},
	}
	r.Settle = in
	defer func() { in.RetryAt = core.SourceRetryAt(r.Err) }()
	if !rc.Sent {
		in.Receipt = keep.Receipt{Outcome: keep.ReceiptUnsent}
		return
	}
	switch rc.Outcome {
	case debrid.KeepUncertain:
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			r.Err, r.Settle = err, nil
			return
		}
		in.SentBy = at
	case debrid.KeepReady:
		if rc.ItemID == "" {
			return
		}
		ctx = core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
		files, err := a.Files(ctx, rel.InfoHash, rc.ItemID)
		var d decision
		if err != nil || !d.addItem(t, rel, a, rc.ItemID, files, now) {
			r.Err = err
			return
		}
		if err = p.describe(ctx, &d, rel, files, now); err != nil {
			r.Err = err
			return
		}
		if j.Reason == keep.ReasonPicked {
			d.binding.BoundBy = keep.BoundByPick
		}
		r.Release = vault.Hold(p.Vault, d.hold.VaultKey)
		if !p.verified(ctx, d) {
			r.Err = keep.ErrStale
			return
		}
		if err = p.protect(ctx, j, a, d.routes[0], rel.InfoHash); err != nil {
			r.Err = err
			return
		}
		in.Publication = &keep.Publication{Hold: d.hold, Route: d.routes[0], Binding: d.binding, Check: d.publicationCheck(p.accounts)}
	}
}

func (p *pass) protect(ctx context.Context, j keep.Job, a debrid.KeepInventory, r keep.Route, hash string) error {
	if a.Current != nil && !a.Current() {
		return keep.ErrStale
	}
	return p.Store.ProtectAdoption(ctx, j, keep.ItemRef{InfoHash: hash, ItemID: r.ItemID, CredentialFP: a.CredentialFP}, p.RemovalStarted)
}

// An inventory proves presence only. Only the exact pending item handed
// back to this job can be bound through the open dispatch.
func (p *pass) adopt(ctx context.Context, j keep.Job, d decision) (*keep.Settlement, error) {
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return nil, err
	}
	var pending *keep.Dispatch
	for i, o := range open {
		if o.JobID != j.ID || !slices.ContainsFunc(d.routes, func(r keep.Route) bool { return r.AccountFP == o.AccountFP }) {
			continue
		}
		if o.Unreadable || o.State != keep.DispatchPending || !o.Charged || o.ItemID == "" || o.ContentKey != d.hold.ContentKey {
			return nil, keep.ErrTitleAddOpen
		}
		pending = &open[i]
		break
	}
	for _, route := range d.routes {
		if pending != nil && (route.ProviderID != pending.ProviderID || route.AccountFP != pending.AccountFP || route.ItemID != pending.ItemID) {
			continue
		}
		i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
			return a.ProviderID == route.ProviderID && a.Fingerprint == route.AccountFP
		})
		if i < 0 || pending != nil && p.accounts[i].CredentialFP != pending.CredentialFP {
			return nil, keep.ErrStale
		}
		if err := p.protect(ctx, j, p.accounts[i], route, d.hold.ContentKey); err != nil {
			return nil, err
		}
		if pending == nil {
			continue
		}
		if p.Claim == nil {
			return nil, keep.ErrStale
		}
		c, found, err := p.Claim(ctx, pending.ClaimID, pending.InstallID, pending.ProviderID, pending.CredentialFP, pending.ContentKey)
		if err != nil {
			return nil, err
		}
		in := &keep.Settlement{
			DispatchID:  pending.ID,
			Reading:     keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUsable, ItemID: route.ItemID},
			Publication: &keep.Publication{Hold: d.hold, Route: route, Binding: d.binding, Check: d.publicationCheck(p.accounts)},
		}
		if found {
			in.Claim = claimEvidence(c)
		}
		return in, nil
	}
	if pending != nil {
		return nil, keep.ErrTitleAddOpen
	}
	return nil, nil
}
