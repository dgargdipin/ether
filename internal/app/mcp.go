package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/mcp"
)

// mcpAllowedHosts is the MCP endpoint's Host allowlist beyond localhost
// and IP literals (which the MCP boundary always accepts): this machine's
// own name, plus the host of every public address Ether is configured to
// publish — ETHER_PUBLIC_URL, the effective Plex custom URLs and public
// host, and per-app published addresses — so MCP stays reachable through
// the reverse proxy that serves those names. Nothing else is accepted, so
// the DNS-rebinding protection is unchanged for arbitrary Host headers.
func mcpAllowedHosts(cfg config.Config) []string {
	var hosts []string
	seen := map[string]bool{}
	add := func(host string) {
		host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(strings.Trim(host, "[]")), "."))
		if host == "" || host == "localhost" || net.ParseIP(host) != nil || seen[host] {
			return
		}
		seen[host] = true
		hosts = append(hosts, host)
	}
	addURL := func(raw string) {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Host != "" {
			add(u.Hostname())
		}
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		add(host)
		if !strings.Contains(host, ".") {
			add(host + ".local")
		}
	}
	add(config.EnvPublicURLHost())
	for _, raw := range cfg.Plex.EffectiveCustomURLs() {
		addURL(raw)
	}
	if public := strings.TrimSpace(cfg.Plex.EffectivePublicHost()); public != "" {
		if strings.Contains(public, "://") {
			addURL(public)
		} else if h, _, err := net.SplitHostPort(public); err == nil {
			add(h)
		} else {
			add(strings.TrimSuffix(public, "/"))
		}
	}
	for _, fe := range cfg.Frontends {
		for _, raw := range fe.EffectivePublishedAddresses() {
			addURL(raw)
		}
	}
	return hosts
}

// mcpPublicOrigin uses the configured HTTPS origin only when the proxy
// preserves its authority and confirms HTTPS on the public side.
func (a *App) mcpPublicOrigin(r *http.Request) string {
	if r.TLS != nil || clientnet.ForwardedProto(r) != "https" {
		return ""
	}
	public, err := url.Parse(config.EnvPublicURL())
	if err != nil || public.Scheme != "https" {
		return ""
	}
	host := clientnet.SanitizeHost(r.Host)
	requestOrigin := clientnet.RequestOrigin{Scheme: "https", Host: host}.CanonicalBase("")
	publicOrigin := clientnet.RequestOrigin{Scheme: public.Scheme, Host: public.Host}.CanonicalBase("")
	if requestOrigin != publicOrigin {
		return ""
	}
	// Require a configured proxy even on loopback. Forwarded client and
	// authority headers are irrelevant to this decision.
	peer, ok := clientnet.PeerAddr(r)
	if ok {
		for _, prefix := range a.trustedProxyPrefixes() {
			if prefix.Contains(peer) {
				return publicOrigin
			}
		}
	}
	return ""
}

func (a *App) buildMCPPairing() (*mcp.Pairing, error) {
	if a.db == nil || a.users == nil || a.cfg == nil {
		return nil, fmt.Errorf("mcp: database, users and config required")
	}
	grants, err := identity.NewGrants(a.db, a.users, 30*24*time.Hour, nil)
	if err != nil {
		return nil, err
	}
	return mcp.NewPairing(mcp.PairingOptions{
		DB:             a.db,
		AllowedHosts:   mcpAllowedHosts(a.cfg.Read()),
		ExternalOrigin: a.mcpPublicOrigin,
		Grants:         grants,
		ClientIP:       a.frontendClientIP,
		Logger:         a.log.With("component", "mcp-pairing"),
		Authorize: func(ctx context.Context) (int64, error) {
			if acc, ok := admin.RequestAccess(ctx); !ok || !acc.Owner {
				return 0, fmt.Errorf("owner required")
			}
			owner, err := a.users.Owner(ctx)
			if err != nil || owner == nil {
				return 0, fmt.Errorf("owner required")
			}
			return owner.ID, nil
		},
	})
}

// mcpHandlers mounts the console MCP pairing routes under /api/agent/mcp (WS5).
func (a *App) mcpHandlers(m map[string]http.Handler) {
	pairing, err := a.buildMCPPairing()
	if err != nil {
		a.log.Warn("mcp pairing unavailable", "err", err)
		return
	}
	m["agent/mcp"] = pairing.Handler()
}

// mountMCP keeps OAuth browser authorization behind the console gate.
func (a *App) mountMCP(mux *http.ServeMux) {
	if a.extendRT == nil || a.extendRT.tools == nil {
		return
	}
	pairing, err := a.buildMCPPairing()
	if err != nil {
		a.log.Warn("mcp unavailable", "err", err)
		return
	}
	store := agent.NewStore(a.db)
	srv, err := mcp.New(mcp.Options{
		Catalogue:      a.extendRT.tools,
		AllowedHosts:   mcpAllowedHosts(a.cfg.Read()),
		ExternalOrigin: a.mcpPublicOrigin,
		Approvals:      store,
		Authenticate:   pairing.Authenticate,
		Resources:      mcp.DefaultResources(""),
		Version:        a.opts.Version,
		Logger:         a.log.With("component", "mcp"),
		OnApproval: func(ctx context.Context, appr agent.Approval) {
			if a.streamRT != nil {
				_ = a.streamRT.Publish(ctx, admin.StreamAgentApproval, map[string]any{
					"approvalId":  appr.ID,
					"threadId":    appr.ThreadID,
					"tool":        appr.ToolName,
					"category":    appr.Category,
					"description": appr.Description,
					"status":      appr.Status,
				})
			}
		},
		Audit: func(ctx context.Context, e mcp.AuditEvent) {
			_ = store.Audit(ctx, "", e.Tool, fmt.Sprintf("mcp:viewer:%d", e.ViewerID), e.Status, e.Error, e.Duration)
		},
	})
	if err != nil {
		a.log.Warn("mcp server unavailable", "err", err)
		return
	}
	// A hosted MCP client cannot complete interactive proxy SSO. Only the
	// OAuth browser step uses the console header. Keep LAN-only access for
	// direct installations that have not configured proxy authentication.
	direct := func(h http.Handler) http.Handler {
		if a.proxyAuth != nil {
			return h
		}
		return lanOnly(a.log, a.lanRefusalLimiter(), h, a.cfg.TrustedProxyCIDRs, nil)
	}
	mux.Handle("/ether/mcp", a.perf.wrap("mcp", direct(srv.Handler())))
	oauth := pairing.OAuthHandler()
	machineOAuth := direct(oauth)
	mux.Handle("/ether/oauth/register", machineOAuth)
	mux.Handle("/ether/oauth/token", machineOAuth)
	mux.Handle("/.well-known/oauth-protected-resource", machineOAuth)
	mux.Handle("/.well-known/oauth-protected-resource/ether/mcp", machineOAuth)
	mux.Handle("/.well-known/oauth-authorization-server", machineOAuth)
	mux.Handle("/ether/oauth/authorize", a.proxyConsoleNetwork(oauth, nil))
}
