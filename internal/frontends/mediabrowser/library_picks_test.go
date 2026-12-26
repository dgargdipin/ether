package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type pickableExperience struct {
	frontendtest.Experience
	pickable []frontend.View
	added    []struct {
		lib  core.LibraryID
		keys []core.RatingKey
	}
	addErr error
}

func (p *pickableExperience) PickableLibraries(context.Context, *frontend.Viewer) ([]frontend.View, error) {
	return slices.Clone(p.pickable), nil
}

func (p *pickableExperience) AddLibraryTitles(_ context.Context, _ *frontend.Viewer, _ core.Device, id core.LibraryID, keys []core.RatingKey) error {
	if p.addErr != nil {
		return p.addErr
	}
	p.added = append(p.added, struct {
		lib  core.LibraryID
		keys []core.RatingKey
	}{lib: id, keys: slices.Clone(keys)})
	return nil
}

type pickAPIKeyIdentity struct {
	frontendtest.Identity
	keys map[string]*frontend.Viewer
}

func (m pickAPIKeyIdentity) ResolveAPIKey(_ context.Context, key string) (*frontend.Viewer, frontend.APIKeyInfo, error) {
	if v := m.keys[key]; v != nil {
		u := *v
		return &u, frontend.APIKeyInfo{AppName: "test"}, nil
	}
	return nil, frontend.APIKeyInfo{}, frontend.ErrUnauthorized
}

func (pickAPIKeyIdentity) ListAPIKeys(context.Context) ([]frontend.APIKeyInfo, error) {
	return nil, nil
}

func (pickAPIKeyIdentity) CreateAPIKey(context.Context, string) (frontend.APIKeyInfo, string, error) {
	return frontend.APIKeyInfo{}, "", nil
}

func (pickAPIKeyIdentity) RevokeAPIKey(context.Context, string) (int64, error) {
	return 0, nil
}

