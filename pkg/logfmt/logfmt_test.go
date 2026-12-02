package logfmt

import (
	"bytes"
	"log"
	"testing"
	"time"
)

func TestTimestampHasDateAndOffset(t *testing.T) {
	zone := time.FixedZone("EST", -5*60*60)
	got := Timestamp(time.Date(2026, 12, 2, 11, 40, 44, 0, zone))
	if got != "2026-12-02T11:40:44-05:00" {
		t.Fatalf("Timestamp = %q", got)
	}
}

func TestPrefixWriterWithStdlibLog(t *testing.T) {
	var buf bytes.Buffer
	zone := time.FixedZone("EST", -5*60*60)
	logger := log.New(PrefixWriter{W: &buf, Now: func() time.Time {
		return time.Date(2026, 12, 2, 11, 40, 44, 0, zone)
	}}, "", 0)
	logger.Printf("Web UI login failed user=%q", "rickined")
	want := "time=2026-12-02T11:40:44-05:00 Web UI login failed user=\"rickined\"\n"
	if buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}
}
