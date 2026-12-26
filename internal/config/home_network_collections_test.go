package config

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestHomeNetworkCollectionSettingPrecedence(t *testing.T) {
	t.Setenv(HomeNetworkCollectionsEnv, "")
	if err := os.Unsetenv(HomeNetworkCollectionsEnv); err != nil {
		t.Fatal(err)
	}
	p := Personalize{}
	want := []string{"HBO Max", "Netflix", "Disney+", "Hulu", "Prime Video", "Apple TV+", "Paramount+", "Peacock", "Starz", "AMC+"}
	if got := p.EffectiveHomeNetworkCollections(); len(got) != 35 || !slices.Equal(got[:len(want)], want) || !slices.IsSortedFunc(got[len(want):], func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	}) {
		t.Fatalf("starter order = %v, want %v", got, want)
	}
	p.HomeNetworkCollections = []string{}
	if got := p.EffectiveHomeNetworkCollections(); got == nil || len(got) != 0 {
		t.Fatalf("explicit empty list = %#v", got)
	}
	p.HomeNetworkCollections = []string{"Harbor TV", "Summit Channel"}
	if got := p.EffectiveHomeNetworkCollections(); !slices.Equal(got, p.HomeNetworkCollections) {
		t.Fatalf("file order = %v", got)
	}
	t.Setenv(HomeNetworkCollectionsEnv, "  Summit Channel, Harbor TV , ")
	if got := p.EffectiveHomeNetworkCollections(); !slices.Equal(got, []string{"Summit Channel", "Harbor TV"}) {
		t.Fatalf("deployment order = %v", got)
	}
}
