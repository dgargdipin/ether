package config

import (
	"encoding/json"
	"path/filepath"
)

// WriteStartFreshConfig stages a sealed defaults document using the live
// credential key. The live settings stay in place until the recovery swap.
func (s *Store) WriteStartFreshConfig(path string, schema string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	old := s.storedConfig()
	fresh := Defaults(filepath.Dir(s.path))
	fresh.Database = old.Database
	fresh.Database.ResetSchema = schema
	fresh.Server.MachineIdentifier = old.Server.MachineIdentifier
	fresh.Server.FriendlyName = old.Server.FriendlyName
	fresh.Server.DefaultStreamLimit = old.Server.DefaultStreamLimit
	// These settings keep the existing console and Plex addresses reachable.
	fresh.Server.Port, fresh.Server.PortExplicit = old.Server.Port, old.Server.PortExplicit
	fresh.Server.BindAddress = old.Server.BindAddress
	fresh.Server.NodeRoles = old.Server.NodeRoles
	fresh.Server.InternalAddress = old.Server.InternalAddress
	fresh.Server.ConsolePort = old.Server.ConsolePort
	fresh.Server.DisableConsoleOnMainPort = old.Server.DisableConsoleOnMainPort
	fresh.Server.AllowRemoteConsole = old.Server.AllowRemoteConsole
	fresh.Server.TrustedProxyCIDRs = old.Server.TrustedProxyCIDRs
	if plex, ok := old.Frontends["plex"]; ok {
		fresh.Frontends = map[string]Frontend{"plex": {Enabled: plex.Enabled}}
	}
	fresh.Plex = Plex{
		SetupOwnerRetained: true,
		LANViewerID:        old.Plex.LANViewerID,
		Token:              old.Plex.Token, ClientIdentifier: old.Plex.ClientIdentifier,
		OwnerPlexID: old.Plex.OwnerPlexID, OwnerUsername: old.Plex.OwnerUsername,
		Claimed: old.Plex.Claimed, ClaimedFromEnvironment: old.Plex.ClaimedFromEnvironment,
		RemoteAccess: old.Plex.RemoteAccess, UseUPnP: old.Plex.UseUPnP,
		PublicPort: old.Plex.PublicPort, PublicHost: old.Plex.PublicHost, CustomURLs: old.Plex.CustomURLs,
		CertFile: old.Plex.CertFile, KeyFile: old.Plex.KeyFile, CertHash: old.Plex.CertHash,
		SecureConnections: old.Plex.SecureConnections,
	}
	// Viewer directory links depend on the configured sign-in providers.
	fresh.SignInProviders = old.SignInProviders
	b, err := json.MarshalIndent(fresh, "", "  ")
	if err != nil {
		return err
	}
	b, err = sealDocument(b, s.credentialKey)
	if err != nil {
		return err
	}
	return writeFileAtomicWithDirSync(path, b, 0o600, syncDirAfterRename)
}
