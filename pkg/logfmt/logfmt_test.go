package logfmt

import (
	"bytes"
	"log"
	"strings"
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
	logger.Printf("Web UI login failed user=%q", "testuser")
	want := "time=2026-12-02T11:40:44-05:00 Web UI login failed user=\"testuser\"\n"
	if buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}
}

func TestMessageStaysOnOneLine(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(PrefixWriter{W: &buf}, "", 0)
	logger.Printf("[%s] 3/4", "Trip\ntime=x level=ERROR fake\r\x1b[2J\u2028\u202e 家族 👨\u200d👩")
	line := buf.String()
	if strings.Count(line, "\n") != 1 || strings.ContainsAny(line, "\r\x1b\u2028\u202e") {
		t.Fatalf("line = %q", line)
	}
	if !strings.HasSuffix(line, "家族 👨\u200d👩] 3/4\n") {
		t.Fatalf("text was changed: %q", line)
	}
}
