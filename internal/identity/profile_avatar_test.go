package identity_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

type profileAvatarMembers struct{ members }

func (m profileAvatarMembers) ActiveUser(ctx context.Context, id int64) (*core.User, error) {
	user, err := m.members.ActiveUser(ctx, id)
	if user != nil && id == 2 {
		user.Thumb = "/ether/api/profile-photo/2/local-photo"
	}
	return user, err
}

func TestProfileAvatarGrantRechecksGroupMembership(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,origin,created_at,updated_at) VALUES(1,'local',0,0),(2,'local',0,0)`); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, profileAvatarMembers{members{db}}, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "tv"}
	credential, err := grants.Issue(ctx, 1, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.IssueRefresh(ctx, "vela", credential, device); err != nil {
		t.Fatal(err)
	}
	artwork := &scopedArtworkFixture{}
	service, err := identity.NewArtworkImageGrantService(db, "vela", grants, func() frontend.Experience {
		return frontendtest.Experience{}
	}, artwork, time.Minute, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.IssueProfileAvatar(ctx, credential, device, 2); err == nil {
		t.Fatal("unrelated profile received an avatar grant")
	}
	group, err := grants.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.IssueProfileAvatar(ctx, credential, core.Device{ID: "other-tv"}, 2); err == nil {
		t.Fatal("wrong device received an avatar grant")
	}
	img, secret, err := service.IssueProfileAvatar(ctx, credential, device, 2)
	if err != nil {
		t.Fatal(err)
	}
	read := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		service.Serve(w, httptest.NewRequest(http.MethodGet, "/vela/v0/images/"+secret, nil), secret)
		return w
	}
	if w := read(); w.Code != http.StatusOK || w.Body.String() != "scoped" || artwork.request.Viewer == nil ||
		artwork.request.Viewer.ID != 2 || !frontend.SameImage(artwork.image, img) {
		t.Fatalf("avatar read = %d %q, request %+v", w.Code, w.Body.String(), artwork.request)
	}
	if err := grants.DeleteProfileGroup(ctx, group.ID, group.Revision); err != nil {
		t.Fatal(err)
	}
	if w := read(); w.Code != http.StatusNotFound || artwork.calls != 1 {
		t.Fatalf("removed profile remained readable: status %d, image reads %d", w.Code, artwork.calls)
	}
}
