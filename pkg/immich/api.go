package immich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Version is the version of an Immich server.
type Version struct{ Major, Minor, Patch int }

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

// AtLeast reports whether v is major.minor or later.
func (v Version) AtLeast(major, minor int) bool {
	return v.Major > major || (v.Major == major && v.Minor >= minor)
}

// API returns the calls this version is used with.
func (v Version) API() API {
	if v.AtLeast(3, 2) {
		return APINew
	}
	return APIOld
}

// API is one of the two sets of Immich calls this client knows.
type API int

const (
	APIUnknown API = iota
	// APIOld is for Immich before 3.2: search conditions as plain fields with
	// page numbers, updates with PUT. Immich 5 is to drop these.
	APIOld
	// APINew is for Immich 3.2 and later: search conditions in "filter" with
	// cursors, updates with PATCH.
	APINew
)

func (a API) String() string {
	switch a {
	case APIOld:
		return "old (before 3.2: page search, PUT)"
	case APINew:
		return "new (3.2 and later: filter search, PATCH)"
	default:
		return "unknown"
	}
}

const (
	versionTimeout = 15 * time.Second
	// versionRetry is how long an unreadable version is not asked for again.
	versionRetry = 5 * time.Minute
)

// serverState is what is known about one Immich server. Every client of that
// server shares it, because some callers make a client per request.
type serverState struct {
	mu    sync.Mutex
	api   API
	asked time.Time
	// otherMethod is set when updates only work with the method that is not
	// the API's own, for example behind a proxy that blocks PATCH.
	otherMethod bool
}

var servers sync.Map // API URL -> *serverState

func (c *Client) server() *serverState {
	state, _ := servers.LoadOrStore(c.APIURL, &serverState{})
	return state.(*serverState)
}

// ServerVersion asks Immich for its version and selects the API to use from it.
// Calling it again notices an Immich update. After a failure the API that was in
// use stays.
func (c *Client) ServerVersion(ctx context.Context) (Version, error) {
	s := c.server()
	s.mu.Lock()
	defer s.mu.Unlock()
	return c.readVersion(ctx, s)
}

// readVersion is ServerVersion with s.mu held.
func (c *Client) readVersion(ctx context.Context, s *serverState) (Version, error) {
	askCtx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	body, _, err := c.doHTTP(askCtx, http.MethodGet, "server/version", nil, "")
	if ctx.Err() == nil {
		s.asked = time.Now()
	}
	if err != nil {
		return Version{}, err
	}
	var answer struct{ Major, Minor, Patch *int }
	if json.Unmarshal(body, &answer) != nil || answer.Major == nil || answer.Minor == nil {
		return Version{}, errors.New("the server's answer holds no Immich version")
	}
	version := Version{Major: *answer.Major, Minor: *answer.Minor}
	if answer.Patch != nil {
		version.Patch = *answer.Patch
	}
	if api := version.API(); api != s.api {
		s.api, s.otherMethod = api, false
	}
	return version, nil
}

// api returns the API to use, asking for the version when it isn't known.
func (c *Client) api(ctx context.Context) API {
	s := c.server()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.api == APIUnknown && time.Since(s.asked) > versionRetry {
		_, _ = c.readVersion(ctx, s)
	}
	return s.api
}

// learn records the API that an answer proved to be the right one.
func (c *Client) learn(api API) {
	s := c.server()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.api != api {
		s.api, s.otherMethod = api, false
	}
}

// errOtherAPI reports that Immich answered in the form of the other API. It
// ignores search conditions it doesn't know, so such an answer may hold the
// whole library instead of what was asked for.
var errOtherAPI = errors.New("Immich did not understand the search; its version may have changed")

// search runs the search that fits the server. The version decides; when it is
// unknown the new API is tried first. An answer in the other API's form is
// dropped and the other search is used instead.
func search[T any](ctx context.Context, c *Client, byCursor, byPage func(context.Context) (T, error)) (T, error) {
	known := c.api(ctx)
	api, other := APINew, APIOld
	first, second := byCursor, byPage
	if known == APIOld {
		api, other = other, api
		first, second = second, first
	}
	result, err := first(ctx)
	if err == nil {
		c.learn(api)
		return result, nil
	}
	var httpErr *HTTPError
	refused := known == APIUnknown && errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest
	if !errors.Is(err, errOtherAPI) && !refused {
		return result, err
	}
	result, err = second(ctx)
	if err == nil {
		c.learn(other)
	}
	return result, err
}

// updateAsset changes an asset with PATCH or PUT, whichever fits the server, and
// with the other one when that method is refused.
func (c *Client) updateAsset(ctx context.Context, assetID string, payload []byte) error {
	api := c.api(ctx)
	s := c.server()
	s.mu.Lock()
	swapped := s.otherMethod
	s.mu.Unlock()
	usual, other := http.MethodPatch, http.MethodPut
	if (api == APIOld) != swapped {
		usual, other = other, usual
	}
	path := "assets/" + assetID
	_, err := c.request(ctx, usual, path, payload, "")
	if err == nil || !refusesMethod(err) {
		return err
	}
	if _, otherErr := c.request(ctx, other, path, payload, ""); otherErr != nil {
		if refusesMethod(otherErr) {
			return err
		}
		return otherErr
	}
	s.mu.Lock()
	s.otherMethod = !swapped
	s.mu.Unlock()
	return nil
}

// apiMessage returns the message of an error from Immich's API. ok is false when
// the answer came from something else, such as a proxy.
func (e *HTTPError) apiMessage() (message string, ok bool) {
	var answer struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal([]byte(e.Body), &answer) != nil || len(answer.Message) == 0 ||
		bytes.Equal(answer.Message, []byte("null")) {
		return "", false
	}
	_ = json.Unmarshal(answer.Message, &message) // a list for invalid input
	return message, true
}

// Unserved reports a 404 that says nothing about the asset that was asked for:
// Immich has no such route ("Cannot PUT /api/..."), which is also its answer to
// everything in maintenance mode, or a proxy answered while Immich was down.
func (e *HTTPError) Unserved() bool {
	if e.StatusCode != http.StatusNotFound {
		return false
	}
	message, ok := e.apiMessage()
	return !ok || strings.HasPrefix(message, "Cannot ")
}

// IsUnserved reports whether err is an HTTPError that is Unserved.
func IsUnserved(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.Unserved()
}

// refusesMethod reports whether an error may be about the HTTP method.
func refusesMethod(err error) bool {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	case http.StatusForbidden:
		_, fromImmich := httpErr.apiMessage()
		return !fromImmich
	default:
		return httpErr.Unserved()
	}
}
