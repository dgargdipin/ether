package core

import "testing"

func TestCacheComplete(t *testing.T) {
	for _, tc := range []struct {
		bytes, size int64
		want        bool
	}{
		{1_697_020_395, 1_696_814_088, true},  // container headers add 0.012 %
		{1_496_382_509, 1_496_273_911, true},  // a filled copy, size within rounding
		{1_477_734_478, 1_494_796_244, false}, // 98.9 %
		{300, 100, false},                     // an album: other tracks under the same id
		{100, 0, false},                       // size unknown
	} {
		if got := CacheComplete(tc.bytes, tc.size); got != tc.want {
			t.Errorf("CacheComplete(%d, %d) = %v, want %v", tc.bytes, tc.size, got, tc.want)
		}
	}
}