func TestJellyfinCollectionPickerListsAndAddsToCuratedLibraries(t *testing.T) {
	owner := &frontend.Viewer{ID: 1, IsOwner: true}
	member := &frontend.Viewer{ID: 2, IsOwner: false}
	delegated := &frontend.Viewer{ID: 3, IsOwner: true, Delegated: true}
	tokens := map[string]*frontend.Viewer{
		"owner-token":       owner,
		"member-token":      member,
		"delegated-token":   delegated,
		"ek1_owner_key_123": owner,
	}
	exp := &pickableExperience{
		Experience: frontendtest.Experience{
			CollectionsFunc: func(context.Context, *frontend.Viewer, core.Device, frontend.CollectionQuery) (frontend.CollectionPage, error) {
				return frontend.CollectionPage{
					Items: []frontend.Collection{{Key: core.CollectionKey(42), Title: "Sci-Fi Classics"}},
					Total: 1,
				}, nil
			},
		},
		pickable: []frontend.View{
			{LibraryID: 12, Name: "Zeta Picks", Type: core.TypeMovie},
			{LibraryID: 11, Name: "Alpha Picks", Type: core.TypeMovie},
		},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{
		Experience: exp,
		Identity: pickAPIKeyIdentity{
			Identity: frontendtest.Identity{
				ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
					return tokens[token], nil
				},
			},
			keys: tokens,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())

	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		if token != "" {
			req.Header.Set("X-Emby-Token", token)
		}
		req.Header.Set("X-Emby-Device-Id", "web")
		req.Header.Set("X-Emby-Client", "Jellyfin Web")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		return w
	}

	// Owner policy advertises EnableCollectionManagement; non-owner and delegated do not.
	ownerID, _ := ids.GUID(ids.User, owner.ID)
	memberID, _ := ids.GUID(ids.User, member.ID)
	delegatedID, _ := ids.GUID(ids.User, delegated.ID)
	for _, tc := range []struct {
		name  string
		path  string
		token string
		want  bool
	}{
		{"owner", "/Users/" + ownerID, "owner-token", true},
		{"member", "/Users/" + memberID, "member-token", false},
		{"delegated", "/Users/" + delegatedID, "delegated-token", false},
	} {
		w := call(http.MethodGet, tc.path, tc.token, "")
		var dto struct {
			Policy struct{ EnableCollectionManagement bool }
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &dto) != nil {
			t.Fatalf("%s user DTO: %d %s", tc.name, w.Code, w.Body)
		}
		if dto.Policy.EnableCollectionManagement != tc.want {
			t.Errorf("%s EnableCollectionManagement = %v, want %v", tc.name, dto.Policy.EnableCollectionManagement, tc.want)
		}
	}

	// Unscoped BoxSet picker query lists curated libraries sorted before collections.
	pickerPath := "/Items?Recursive=true&IncludeItemTypes=BoxSet&SortBy=SortName&EnableTotalRecordCount=false"
	w := call(http.MethodGet, pickerPath, "owner-token", "")
	var picker struct {
		Items            []struct{ ID, Name, Type string }
		TotalRecordCount int
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &picker) != nil {
		t.Fatalf("picker: %d %s", w.Code, w.Body)
	}
	if picker.TotalRecordCount != 3 || len(picker.Items) != 3 {
		t.Fatalf("picker items = %+v (total %d), want 3", picker.Items, picker.TotalRecordCount)
	}
	alphaID, _ := ids.GUID(ids.View, 11)
	zetaID, _ := ids.GUID(ids.View, 12)
	if picker.Items[0].ID != alphaID || picker.Items[0].Name != "Alpha Picks" || picker.Items[1].ID != zetaID || picker.Items[1].Name != "Zeta Picks" {
		t.Fatalf("picker order = %+v", picker.Items)
	}
	if picker.Items[2].Name != "Sci-Fi Classics" {
		t.Fatalf("collection item missing: %+v", picker.Items)
	}

	// Count-only BoxSet query returns total including pickable libraries and empty items.
	w = call(http.MethodGet, pickerPath+"&Limit=0", "owner-token", "")
	picker = struct {
		Items            []struct{ ID, Name, Type string }
		TotalRecordCount int
	}{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &picker) != nil {
		t.Fatalf("count-only picker: %d %s", w.Code, w.Body)
	}
	if len(picker.Items) != 0 || picker.TotalRecordCount != 3 {
		t.Fatalf("count-only picker = %+v (total %d), want 0 items and total 3", picker.Items, picker.TotalRecordCount)
	}

	// API key credential does not receive library pick choices.
	w = call(http.MethodGet, pickerPath, "ek1_owner_key_123", "")
	picker = struct {
		Items            []struct{ ID, Name, Type string }
		TotalRecordCount int
	}{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &picker) != nil {
		t.Fatalf("api-key picker: %d %s", w.Code, w.Body)
	}
	if picker.TotalRecordCount != 1 || len(picker.Items) != 1 {
		t.Fatalf("api-key picker = %+v (total %d), want 1", picker.Items, picker.TotalRecordCount)
	}

	// POST /Collections/{collectionId}/Items adds titles to the curated library.
	movieKey := core.MovieKey(555)
	movieGUID := ids.RatingKeyGUID(movieKey)
	w = call(http.MethodPost, "/Collections/"+alphaID+"/Items?Ids="+movieGUID, "owner-token", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("add items: %d %s", w.Code, w.Body)
	}
	if len(exp.added) != 1 || exp.added[0].lib != 11 || !slices.Equal(exp.added[0].keys, []core.RatingKey{movieKey}) {
		t.Fatalf("added = %+v", exp.added)
	}

	// Rejects non-owner, delegated, API key, personal view, and unsupported payloads.
	if w := call(http.MethodPost, "/Collections/"+alphaID+"/Items?Ids="+movieGUID, "member-token", ""); w.Code != http.StatusForbidden {
		t.Errorf("member add = %d, want 403", w.Code)
	}
	if w := call(http.MethodPost, "/Collections/"+alphaID+"/Items?Ids="+movieGUID, "delegated-token", ""); w.Code != http.StatusForbidden {
		t.Errorf("delegated add = %d, want 403", w.Code)
	}
	if w := call(http.MethodPost, "/Collections/"+alphaID+"/Items?Ids="+movieGUID, "ek1_owner_key_123", ""); w.Code != http.StatusForbidden {
		t.Errorf("api-key add = %d, want 403", w.Code)
	}
	personalID, _ := ids.GUID(ids.View, ids.PersonalViewBit|1)
	if w := call(http.MethodPost, "/Collections/"+personalID+"/Items?Ids="+movieGUID, "owner-token", ""); w.Code != http.StatusNotFound {
		t.Errorf("personal view add = %d, want 404", w.Code)
	}
	exp.addErr = core.ErrUnsupported
	if w := call(http.MethodPost, "/Collections/"+alphaID+"/Items?Ids="+movieGUID, "owner-token", ""); w.Code != http.StatusBadRequest {
		t.Errorf("unsupported add = %d, want 400", w.Code)
	}
}
