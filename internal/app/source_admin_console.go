package app

import (
	"context"
	"reflect"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sourceadmin"
	"github.com/braedonsaunders/ether/internal/speedtest"
	"github.com/braedonsaunders/ether/internal/usenet"
)

func indexerDashboardStatus(configured []config.Indexer, rows []sourceadmin.Indexer) []core.IndexerStatus {
	byID, byLegacyKey := indexerStatusLabels(configured)
	out := make([]core.IndexerStatus, 0, len(rows))
	for _, row := range rows {
		label, ok := byID[row.ID]
		if row.ID == "" {
			label, ok = byLegacyKey[row.LegacyNameKey]
		}
		if ok {
			ix := row.IndexerStatus
			ix.Indexer = label
			out = append(out, ix)
		}
	}
	return out
}

// These are real private RPC dependencies, installed only when this server has
// no local source. The original console/CSRF/owner middleware remains in place.
func (a *App) remoteSourceAdminDeps(d *admin.Deps) {
	if a.deployment == nil || a.deployment.settings.Roles.Has(config.RoleSource) {
		return
	}
	snapshot := func(ctx context.Context) (*sourceadmin.Diagnostics, error) {
		response, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: sourceadmin.Snapshot, Payload: &sourceadmin.Query{Limit: sourceadmin.MaxItems}})
		return response.Diagnostics, err
	}
	failure := func(err error) any { return map[string]string{"error": "source administration unavailable"} }
	d.ProvidersStatus = func(ctx context.Context) any {
		response, err := snapshot(ctx)
		if err != nil || response == nil {
			return failure(err)
		}
		cfg := a.cfg.Get()
		out := []usenet.ProviderStats{}
		for _, p := range response.Providers {
			if p.Slot < 0 || p.Slot >= len(cfg.Usenet.Providers) {
				continue
			}
			v := cfg.Usenet.Providers[p.Slot]
			state := "unknown"
			switch p.State {
			case sourceadmin.Healthy:
				state = usenet.StateOK
			case sourceadmin.Backoff:
				state = usenet.StateBackoff
			case sourceadmin.Failed:
				state = usenet.StateAuthFail
			}
			out = append(out, usenet.ProviderStats{ID: v.ID, Name: v.Name, Host: v.Host, Priority: v.Priority, Backfill: v.Backfill, State: state, MaxConnections: p.MaxConnections, LiveConnections: p.LiveConnections, ActiveConnections: p.ActiveConnections, NodeShare: p.NodeShare})
		}
		return out
	}
	d.IndexersStatus = func(ctx context.Context) any {
		response, err := snapshot(ctx)
		if err != nil || response == nil {
			return failure(err)
		}
		return indexerDashboardStatus(a.cfg.Get().Indexers, response.Indexers)
	}
	d.CacheStatus = func(ctx context.Context) any {
		response, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: sourceadmin.CacheStatus, ResourceID: localCacheResource})
		if err != nil || response.Cache == nil {
			return failure(err)
		}
		return map[string]any{"used": response.Cache.Used, "budget": response.Cache.Budget, "mode": a.cfg.Get().Cache.Mode}
	}
	d.TestProviderSpeed = func(ctx context.Context, kind, id string) speedtest.Result {
		operation := sourceadmin.SpeedUsenet
		if kind == "debrid" {
			operation = sourceadmin.SpeedDebrid
		}
		revision := a.speedRevision(providerSpeedSettingsFor(a.cfg.Get(), kind, id))
		playing, _ := a.providerSpeedPlayback()
		response, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: operation, ResourceID: id})
		if err != nil || response.Speed == nil || revision == "" ||
			revision != a.speedRevision(providerSpeedSettingsFor(a.cfg.Get(), kind, id)) {
			return speedtest.Result{Status: "unavailable"}
		}
		result := *response.Speed
		// The source node measures delivery; this node observes playback.
		if result.Status == "ok" {
			if result.StreamsPlaying == 0 {
				result.StreamsPlaying = playing
			}
			if typical, _ := a.playback.ProviderSpeedEvidence(); typical > 0 {
				result.TypicalMbps = typical
			}
			a.enrichSpeedResult(ctx, kind, id, revision, *response.Speed, result)
		}
		return result
	}
	d.TestUsenet = func(ctx context.Context, input config.UsenetProvider) error {
		for _, v := range a.cfg.Get().Usenet.Providers {
			if input.ID != "" && input.ID == v.ID && reflect.DeepEqual(input, v) {
				_, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: sourceadmin.TestProvider, ResourceID: v.ID})
				return err
			}
		}
		return sourceadmin.ErrDenied
	}
	d.TestIndexer = func(ctx context.Context, input config.Indexer) error {
		for _, v := range a.cfg.Get().Indexers {
			if input.ID != "" && input.ID == v.ID && reflect.DeepEqual(input, v) {
				_, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: sourceadmin.TestIndexer, ResourceID: v.ID})
				return err
			}
		}
		return sourceadmin.ErrDenied
	}
	d.TestDebrid = func(ctx context.Context, input config.DebridProvider) error {
		for _, v := range a.cfg.Get().Debrid.Providers {
			if input.ID != "" && input.ID == v.ID && reflect.DeepEqual(input, v) {
				_, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: sourceadmin.TestDebrid, ResourceID: v.ID})
				return err
			}
		}
		return sourceadmin.ErrDenied
	}
	d.ResolverTraces = func(ctx context.Context) (any, error) {
		response, err := a.callSourceAdmin(ctx, sourceadmin.Request{Operation: sourceadmin.Traces, Payload: &sourceadmin.Query{Limit: sourceadmin.MaxItems}})
		return response.Traces, err
	}
}
