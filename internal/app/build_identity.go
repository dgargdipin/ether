package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/safety"
)

func (a *App) buildIdentity(ctx context.Context, cfg config.Config) error {
	log := a.log
	dataDir := a.opts.DataDir
	var err error
	if _, err := auth.SetAccountLanguageFallback(ctx, a.db, cfg.Catalog.Language); err != nil {
		return fmt.Errorf("account language fallback: %w", err)
	}
	// plex.tv, users, certificates, LAN discovery.
	if a.plextv, err = plextv.New(plextv.Options{BaseURL: parityPlexTVBaseURL(), HTTPClient: a.opts.plextvHTTP, Identity: plextv.ServerIdentity(cfg, ""), VersionSource: func() string { return plextv.PMSVersion(a.cfg.Read()) }}); err != nil {
		return fmt.Errorf("plex.tv client: %w", err)
	}
	if a.users, err = auth.New(context.Background(), a.db, auth.Options{
		AsyncProfileRefresh: !a.clustered(),
		Now:                 parityClock(),
		Sealer:              a.cfg,
		Validator: auth.PlexTVValidator{
			Client:    a.plextv,
			MachineID: cfg.Server.MachineIdentifier,
			ClaimedOwner: func() int64 {
				p := a.cfg.Read().Plex
				if !p.Claimed || p.Token == "" {
					return 0
				}
				return p.OwnerPlexID
			},
		},
		Logger: log.With("component", "auth"),
	}); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	var fallbackMu sync.Mutex
	fallbackLanguage := cfg.Catalog.Language
	a.cfg.Subscribe(func(config.Config) {
		fallbackMu.Lock()
		defer fallbackMu.Unlock()
		language := a.cfg.Read().Catalog.Language
		if language == fallbackLanguage {
			return
		}
		ctx := context.Background()
		changed, err := auth.SetAccountLanguageFallback(ctx, a.db, language)
		if err == nil && changed {
			err = a.users.TrackLanguagesCommitted(ctx)
		}
		if err != nil {
			log.Warn("refresh account language fallback", "err", err)
			return
		}
		fallbackLanguage = language
	})
	if !a.clustered() {
		a.closers = append(a.closers, a.users.Close)
	}
	if cfg.Plex.Token != "" {
		if err := a.users.BootstrapOwner(context.Background(), cfg.Plex); err != nil {
			log.Warn("owner bootstrap", "err", err)
		}
	}
	if a.safety != nil {
		a.safety.SetPlexShare(func(u *core.User) safety.PlexShare {
			if a.users == nil || u == nil {
				return safety.PlexShare{}
			}
			d, ok := a.users.PlexDefaults(u.ID)
			if !ok {
				return safety.PlexShare{}
			}
			return safety.PlexShare{FilterMovies: d.FilterMovies, FilterTelevision: d.FilterTelevision, AllowSync: d.AllowSync}
		})
		a.safety.SetFriendsDownloads(func() bool {
			if a.cfg == nil {
				return false
			}
			return a.cfg.Get().Downloads.AllowFriends
		})
		a.safety.SetDownloadDefaults(func() core.DownloadAllowance {
			if a.cfg == nil {
				return core.DownloadAllowance{}
			}
			d := a.cfg.Get().Downloads
			return core.DownloadAllowance{
				LimitUnit:   d.LimitUnit,
				LimitAmount: d.LimitAmount,
				LimitPeriod: d.LimitPeriod,
				MaxHeight:   d.MaxHeight,
				NoTranscode: d.NoTranscode,
			}
		})
		if a.catalog != nil {
			a.catalog.SetOwnerContentPolicy(func(ctx context.Context, t *core.Title) bool {
				if a.users == nil || a.safety == nil {
					return true
				}
				owner, err := a.users.Owner(ctx)
				if errors.Is(err, core.ErrNotFound) || owner == nil {
					return true
				}
				if err != nil {
					return false
				}
				return a.safety.PolicyAllowedContext(ctx, owner, t)
			})
		}
	}
	a.certs, err = plextv.NewCertManager(plextv.CertManagerOptions{
		Dir:            filepath.Join(dataDir, "certs"),
		Client:         a.plextv,
		CustomCertFile: cfg.Plex.CertFile,
		CustomKeyFile:  cfg.Plex.KeyFile,
		Shared:         a.sharedCerts(),
		Logger:         log.With("component", "certs"),
		OnChange:       a.publishDashboard,
		OnRenewed:      a.emitCertificateRenewed,
	})
	a.optionalStartup(ctx, "certificates", "Secure connection certificates", err)
	if a.certs != nil {
		// Stop certificate sync before the bus and shared store close.
		a.closers = append(a.closers, a.certs.Close)
	}
	ropts := plextv.RegistrarOptions{
		Config: a.cfg,
		Client: a.plextv,
		Users:  a.users,
		Certs:  a.certs,
		Logger: log.With("component", "registrar"),
		// Plex Pass and the owner's features from the last start answer
		// until refreshPlexOwner asks plex.tv, after the server listens.
		OwnerCache: plexOwnerFile(filepath.Join(a.opts.DataDir, "plex-owner.json")),
		OnChange: func() {
			a.observeReachabilityChange()
			a.publishDashboard()
		},
	}
	if a.clustered() {
		ropts.PeerURIs = a.peers.get // publish the union of every live node
		ropts.NodeMapping = true     // every node maps its own port (runRegistrarAsLeader)
	}
	if a.registrar, err = plextv.NewRegistrar(ropts); err != nil {
		return fmt.Errorf("registrar: %w", err)
	}
	a.users.SetUnknownTokenRefresher(a.registrar.SyncFriendsOnUnknownToken)
	a.gdm = a.newGDMResponder()

	return nil
}

func (a *App) newGDMResponder() *remote.GDMResponder {
	return remote.NewGDMResponder(remote.GDMOptions{
		Info: func() remote.GDMInfo {
			c := a.cfg.Read()
			return remote.GDMInfo{Name: c.Server.FriendlyName, MachineIdentifier: c.Server.MachineIdentifier, Port: c.Server.Port, Version: plextv.PMSVersion(c), UpdatedAt: time.Now()}
		},
		Logger: a.log.With("component", "gdm"),
	})
}

// refreshPlexOwner asks plex.tv for the owner's Plex Pass state and
// features once the server listens. Until it answers, the registrar serves
// the state the previous start confirmed.
func (a *App) refreshPlexOwner(ctx context.Context) {
	cfg := a.cfg.Read()
	if a.registrar == nil || !cfg.Plex.Claimed || cfg.Plex.Token == "" || (cfg.Frontends != nil && !cfg.Frontends["plex"].Enabled) {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.registrar.RefreshOwner(rctx); err != nil && ctx.Err() == nil {
		a.log.Warn("plex.tv owner refresh", "err", err)
	}
}

// plexOwnerFile keeps the registrar's owner snapshot in the data directory.
type plexOwnerFile string

func (f plexOwnerFile) Load() (plextv.OwnerSnapshot, bool) {
	var snap plextv.OwnerSnapshot
	data, err := os.ReadFile(string(f))
	if err != nil || json.Unmarshal(data, &snap) != nil {
		return plextv.OwnerSnapshot{}, false
	}
	return snap, true
}

func (f plexOwnerFile) Save(snap plextv.OwnerSnapshot) error {
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return atomicfile.Write(string(f), data, 0o600)
}
