package app

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/plugins/studio"
)

const availabilityFeedUpgradeOrigin = "availability feed upgrade"

// extendRuntime owns the descriptor registry and the tool catalogue that the
// console, Ask Ether, MCP and the plugin host share (docs/extend/SPEC.md §5.9,
// §5.10). Owned by WS0; workstreams register through their own files.
type extendRuntime struct {
	registry *extend.Registry
	tools    *tools.Catalogue
}

// buildExtensibility constructs the registry, registers every built-in
// descriptor and tool, then builds the console stream, the plugin host and
// the agent, in that order: each later part may use the earlier ones.
func (a *App) buildExtensibility(ctx context.Context, cfg config.Config) error {
	step := a.startupStep("extension descriptors and tools")
	a.extendRT = &extendRuntime{registry: extend.New(), tools: tools.NewCatalogue()}
	a.optionalStartup(ctx, "extension-registry", "Add-on settings", a.registerBuiltinDescriptors(a.extendRT.registry))
	a.optionalStartup(ctx, "agent-tools", "Assistant tools", a.registerBuiltinTools(a.extendRT.tools))
	var err error
	a.streamRT, err = a.buildConsoleStream(ctx, cfg)
	a.optionalStartup(ctx, "console-stream", "Live console updates", err)
	step()
	step = a.startupStep("flows and plugins")
	a.buildFlows()
	a.pluginsRT, err = a.buildPlugins(ctx, cfg)
	a.optionalStartup(ctx, "plugins", "Add-ons", err)
	if a.pluginsRT != nil {
		a.pluginsRT.pluginitems.SetMetadataObserver(func(ctx context.Context, keys []core.RatingKey) {
			if err := a.favorites.RepairTitleRoles(ctx, keys); err != nil {
				a.log.Warn("Could not fill favorite roles", "error", err)
			}
		})
	}
	var upgradeState atomic.Uint32
	var lastUnreadableWarning time.Time
	if !a.opts.fixtureDisableAvailability {
		// Installed add-ons join the runtime indexer list after the plugin
		// manager starts. Include them before publishing availability.
		a.reapplyAddonIndexers()
		// Only the upgrade markers are read here. Rekeying the stored
		// evidence runs after the server listens; until then the service
		// reads the evidence under the generation it was written with.
		state, err := a.availabilityUpgradeState(ctx)
		if err != nil {
			if ctx.Err() != nil {
				step()
				return fmt.Errorf("availability upgrade: %w", err)
			}
			a.log.Warn("Could not read the availability upgrade state; will retry", "error", err)
		}
		upgradeState.Store(uint32(state))
	}
	a.optionalStartup(ctx, "availability", "Availability checks", a.buildAvailability(func() availability.FeedUpgradeState {
		return availability.FeedUpgradeState(upgradeState.Load())
	}))
	step()
	step = a.startupStep("assistant transcript upgrade")
	_, err = a.migrateAssistantTranscripts(ctx)
	a.optionalStartup(ctx, "assistant-transcripts", "Assistant history upgrade", err)
	step()
	step = a.startupStep("live events and agent")
	a.buildLiveEvents()
	a.buildLoudness()
	// Add-ons entered before they had one home move into installed
	// add-ons; playback never waits on it.
	migrationCtx, stopMigration := context.WithCancel(context.WithoutCancel(ctx))
	var migration backgroundGroup
	a.closers = append(a.closers, func() {
		stopMigration()
		migration.Wait()
	})
	if a.availabilityRetries(&upgradeState) {
		migration.start(func() {
			upgradeCtx := perftrace.WithOrigin(migrationCtx, availabilityFeedUpgradeOrigin)
			// The upgrade writes the evidence of every source: it waits
			// until the server listens, then runs at once.
			if !a.listening.wait(migrationCtx) {
				return
			}
			retryInterval := func(state availability.FeedUpgradeState) time.Duration {
				if state == availability.FeedUpgradePolicyPending {
					return availabilityUpgradeBackoff
				}
				return time.Second
			}
			var lastWarning time.Time
			timer := time.NewTimer(0)
			defer timer.Stop()
			for {
				select {
				case <-migrationCtx.Done():
					return
				case <-timer.C:
				}
				state, err := a.upgradeAvailabilityFeeds(upgradeCtx, &lastUnreadableWarning)
				if err != nil {
					if migrationCtx.Err() == nil && time.Since(lastWarning) >= availabilityUpgradeBackoff {
						a.log.Warn("Could not finish the availability upgrade; will retry", "error", err)
						lastWarning = time.Now()
					}
					timer.Reset(retryInterval(availability.FeedUpgradeState(upgradeState.Load())))
					continue
				}
				if previous := upgradeState.Swap(uint32(state)); previous != uint32(state) && a.availability != nil {
					a.availability.InvalidateTitleMatches()
				}
				if state == availability.FeedUpgradeComplete {
					return
				}
				timer.Reset(retryInterval(state))
			}
		})
	}
	migration.start(func() {
		if err := a.favorites.BackfillRoles(migrationCtx); err != nil && migrationCtx.Err() == nil {
			a.log.Warn("Could not fill favorite roles", "error", err)
		}
	})
	migration.start(func() {
		mctx, cancel := context.WithTimeout(migrationCtx, 5*time.Minute)
		defer cancel()
		a.migrateLegacyStremio(mctx)
		if migrationCtx.Err() == nil {
			a.reapplyAddonIndexers()
		}
	})
	if a.pluginsRT != nil && a.pluginsRT.cat != nil {
		err := a.pluginsRT.cat.RegisterTools(a.extendRT.tools)
		a.optionalStartup(ctx, "marketplace-tools", "Marketplace tools", err)
	}

	if a.pluginsRT != nil && a.pluginsRT.studio != nil {
		err := studio.RegisterTools(a.extendRT.tools, studio.ToolDeps{Studio: a.pluginsRT.studio, Registry: a.extendRT.registry, TextResolver: a.pluginTextResolver(), Manager: a.pluginsRT.mgr})
		a.optionalStartup(ctx, "studio-tools", "Studio tools", err)
	}
	a.agentRT, err = a.buildAgent(ctx, cfg)
	a.optionalStartup(ctx, "assistant", "Ask Ether", err)
	step()
	return nil
}

// extensibilityHandlers mounts owner API subtrees (under /ether/api/).
func (a *App) extensibilityHandlers(m map[string]http.Handler) {
	if a.extendRT == nil {
		return
	}
	m["extend/registry"] = route.Leaf(extend.Handler(a.extendRT.registry, a.pluginTextResolver()))
	a.consoleStreamHandlers(m)
	a.pluginHandlers(m)
	a.agentHandlers(m)
	a.mcpHandlers(m)
}

// mountExtensibility mounts routes that do not use owner-token auth: the MCP
// endpoint (MCP grants) and the plugin tunnel and host API (plugin
// credentials). Hosted MCP machine endpoints bypass proxy SSO.
func (a *App) mountExtensibility(mux *http.ServeMux) {
	a.mountMCP(mux)
	a.mountPlugins(mux)
}
