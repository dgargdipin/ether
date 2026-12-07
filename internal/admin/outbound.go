package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/remote"
)

func (h *Handler) handleOutboundCheck(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	cfg := h.deps.Config.Get()
	o := cfg.Outbound
	if len(bytes.TrimSpace(body)) > 0 && string(bytes.TrimSpace(body)) != "null" {
		var posted config.Outbound
		if err := json.Unmarshal(body, &posted); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", "could not read the proxy settings")
			return
		}
		if isRedacted(posted.Password) && strings.TrimSpace(posted.URL) == strings.TrimSpace(cfg.Outbound.URL) {
			posted.Password = cfg.Outbound.Password
		} else if isRedacted(posted.Password) {
			posted.Password = ""
		}
		posted.Rules = cfg.Outbound.Rules
		o = posted
	}
	if probs := o.Problems(); len(probs) > 0 && (o.Enabled || strings.TrimSpace(o.URL) != "") {
		errs := make([]FieldError, len(probs))
		for i, p := range probs {
			errs[i] = FieldError{Field: p.Field, Message: p.Message}
		}
		writeValidationError(w, errs)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	res := remote.CheckEgress(ctx, egress.PolicyFrom(o), nil)
	res.RemoteAccess = cfg.Plex.EffectiveRemoteAccess()
	if host := strings.TrimSpace(cfg.Plex.EffectivePublicHost()); host != "" {
		res.PublishedIP = host
		res.PublishedError = ""
	}
	if o.Password != "" {
		res.SourceError = strings.ReplaceAll(res.SourceError, o.Password, "")
		res.PublishedError = strings.ReplaceAll(res.PublishedError, o.Password, "")
		res.PlexTVError = strings.ReplaceAll(res.PlexTVError, o.Password, "")
	}
	writeJSON(w, http.StatusOK, res)
}

var connectionRoutes = map[string]egress.Capability{
	"indexers": egress.CapIndexers, "stremio": egress.CapStremio,
	"liveTV": egress.CapLiveTV, "debrid": egress.CapDebrid,
	"usenet": egress.CapUsenet, "metadata": egress.CapMetadata,
	"plugins": egress.CapPlugins, "remotePlugin": egress.CapPlugins, "remoteStremio": egress.CapPlugins,
}

func (h *Handler) handleOutboundConnection(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	route := q.Get("route")
	capability, ok := connectionRoutes[route]
	host := config.OutboundHost(q.Get("host"))
	if !ok || strings.HasPrefix(host, ".") || !config.ValidOutboundRuleHost(host) {
		writeError(w, http.StatusBadRequest, "invalid_connection", "invalid source host or route")
		return
	}
	scheme, authority := q.Get("scheme"), host
	if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	if port := q.Get("port"); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			writeError(w, http.StatusBadRequest, "invalid_connection", "invalid source port")
			return
		}
		authority = net.JoinHostPort(host, port)
	}
	if scheme != "http" && scheme != "https" {
		scheme = "https"
	}
	target := &url.URL{Scheme: scheme, Host: authority}
	c := h.deps.Config.Get()
	address, rule, err := egress.PolicyFrom(c.Outbound).Connection(capability, target, route == "remotePlugin" || route == "remoteStremio")
	var locked string
	for _, path := range h.deps.Config.LockedSettings() {
		if path == config.OutboundRuleLockPrefix+host || (rule != "" && path == config.OutboundRuleLockPrefix+rule) {
			locked = h.deps.Config.EnvironmentLock(path)
			if locked == "" {
				locked = "policy"
			}
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"proxy": address, "rule": rule, "locked": locked, "unavailable": err != nil,
	})
}

func (h *Handler) handleOutboundRule(w http.ResponseWriter, r *http.Request) {
	var edit struct {
		Host         string `json:"host"`
		PreviousHost string `json:"previousHost"`
		Proxy        string `json:"proxy"`
		FromRule     string `json:"fromRule"`
		FromRoute    bool   `json:"fromRoute"`
		Remove       bool   `json:"remove"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil || strictDecode(body, &edit) != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read the proxy rule")
		return
	}
	host, previous := config.OutboundHost(edit.Host), config.OutboundHost(edit.PreviousHost)
	errs, err := h.saveConfig(func(prev config.Config) (config.Config, []FieldError, error) {
		rule := config.OutboundRule{Host: host, Proxy: strings.TrimSpace(edit.Proxy)}
		if !config.ValidOutboundRuleHost(host) || (previous != "" && !config.ValidOutboundRuleHost(previous)) {
			return prev, []FieldError{{Field: "host", Message: "enter a hostname or a domain starting with a dot"}}, nil
		}
		existing := prev.Outbound.Rule(host)
		switch {
		case edit.Remove:
			rule.Proxy = ""
		case edit.FromRule != "":
			rule.Proxy = prev.Outbound.Rule(edit.FromRule).Proxy
		case edit.FromRoute:
			rule.Proxy = prev.Outbound.URL
			if u, err := prev.Outbound.ProxyURL(); err == nil && (prev.Outbound.Username != "" || prev.Outbound.Password != "") {
				u.User = url.UserPassword(prev.Outbound.Username, prev.Outbound.Password)
				rule.Proxy = u.String()
			}
		case rule.HasMaskedPassword():
			old := prev.Outbound.Rule(previous)
			if !old.MatchesMaskedProxy(rule.Proxy) {
				return prev, []FieldError{{Field: "proxy", Message: "enter the full proxy URL to replace its credentials"}}, nil
			}
			rule.Proxy = old.Proxy
		}
		if !edit.Remove && previous != host && existing.Proxy != "" {
			return prev, []FieldError{{Field: "host", Message: "a rule already exists for this host"}}, nil
		}
		if !edit.Remove {
			if _, err := rule.ProxyURL(); err != nil {
				return prev, []FieldError{{Field: "proxy", Message: "enter direct or an http://, https://, or socks5:// proxy with a host and port"}}, nil
			}
		}
		next := prev
		next.Outbound.Rules = slices.Clone(prev.Outbound.Rules)
		if previous != "" && previous != host {
			next.Outbound.SetRule(config.OutboundRule{Host: previous})
		}
		next.Outbound.SetRule(rule)
		return next, nil, nil
	}, nil, nil, func(_, _ config.Config) bool { return false }, "outbound")
	switch {
	case err != nil:
		h.log.Error("admin: save proxy rule", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save proxy rule")
	case len(errs) > 0:
		writeValidationError(w, errs)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"config": effectiveRedacted(h.deps.Config.Read())})
	}
}
