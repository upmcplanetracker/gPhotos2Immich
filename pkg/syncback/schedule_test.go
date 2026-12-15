package syncback

import (
	"testing"
	"time"
)

func TestScheduleNext(t *testing.T) {
	start := time.Now()
	p := schedule{start: start, interval: 15 * time.Minute}
	for after, want := range map[time.Duration]time.Duration{
		0:                15 * time.Minute,
		time.Minute:      15 * time.Minute,
		15 * time.Minute: 30 * time.Minute,
		40 * time.Minute: 45 * time.Minute,
	} {
		if got := p.next(start.Add(after)); !got.Equal(start.Add(want)) {
			t.Errorf("after %s: next = +%s, want +%s", after, got.Sub(start), want)
		}
	}
}
