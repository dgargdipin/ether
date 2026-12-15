package auth

import (
	"bytes"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestProfileDetailsPhotoUpdates(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	users, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	photo := []byte("photo data")
	if err := users.SetProfileDetails(ctx, owner.ID, nil, &photo); err != nil {
		t.Fatal(err)
	}
	var tag string
	if err := db.QueryRowContext(ctx, `SELECT profile_photo_tag FROM auth_users WHERE id=?`, owner.ID).Scan(&tag); err != nil || tag == "" {
		t.Fatalf("photo tag = %q, err = %v", tag, err)
	}
	name := "New name"
	if err := users.SetProfileDetails(ctx, owner.ID, &name, nil); err != nil {
		t.Fatal(err)
	}
	updated, err := users.User(ctx, owner.ID)
	if err != nil || updated.ProfileName != name {
		t.Fatalf("updated profile = %+v, err = %v", updated, err)
	}
	if got, err := users.ProfilePhoto(ctx, owner.ID, tag); err != nil || !bytes.Equal(got, photo) {
		t.Fatalf("photo after name change = %q, err = %v", got, err)
	}
	var clear []byte
	if err := users.SetProfileDetails(ctx, owner.ID, nil, &clear); err != nil {
		t.Fatal(err)
	}
	if _, err := users.ProfilePhoto(ctx, owner.ID, tag); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("reading removed photo: %v", err)
	}
}
