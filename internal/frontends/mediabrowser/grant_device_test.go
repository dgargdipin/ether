package mediabrowser

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Replay v0.20.0 AuthenticationRepository + SessionRepository: the login
// and first authenticated request deliberately use different SHA-1 IDs.
func TestAndroidTVSignIn(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1, Username: "alice"}
	guid, _ := ids.GUID(ids.User, viewer.ID)
	uuid := guid[:8] + "-" + guid[8:12] + "-" + guid[12:16] + "-" + guid[16:20] + "-" + guid[20:]
	hash := func(user string) string { return fmt.Sprintf("%x", sha1.Sum([]byte("shield-installation+"+user))) }
	var stored frontend.Device
	ident := frontendtest.GrantDeviceIdentity{
		Identity: frontendtest.Identity{
			SignInFunc: func(_ context.Context, user, pw string, d frontend.Device) (string, error) {
				if user != "alice" || pw != "secret" || d.ID != hash("alice") || !frontend.JellyfinAndroidTVClient(d.Client) || d.DeviceName != "SHIELD Android TV" {
					return "", errors.New("bad login")
				}
				stored = d
				return "valid", nil
			},
			ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
				if token != "valid" {
					return nil, errors.New("bad token")
				}
				return viewer, nil
			},
		},
		ResolveGrantDeviceFunc: func(_ context.Context, token, claim string) (*frontend.Viewer, frontend.Device, time.Time, error) {
			if token != "valid" || (claim != "" && claim != stored.ID) {
				return nil, frontend.Device{}, time.Time{}, errors.New("device mismatch")
			}
			return viewer, stored, time.Now().Add(time.Hour), nil
		},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, deviceID, client, token string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		header := fmt.Sprintf(`MediaBrowser Client="%s", Version="0.20.0", DeviceId="%s", Device="SHIELD+Android+TV"`, client, deviceID)
		if token != "" {
			header += `, Token="` + token + `"`
		}
		r.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w.Code
	}
	for _, client := range []string{"Android+TV", "Jellyfin+Android+TV", "Jellyfin+for+Android+TV"} {
		if got := call("POST", "/Users/AuthenticateByName", `{"Username":"alice","Pw":"secret"}`, hash("alice"), client, ""); got != 200 {
			t.Fatal("login", got)
		}
		if got := call("GET", "/Users/Me", "", hash(uuid), client, "valid"); got != 200 {
			t.Fatal("session", got)
		}
		if got := call("GET", "/Users/Me", "", hash(uuid), "Other", "valid"); got != 401 {
			t.Fatal("foreign client", got)
		}
		if got := call("GET", "/Users/Me", "", hash(uuid), client, "revoked"); got != 401 {
			t.Fatal("bad token", got)
		}
	}
}

func TestRokuUserScopedDeviceAfterSignIn(t *testing.T) {
	const base = "1dfd2f55-e325-484a-90c9-ccaf22db437d"
	const client = "Jellyfin Roku"
	viewer := &frontend.Viewer{ID: 1, Username: "Róku QA-1_!"}
	guid, _ := ids.GUID(ids.User, viewer.ID)
	for _, quick := range []bool{false, true} {
		t.Run(fmt.Sprintf("quickConnect=%t", quick), func(t *testing.T) {
			var stored frontend.Device
			ident := frontendtest.GrantDeviceIdentity{
				Identity: frontendtest.Identity{
					SignInFunc: func(_ context.Context, _, _ string, d frontend.Device) (string, error) {
						stored = d
						return "valid", nil
					},
					InitiateFunc: func(_ context.Context, d frontend.Device) (string, string, error) {
						stored = d
						return "123456", "secret", nil
					},
					PollFunc: func(_ context.Context, _ string) (string, error) { return "valid", nil },
					ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
						if token != "valid" {
							return nil, frontend.ErrUnauthorized
						}
						return viewer, nil
					},
				},
				ResolveGrantDeviceFunc: func(_ context.Context, token, claim string) (*frontend.Viewer, frontend.Device, time.Time, error) {
					if token != "valid" || (claim != "" && claim != stored.ID) {
						return nil, frontend.Device{}, time.Time{}, frontend.ErrUnauthorized
					}
					return viewer, stored, time.Now().Add(time.Hour), nil
				},
			}
			sessions := frontendtest.Sessions{UpdateCapabilitiesFunc: func(_ context.Context, access frontend.SessionAccess, _ frontend.SessionCapabilities) error {
				if access.Device.ID != base || access.Viewer.ID != viewer.ID {
					t.Fatalf("capabilities scoped to %+v", access)
				}
				return nil
			}}
			inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Identity: ident, Sessions: sessions})
			if err != nil {
				t.Fatal(err)
			}
			call := func(method, path, body, product, id, token string) int {
				header := fmt.Sprintf(`MediaBrowser Client="%s", Device="Roku (3840CA)", Version="3.2.5", DeviceId="%s"`, product, id)
				if token != "" {
					header += fmt.Sprintf(`, UserId="%s", Token="%s"`, guid, token)
				}
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", header)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w.Code
			}
			if quick {
				if got := call("POST", "/QuickConnect/Initiate", "", client, base, ""); got != 200 {
					t.Fatal("initiate", got)
				}
				if got := call("POST", "/Users/AuthenticateWithQuickConnect", `{"Secret":"secret"}`, client, base, ""); got != 200 {
					t.Fatal("redeem", got)
				}
			} else if got := call("POST", "/Users/AuthenticateByName", `{"Username":"Róku QA-1_!","Pw":"password"}`, client, base, ""); got != 200 {
				t.Fatal("sign in", got)
			}
			for _, tc := range []struct {
				product, id, token string
				want               int
			}{
				{client, base, "valid", 204},
				{client, base + "RkuQA-1_", "valid", 204},
				{"", base + "RkuQA-1_", "valid", 204},
				{client, base + "SomeoneElse", "valid", 401},
				{client, "other-deviceRkuQA-1_", "valid", 401},
				{"Other client", base + "RkuQA-1_", "valid", 401},
				{client, base + "RkuQA-1_", "revoked", 401},
			} {
				if got := call("POST", "/Sessions/Capabilities/Full", `{"PlayableMediaTypes":["Video"]}`, tc.product, tc.id, tc.token); got != tc.want {
					t.Errorf("client=%q device=%q got %d, want %d", tc.product, tc.id, got, tc.want)
				}
			}
			stored.Client = "Other client"
			if got := call("POST", "/Sessions/Capabilities/Full", `{"PlayableMediaTypes":["Video"]}`, client, base+"RkuQA-1_", "valid"); got != 401 {
				t.Fatal("claimed Roku with non-Roku grant", got)
			}
		})
	}
}

