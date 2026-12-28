package util

import "testing"

func TestOffsetZone(t *testing.T) {
	const hour = 3600 * 1000
	for ms, want := range map[int64]int{
		0: 0, -5 * hour: -18000, 5*hour + 30*60000: 19800, 14 * hour: 50400, -12 * hour: -43200,
		15 * hour: 0, -13 * hour: 0, 1234: 0, 1788523856669: 0,
	} {
		if got := OffsetZone(ms).String(); (got == "UTC") != (want == 0) {
			t.Errorf("%d: zone %q", ms, got)
		}
	}
}
