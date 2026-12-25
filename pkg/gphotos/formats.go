package gphotos

import (
	"path/filepath"
	"strings"
)

// acceptedFormats are the extensions gotohp sends to Google Photos (its
// supportedFormats, v0.11.1). It drops any other file without a word. Update
// this together with GOTOHP_VERSION in the Dockerfile.
var acceptedFormats = map[string]bool{
	".avif": true, ".bmp": true, ".gif": true, ".heic": true, ".heif": true, ".ico": true,
	".jpg": true, ".jpeg": true, ".png": true, ".tif": true, ".tiff": true, ".webp": true,
	".cr2": true, ".cr3": true, ".nef": true, ".arw": true, ".orf": true,
	".raf": true, ".rw2": true, ".pef": true, ".sr2": true, ".dng": true,

	".3gp": true, ".3g2": true, ".asf": true, ".avi": true, ".divx": true,
	".m2t": true, ".m2ts": true, ".m4v": true, ".mkv": true, ".mmv": true,
	".mod": true, ".mov": true, ".mp4": true, ".mpg": true, ".mpeg": true,
	".mts": true, ".tod": true, ".wmv": true, ".ts": true, ".webm": true,
}

// otherNames are extensions Immich also knows for a format that is accepted
// under its usual one.
var otherNames = map[string]string{".jpe": ".jpg", ".jfif": ".jpg", ".hif": ".heic"}

// UploadName returns the name to send a file under, and whether Google Photos
// takes its format.
func UploadName(filename string) (string, bool) {
	ext := filepath.Ext(filename)
	if usual, ok := otherNames[strings.ToLower(ext)]; ok {
		return strings.TrimSuffix(filename, ext) + usual, true
	}
	return filename, acceptedFormats[strings.ToLower(ext)]
}
