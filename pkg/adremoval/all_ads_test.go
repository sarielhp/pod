package adremoval

import (
	"testing"

	"pod/pkg/types"
)

func TestIsAllAdEpisode(t *testing.T) {
	t.Parallel()
	tail := [][2]float64{{150.42, 151.5}}
	cases := []struct {
		name        string
		duration    float64
		keep        [][2]float64
		boilerplate []types.AdSegment
		want        bool
	}{
		{"promo corroborated by boilerplate", 151.5, tail, []types.AdSegment{{Start: 118.31, End: 150.42}}, true},
		{"no boilerplate means the detector alone decided", 151.5, tail, nil, false},
		{"boilerplate too small to corroborate", 3600, [][2]float64{{3590, 3600}}, []types.AdSegment{{Start: 0, End: 30}}, false},
		{"plausible cut is never all-ads", 151.5, [][2]float64{{0, 100}}, []types.AdSegment{{Start: 118, End: 150}}, false},
		{"unknown duration", 0, nil, []types.AdSegment{{Start: 0, End: 10}}, false},
	}
	for _, tc := range cases {
		if got := isAllAdEpisode(tc.duration, tc.keep, tc.boilerplate); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
