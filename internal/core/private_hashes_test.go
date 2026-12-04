package core

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// A private copy is noted lower-cased, fallbacks included, in the record
// and every parent; a public copy and a copy with no hash are not, and a
// detached search carrying the gather notes to the same record.
func TestPrivateHashesNoteToParents(t *testing.T) {
	ForgetPrivateHashes()
	t.Cleanup(ForgetPrivateHashes)
	outer, top := WithPrivateHashes(context.Background())
	gctx, gather, owner := WithSearchGather(outer)
	qctx, query := WithPrivateHashes(gctx)
	public := Release{InfoHash: "BBBB"}
	public.Fallbacks = []Release{{InfoHash: "CCCC", Private: true}, {Private: true}}
	NotePrivate(qctx, []Release{{InfoHash: "AAAA", Private: true}, public})
	want := []string{"aaaa", "cccc"}
	for name, got := range map[string][]string{"query": query.Hashes(), "gather": gather.PrivateHashes(), "outer": top.Hashes()} {
		if !owner || !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", name, got, want)
		}
	}
	NotePrivateHashes(CarrySearchGather(context.Background(), gctx), []string{"DDDD"})
	if got := gather.PrivateHashes(); !slices.Equal(got, []string{"aaaa", "cccc", "dddd"}) || len(query.Hashes()) != 2 {
		t.Fatalf("carried note: gather %v, query %v", got, query.Hashes())
	}
	NotePrivate(context.Background(), []Release{{InfoHash: "EEEE", Private: true}}) // no record: no-op
	if (*SearchGather)(nil).PrivateHashes() != nil || (*PrivateHashes)(nil).Hashes() != nil {
		t.Fatal("nil records hold hashes")
	}
}

// Every note reaches the process-wide record, with or without a record on
// the context, in any case and spelling; past maxSeenPrivate the oldest
// hash is forgotten first.
func TestPrivateHashSeenProcessWide(t *testing.T) {
	ForgetPrivateHashes()
	t.Cleanup(ForgetPrivateHashes)
	NotePrivate(context.Background(), []Release{{InfoHash: "0123456789ABCDEF0123456789ABCDEF01234567", Private: true}, {InfoHash: "fedcba9876543210fedcba9876543210fedcba98"}})
	ctx, _ := WithPrivateHashes(context.Background())
	NotePrivateHashes(ctx, []string{"BTIH-OTHER"})
	switch {
	case !PrivateHashSeen("0123456789abcdef0123456789abcdef01234567"), !PrivateHashSeen("btih-other"):
		t.Fatal("a noted hash is not seen")
	case PrivateHashSeen("fedcba9876543210fedcba9876543210fedcba98"), PrivateHashSeen(""):
		t.Fatal("a public or empty hash is seen")
	}
	for i := range maxSeenPrivate - 2 { // two are held already
		NotePrivateHashes(context.Background(), []string{fmt.Sprintf("%040x", i+1)})
	}
	if !PrivateHashSeen("0123456789abcdef0123456789abcdef01234567") || !PrivateHashSeen(fmt.Sprintf("%040x", 1)) {
		t.Fatal("a hash was forgotten below the bound")
	}
	NotePrivateHashes(context.Background(), []string{fmt.Sprintf("%040x", maxSeenPrivate)})
	if PrivateHashSeen("0123456789abcdef0123456789abcdef01234567") || !PrivateHashSeen("btih-other") || !PrivateHashSeen(fmt.Sprintf("%040x", maxSeenPrivate)) {
		t.Fatal("past the bound the oldest hash is not the one forgotten")
	}
}
