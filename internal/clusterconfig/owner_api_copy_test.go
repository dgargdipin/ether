package clusterconfig

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

type activeViewer struct{}

func (activeViewer) ActiveUser(_ context.Context, id int64) (*core.User, error) {
	return &core.User{ID: id}, nil
}

// Forming a cluster copies the server's live database, which is not a
// restore: an active owner's owner API tokens come along and keep working.
func TestClusterCopyKeepsOwnerAPITokens(t *testing.T) {
	ctx := context.Background()
	src := store.OpenTest(t)
	local, err := identity.NewLocal(src)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := local.CreateOwner(ctx, "owner", "owner test password")
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(src, activeViewer{}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, rec, err := grants.IssueOwnerAPI(ctx, owner, "monitor", identity.ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	dst := store.OpenTest(t)
	if err := copyDatabase(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	copied, err := identity.NewGrants(dst, activeViewer{}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, scope, err := copied.ResolveOwnerAPI(ctx, token); err != nil || scope != identity.ScopeRead {
		t.Fatalf("owner API token after the cluster copy: %q %v", scope, err)
	}
	var revoked int
	if err := dst.QueryRowContext(ctx, `SELECT revoked FROM identity_grants WHERE hash=?`, rec.ID).Scan(&revoked); err != nil || revoked != 0 {
		t.Fatalf("copied token row revoked=%d %v", revoked, err)
	}
}
