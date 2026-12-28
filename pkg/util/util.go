package util

import (
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"strings"
	"time"
)

// StripExtension removes the file extension from a filename
func StripExtension(name string) string {
	if dot := strings.LastIndex(name, "."); dot != -1 {
		return name[:dot]
	}
	return name
}

// IsVideoFilename returns true when a filename has a known video extension.
func IsVideoFilename(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mov", ".webm", ".mkv", ".avi", ".m4v", ".3gp":
		return true
	default:
		return false
	}
}

// FileHash returns the SHA-1 that Google keeps of an item's original file, as hex.
// Google writes it as base64 with the URL alphabet. Anything else gives "".
func FileHash(key string) string {
	const sha1Size = 20
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(key, "="))
	if err != nil || len(raw) != sha1Size {
		return ""
	}
	return hex.EncodeToString(raw)
}

// OffsetZone returns the time zone for the UTC offset Google keeps with each
// item, in milliseconds. A value that can't be an offset gives UTC.
func OffsetZone(ms int64) *time.Location {
	const hour = 3600 * 1000
	if ms == 0 || ms < -12*hour || ms > 14*hour || ms%60000 != 0 {
		return time.UTC
	}
	return time.FixedZone("", int(ms/1000))
}
