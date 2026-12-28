package gphotos

import (
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
)

const (
	// maxLiveClip is far above the few seconds of a Live Photo's video.
	maxLiveClip = 256 << 20
	scanChunk   = 1 << 20
)

var (
	stillImageTime = []byte("com.apple.quicktime.still-image-time")
	contentID      = []byte("com.apple.quicktime.content.identifier")
	appleUUID      = regexp.MustCompile(`[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}`)
)

// IsLivePair reports whether gotohp can join a photo and its video to one Live
// Photo. It goes by the identifier Apple writes into both. Without it, gotohp
// sends the two as separate items. That is the case for Android motion photos:
// Immich keeps a copy of their video, but the photo itself holds it as well.
func IsLivePair(stillPath, videoPath string) (bool, error) {
	info, err := os.Stat(videoPath)
	if err != nil {
		return false, err
	}
	if info.Size() > maxLiveClip {
		return false, nil
	}
	video, err := os.ReadFile(videoPath)
	if err != nil {
		return false, err
	}
	if !bytes.Contains(video, stillImageTime) || !bytes.Contains(video, contentID) {
		return false, nil
	}
	ids := appleUUID.FindAll(video, -1)
	if len(ids) == 0 {
		return false, nil
	}
	return fileContains(stillPath, ids)
}

// fileContains reports whether the file holds any of the values, in any case.
func fileContains(path string, values [][]byte) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	overlap := 0
	for i, value := range values {
		values[i] = bytes.ToLower(value)
		overlap = max(overlap, len(value)-1)
	}
	buf := make([]byte, overlap+scanChunk)
	kept := 0
	for {
		n, err := io.ReadFull(file, buf[kept:])
		window := bytes.ToLower(buf[:kept+n])
		for _, value := range values {
			if bytes.Contains(window, value) {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// A value can lie across two chunks.
		kept = copy(buf, buf[len(buf)-overlap:])
	}
}
