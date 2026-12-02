// Package logfmt holds the log timestamp format shared by every logger in the
// application, so all lines carry the date, the time and the UTC offset of the
// container's time zone (TZ).
package logfmt

import (
	"io"
	"time"
)

// TimeLayout is the timestamp layout of every log line, for example
// 2026-12-02T11:40:44-05:00.
const TimeLayout = time.RFC3339

// Timestamp formats t for a log line.
func Timestamp(t time.Time) string {
	return t.Format(TimeLayout)
}

// PrefixWriter prefixes every Write with "time=<timestamp> ". It is meant for
// the standard library log package, which writes one line per call.
type PrefixWriter struct {
	W   io.Writer
	Now func() time.Time
}

// Write writes p with the timestamp prefix. It reports len(p) on success so
// callers see their own byte count.
func (pw PrefixWriter) Write(p []byte) (int, error) {
	now := time.Now
	if pw.Now != nil {
		now = pw.Now
	}
	line := make([]byte, 0, len(p)+32)
	line = append(line, "time="...)
	line = append(line, Timestamp(now())...)
	line = append(line, ' ')
	line = append(line, p...)
	if _, err := pw.W.Write(line); err != nil {
		return 0, err
	}
	return len(p), nil
}
