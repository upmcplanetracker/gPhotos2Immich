package state

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLoadNullFileDoesNotPanicOnSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync-state.json")
	os.WriteFile(path, []byte("null"), 0644)
	s := New(path)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	s.Set("gp_a", "asset-a") // panicked with a nil map before
	if id, ok := s.Get("gp_a"); !ok || id != "asset-a" {
		t.Fatalf("Get = %q %v", id, ok)
	}
}

func TestSaveFailureKeepsStateDirty(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	os.WriteFile(blocker, []byte("x"), 0644)
	// The parent "directory" is a regular file, so the write fails.
	s := New(filepath.Join(blocker, "sync-state.json"))
	s.Set("gp_a", "asset-a")
	if err := s.Save(); err == nil {
		t.Fatal("expected a write error")
	}
	// Fix the path; the entry must still be written by the next Save.
	s.filePath = filepath.Join(dir, "sync-state.json")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	loaded := New(s.filePath)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Get("gp_a"); !ok {
		t.Fatal("entry from the failed save was lost")
	}
}

func TestConcurrentSavesKeepNewestSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync-state.json")
	s := New(path)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s.Set("gp_"+strings.Repeat("x", i+1), "asset")
			if err := s.Save(); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	loaded := New(path)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if loaded.Count() != 50 {
		t.Fatalf("count = %d, want 50", loaded.Count())
	}
}

func TestSharedQuarantinesCorruptFileAndReturnsSameInstance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync-state.json")
	os.WriteFile(path, []byte(`{"gp_a":"asset-a"`), 0644) // truncated write

	s, moved, err := Shared(path)
	if err == nil || moved == "" {
		t.Fatalf("moved = %q, err = %v", moved, err)
	}
	if got, _ := os.ReadFile(moved); string(got) != `{"gp_a":"asset-a"` {
		t.Fatalf("quarantined content = %q", got)
	}
	s.Set("gp_b", "asset-b")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	again, moved2, err := Shared(path)
	if err != nil || moved2 != "" || again != s {
		t.Fatalf("second Shared: same=%v moved=%q err=%v", again == s, moved2, err)
	}
}

func TestUnreadableFileBlocksSave(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	path := filepath.Join(t.TempDir(), "sync-state.json")
	os.WriteFile(path, []byte(`{"gp_a":"asset-a"}`), 0000)
	s := New(path)
	if _, err := s.LoadOrQuarantine(); err == nil {
		t.Fatal("expected a read error")
	}
	s.Set("gp_b", "b")
	if err := s.Save(); err == nil {
		t.Fatal("Save must refuse to replace a file it could not read")
	}
}
