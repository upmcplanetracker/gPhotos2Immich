package privateimport

import (
	"context"
	"errors"
	"testing"
	"time"
)

// U5: the upload worked, the album add did not. The next run gets "duplicate"
// for the file, so this is the only chance to queue the description.
func TestDescriptionIsQueuedWhenTheAlbumAddFails(t *testing.T) {
	items, infos, downloads := testItems()
	var queued []string
	service := &Service{
		Web:         &fakeWeb{items: items[:1], infos: infos, downloads: downloads},
		Immich:      &fakeImmich{addErr: errors.New("timeout")},
		State:       &fakeState{},
		StagingRoot: t.TempDir(),
		OnUploaded:  func(id, _ string, _ time.Time, _ bool) { queued = append(queued, id) },
	}
	if _, err := service.Import(context.Background(), Request{AlbumKey: "a", AlbumTitle: "A", ImmichAlbumID: "t"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 {
		t.Fatalf("queued = %v", queued)
	}
}
