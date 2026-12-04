package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A configured public host (the reverse proxy's name) passes the MCP
// boundary check; any other name is still rejected as DNS rebinding.
func TestBoundaryConfiguredPublicHost(t *testing.T) {
	allowed := []string{"alice.example.com"}
	for _, tc := range []struct {
		host string
		ok   bool
	}{
		{"alice.example.com", true},
		{"alice.example.com:443", true},
		{"ALICE.EXAMPLE.COM", true},
		{"evil.example.com", false},
		{"alice.example.com.evil.example.com", false},
		{"localhost", true},
		{"192.168.1.5:32400", true},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/ether/mcp", strings.NewReader(`{}`))
		v := checkBoundary(r, allowed, nil)
		if tc.ok && v != nil {
			t.Errorf("host %q rejected: %+v", tc.host, v)
		}
		if !tc.ok && (v == nil || v.status != http.StatusMisdirectedRequest) {
			t.Errorf("host %q accepted, want 421", tc.host)
		}
	}
}
