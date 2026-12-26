package debrid

import "testing"

func TestReplayProviderLinkProof(t *testing.T) {
	s := &Service{opts: Options{ProviderLinkKey: []byte("test link key")}}
	p := Payload{Provider: "account", Kind: "torbox", URL: "https://original.example/file"}
	s.attestProviderLink(newTorBox("key", ProviderOptions{}), &p)
	if !s.hasProviderLinkProof(p) {
		t.Fatal("provider-issued URL has no proof")
	}

	const target = "https://replacement.example/file"
	replayed := s.replayProviderLink(p, target)
	if replayed.URL != target || !replayed.OnReplayEdge || !s.hasProviderLinkProof(replayed) {
		t.Fatal("approved replay did not carry a proof for its new URL")
	}
	replayed.URL = "https://third.example/file"
	if s.hasProviderLinkProof(replayed) {
		t.Fatal("replay proof also authenticates another URL")
	}
	p.ProviderLinkProof = ""
	if s.hasProviderLinkProof(s.replayProviderLink(p, target)) {
		t.Fatal("unverified input gained a proof")
	}
}
