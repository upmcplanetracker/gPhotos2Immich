package gphotosweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// U13: an answer without a record gave the item a made-up name and date.
func TestGetMediaInfoNeedsARecord(t *testing.T) {
	for _, metadata := range []any{nil, "null", "[]", "[null]", "[[]]"} {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			entries := []any{[]any{"wrb.fr", "VrseUb", `[null,"https://x/y"]`, nil, nil, nil, "generic"}}
			if metadata != nil {
				entries = append(entries, []any{"wrb.fr", "fDcn4b", metadata, nil, nil, nil, "generic"})
			}
			line, _ := json.Marshal(entries)
			fmt.Fprintf(w, ")]}'\n\n1\n%s\n", line)
		})
		if info, err := client.GetMediaInfo(context.Background(), "m"); err == nil {
			t.Errorf("%v: info = %+v, want an error", metadata, info)
		}
	}
}

// U4: callers tell a refusal from a failure that may pass.
func TestRefusedCallsAreMarked(t *testing.T) {
	for code, want := range map[int]bool{3: true, 5: true, 7: true, 9: true, 4: false, 8: false, 13: false, 14: false, 16: false} {
		var refused interface{ Refused() bool }
		err := rpcStatusError("laUYf", code)
		if got := errors.As(err, &refused) && refused.Refused(); got != want {
			t.Errorf("status %d: refused = %v, want %v", code, got, want)
		}
	}
}
