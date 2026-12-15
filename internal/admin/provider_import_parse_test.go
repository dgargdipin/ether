package admin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestProviderImportParsers(t *testing.T) {
	for _, tc := range []struct {
		file  string
		parse func([]byte) ([]importProvider, error)
		check func(*testing.T, []importProvider)
	}{
		{
			// https://github.com/sirrobot01/decypharr/blob/v2.7.2/docs/src/content/docs/guides/configuration.md
			"decypharr.json", parseDecypharr,
			func(t *testing.T, rows []importProvider) {
				d, u := rows[0].debrid, rows[1].usenet
				if d == nil || d.Kind != config.DebridRealDebrid || d.Name != "RD Primary" || d.APIKey != "fixture-primary-key" || !d.Enabled {
					t.Fatal("primary debrid account was not mapped")
				}
				if u == nil || u.Priority != 1 || !u.Backfill || u.Backbone != "Example backbone" ||
					!u.TLS || u.Port != 563 || u.Connections != 20 || !u.Enabled || u.Password != "fixture-password" {
					t.Fatal("Decypharr NNTP account was not mapped")
				}
			},
		},
		{
			"sabnzbd.ini", func(b []byte) ([]importProvider, error) { return parseSABnzbd(string(b)) },
			func(t *testing.T, rows []importProvider) {
				a, b := rows[0].usenet, rows[1].usenet
				if a == nil || a.Name != "Test, Main" || a.Username != "fixture-user" || a.Password != "hash##" ||
					a.Host != "news.example.com" || a.Port != 563 || !a.TLS || !a.Enabled || a.Connections != 20 || a.Backfill {
					t.Fatal("SABnzbd primary account or encoded password was not mapped")
				}
				if b == nil || b.Password != "fixture=backup" || b.Enabled || !b.Backfill || b.Priority != 10 {
					t.Fatal("SABnzbd disabled optional account was not mapped")
				}
			},
		},
		{
			"nzbget.conf", func(b []byte) ([]importProvider, error) { return parseNZBGet(parseNZBGetFile(string(b)), false) },
			func(t *testing.T, rows []importProvider) {
				a, b := rows[0].usenet, rows[1].usenet
				if a == nil || a.Host != "my.newsserver.com" || a.Port != 563 || !a.TLS || !a.Enabled ||
					a.Username != "fixture-user" || a.Password != "fixture-password" || a.Connections != 8 || a.Backfill {
					t.Fatal("NZBGet primary account was not mapped")
				}
				if b == nil || b.Host != "fills.newsserver.com" || b.Password != "fixture=password2" ||
					b.TLS || b.Enabled || !b.Backfill || b.Priority != 1 {
					t.Fatal("NZBGet higher-level account was not mapped")
				}
			},
		},
	} {
		t.Run(tc.file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", "provider-import", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			rows, err := tc.parse(b)
			if err != nil || len(rows) != 2 || rows[0].problem != "" || rows[1].problem != "" {
				t.Fatalf("expected two usable accounts, got %d rows, error %v", len(rows), err)
			}
			tc.check(t, rows)
		})
	}
}

func TestProviderImportTorrin(t *testing.T) {
	rows, err := parseDecypharr([]byte(`{"debrids":[{"provider":"Torrin","name":"Torrin","api_key":"tr_fixture"}]}`))
	if err != nil || len(rows) != 1 || rows[0].problem != "" {
		t.Fatalf("expected one usable account, got %d rows, error %v", len(rows), err)
	}
	if d := rows[0].debrid; d == nil || d.Kind != config.DebridTorrin || d.APIKey != "tr_fixture" || !d.Enabled {
		t.Fatal("Torrin account was not mapped")
	}
}

func TestProviderImportAccountIdentity(t *testing.T) {
	c := config.Config{}
	c.Debrid.Providers = []config.DebridProvider{{Kind: config.DebridTorBox, APIKey: "fixture-key"}}
	c.Usenet.Providers = []config.UsenetProvider{{Host: "NEWS.example.com.", Port: 563, Username: "main", Password: "old-password"}}
	accounts := providerImportAccounts(c)
	for _, tc := range []struct {
		key  importedAccount
		want bool
	}{
		{debridImportAccount(config.DebridProvider{Kind: config.DebridTorBox, Name: "Another name", APIKey: "fixture-key"}), true},
		{debridImportAccount(config.DebridProvider{Kind: config.DebridTorBox, APIKey: "a different key"}), false},
		{debridImportAccount(config.DebridProvider{Kind: config.DebridRealDebrid, APIKey: "fixture-key"}), false},
		{usenetImportAccount(config.UsenetProvider{Host: "news.example.com", Port: 563, Username: "main", Password: "another-password"}), true},
		{usenetImportAccount(config.UsenetProvider{Host: "news.example.com", Port: 563, Username: "block"}), false},
		{usenetImportAccount(config.UsenetProvider{Host: "news.example.com", Port: 119, Username: "main"}), false},
	} {
		if accounts[tc.key] != tc.want {
			t.Fatalf("unexpected duplicate decision for %s", tc.key.kind)
		}
	}
}
