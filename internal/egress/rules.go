package egress

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

type hostRule struct {
	host     string
	proxy    *url.URL
	err      error
	operator bool
}

func (p Policy) selectRule(host string) (*url.URL, string, error) {
	return p.matchRule(host, false)
}

func (p Policy) matchRule(host string, operatorOnly bool) (*url.URL, string, error) {
	host = config.OutboundHost(host)
	var best hostRule
	for _, rule := range p.rules {
		if operatorOnly && !rule.operator {
			continue
		}
		if rule.host == host {
			best = rule
			break
		}
		if domain, suffix := strings.CutPrefix(rule.host, "."); suffix &&
			(host == domain || strings.HasSuffix(host, rule.host)) && len(rule.host) > len(best.host) {
			best = rule
		}
	}
	if best.host != "" && bypass(host, nil) {
		return nil, best.host, nil
	}
	return best.proxy, best.host, best.err
}

// ExplicitProxy is used by URL-mode plugins, which do not inherit ambient
// HTTP proxy variables when Ether's route proxy is disabled.
func (p Policy) ExplicitProxy(cap Capability, req *http.Request) (*url.URL, error) {
	if p.Enabled {
		return p.selectProxy(req, cap)
	}
	if req.Context().Value(operatorRouteKey{}) == true {
		proxy, _, err := p.matchRule(requestHost(req), true)
		return proxy, err
	}
	proxy, _, err := p.selectRule(requestHost(req))
	if proxy != nil || err != nil {
		reportProxyDNS(req, cap)
	}
	return proxy, err
}

func (p Policy) nntpProxy(addr string) (*url.URL, error) {
	host, _, err := net.SplitHostPort(addr)
	if err == nil {
		if proxy, rule, err := p.selectRule(host); rule != "" {
			return proxy, err
		}
	}
	if !p.Enabled || !p.Usenet {
		return nil, nil
	}
	if p.Proxy == nil || p.Proxy.Hostname() == "" {
		return nil, ErrNotConfigured
	}
	return p.Proxy, nil
}

// Connection explains the configured first-hop selection for a source host.
// It only returns a display address, with proxy userinfo removed.
func (p Policy) Connection(cap Capability, target *url.URL, explicitOnly bool) (address, rule string, err error) {
	proxy, rule, err := p.selectRule(target.Hostname())
	if rule == "" {
		switch {
		case cap == CapUsenet:
			proxy, err = p.nntpProxy(target.Host)
		case explicitOnly:
			proxy, err = p.ExplicitProxy(cap, &http.Request{URL: target})
		default:
			proxy, err = p.selectProxy(&http.Request{URL: target}, cap)
		}
	}
	if proxy != nil {
		address = (&url.URL{Scheme: proxy.Scheme, Host: proxy.Host}).String()
	}
	return address, rule, err
}
