package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestDiscoveryHandoffPreferredDebridGrace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		preference string
		protocol   string
		source     roundSource
		elapsed    time.Duration
		purpose    string
		wantHold   bool
	}{
		{"late plugin", PreferDebrid, core.ProtocolUsenet, roundSource{kind: "addon", torrent: true}, 2200 * time.Millisecond, "", true},
		{"three second cap", PreferDebrid, core.ProtocolUsenet, roundSource{torrent: true}, 3 * time.Second, "", false},
		{"answered", PreferDebrid, core.ProtocolUsenet, roundSource{torrent: true, status: core.IndexerStatusAnswered}, 2200 * time.Millisecond, "", false},
		{"pending Usenet", PreferDebrid, core.ProtocolUsenet, roundSource{kind: "newznab"}, 2200 * time.Millisecond, "", false},
		{"cached Debrid lead", PreferDebrid, core.ProtocolTorrent, roundSource{torrent: true}, 2200 * time.Millisecond, "", false},
		{"auto", "", core.ProtocolUsenet, roundSource{torrent: true}, 2 * time.Second, "", false},
		{"prefer Usenet", PreferUsenet, core.ProtocolUsenet, roundSource{torrent: true}, 2 * time.Second, "", false},
		{"background", PreferDebrid, core.ProtocolUsenet, roundSource{torrent: true}, 2 * time.Second, core.IndexerPurposeAvailability, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &searchPreparation{
				ctx:   core.WithIndexerPurpose(context.Background(), tc.purpose),
				svc:   &Service{rcfg: config.Resolver{SourcePreference: tc.preference}},
				first: time.Now().Add(-tc.elapsed),
			}
			round := &sourceRound{sources: map[string]roundSource{"source": tc.source}}
			lead := candidate{rel: core.Release{Protocol: tc.protocol}, knownCachedHint: tc.protocol == core.ProtocolTorrent}
			if ready := p.discoveryHandoffReady(round, lead, tc.elapsed, rankedSourceGrace); ready == tc.wantHold {
				t.Fatalf("handoff ready = %t, want %t", ready, !tc.wantHold)
			}
			if p.waitedForPreferredDebrid != tc.wantHold {
				t.Fatalf("preferred Debrid hold recorded = %t, want %t", p.waitedForPreferredDebrid, tc.wantHold)
			}
		})
	}
}
