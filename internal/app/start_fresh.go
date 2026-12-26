package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/state"
)

func (a *App) requestStartFresh(ctx context.Context) (backup.StartFreshResult, error) {
	if a.backups == nil || !a.cfg.Read().SetupComplete {
		return backup.StartFreshResult{}, backup.ErrFreshUnavailable
	}
	if a.clustered() {
		nodes, err := a.cluster.AllNodes(ctx)
		if err != nil {
			return backup.StartFreshResult{}, err
		}
		for _, node := range nodes {
			if node.ID != a.cluster.Self().ID {
				return backup.StartFreshResult{}, backup.ErrFreshPeers
			}
		}
	}
	return a.backups.RequestStartFresh(ctx, a.cfg, a.dbConfig.IsPostgres())
}

func (a *App) prepareStartFresh(ctx context.Context, p backup.Pending) error {
	id, err := cluster.LoadIdentity(a.opts.DataDir)
	if err != nil {
		return err
	}
	if p.Kind == "start_fresh" {
		return backup.PrepareStartFresh(ctx, a.opts.DataDir, p, id.NodeID)
	}
	if p.ExternalDatabase {
		return backup.CheckFreshUndo(ctx, a.opts.DataDir, p, id.NodeID)
	}
	return nil
}

func (a *App) restoreFreshWatchState(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		pending, err := state.AttachFreshTitles(ctx, a.db)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.log.Warn("Could not restore waiting watch state", "error", err)
		}
		if err == nil && !pending {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *App) startFreshTool() tools.Tool {
	return tools.Tool{
		Name: "start_fresh", Title: "Start fresh",
		Description: "Save a backup and reset Ether. Keeps the server name and Plex sign-in, the owner, viewers, their restrictions, and watch progress. Removes sources, libraries, pages, add-ons, Live TV, recommendations, collections, caches and other settings. Restarts into setup.",
		InputSchema: []byte(`{"type":"object","properties":{},"additionalProperties":false}`),
		Destructive: true, Audience: tools.AudienceOwner, Owner: "builtin",
		Execute: func(ctx context.Context, p tools.Principal, input map[string]any) (tools.Result, error) {
			if !p.IsOwner || !p.HasScope("full") || len(input) != 0 {
				return tools.Result{}, tools.Userf("Start fresh requires full owner access and takes no arguments.")
			}
			apply := func(ctx context.Context) (tools.Result, error) {
				result, err := a.requestStartFresh(ctx)
				if err != nil {
					return tools.Result{}, err
				}
				return tools.Result{Data: map[string]any{"snapshot": result.Snapshot, "restarting": true}}, nil
			}
			if tools.IsApprovalReplay(ctx) {
				return apply(ctx)
			}
			return tools.Result{Proposal: &tools.Proposal{
				Category:    "Start fresh",
				Description: extend.T("Ether saves a backup, then restarts and opens setup.").Source,
				Details: []tools.ProposalDetail{
					{Label: "Keep", Value: extend.T("Server name, Plex sign-in, owner and viewer accounts, PINs, viewing limits, watch history, and where everyone left off.").Source},
					{Label: "Remove", Value: extend.T("Sources, libraries, pages, add-ons, Live TV, recommendations, collections, caches, and other settings.").Source},
				},
				Input: map[string]any{}, Apply: apply,
			}}, nil
		},
	}
}
