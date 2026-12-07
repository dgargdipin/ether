package app

import "github.com/braedonsaunders/ether/internal/simkl"

func (a *App) simklEnabled() bool {
	c := a.cfg.Get().Simkl
	return c.Enabled && c.ClientID != ""
}

func (a *App) simklAuth() simkl.AuthClient {
	c := a.cfg.Get().Simkl
	return simkl.AuthClient{ClientID: c.ClientID, ClientSecret: c.ClientSecret}
}
func (a *App) simklService() simkl.Service {
	return simkl.Service{
		Auth:   a.simklAuth(),
		Tokens: simkl.TokenStore{DB: a.db, Sealer: a.cfg},
		State:  a.state,
		OnTokenExpired: func(userID int64, errMsg string) {
			a.emitTokenExpired("simkl", "watch_sync", "", userID, errMsg)
		},
	}
}
