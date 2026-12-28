// Package logfmt holds the log timestamp format shared by every logger in the
// application, so all lines carry the date, the time and the UTC offset of the
// container's time zone (TZ).
package logfmt

import (
	"io"
	"strings"
	"time"
	"unicode"
)

// TimeLayout is the timestamp layout of every log line, for example
// 2026-12-02T11:40:44-05:00.
const TimeLayout = time.RFC3339

// Timestamp formats t for a log line.
func Timestamp(t time.Time) string {
	return t.Format(TimeLayout)
}

// OneLine returns text as harmless text on one line. Album names and errors come
// from Google and Immich, where others can choose them: a line break in one
// could fake a log line, and a terminal escape clear or rewrite the screen of
// whoever reads the log.
func OneLine(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\u200c' || r == '\u200d': // spell words in some scripts, join emoji
			return r
		case unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp):
			return ' '
		case unicode.Is(unicode.Cf, r): // direction marks and other invisible ones
			return -1
		}
		return r
	}, text)
}

// PrefixWriter prefixes every Write with "time=<timestamp> " and keeps it on
// one line. It is meant for the standard library log package, which writes one
// message per call. (slog quotes such characters by itself.)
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
	line = append(line, OneLine(strings.TrimRight(string(p), "\r\n"))...)
	line = append(line, '\n')
	if _, err := pw.W.Write(line); err != nil {
		return 0, err
	}
	return len(p), nil
}
