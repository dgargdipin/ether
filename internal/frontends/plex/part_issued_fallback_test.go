package plex

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// issuedPrepareRuntime answers PrepareSource per release, so a test can make
// the release a Part id was issued for refuse while the slot opens another.
type issuedPrepareRuntime struct {
	frontend.SessionRuntime
	calls    []string // "release/exact" or "release/open"
	explicit []bool   // core.ExplicitPlay(ctx) per call
	exactErr error    // answer for an exact open
	exact    bool     // the playback offers ExactVariantPlayback
}

// Playback returns a playback that also implements ExactVariantPlayback when
// the test asks for it, as the real one does.
func (r *issuedPrepareRuntime) Playback() frontend.Playback {
	p := r.SessionRuntime.Playback()
	if r.exact {
		return exactPlayback{p}
	}
	return p
}

type exactPlayback struct{ frontend.Playback }

func (exactPlayback) PrepareExactVariant(context.Context, *core.User, core.RatingKey, core.ClientCaps, string) (*core.PlaySession, error) {
	return nil, core.ErrNotAvailable
}

func (r *issuedPrepareRuntime) PrepareSource(ctx context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps, release string, exact bool, _ time.Duration) (*core.PlaySession, error) {
	tag := release + "/open"
	if exact {
		tag = release + "/exact"
	}
	r.calls = append(r.calls, tag)
	r.explicit = append(r.explicit, core.ExplicitPlay(ctx))
	if exact {
		if r.exactErr != nil {
			return nil, r.exactErr
		}
		return &core.PlaySession{ID: "session-" + release}, nil
	}
	return &core.PlaySession{ID: "session-decision"}, nil
}

func TestPrepareIssuedVersionPluginFallback(t *testing.T) {
	cases := []struct {
		name         string
		key          core.RatingKey
		download     bool
		pluginMusic  bool
		fromStart    bool
		exactErr     error
		wantID       string
		wantErr      error
		wantCalls    []string
		wantExplicit []bool
	}{
		{"issued release still opens", core.PluginKey(5), false, true, true, nil, "session-relA", nil, []string{"relA/exact"}, []bool{true}},
		{"issued release gone at byte 0, decision source served", core.PluginKey(5), false, true, true, core.ErrNotAvailable, "session-decision", nil, []string{"relA/exact", "/open"}, []bool{true, false}},
		{"issued release unavailable version at byte 0", core.PluginKey(5), false, true, true, core.ErrVersionUnavailable, "session-decision", nil, []string{"relA/exact", "/open"}, []bool{true, false}},
		{"issued release refuses for another reason", core.PluginKey(5), false, true, true, core.ErrUnauthorized, "", core.ErrUnauthorized, []string{"relA/exact"}, []bool{true}},
		{"plugin music on download=1 at byte 0 falls back", core.PluginKey(5), true, true, true, core.ErrNotAvailable, "session-decision", nil, []string{"relA/exact", "/open"}, []bool{true, false}},
		{"plugin music at nonzero offset refuses replacement", core.PluginKey(5), true, true, false, core.ErrNotAvailable, "", core.ErrNotAvailable, []string{"relA/exact"}, []bool{true}},
		{"plugin video keeps exact release", core.PluginKey(5), false, false, true, core.ErrNotAvailable, "", core.ErrNotAvailable, []string{"relA/exact"}, []bool{true}},
		{"other item types keep the issued release even without download=1", core.RatingKey(77), false, false, true, core.ErrNotAvailable, "", core.ErrNotAvailable, []string{"relA/exact"}, []bool{true}},
		{"other item types keep the selected release on download=1", core.RatingKey(77), true, false, true, core.ErrNotAvailable, "", core.ErrNotAvailable, []string{"relA/exact"}, []bool{true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			rt := &issuedPrepareRuntime{SessionRuntime: f.srv.sessionRuntime(), exactErr: c.exactErr, exact: true}
			st := f.srv.loadRuntimeState()
			st.runtime = rt
			f.srv.rtState.Store(&st)
			pr := &Request{User: &ownerUser, ClientID: "device"}
			ctx := context.WithValue(context.Background(), partDownloadCtxKey{}, c.download)
			ctx = withPluginMusicFallback(ctx, c.pluginMusic && c.fromStart)
			ps, err := f.srv.prepareIssuedVersion(ctx, pr, c.key, core.ClientCaps{ClientID: "device"}, "relA", partAllowsFallback(c.download, c.pluginMusic, c.fromStart), false)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
			} else if err != nil || ps == nil || ps.ID != c.wantID {
				t.Fatalf("ps = %+v err = %v, want session %s", ps, err, c.wantID)
			}
			if !slices.Equal(rt.calls, c.wantCalls) {
				t.Fatalf("calls = %v, want %v", rt.calls, c.wantCalls)
			}
			if !slices.Equal(rt.explicit, c.wantExplicit) {
				t.Fatalf("explicit = %v, want %v", rt.explicit, c.wantExplicit)
			}
		})
	}
}

// handlePart passes these two gates; plugin music tracks fall back only at byte
// 0 and keep the admitted release on download=1 ranges.
func TestPartDownloadGates(t *testing.T) {
	for _, c := range []struct {
		download    bool
		pluginMusic bool
		fromStart   bool
		wantFall    bool
		wantKeep    bool
	}{
		{false, true, true, true, true},
		{true, true, true, true, true},
		{true, true, false, false, true},
		{false, true, false, false, true},
		{false, false, true, true, true},
		{true, false, true, false, false},
	} {
		if got := partAllowsFallback(c.download, c.pluginMusic, c.fromStart); got != c.wantFall {
			t.Errorf("partAllowsFallback(%v, %v, %v) = %v, want %v", c.download, c.pluginMusic, c.fromStart, got, c.wantFall)
		}
		if got := partKeepsAdmittedRelease(c.download, c.pluginMusic); got != c.wantKeep {
			t.Errorf("partKeepsAdmittedRelease(%v, %v) = %v, want %v", c.download, c.pluginMusic, got, c.wantKeep)
		}
	}
}

func TestIsPluginMusicTitle(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for _, tc := range []struct {
		name  string
		title *frontend.Title
		want  bool
	}{
		{"music class", &frontend.Title{Key: core.PluginKey(1), Type: core.TypeEpisode, MediaClass: core.MediaClassMusic, KindLevel: "track"}, true},
		{"track level", &frontend.Title{Key: core.PluginKey(2), Type: core.TypeEpisode, KindLevel: "track"}, true},
		{"plugin video", &frontend.Title{Key: core.PluginKey(3), Type: core.TypeEpisode, MediaClass: core.MediaClassVideo, KindLevel: "match"}, false},
		{"music video clip", &frontend.Title{Key: core.PluginKey(4), Type: core.TypeMovie, MediaClass: core.MediaClassVideo, KindLevel: "track"}, false},
		{"plugin photo", &frontend.Title{Key: core.PluginKey(5), Type: core.TypeEpisode, MediaClass: core.MediaClassPhoto, KindLevel: "photo"}, false},
		{"non-plugin movie", &frontend.Title{Key: core.MovieKey(6), Type: core.TypeMovie}, false},
	} {
		if got := f.srv.isPluginMusicTitle(context.Background(), tc.title.Key, tc.title); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
