package newznab

import (
	"fmt"
	"testing"
)

func TestReleaseHealthFeedSizes(t *testing.T) {
	for _, tc := range []struct {
		size, enclosure string
		want            int64
	}{
		{"1234567", "4831838208", 4831838208},
		{"1234567", "0", 1234567},
		{"1234567", "-1", 1234567},
		{"1234567", "9007199254740992", 9007199254740992},
		{"0", "0", 0},
		{"-1", "0", -1},
		{"1.5", "0", 0},
		{"true", "0", 0},
	} {
		xml := fmt.Sprintf(`<rss><channel><item><title>release</title><attr name="size" value="%s"/><enclosure length="%s"/></item></channel></rss>`, tc.size, tc.enclosure)
		json := fmt.Sprintf(`{"item":{"title":"release","enclosure":{"@attributes":{"length":%s}},"attr":{"@attributes":{"name":"size","value":%s}}}}`, tc.enclosure, tc.size)
		for _, feed := range []string{xml, json} {
			got, err := parseFeed([]byte(feed), "test")
			if err != nil || len(got) != 1 {
				t.Fatalf("invalid feed result %v: %v", got, err)
			}
			size := got[0].Size
			if got[0].EnclosureLength > 0 {
				size = got[0].EnclosureLength
			}
			if size != tc.want {
				t.Errorf("size %d, want %d for %s", size, tc.want, feed)
			}
		}
	}
}
