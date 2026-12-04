package config

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
)

const (
	OutboundProxyRulesEnv     = "ETHER_OUTBOUND_PROXY_RULES"
	OutboundProxyRulesFileEnv = "ETHER_OUTBOUND_PROXY_RULES_FILE"
	OutboundRuleLockPrefix    = "outbound.rules."
	OutboundDirect            = "direct"
	outboundMaskedPassword    = "\x00" // A control character cannot be part of a configured password.
)

// OutboundRule selects a proxy for a hostname, or for a domain and all
// its subdomains when Host begins with a dot.
type OutboundRule struct {
	Host  string `json:"host"`
	Proxy string `json:"proxy"`
}

func OutboundHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

func ValidOutboundRuleHost(host string) bool {
	domain := strings.TrimPrefix(host, ".")
	if ip := net.ParseIP(domain); ip != nil {
		return domain == host
	}
	if strings.Contains(domain, ":") || !validBypass(domain) || strings.HasPrefix(domain, ".") {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
	}
	return true
}

// ProxyURL returns nil for an explicitly direct rule.
func (r OutboundRule) ProxyURL() (*url.URL, error) {
	if strings.TrimSpace(r.Proxy) == OutboundDirect {
		return nil, nil
	}
	raw := strings.TrimSpace(r.Proxy)
	u, err := parseEnvProxyURL(raw)
	if err != nil || !ValidOutboundRuleHost(strings.TrimSuffix(u.Hostname(), ".")) ||
		strings.HasPrefix(u.Hostname(), ".") || strings.ContainsAny(raw, "?#") || strings.HasSuffix(raw, "//") ||
		(u.User != nil && !validProxyUser(u.User)) {
		return nil, errOutboundURL
	}
	return u, nil
}

func validProxyUser(user *url.Userinfo) bool {
	password, _ := user.Password()
	return (user.Username() != "" || password != "") && plainSecret(user.Username(), false) && plainSecret(password, true)
}

func (r OutboundRule) Masked() OutboundRule {
	if u, err := url.Parse(strings.TrimSpace(r.Proxy)); err == nil && u.User != nil {
		if _, hasPassword := u.User.Password(); !hasPassword {
			return r
		}
		u.User = url.UserPassword(u.User.Username(), outboundMaskedPassword)
		r.Proxy = u.String()
	} else if err != nil && strings.Contains(r.Proxy, "@") {
		r.Proxy = "xxxxx"
	}
	return r
}

// HasMaskedPassword reports whether the rule carries the API's password placeholder.
func (r OutboundRule) HasMaskedPassword() bool {
	u, err := url.Parse(r.Proxy)
	if err != nil || u.User == nil {
		return false
	}
	password, _ := u.User.Password()
	return password == outboundMaskedPassword || (u.User.Username() == "xxxxx" && password == "xxxxx")
}

// MatchesMaskedProxy also accepts the former placeholder that masked both credentials.
func (r OutboundRule) MatchesMaskedProxy(proxy string) bool {
	if r.Masked().Proxy == proxy {
		return true
	}
	u, err := url.Parse(r.Proxy)
	if err != nil || u.User == nil {
		return false
	}
	u.User = url.UserPassword("xxxxx", "xxxxx")
	return u.String() == proxy
}

// RuleLocked reports whether the rule came from operator settings.
func (o Outbound) RuleLocked(host string) bool {
	return slices.Contains(o.lockedRules, OutboundHost(host))
}

func (o Outbound) Rule(host string) OutboundRule {
	host = OutboundHost(host)
	for _, rule := range o.Rules {
		if OutboundHost(rule.Host) == host {
			return rule
		}
	}
	return OutboundRule{}
}

// SetRule replaces a rule by pattern. An empty proxy removes it.
func (o *Outbound) SetRule(rule OutboundRule) {
	rule.Host = OutboundHost(rule.Host)
	o.Rules = slices.DeleteFunc(o.Rules, func(old OutboundRule) bool {
		return OutboundHost(old.Host) == rule.Host
	})
	if rule.Proxy != "" {
		o.Rules = append(o.Rules, rule)
	}
}

func outboundRuleProblems(rules []OutboundRule) []OutboundProblem {
	var problems []OutboundProblem
	seen := make(map[string]bool, len(rules))
	for i, rule := range rules {
		host := OutboundHost(rule.Host)
		field := fmt.Sprintf("outbound.rules.%d", i)
		switch {
		case !ValidOutboundRuleHost(host):
			problems = append(problems, OutboundProblem{field + ".host", "enter a hostname or a domain starting with a dot"})
		case seen[host]:
			problems = append(problems, OutboundProblem{field + ".host", "a rule already exists for this host"})
		}
		seen[host] = true
		if _, err := rule.ProxyURL(); err != nil {
			problems = append(problems, OutboundProblem{field + ".proxy", "enter direct or an http://, https://, or socks5:// proxy with a host and port"})
		}
	}
	return problems
}

func outboundEnvRules() ([]OutboundRule, error) {
	raw := strings.TrimSpace(os.Getenv(OutboundProxyRulesEnv))
	source := OutboundProxyRulesEnv
	if file := strings.TrimSpace(os.Getenv(OutboundProxyRulesFileEnv)); raw == "" && file != "" {
		source = OutboundProxyRulesFileEnv
		f, err := os.Open(file)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", source, err)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxEnvSecretFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", source, err)
		}
		if len(b) > maxEnvSecretFileBytes {
			return nil, fmt.Errorf("%s exceeds %d bytes", source, maxEnvSecretFileBytes)
		}
		raw = strings.TrimSpace(string(b))
		if raw == "" {
			return nil, fmt.Errorf("%s is empty", source)
		}
		raw = strings.NewReplacer("\r\n", "\n", "\n", ",").Replace(raw)
	}
	if raw == "" {
		return nil, nil
	}
	var rules []OutboundRule
	for i, entry := range strings.Split(raw, ",") {
		host, value, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("%s entry %d must be host=proxy or host=direct", source, i+1)
		}
		rules = append(rules, OutboundRule{Host: OutboundHost(host), Proxy: strings.TrimSpace(value)})
	}
	if problems := outboundRuleProblems(rules); len(problems) != 0 {
		var index int
		_, _ = fmt.Sscanf(problems[0].Field, "outbound.rules.%d", &index)
		return nil, fmt.Errorf("%s entry %d: %s", source, index+1, problems[0].Message)
	}
	return rules, nil
}
