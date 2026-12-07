package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/veladist"
)

// velaManager is this node's one Vela web client installer, shared by the
// console's Apps page and the automatic first install.
func (a *App) velaManager() *veladist.Manager {
	a.velaOnce.Do(func() {
		m := veladist.New(a.frontendClientsDir(), a.opts.Version, func() string { return a.cfg.Get().Vela.ChannelURL })
		if a.clientsDirReadOnly() {
			m.SetManagedByEnvironment(config.ClientsDirEnv)
		}
		a.velaDist = m
	})
	return a.velaDist
}

// ensureVelaInstalled installs the signed stable Vela web client once, so
// Watch opens Vela on a new install without anyone visiting Apps. Updates
// and rollbacks stay the owner's choice on the Apps page. An owner who
// turned Vela off gets nothing installed. When ETHER_CLIENTS_DIR is read-only,
// Ether never downloads clients.
func (a *App) ensureVelaInstalled(ctx context.Context) {
	if a.clientsDirReadOnly() {
		return
	}
	wait := time.Minute // let startup settle before a ~100 MB download
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		m := a.velaManager()
		if st := m.Status(); st.Installed || st.Busy || st.ManagedByEnvironment {
			return
		}
		if !frontendDesired(a.cfg.Read(), "vela") {
			wait = time.Hour
			continue
		}
		err := m.Check(ctx)
		if err == nil {
			err = m.Install(ctx)
		}
		if err == nil {
			a.log.Info("vela: installed the web client", "version", m.Status().InstalledVersion)
			return
		}
		if ctx.Err() != nil {
			return
		}
		a.log.Warn("vela: web client install failed; retrying later", "err", err, "retry", wait*5)
		wait = min(wait*5, 24*time.Hour)
	}
}
