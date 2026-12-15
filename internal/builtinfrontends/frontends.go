// Package builtinfrontends declares the front ends registered by Ether.
package builtinfrontends

import (
	"errors"
	"path"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/dlna"
	"github.com/braedonsaunders/ether/internal/frontends/m3u"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/stremio"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/frontends/xtream"
)

type Frontend interface {
	frontend.Frontend
	ReservedPaths() []string
}

type Config struct {
	Plex      plex.Frontend
	Vela      vela.Frontend
	MachineID string
	Version   string
}

// Frontends is used for runtime registration and for path validation before
// any front ends are mounted, including when an owner has disabled one.
func Frontends(cfg Config) []Frontend {
	return []Frontend{
		cfg.Plex,
		mediabrowser.Jellyfin{MachineID: cfg.MachineID},
		mediabrowser.Emby{MachineID: cfg.MachineID},
		silo.Frontend{MachineID: cfg.MachineID, Version: cfg.Version},
		cfg.Vela,
		stremio.Frontend{},
		webdav.Frontend{},
		dlna.Frontend{MachineID: cfg.MachineID},
		xtreamFrontend{},
		m3u.Frontend{},
	}
}

// Xtream exposes its registered routes under its mount and at the server root.
type xtreamFrontend struct{ xtream.Frontend }

func (xtreamFrontend) ReservedPaths() []string {
	routes, err := xtream.RegisteredRoutes()
	if err != nil {
		panic(err)
	}
	paths := []string{xtream.MountPath}
	for _, route := range routes {
		prefix, _, _ := strings.Cut(route.Pattern, "/{")
		paths = append(paths, prefix)
	}
	return paths
}

const ConsolePath = "/ether"

func ConsoleDiscoveryPaths() []string {
	return []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/ether/mcp",
		"/.well-known/oauth-authorization-server",
	}
}

var reservedPaths = sync.OnceValue(func() map[string]struct{} {
	result := map[string]struct{}{
		ConsolePath: {},
		strings.TrimSuffix(arrdownload.Prefix, "/"): {},
	}
	for _, discovery := range ConsoleDiscoveryPaths() {
		result[discovery] = struct{}{}
	}
	for _, f := range Frontends(Config{}) {
		for _, prefix := range f.ReservedPaths() {
			if prefix != "" && prefix != "/" {
				result[prefix] = struct{}{}
			}
		}
	}
	return result
})

// ValidateAdapterPrefix checks the path the adapter will claim on a listener.
func ValidateAdapterPrefix(prefix string) error {
	prefix = strings.TrimSuffix(prefix, "/")
	if !strings.HasPrefix(prefix, "/") || path.Clean(prefix) != prefix || prefix == "/" {
		return errors.New("choose a path below the server address, such as /opds")
	}
	for reserved := range reservedPaths() {
		if prefixesOverlap(prefix, reserved) {
			return errors.New("choose a path that does not overlap a built-in app path")
		}
	}
	return nil
}

func prefixesOverlap(left, right string) bool {
	for {
		leftSegment, leftRest, _ := strings.Cut(left, "/")
		rightSegment, rightRest, _ := strings.Cut(right, "/")
		if !strings.EqualFold(leftSegment, rightSegment) {
			return false
		}
		if leftRest == "" || rightRest == "" {
			return true
		}
		left, right = leftRest, rightRest
	}
}
