package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// Build the store before debrid so even startup cleanup sees Keep's
// references. Only a full server runs the leader loop.
func (a *App) initKeep(installID string) {
	store := keep.NewStore(a.db, nil)
	a.keepRunner = runner.Runner{Store: store, Cluster: a.cluster,
		NewPass: func(leader *keep.Store) runner.Step {
			return match.Sources{
				Title: a.catalog.Get, Search: a.resolver.SearchForKeep, Vault: a.vault,
				Inventories: a.debrid.KeepInventories, Add: a.debrid.AcquireForKeep,
				ResumeSelection: a.debrid.ResumeKeepSelection,
				Claim:           a.debrid.ReadKeepClaim, RemovalStarted: a.debrid.KeepAdoptionRemovalStarted,
				InstallID: installID, Download: func() bool { return !a.cfg.Read().Debrid.CachedOnly },
			}.LeaderPass(leader)
		},
	}
}

func (a *App) keepProtected(ctx context.Context, item debrid.KeepRemoval) (bool, error) {
	// A negative lookup must not scan all routes or running adoptions
	// during an online upgrade. Successful migration checks are cached.
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	for _, version := range []int{5, 8} {
		ready, err := store.Applied(ctx, a.db, "keep", version)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, errors.New("keep: protection index pending")
		}
	}
	// Removal supplies one ID for either namespace. A collision keeps both.
	held, err := a.keepRunner.Store.ItemProtected(ctx, keep.ItemRef{
		ClaimID: item.ClaimID, ProviderID: item.ProviderID, CredentialFP: item.CredentialFP,
		InfoHash: item.InfoHash, ItemID: item.ItemID, QueueID: item.ItemID,
		OnAccount: item.OnAccount, Configured: item.Configured, PossibleAliases: item.PossibleAliases,
	})
	if err == nil {
		err = ctx.Err()
	}
	return held, err
}

func (a *App) keepReconcile() *runner.Reconcile {
	s := a.debrid
	return &runner.Reconcile{Removals: s.RecoverKeepRemovals, SubscribeRemovals: s.SubscribeKeepRemovals, Evidence: match.ReconcileSources{
		CanResume: func(claim debrid.KeepClaim, item string) bool {
			return !a.cfg.Read().Debrid.CachedOnly && s.CanResumeKeepSelection(claim, item)
		},
		Configured: s.KeepAccountConfigured, Observe: s.ObserveKeepAccounts,
		Lookup: s.LookupKeepItem, Claim: s.ReadKeepClaim, Clock: a.keepRunner.Store.DatabaseTime,
	}.Pass}
}
