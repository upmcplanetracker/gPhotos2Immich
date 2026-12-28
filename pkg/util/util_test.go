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

func TestFileHash(t *testing.T) {
	for key, want := range map[string]string{
		"Q1vkRe74N3bKOqqanVPowdIGU9E":  "435be445eef83776ca3aaa9a9d53e8c1d20653d1",
		"Q1vkRe74N3bKOqqanVPowdIGU9E=": "435be445eef83776ca3aaa9a9d53e8c1d20653d1",
		"__________________________8":  "ffffffffffffffffffffffffffffffffffffffff",
		"":                             "", "abc": "", "AF1QipN-something-that-is-longer-than-a-hash": "", "not base64!": "",
	} {
		if got := FileHash(key); got != want {
			t.Errorf("%q: %q, want %q", key, got, want)
		}
	}
}
