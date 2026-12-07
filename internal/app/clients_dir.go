package app

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/webclient"
)

type clientPresenceStatus struct {
	Enabled  bool   `json:"enabled"`
	Ready    bool   `json:"ready"`
	Missing  bool   `json:"missing"`
	Version  string `json:"version,omitempty"`
	Expected string `json:"expected,omitempty"`
}

type clientsDirStatus struct {
	FromEnvironment bool                 `json:"fromEnvironment"`
	ReadOnly        bool                 `json:"readOnly"`
	Variable        string               `json:"variable,omitempty"`
	Vela            clientPresenceStatus `json:"vela"`
	JellyfinWeb     clientPresenceStatus `json:"jellyfinWeb"`
}

func (a *App) clientsDirInfo() config.ClientsDirInfo {
	if a == nil {
		return config.ClientsDirInfo{}
	}
	a.clientsDirOnce.Do(func() {
		a.clientsDir = config.ResolveClientsDir(a.opts.DataDir)
	})
	return a.clientsDir
}

func (a *App) clientsDirReadOnly() bool {
	return a.clientsDirInfo().ReadOnly
}

func (a *App) clientsStatusValue() clientsDirStatus {
	info := a.clientsDirInfo()
	var cfg config.Config
	if a != nil && a.cfg != nil {
		cfg = a.cfg.Read()
	}
	status := clientsDirStatus{
		FromEnvironment: info.FromEnvironment,
		ReadOnly:        info.ReadOnly,
	}
	if info.FromEnvironment {
		status.Variable = config.ClientsDirEnv
	}

	velaEnabled := frontendDesired(cfg, "vela")
	velaDir := ""
	if info.Dir != "" {
		velaDir = filepath.Join(info.Dir, "vela")
	}
	velaReady := velaDir != "" && webclient.VelaReady(velaDir)
	velaVersion := ""
	if velaReady && a != nil && a.cfg != nil {
		velaVersion = a.velaManager().Status().InstalledVersion
	}
	status.Vela = clientPresenceStatus{
		Enabled:  velaEnabled,
		Ready:    velaReady,
		Missing:  info.ReadOnly && velaEnabled && !velaReady,
		Version:  velaVersion,
		Expected: "vela/index.html",
	}

	jfEnabled := frontendDesired(cfg, "jellyfin")
	jfDir := ""
	if info.Dir != "" {
		jfDir = filepath.Join(info.Dir, "jellyfin-web")
	}
	jfReady := jfDir != "" && webclient.Ready(jfDir)
	jfVersion := ""
	if jfReady {
		jfVersion = webclient.Version
	}
	status.JellyfinWeb = clientPresenceStatus{
		Enabled:  jfEnabled,
		Ready:    jfReady,
		Missing:  info.ReadOnly && jfEnabled && !jfReady,
		Version:  jfVersion,
		Expected: "jellyfin-web/" + webclient.Version,
	}
	return status
}

func (a *App) clientsStatus(context.Context) any {
	return a.clientsStatusValue()
}

func (a *App) logClientsDirStatus() {
	if a == nil || a.log == nil {
		return
	}
	status := a.clientsStatusValue()
	if !status.ReadOnly {
		return
	}
	if status.Vela.Missing {
		a.log.Warn("vela web client is missing from read-only clients directory",
			"env", config.ClientsDirEnv,
			"expected", status.Vela.Expected,
		)
	}
	if status.JellyfinWeb.Missing {
		a.log.Warn("jellyfin web client is missing from read-only clients directory",
			"env", config.ClientsDirEnv,
			"expected", status.JellyfinWeb.Expected,
		)
	}
}

func missingClientsSummary(st clientsDirStatus) string {
	var missing []string
	if st.Vela.Missing {
		missing = append(missing, "Vela ("+st.Vela.Expected+")")
	}
	if st.JellyfinWeb.Missing {
		missing = append(missing, "Jellyfin Web ("+st.JellyfinWeb.Expected+")")
	}
	if len(missing) == 0 {
		return ""
	}
	return "Missing pre-seeded web client(s) in read-only " + config.ClientsDirEnv + ": " + strings.Join(missing, ", ") + "."
}
