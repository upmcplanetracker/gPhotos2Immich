package gphotos

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSetExtraFormats(t *testing.T) {
	t.Cleanup(func() { extraFormats = nil })
	if _, ok := UploadName("a.jxl"); ok {
		t.Fatal(".jxl is sent without being asked for")
	}
	got, err := SetExtraFormats(" .JXL, psd  jpg,jxl ")
	if err != nil || !slices.Equal(got, []string{".jxl", ".psd"}) {
		t.Fatalf("got %v, %v; want the new ones only, sorted", got, err)
	}
	for _, name := range []string{"a.jxl", "a.JXL", "b.psd", "c.jpg"} {
		if _, ok := UploadName(name); !ok {
			t.Errorf("%s is not sent", name)
		}
	}
	if _, ok := UploadName("a.svg"); ok {
		t.Error("a type that was not asked for is sent")
	}
	for _, bad := range []string{"image/jxl", "*.jxl", "..", "."} {
		if _, err := SetExtraFormats(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if got, err := SetExtraFormats(""); err != nil || len(got) != 0 {
		t.Errorf("empty: %v, %v", got, err)
	}
}

// gotohp has its own list and drops anything else without a word.
func TestExtraFormatsReachGotohp(t *testing.T) {
	t.Cleanup(func() { extraFormats = nil })
	client := fakeCLI(t, `echo "$*" >"$(dirname "$0")/args"; echo '{"total":0,"results":[]}'`)
	args := func() string {
		t.Helper()
		if _, err := client.Upload(context.Background(), UploadRequest{StagingDir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(client.Binary), "args"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if strings.Contains(args(), "--disable-filter") {
		t.Error("the filter is off by default")
	}
	if _, err := SetExtraFormats("jxl"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(args(), "--disable-filter") {
		t.Error("gotohp would drop the extra formats")
	}
}
