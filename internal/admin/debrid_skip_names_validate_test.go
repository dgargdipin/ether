package admin

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestRealDebridSkipAddNamesValidation(t *testing.T) {
	has := func(cfg config.Config) bool {
		for _, e := range ValidateConfig(cfg) {
			if e.Field == "debrid.realDebridSkipAddNames" {
				return true
			}
		}
		return false
	}
	cfg := config.Defaults(t.TempDir())
	if has(cfg) {
		t.Fatal("default config refused")
	}
	cfg.Debrid.RealDebridSkipAddNames = []string{"WEB-DL", "WEBRip"}
	if has(cfg) {
		t.Fatal("valid list refused")
	}
	cfg.Debrid.RealDebridSkipAddNames = []string{"WEB-DL", " "}
	if !has(cfg) {
		t.Fatal("blank entry accepted")
	}
}
