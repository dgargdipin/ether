package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestSimklWorkerRespectsEffectiveConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, clientID, secret string
		enabled                bool
	}{
		{name: "disabled"},
		{name: "secret without client ID", secret: "env-secret"},
		{name: "environment credentials", clientID: "env-id", secret: "env-secret", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ETHER_SIMKL_CLIENT_ID", tc.clientID)
			t.Setenv("ETHER_SIMKL_CLIENT_SECRET", tc.secret)
			cfg, err := config.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			a := &App{cfg: cfg}
			auth := a.simklService().Auth
			if a.simklEnabled() != tc.enabled || auth.ClientID != tc.clientID || auth.ClientSecret != tc.secret {
				t.Fatal("worker did not use effective Simkl configuration")
			}
		})
	}
}
