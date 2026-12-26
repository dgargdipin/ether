package match

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// flakyVault fails one read with a transient database error.
type flakyVault struct {
	vault.Store
	fail string
}

var errBusy = errors.New("database is locked (5) (SQLITE_BUSY)")

func (f flakyVault) ByAlias(ctx context.Context, indexer, id string) (vault.Key, bool, error) {
	if f.fail == "ByAlias" {
		return "", false, errBusy
	}
	return f.Store.ByAlias(ctx, indexer, id)
}
func (f flakyVault) Entry(ctx context.Context, k vault.Key) (vault.Entry, error) {
	if f.fail == "Entry" {
		return vault.Entry{}, errBusy
	}
	return f.Store.Entry(ctx, k)
}
func (f flakyVault) Get(ctx context.Context, k vault.Key) (*vault.Record, error) {
	if f.fail == "Get" {
		return nil, errBusy
	}
	return f.Store.Get(ctx, k)
}

func TestUsenetTransientVaultError(t *testing.T) {
	for _, fail := range []string{"", "ByAlias", "Entry", "Get"} {
		s, j := fixture(t)
		ctx := t.Context()
		const raw = `<nzb><file subject="Signal.S01E02.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`
		k := must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(raw)}))
		check(t, s.Vault.SetLayout(ctx, k, vault.Layout{Members: []vault.Member{{Name: member, Size: 1 << 30, Season: 1, Episode: 2}}}))
		check(t, s.Vault.MarkHealth(ctx, k, vault.HealthOK))
		s.UsenetFingerprint = "server"
		s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			r := pack
			r.Protocol = core.ProtocolUsenet
			r.InfoHash = ""
			return []core.Release{r}, nil
		}
		s.MemberHealth = func(context.Context, vault.Key, vault.Member) (vault.Health, time.Time) {
			return vault.HealthOK, must(s.Store.DatabaseTime(ctx)).Add(-time.Minute)
		}
		s.Vault = flakyVault{Store: s.Vault, fail: fail}
		r := s.NewPass().Run(ctx, j)
		if r.Release != nil {
			r.Release()
		}
		if fail != "" {
			if !errors.Is(r.Err, errBusy) || r.Verdict != runner.Retry || r.Publish != nil {
				t.Errorf("%s: %+v", fail, r)
			}
			s.Vault = s.Vault.(flakyVault).Store
			r = s.NewPass().Run(ctx, j)
			if r.Release != nil {
				r.Release()
			}
		}
		if r.Verdict != runner.Matched || r.Publish == nil {
			t.Errorf("healthy: %s %+v", fail, r)
		}
	}
}
