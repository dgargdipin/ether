package plex

import (
	"slices"
	"testing"
)

func TestChangedHomeInputsNamesOnlyWhatDiffers(t *testing.T) {
	stamp := func(viewer, account string, layout int) homeStamp {
		return homeStamp{authorization: homeStampPart("viewer", viewer) + homeStampPart("account", account) + homeStampPart("layout", layout), kindSync: uint64(layout)}
	}
	from := stamp("1.2.3.4.5.6.7.0.rows-a", `{"name":"a|b"}`, 1)
	for _, tc := range []struct {
		now     homeStamp
		plugins bool
		want    []string
	}{
		{from, true, nil},
		{stamp("9.2.3.4.5.6.7.0.rows-a", `{"name":"a|b"}`, 1), true, []string{"watched"}},
		{stamp("1.2.3.4.5.8.7.0.rows-b", `{"name":"a|c"}`, 1), true, []string{"account", "home rows", "not interested"}},
		{stamp("1.2.3.4.5.6.7.0.rows-a", `{"name":"a|b"}`, 2), true, []string{"layout", "plugin sync"}},
		{stamp("1.2.3.4.5.6.7.0.rows-a", `{"name":"a|b"}`, 2), false, []string{"layout"}},
	} {
		if got := changedHomeInputs(from, tc.now, tc.plugins); !slices.Equal(got, tc.want) {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
