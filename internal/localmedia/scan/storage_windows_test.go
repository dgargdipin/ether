package scan

import "testing"

func TestWindowsMountPath(t *testing.T) {
	for _, tc := range []struct{ path, drive, share string }{
		{`\\?\UNC\NAS\Movies\HD`, "", `\\nas\movies`},
		{`\\NAS\Movies\HD`, "", `\\nas\movies`},
		{`\\?\Z:\Movies`, "Z:", ""},
		{`\\?\Volume{00000000-0000-0000-0000-000000000000}\Movies`, "", ""},
	} {
		if drive, share := windowsMountPath(tc.path); drive != tc.drive || share != tc.share {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.path, drive, share, tc.drive, tc.share)
		}
	}
}
