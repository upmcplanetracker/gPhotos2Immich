package googlephotos

import "testing"

// Immich goes by the extension. Everything unknown used to be stored as .jpg.
func TestImageExtension(t *testing.T) {
	const (
		bare      = "\xff\x0a\xfa\x7f\x01\x90\x08\x06\x01\x00\x4c\x00"
		container = "\x00\x00\x00\x0cJXL \r\n\x87\n\x00\x00\x00\x14ftypjxl "
		tiff      = "II*\x00\x08\x00\x00\x00\x00\x00\x00\x00"
		jpeg      = "\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01"
	)
	for _, tc := range []struct{ contentType, data, want string }{
		{"image/jxl", bare, ".jxl"},
		{"application/octet-stream", bare, ".jxl"},
		{"", container, ".jxl"},
		{"image/x-adobe-dng", tiff, ".dng"},
		{"image/tiff", tiff, ".tif"},
		{"image/x-canon-cr2", tiff, ".tif"},
		{"image/bmp", "BM", ".bmp"},
		{"IMAGE/JPEG; charset=binary", jpeg, ".jpg"},
		{"application/octet-stream", jpeg, ".jpg"},
		{"image/heic", "", ".heic"},
	} {
		if got := imageExtension(tc.contentType, []byte(tc.data)); got != tc.want {
			t.Errorf("imageExtension(%q, %.12q) = %q, want %q", tc.contentType, tc.data, got, tc.want)
		}
	}
	for name, data := range map[string]string{"bare": bare, "container": container} {
		if !isImageMagicBytes([]byte(data)) || isVideoBytes([]byte(data)) {
			t.Errorf("a %s JPEG XL file does not count as an image", name)
		}
		if err := checkMediaPayload("application/octet-stream", []byte(data)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := extensionFromContentType("video/x-unknown"); got != ".mp4" {
		t.Errorf("unknown video = %q", got)
	}
}