func TestGrantDeviceEnablesTokenOnlyAndRejectsMismatch(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.GrantDeviceIdentity{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, credential string) (*frontend.Viewer, error) {
			if credential == "revoked" {
				return nil, errors.New("revoked")
			}
			return viewer, nil
		}},
		ResolveGrantDeviceFunc: func(_ context.Context, credential, claim string) (*frontend.Viewer, frontend.Device, time.Time, error) {
			if credential != "valid" || (claim != "" && claim != "stored-device") {
				return nil, frontend.Device{}, time.Time{}, errors.New("unauthorized")
			}
			return viewer, frontend.Device{ID: "stored-device", Client: "Client", Product: "Client"}, time.Now().Add(time.Hour), nil
		},
	}
	experience := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		if req.Device.ID != "stored-device" {
			t.Fatal("missing verified binding", req.Device)
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie"}, Versions: []frontend.Version{{ID: "private-release"}}}, nil
	}}
	for _, dialect := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		var planned frontend.PlanRequest
		sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
			planned = req
			return frontend.PlayPlan{Estimated: true, DirectPlay: true}, nil
		}}
		lazy := &lazyStub{path: "/sessions/lazy/scoped/file"}
		inst, err := dialect.Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: sessions, Capabilities: frontendtest.Capabilities{}, VersionHandles: missingVersionHandles{}, LazyStreams: lazy, SurfaceURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example", nil }})
		if err != nil {
			t.Fatal(err)
		}
		call := func(credential, claim string) *httptest.ResponseRecorder {
			r := httptest.NewRequest("GET", "/Items/"+ids.RatingKeyGUID(5), nil)
			r.Header.Set("X-Emby-Token", credential)
			if claim != "" {
				r.Header.Set("X-Emby-Device-Id", claim)
			}
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			return w
		}
		_, emby := dialect.(Emby)
		for _, claim := range []string{"", "stored-device"} {
			w := call("valid", claim)
			body := w.Body.String()
			if w.Code != 200 || planned.Device.ID != "stored-device" || lazy.seen.Device.ID != "stored-device" || strings.Contains(body, "valid") {
				t.Fatal(claim, w.Code, planned.Device, lazy.seen.Device)
			}
			if emby && !strings.Contains(body, `"DirectStreamUrl":"/sessions/lazy/scoped/file"`) {
				t.Fatal("Emby detail is missing the relative direct stream URL", body)
			}
			if !emby && strings.Contains(body, `"DirectStreamUrl":`) {
				t.Fatal("Jellyfin detail includes DirectStreamUrl", body)
			}
		}
		if w := call("valid", "other-device"); w.Code != 401 {
			t.Fatal("mismatched claim accepted", w.Code)
		}
		if w := call("revoked", ""); w.Code != 401 {
			t.Fatal("revoked grant accepted", w.Code)
		}
	}
}
