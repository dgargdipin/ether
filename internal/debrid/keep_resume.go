package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// KeepResume describes a selection left open by a Keep add.
type KeepResume struct {
	Sent                          *bool // set when a selection passes the last wire check
	ClaimID, CredentialFP, ItemID string
	Release                       core.Release
	SelectCount                   int
	AllowDownload                 func() bool
	AuthorizeSelect               func(context.Context, KeepSelection) error
}

// CanResumeKeepSelection checks the local gate and the claim read by
// reconciliation. ResumeKeepSelection reads it again before any request.
func (s *Service) CanResumeKeepSelection(c KeepClaim, item string) bool {
	return s.keepAdds.enabled(config.DebridRealDebrid) && s.opts.InstallID != "" && c.InstallID == s.opts.InstallID &&
		c.Lane == "keep-add" && c.State == claimAcked && c.Origin == originCreated && c.Proof == proofStrong && c.ItemKind == itemTorrent && item != "" && c.ItemID == item
}

var (
	errKeepNoSelection          = errors.New("debrid: no selectable file")
	errKeepSelectionDownloadOff = errors.New("debrid: selection download permission unavailable")
)

// KeepSelectionStop returns a safe reason for a passive wait. Other
// errors can be retried, respecting the provider's deadline.
func KeepSelectionStop(err error) string {
	switch {
	case errors.Is(err, ErrKeepAddsOff):
		return "adds disabled"
	case errors.Is(err, errKeepSelectionDownloadOff):
		return "download permission unavailable"
	case errors.Is(err, ErrNoProvider):
		return "account unavailable"
	case errors.Is(err, errKeepClaimOther), errors.Is(err, errKeepSelectOwner):
		return "creation or item identity not confirmed"
	case errors.Is(err, errKeepNoSelection), errors.Is(err, ErrBlockedFile):
		return "no selectable file"
	case errors.Is(err, ErrKeepInvalid):
		return "invalid selection"
	}
	return ""
}

// ResumeKeepSelection sends only a missing file selection. Reconciliation
// can follow another installation's claim, but only the creating installation
// may select. The caller records each attempt before it leaves.
func (s *Service) ResumeKeepSelection(ctx context.Context, providerID string, q KeepResume) error {
	const kind = config.DebridRealDebrid
	if !s.keepAdds.enabled(kind) {
		return ErrKeepAddsOff
	}
	work, end, ok := s.startWork(ctx)
	if !ok {
		return errKeepClosed
	}
	defer end()
	// Keep the job's cancellation and deadline as well as Close's.
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	stop := context.AfterFunc(work, cancel)
	defer stop()

	hash := strings.ToLower(q.Release.InfoHash)
	if core.ExplicitPlay(ctx) || q.AuthorizeSelect == nil || q.SelectCount < 0 || q.SelectCount >= keepSelectCap || !isInfoHashV1(hash) {
		return ErrKeepInvalid
	}
	e := s.entryByID(providerID)
	if e == nil || e.config().Kind != kind || e.accountFP() != q.CredentialFP {
		return ErrNoProvider
	}
	p, ok := e.p.(*realDebrid)
	if !ok || !keepAddressable(p, q.ItemID) || len(q.ItemID) > 256 {
		return ErrKeepInvalid
	}
	c, found, err := s.ReadKeepClaim(ctx, q.ClaimID, s.opts.InstallID, providerID, q.CredentialFP, hash)
	if err != nil {
		return err
	}
	if !found || !s.CanResumeKeepSelection(c, q.ItemID) {
		return errKeepSelectOwner
	}
	t := newKeepTicket(providerID, q.CredentialFP, hash, e.api, true)
	t.selectionCheck = func() error {
		if q.Release.Private || core.PrivateHashSeen(hash) || q.AllowDownload == nil || !q.AllowDownload() {
			return errKeepSelectionDownloadOff
		}
		return nil
	}
	t.class, t.sw, t.waiting = kind, &s.keepAdds, e.playWaiting
	t.closing = func() bool { return s.closing() || s.entryByID(providerID) != e }
	t.slot, t.resumeItem, t.selects, t.authorizeSelect = keepSlotSpent, c.ItemID, q.SelectCount, q.AuthorizeSelect
	ctx = context.WithValue(core.WithKeepAdd(keepOwnLane(ctx)), keepTicketKey{}, t)
	if err := t.finalCheck(ctx); err != nil {
		return err
	}
	if err := e.blocked(s.now()); err != nil {
		return err
	}
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	info, err := p.readInfo(ctx, c.ItemID, nil)
	if err != nil {
		return e.withCooldown(err)
	}
	if info.ID != c.ItemID || !strings.EqualFold(info.Hash, hash) || info.Status != "waiting_files_selection" {
		return errKeepSelectOwner
	}
	files := rdFiles(info)
	chosen, err := chooseKeepReleaseFile(files, q.Release)
	if err != nil {
		return fmt.Errorf("%w: %w", errKeepNoSelection, err)
	}
	send := func(ids string) error {
		var sent bool
		err := p.send(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/" + url.PathEscape(c.ItemID), form: url.Values{"files": {ids}}, dispatched: &sent}, nil)
		if sent && q.Sent != nil {
			*q.Sent = true
		}
		return err
	}
	// A recorded pack attempt leaves only the chosen file to try.
	if ids := rdSelection(files, chosen); q.SelectCount == 0 && ids != chosen.ID {
		if err := send(ids); !errors.Is(err, ErrBlockedFile) {
			return e.withCooldown(err)
		}
	}
	return e.withCooldown(send(chosen.ID))
}
