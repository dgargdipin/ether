package plugins

import (
	"slices"
	"testing"
)

func TestKeepDeclaredPublicIPGrants(t *testing.T) {
	man := Manifest{Ether: &EtherBlock{Permissions: Permissions{Network: []string{
		"8.8.8.8:8443", "[2606:4700:4700::1111]:443", "127.0.0.1", "10.0.0.1", "media.example",
	}}}}
	g := Grants{LocalHosts: []string{"tuner.local:8080"}, OperatorHosts: []string{"custom.example"}}
	want := []string{"tuner.local:8080", "8.8.8.8:8443", "[2606:4700:4700::1111]:443"}
	if !keepDeclaredPublicIPGrants(man, &g) || !slices.Equal(g.LocalHosts, want) {
		t.Fatalf("migrated hosts = %v, want %v", g.LocalHosts, want)
	}
	if keepDeclaredPublicIPGrants(man, &g) {
		t.Fatal("migration changed already migrated grants")
	}
	next := Grants{Viewers: []int64{1}, OperatorHosts: []string{}}
	next.keepOmitted(g)
	if !slices.Equal(next.LocalHosts, want) || len(next.OperatorHosts) != 0 {
		t.Fatalf("partial reinstall grants = %+v", next)
	}
	revoked := Grants{Revoked: []string{"network"}}
	if keepDeclaredPublicIPGrants(man, &revoked) {
		t.Fatal("migration restored revoked network access")
	}
}
