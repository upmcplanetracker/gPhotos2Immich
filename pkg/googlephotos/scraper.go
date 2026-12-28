package googlephotos

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"warreth.dev/gphotos2immich/pkg/util"
)

// Pre-compiled regexps for scraping performance
var (
	titleRe      = regexp.MustCompile(`<meta property="og:title" content="([^"]+)">`)
	dateSuffixRe = regexp.MustCompile(`\s*·.*$`)
	startRe      = regexp.MustCompile(`key:\s*'ds:1'.*?data:`)
	wizSNlM0eRe  = regexp.MustCompile(`"SNlM0e":"([^"]+)"`)
	wizFdrFJeRe  = regexp.MustCompile(`"FdrFJe":"([^"]+)"`)
	wizCfb2hRe   = regexp.MustCompile(`"cfb2h":"([^"]+)"`)
	wizEptZeRe   = regexp.MustCompile(`"eptZe":"([^"]+)"`)
)

type Album struct {
	ID       string
	Title    string
	Photos   []Photo
	MediaKey string // album media key used by the Google Photos API
	// Incomplete is set when a later page of the album could not be read.
	// Photos then holds only the pages read so far; callers import them but
	// must report the album as not fully synced.
	Incomplete error
	// Unreadable is the number of listed items in an unknown format or without
	// an ID. They are not in Photos.
	Unreadable int
}

type Photo struct {
	ID      string
	URL     string
	Width   int
	Height  int
	IsVideo bool
	// IsPhoto is set when the album data says the item is not a video. With
	// neither set, only the downloaded bytes can tell.
	IsPhoto bool
	TakenAt time.Time
	// FileHash is the SHA-1 (hex) of the file as it was uploaded to Google, or
	// "" when the album data has none. A download can differ from that file:
	// Google leaves the location out of shared photos.
	FileHash string
	// Description is reserved for a per-item caption. Google's shared-album
	// page does not expose captions inline, so this is normally empty.
	Description  string
	Photographer string
}

// ScrapeAlbum parses a Google Photos shared album URL and returns the Album structure.
// Handles pagination automatically for albums with more than ~300 items.
func ScrapeAlbum(ctx context.Context, client *Client, albumURL string) (*Album, error) {
	resp, err := client.Get(ctx, albumURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("failed to fetch album: %d", resp.StatusCode)
	}

	// Capture final URL after redirects (short URLs like photos.app.goo.gl redirect to photos.google.com)
	finalURL := albumURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	htmlContent := string(bodyBytes)

	// Extract Title from OG:TITLE
	title := "Google Photos Album"
	titleMatch := titleRe.FindStringSubmatch(htmlContent)
	if len(titleMatch) > 1 {
		title = titleMatch[1]
	}

	// Clean Title
	title = html.UnescapeString(title)
	// Remove Date Range Suffix (e.g. " · Feb 6–7") and emojis
	title = dateSuffixRe.ReplaceAllString(title, "")
	title = strings.TrimSpace(title)
	title = strings.TrimSuffix(title, " 📸")

	data, err := extractAlbumData(htmlContent)
	if err != nil {
		return nil, err
	}

	// Structure: [metadata, [item1, item2, ...], token, ...]
	// Index 1 is usually the item list; null means an empty album.
	var list []interface{}
	if len(data) > 1 {
		l, ok := data[1].([]interface{})
		if !ok && data[1] != nil {
			// Reporting this as an empty album would hide that syncing has
			// stopped working.
			return nil, errors.New("the album page has no item list where one is expected; Google may have changed the page format")
		}
		list = l
	}
	itemList := list
	// Fallback check
	if list == nil && len(data) > 0 {
		if l, ok := data[0].([]interface{}); ok {
			list = l
		}
	}

	// Parse the album's contributor list so every item can carry the name of
	// the person who added (and normally took) the photo.
	contributors := parseContributors(data)

	// Parse initial batch of items from embedded page data
	photos := parsePhotoItems(list, contributors)
	if len(itemList) > 0 && len(photos) == 0 {
		return nil, fmt.Errorf("none of the %d album items could be read; Google may have changed the page format", len(itemList))
	}
	unreadable := max(len(itemList)-len(photos), 0)

	// Extract pagination tokens for fetching remaining album items
	wiz := extractWizTokens(htmlContent)
	var continueToken string
	// Primary: continuation token is at data[2]
	if len(data) > 2 {
		if tok, ok := data[2].(string); ok && tok != "" {
			continueToken = tok
		}
	}
	// Fallback: scan all top-level string elements after the item list for a long token-like string
	if continueToken == "" {
		for i := 2; i < len(data); i++ {
			if tok, ok := data[i].(string); ok && len(tok) > 10 {
				continueToken = tok
				break
			}
		}
	}

	// Paginate through remaining pages via batchexecute API
	// Note: wiz.AT (SNlM0e CSRF token) is NOT present on public shared album pages
	// batchexecute works without it for public albums
	sourcePath, albumMediaKey := extractAlbumPath(finalURL)
	if albumMediaKey == "" && len(data) > 3 {
		if meta, ok := data[3].([]interface{}); ok && len(meta) > 0 {
			if key, ok := meta[0].(string); ok {
				albumMediaKey = key
			}
		}
	}

	var incomplete error
	if continueToken != "" {
		mediaKey := albumMediaKey
		authKey := extractAuthKeyFromURL(finalURL)

		// Fallback: extract authKey from embedded album metadata at data[3][19]
		if authKey == "" && len(data) > 3 {
			if meta, ok := data[3].([]interface{}); ok && len(meta) > 19 {
				if key, ok := meta[19].(string); ok {
					authKey = key
				}
			}
		}

		if mediaKey != "" {
			client.logger.Info("Album has continuation token, fetching remaining items", "count", len(photos))
			const maxPages = 500
			for page := 0; page < maxPages && continueToken != ""; page++ {
				client.logger.Debug("Fetching album page", "page", page+2, "total_items", len(photos))
				nextPhotos, skipped, nextToken, fetchErr := fetchNextPage(ctx, client, mediaKey, authKey, continueToken, sourcePath, wiz, contributors)
				if fetchErr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					client.logger.Warn("Pagination stopped", "page", page+2, "error", fetchErr)
					incomplete = fmt.Errorf("album page %d could not be read, %d items found so far: %w", page+2, len(photos), fetchErr)
					break
				}
				if nextToken != "" && (nextToken == continueToken || len(nextPhotos) == 0) {
					// Google says there is more but does not deliver it.
					incomplete = fmt.Errorf("album page %d did not advance, %d items found so far", page+2, len(photos))
					break
				}
				unreadable += skipped
				photos = append(photos, nextPhotos...)
				continueToken = nextToken
			}
			if continueToken != "" && incomplete == nil {
				incomplete = fmt.Errorf("album has more than %d pages; only %d items were read", maxPages+1, len(photos))
			}
		} else {
			client.logger.Warn("Could not determine album mediaKey, pagination skipped")
			incomplete = fmt.Errorf("album has more items but its key could not be read; only %d items were read", len(photos))
		}
	}

	// Remove duplicate photos from overlapping pages
	photos = deduplicatePhotos(photos)

	return &Album{
		ID:         finalURL,
		Title:      title,
		Photos:     photos,
		MediaKey:   albumMediaKey,
		Incomplete: incomplete,
		Unreadable: unreadable,
	}, nil
}

// extractAlbumData finds the embedded album data array in a shared album page.
// Google wraps it in an AF_initDataCallback script block with key 'ds:1'.
// Kept as one function so the parser has a single seam to repair when Google
// changes the page format again.
func extractAlbumData(htmlContent string) ([]interface{}, error) {
	loc := startRe.FindStringIndex(htmlContent)
	if loc == nil {
		return nil, fmt.Errorf("could not find album data (ds:1) in page")
	}

	startPos := loc[1]
	jsonStart := -1
	for i := startPos; i < len(htmlContent); i++ {
		if htmlContent[i] == '[' {
			jsonStart = i
			break
		}
	}
	if jsonStart == -1 {
		return nil, fmt.Errorf("could not find start of JSON array")
	}

	balance := 0
	inString := false
	escape := false
	jsonEnd := -1
	for i := jsonStart; i < len(htmlContent); i++ {
		char := htmlContent[i]
		if escape {
			escape = false
			continue
		}
		if char == '\\' {
			escape = true
			continue
		}
		if char == '"' {
			inString = !inString
			continue
		}
		if !inString {
			if char == '[' {
				balance++
			} else if char == ']' {
				balance--
				if balance == 0 {
					jsonEnd = i + 1
					break
				}
			}
		}
	}
	if jsonEnd == -1 {
		return nil, fmt.Errorf("could not find end of JSON array")
	}

	var data []interface{}
	if err := json.Unmarshal([]byte(htmlContent[jsonStart:jsonEnd]), &data); err != nil {
		return nil, fmt.Errorf("failed to parse album JSON: %v", err)
	}
	return data, nil
}

// extractInt converts interface{} values to int64 (handles JSON string and float64)
func extractInt(v interface{}) (int64, bool) {
	switch val := v.(type) {
	case string:
		if i, err := strconv.ParseInt(val, 10, 64); err == nil {
			return i, true
		}
	case float64:
		return int64(val), true
	}
	return 0, false
}

// normalizeTimestamp converts timestamps in various epoch units to milliseconds
func normalizeTimestamp(t int64) int64 {
	if t > 1e15 {
		return t / 1000 // microseconds to milliseconds
	}
	if t > 0 && t < 1e10 {
		return t * 1000 // seconds to milliseconds
	}
	return t
}

// Pre-2000 dates that are certain to be milliseconds: 1850 to 1999, without the
// four months around 1970 whose values also fit a timestamp in seconds.
const (
	minTakenMillis   = -3786825600000 // 1850-01-01
	year2000Millis   = 946684800000
	ambiguousSeconds = 10_000_000_000
)

// isPre2000Millis reports whether t, the item's own "taken" timestamp, is a
// date before 2000, as scanned photos have. extractTimestamp ignores such small
// numbers in the other fields, where they are not dates; doing the same here
// replaced the date with the one the scan was uploaded on.
func isPre2000Millis(t int64) bool {
	return (t >= ambiguousSeconds && t < year2000Millis) || (t <= -ambiguousSeconds && t >= minTakenMillis)
}

func firstString(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case []interface{}:
		for _, item := range val {
			if s, ok := item.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// parseContributors extracts the album's contributor list. Google stores one
// or more contributor entries in the album metadata; the exact index varies
// between page versions (data[3][9] holds a list of entries on current pages,
// while data[3][21] has been seen on others). Each entry carries the user ID
// at index 0 or 5 and the display-name details at index 3 or 11.
func parseContributors(data []interface{}) map[string]string {
	contributors := make(map[string]string)
	if len(data) <= 3 {
		return contributors
	}
	meta, ok := data[3].([]interface{})
	if !ok {
		return contributors
	}

	// contributorID accepts both layouts: the owner object has the ID (or an
	// ID pair) at index 0, while the contributor list may also carry the pair
	// at index 5.
	contributorID := func(entry []interface{}) string {
		if len(entry) == 0 {
			return ""
		}
		if id := firstString(entry[0]); id != "" {
			return id
		}
		if len(entry) > 5 {
			if id := firstString(entry[5]); id != "" {
				return id
			}
		}
		return ""
	}

	// contributorName accepts the owner layout (index 11) and the
	// contributor-list layout (index 3).
	contributorName := func(entry []interface{}) string {
		for _, idx := range []int{3, 11} {
			if len(entry) <= idx {
				continue
			}
			if details, ok := entry[idx].([]interface{}); ok && len(details) > 0 {
				if name, ok := details[0].(string); ok && name != "" {
					return name
				}
			}
		}
		return ""
	}

	var addAll func(interface{})
	addAll = func(v interface{}) {
		entry, ok := v.([]interface{})
		if !ok || len(entry) == 0 {
			return
		}

		// A single contributor entry starts with a string ID, or with an ID
		// pair of exactly two strings. A list of entries starts with another
		// entry, so the first element is a longer list.
		isSingle := false
		switch first := entry[0].(type) {
		case string:
			isSingle = true
		case []interface{}:
			if len(first) == 2 {
				_, idOK := first[0].(string)
				_, userOK := first[1].(string)
				isSingle = idOK && userOK
			}
		}

		if isSingle {
			if id := contributorID(entry); id != "" {
				if name := contributorName(entry); name != "" {
					contributors[id] = name
				}
			}
			return
		}

		for _, child := range entry {
			addAll(child)
		}
	}

	if len(meta) > 21 {
		addAll(meta[21])
	}
	if len(meta) > 9 {
		addAll(meta[9])
	}
	return contributors
}

// itemContributorID returns the contributor ID stored on a scraped item.
// Google puts it in the item's index 6 list.
func itemContributorID(itemArr []interface{}) string {
	if len(itemArr) <= 6 {
		return ""
	}
	list, ok := itemArr[6].([]interface{})
	if !ok {
		return ""
	}
	for _, v := range list {
		if id, ok := v.(string); ok && id != "" {
			return id
		}
	}
	return ""
}

// parsePhotoItems extracts Photo structs from a list of raw scraped item arrays.
func parsePhotoItems(list []interface{}, contributors map[string]string) []Photo {
	var photos []Photo
	for _, item := range list {
		itemArr, ok := item.([]interface{})
		if !ok || len(itemArr) < 2 {
			continue
		}

		id, _ := itemArr[0].(string)

		mediaArr, ok := itemArr[1].([]interface{})
		if !ok || len(mediaArr) < 1 {
			continue
		}

		photoURL, _ := mediaArr[0].(string)
		w := 0
		h := 0
		if len(mediaArr) >= 3 {
			if fw, ok := mediaArr[1].(float64); ok {
				w = int(fw)
			}
			if fh, ok := mediaArr[2].(float64); ok {
				h = int(fh)
			}
		}

		timestamp := extractTimestamp(itemArr)
		hash := ""
		if len(itemArr) > 3 {
			key, _ := itemArr[3].(string)
			hash = util.FileHash(key)
		}
		isVideo, described := itemMediaType(itemArr)

		photographer := contributors[itemContributorID(itemArr)]
		if photographer == "" && len(contributors) == 1 {
			// Older album payloads do not carry a per-item contributor ID.
			for _, name := range contributors {
				photographer = name
			}
		}

		// Without an ID an item cannot be told apart from others or remembered.
		if photoURL != "" && id != "" {
			photos = append(photos, Photo{
				ID:           id,
				URL:          photoURL,
				Width:        w,
				Height:       h,
				IsVideo:      isVideo,
				IsPhoto:      described && !isVideo,
				TakenAt:      timestamp,
				FileHash:     hash,
				Photographer: photographer,
			})
		}
	}

	return photos
}

// itemIsVideo reports whether a scraped album item is a video, based on the
// item's embedded media metadata. Google marks video items with a video-info
// object (key "76647426") whose media-type element equals 4, e.g.
//
//	"76647426":[46929,null,1080,1920,null,4,134,null,[[1,null,1080,1920]],...]
//
// Photos and motion-photo containers do not carry this object. The key name is
// opaque, so every metadata object is scanned for the video shape instead of
// relying on the key alone.
func itemIsVideo(itemArr []interface{}) bool {
	isVideo, _ := itemMediaType(itemArr)
	return isVideo
}

// itemMediaType is itemIsVideo that also reports whether the item has any
// metadata object. Without one, "not a video" is only a guess.
func itemMediaType(itemArr []interface{}) (isVideo, described bool) {
	for _, part := range itemArr {
		meta, ok := part.(map[string]interface{})
		if !ok {
			continue
		}
		described = true
		for _, v := range meta {
			entry, ok := v.([]interface{})
			if !ok || len(entry) < 6 {
				continue
			}
			mediaType, ok := entry[5].(float64)
			if ok && mediaType == 4 {
				return true, true
			}
		}
	}
	return false, described
}

// wizTokens holds Google session tokens needed for pagination requests
type wizTokens struct {
	AT   string // CSRF token (SNlM0e)
	SID  string // Session ID (FdrFJe)
	BL   string // Build label (cfb2h)
	Path string // URL path prefix (eptZe), typically "/_/PhotosUi/"
}

// extractWizTokens parses WIZ_global_data tokens from page HTML for batchexecute requests
func extractWizTokens(htmlContent string) wizTokens {
	var tokens wizTokens
	if m := wizSNlM0eRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.AT = m[1]
	}
	if m := wizFdrFJeRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.SID = m[1]
	}
	if m := wizCfb2hRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.BL = m[1]
	}
	if m := wizEptZeRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.Path = m[1]
	}
	if tokens.Path == "" {
		tokens.Path = "/_/PhotosUi/"
	}
	return tokens
}

// extractAlbumPath returns the source-path and album media key from a shared album URL
func extractAlbumPath(rawURL string) (string, string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", ""
	}

	sourcePath := u.Path
	if u.RawQuery != "" {
		sourcePath += "?" + u.RawQuery
	}

	// Extract media key from path: /share/<mediaKey>
	parts := strings.Split(strings.TrimRight(u.Path, "/"), "/")
	mediaKey := ""
	for i, p := range parts {
		if p == "share" && i+1 < len(parts) {
			mediaKey = parts[i+1]
			break
		}
	}

	return sourcePath, mediaKey
}

// extractAuthKeyFromURL gets the shared album auth key from URL query parameter
func extractAuthKeyFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("key")
}

// fetchNextPage calls Google's internal batchexecute API to get the next page of
// album items. It returns them, the number of unreadable ones and the next token.
func fetchNextPage(ctx context.Context, client *Client, mediaKey, authKey, pageToken, sourcePath string, wiz wizTokens, contributors map[string]string) ([]Photo, int, string, error) {
	// Build the inner request payload
	innerData := []interface{}{mediaKey, pageToken, nil, authKey}
	innerJSON, err := json.Marshal(innerData)
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to marshal inner request: %w", err)
	}

	// Wrap in batchexecute envelope
	outerData := []interface{}{
		[]interface{}{
			[]interface{}{"snAcKc", string(innerJSON), nil, "generic"},
		},
	}
	outerJSON, err := json.Marshal(outerData)
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to marshal outer request: %w", err)
	}

	formBody := url.Values{}
	formBody.Set("f.req", string(outerJSON))
	// AT (CSRF token) is optional — not present on public shared album pages
	if wiz.AT != "" {
		formBody.Set("at", wiz.AT)
	}

	batchURL := fmt.Sprintf(
		"https://photos.google.com%sdata/batchexecute?rpcids=snAcKc&source-path=%s&f.sid=%s&bl=%s&pageId=none&rt=c",
		wiz.Path,
		url.QueryEscape(sourcePath),
		url.QueryEscape(wiz.SID),
		url.QueryEscape(wiz.BL),
	)

	resp, err := client.Post(ctx, batchURL, "application/x-www-form-urlencoded;charset=UTF-8", formBody.Encode())
	if err != nil {
		return nil, 0, "", fmt.Errorf("batchexecute request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, 0, "", fmt.Errorf("batchexecute returned status %d", resp.StatusCode)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to read batchexecute response: %w", err)
	}

	return parseBatchResponse(string(respBody), contributors)
}

// parseBatchResponse parses Google's batchexecute multi-line RPC response format.
// It returns the items, the number of unreadable ones and the next page token.
func parseBatchResponse(body string, contributors map[string]string) ([]Photo, int, string, error) {
	lines := strings.Split(body, "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "wrb.fr") {
			continue
		}

		// Parse the envelope JSON
		var envelope []interface{}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			continue
		}

		if len(envelope) == 0 {
			continue
		}

		respArr, ok := envelope[0].([]interface{})
		if !ok || len(respArr) < 3 {
			continue
		}

		// Verify RPC ID matches our request
		rpcId, _ := respArr[1].(string)
		if rpcId != "snAcKc" {
			continue
		}

		payloadStr, ok := respArr[2].(string)
		if !ok || payloadStr == "" {
			continue
		}

		// Parse the actual data payload
		var payload []interface{}
		if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
			continue
		}

		// Extract items from payload[1]
		var photos []Photo
		unreadable := 0
		if len(payload) > 1 && payload[1] != nil {
			items, ok := payload[1].([]interface{})
			if !ok {
				return nil, 0, "", errors.New("batchexecute response has no item list where one is expected")
			}
			photos = parsePhotoItems(items, contributors)
			if len(items) > 0 && len(photos) == 0 {
				return nil, 0, "", fmt.Errorf("none of the %d items on the page could be read", len(items))
			}
			unreadable = len(items) - len(photos)
		}

		// Extract continuation token from payload[2]
		var nextToken string
		if len(payload) > 2 {
			if tok, ok := payload[2].(string); ok {
				nextToken = tok
			}
		}

		return photos, unreadable, nextToken, nil
	}

	return nil, 0, "", fmt.Errorf("no valid response envelope found in batchexecute response")
}

// deduplicatePhotos removes duplicate photos based on their ID
func deduplicatePhotos(photos []Photo) []Photo {
	seen := make(map[string]bool, len(photos))
	result := make([]Photo, 0, len(photos))
	for _, p := range photos {
		if p.ID != "" && !seen[p.ID] {
			seen[p.ID] = true
			result = append(result, p)
		}
	}
	return result
}

// extractTimestamp extracts the best available timestamp from a scraped item,
// in the time zone the item was taken in. Without a zone it is in UTC.
func extractTimestamp(itemArr []interface{}) time.Time {
	now := time.Now()
	zone := time.UTC
	if len(itemArr) > 4 {
		if ms, ok := extractInt(itemArr[4]); ok {
			zone = util.OffsetZone(ms)
		}
	}
	if len(itemArr) > 2 {
		if t, ok := extractInt(itemArr[2]); ok && isPre2000Millis(t) {
			return time.UnixMilli(t).In(zone)
		}
	}
	var candidates []int64

	// Collect all plausible timestamps from the item
	for i := 2; i < len(itemArr); i++ {
		if metaArr, ok := itemArr[i].([]interface{}); ok && len(metaArr) > 0 {
			if t, ok := extractInt(metaArr[0]); ok {
				t = normalizeTimestamp(t)
				if t > 946684800000 && time.UnixMilli(t).Before(now.Add(24*time.Hour)) {
					candidates = append(candidates, t)
				}
			}
		}
		if t, ok := extractInt(itemArr[i]); ok {
			t = normalizeTimestamp(t)
			if t > 946684800000 && time.UnixMilli(t).Before(now.Add(24*time.Hour)) {
				candidates = append(candidates, t)
			}
		}
	}

	if len(candidates) == 0 {
		return time.Time{}
	}

	// Prefer the oldest valid timestamp (most likely the "taken" date)
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c < best {
			best = c
		}
	}

	return time.UnixMilli(best).In(zone)
}

// hasMotionPhotoXMP checks if data contains any motion photo XMP markers
func hasMotionPhotoXMP(data []byte) bool {
	markers := [][]byte{
		[]byte(`MotionPhoto="1"`),
		[]byte(`MicroVideo="1"`),
		[]byte("MotionPhoto>1<"),
		[]byte("MicroVideo>1<"),
	}
	for _, m := range markers {
		if bytes.Contains(data, m) {
			return true
		}
	}
	return false
}

// ExtractMotionPhoto checks if a JPEG contains an embedded MP4 video.
// Returns hadMotionXMP=true when motion markers are present even if no video payload
// is embedded in the image bytes.
func ExtractMotionPhoto(data []byte, logger *slog.Logger) ([]byte, []byte, bool, bool) {
	if !hasMotionPhotoXMP(data) {
		return data, nil, false, false
	}

	// Check if actual video data is embedded
	ftypMagic := []byte("ftyp")
	lastFtyp := bytes.LastIndex(data, ftypMagic)

	// ftyp must be after image header (>4KB) with 4 bytes before for box size
	if lastFtyp >= 8 && lastFtyp > 4096 {
		videoStart := lastFtyp - 4
		videoSize := len(data) - videoStart

		// Validate: box size should be reasonable (8 bytes to 1MB) and video should be > 1KB
		boxSize := int(data[videoStart])<<24 | int(data[videoStart+1])<<16 | int(data[videoStart+2])<<8 | int(data[videoStart+3])
		if boxSize >= 8 && boxSize <= 1024*1024 && videoSize > 1024 {
			videoData := data[videoStart:]
			imageData := make([]byte, videoStart)
			copy(imageData, data[:videoStart])
			StripMotionPhotoXMP(imageData)

			logger.Debug("Motion photo extracted",
				"image_size", videoStart,
				"video_size", videoSize,
				"ftyp_offset", lastFtyp,
			)
			return imageData, videoData, true, true
		}
	}

	// Has motion photo XMP but no valid embedded video in the container bytes.
	// Caller may attempt sidecar download (=dv) before deciding to strip XMP.
	logger.Debug("Motion photo XMP found but no embedded video",
		"file_size", len(data),
	)
	return data, nil, false, true
}

// StripMotionPhotoXMP disables motion photo flags in XMP metadata (same-length replacements)
func StripMotionPhotoXMP(data []byte) {
	replacements := []struct{ old, new []byte }{
		{[]byte(`MotionPhoto="1"`), []byte(`MotionPhoto="0"`)},
		{[]byte(`MicroVideo="1"`), []byte(`MicroVideo="0"`)},
		{[]byte("MotionPhoto>1<"), []byte("MotionPhoto>0<")},
		{[]byte("MicroVideo>1<"), []byte("MicroVideo>0<")},
	}
	for _, r := range replacements {
		if idx := bytes.Index(data, r.old); idx != -1 {
			copy(data[idx:], r.new)
		}
	}
}

// imageExtension returns the extension for a downloaded image. Immich goes by
// it, so a format it is wrong about is stored as something it isn't. The bytes
// are looked at when the Content-Type is none of the known ones.
func imageExtension(contentType string, data []byte) string {
	if ext := knownExtension(contentType); ext != "" {
		return ext
	}
	switch {
	case isJPEGXL(data):
		return ".jxl"
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return ".tif" // also most raw formats, whose maker can't be told from this
	case bytes.HasPrefix(data, []byte("\x89PNG")):
		return ".png"
	case bytes.HasPrefix(data, []byte("GIF8")):
		return ".gif"
	case bytes.HasPrefix(data, []byte("BM")):
		return ".bmp"
	}
	return extensionFromContentType(contentType)
}

// isJPEGXL reports whether data is a JPEG XL file, bare or in a container.
func isJPEGXL(data []byte) bool {
	return bytes.HasPrefix(data, []byte("\xff\x0a")) ||
		bytes.HasPrefix(data, []byte("\x00\x00\x00\x0cJXL \r\n\x87\n"))
}

// extensionFromContentType maps Content-Type to file extension. An unknown
// type counts as MP4 for videos, and as JPEG for the rest.
func extensionFromContentType(contentType string) string {
	if ext := knownExtension(contentType); ext != "" {
		return ext
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "video/") {
		return ".mp4"
	}
	return ".jpg"
}

// knownExtension maps the Content-Types of files Immich takes, or returns "".
func knownExtension(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch ct {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/heic", "image/heif":
		return ".heic"
	case "image/avif":
		return ".avif"
	case "image/jxl":
		return ".jxl"
	case "image/tiff":
		return ".tif"
	case "image/bmp", "image/x-ms-bmp":
		return ".bmp"
	case "image/x-adobe-dng", "image/dng":
		return ".dng"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	case "video/x-matroska":
		return ".mkv"
	}
	return ""
}

// isVideoMagicBytes checks if data starts with known video container signatures
func isVideoMagicBytes(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	// MP4/MOV: ftyp box at offset 4. The video of an iPhone Live Photo can come
	// without one and start with another QuickTime atom.
	switch string(data[4:8]) {
	case "ftyp":
		return true
	case "wide", "mdat", "moov", "free", "skip", "pnot":
		size := binary.BigEndian.Uint32(data[:4])
		return size == 1 || size >= 8 // 1: the size follows as 64 bits
	}
	// WebM/Matroska: EBML header
	if data[0] == 0x1A && data[1] == 0x45 && data[2] == 0xDF && data[3] == 0xA3 {
		return true
	}
	// AVI: RIFF....AVI
	if string(data[0:4]) == "RIFF" && len(data) >= 12 && string(data[8:12]) == "AVI " {
		return true
	}
	return false
}

// isImageMagicBytes checks if data starts with known image file signatures.
// Used to distinguish real image content from video poster frames so that
// iOS Live Photo JPEG components are not accidentally replaced by their
// paired .MOV sidecar.
func isImageMagicBytes(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	// JPEG: FF D8 FF
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return true
	}
	if isJPEGXL(data) {
		return true
	}
	// PNG: 89 50 4E 47 0D 0A 1A 0A
	if data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 {
		return true
	}
	// GIF: GIF87a or GIF89a
	if string(data[0:3]) == "GIF" {
		return true
	}
	// WebP: RIFF....WEBP
	if string(data[0:4]) == "RIFF" && len(data) >= 12 && string(data[8:12]) == "WEBP" {
		return true
	}
	// HEIC/HEIF: ftyp box with an ISO BMFF image brand. Besides the common
	// heic/mif1/heif brands, cover the HEVC image-sequence and AVIF brands so
	// they are never mistaken for a video container.
	if string(data[4:8]) == "ftyp" && len(data) >= 12 {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "heif", "avif", "avis":
			return true
		}
	}
	// TIFF: II (little-endian) or MM (big-endian)
	if (data[0] == 0x49 && data[1] == 0x49 && data[2] == 0x2A && data[3] == 0x00) ||
		(data[0] == 0x4D && data[1] == 0x4D && data[2] == 0x00 && data[3] == 0x2A) {
		return true
	}
	// BMP: BM
	if data[0] == 0x42 && data[1] == 0x4D {
		return true
	}
	return false
}

// ItemMedia is the fully classified result of downloading one album item.
type ItemMedia struct {
	Kind      string // "image", "video" or "live"
	Data      []byte // primary asset bytes
	Ext       string // extension for the primary asset, including the dot
	VideoData []byte // motion/live video component, nil for plain images and videos
	VideoExt  string // extension of the video component, including the dot
	// Path is set instead of Data when a video was streamed to disk. The
	// caller removes the file.
	Path string
	Size int64 // bytes in Path
	// SidecarErr is set when the item may have a motion video that could not
	// be fetched for a reason that may pass (network, 5xx). Data is valid.
	SidecarErr error
}

// ErrNoSidecar means Google definitely has no motion video for an item, as
// opposed to a failure to fetch it.
var ErrNoSidecar = errors.New("no motion video")

// DownloadItemMedia downloads one album item and classifies it using both the
// item metadata from the album scrape and the downloaded bytes.
//
// Video items are authoritatively marked in the album data (Photo.IsVideo).
// Their =d endpoint serves a JPEG poster frame, and =dv serves the actual
// stream, which may still carry Apple Live Photo metadata tags even though it
// is a standalone video: iPhone clips shared to Google Photos keep those tags.
// Byte-based sniffing alone therefore misclassifies iPhone videos as live
// photo sidecars, so the item metadata decides first and the bytes only
// validate the result.
//
// With a non-empty spoolDir, videos are streamed into a file there instead of
// being held in memory: a few multi-gigabyte videos at once otherwise get the
// container killed, and it runs into the same videos again after the restart.
func DownloadItemMedia(ctx context.Context, client *Client, p Photo, spoolDir string) (ItemMedia, error) {
	if p.IsVideo {
		if spoolDir != "" {
			media, err := spoolVideo(ctx, client, p, spoolDir)
			if err == nil || !errors.Is(err, ErrNoSidecar) {
				return media, err
			}
			// =dv has no video stream; the in-memory path also tries =d.
		}
		return downloadVideoItem(ctx, client, p)
	}
	return downloadImageItem(ctx, client, p)
}

// spoolVideo streams the =dv payload of a video item into a new file in dir.
func spoolVideo(ctx context.Context, client *Client, p Photo, dir string) (media ItemMedia, err error) {
	resp, err := client.Get(ctx, p.URL+"=dv")
	if err != nil {
		return ItemMedia{}, fmt.Errorf("video download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ItemMedia{}, fmt.Errorf("video download returned status %d: %w", resp.StatusCode, ErrNoSidecar)
	}
	ct := resp.Header.Get("Content-Type")
	body := bufio.NewReader(resp.Body)
	head, peekErr := body.Peek(512)
	if peekErr != nil && peekErr != io.EOF {
		return ItemMedia{}, fmt.Errorf("failed to read video response body: %w", peekErr)
	}
	if err := checkMediaPayload(ct, head); err != nil {
		return ItemMedia{}, err
	}
	if !isVideoBytes(head) && !strings.HasPrefix(strings.ToLower(ct), "video/") {
		return ItemMedia{}, fmt.Errorf("=dv is not a video (type: %s): %w", ct, ErrNoSidecar)
	}

	file, err := os.CreateTemp(dir, "video-*")
	if err != nil {
		return ItemMedia{}, fmt.Errorf("create video staging file: %w", err)
	}
	size, err := io.Copy(file, body)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(file.Name())
		return ItemMedia{}, fmt.Errorf("failed to store video: %w", err)
	}
	ext := extensionFromContentType(ct)
	if ext == ".jpg" {
		ext = ".mp4"
	}
	return ItemMedia{Kind: "video", Path: file.Name(), Size: size, Ext: ext}, nil
}

// downloadVideoItem fetches the playable stream of a video item. =d serves a
// poster frame for most shared-album videos, so =dv is the payload of record.
func downloadVideoItem(ctx context.Context, client *Client, p Photo) (ItemMedia, error) {
	data, ext, isVideo, _, err := DownloadMedia(ctx, client, p.URL)
	if err != nil {
		return ItemMedia{}, err
	}
	if isVideo {
		return ItemMedia{Kind: "video", Data: data, Ext: ext}, nil
	}
	// DownloadMedia classified the poster as a live photo or plain image.
	// The album metadata says otherwise: fetch the =dv stream directly.
	sidecarData, sidecarExt, err := DownloadMotionVideoSidecar(ctx, client, p.URL)
	if err != nil {
		return ItemMedia{}, fmt.Errorf("item is a video per album metadata but video download failed: %w", err)
	}
	if !isVideoMagicBytes(sidecarData) {
		return ItemMedia{}, fmt.Errorf("item is a video per album metadata but =dv did not return video bytes (ext %s)", sidecarExt)
	}
	if sidecarExt == "" {
		sidecarExt = ".mp4"
	}
	return ItemMedia{Kind: "video", Data: sidecarData, Ext: sidecarExt}, nil
}

// downloadImageItem fetches a photo item and detects sidecar live photo
// video, preserving live-photo pairing behaviour for photos.
func downloadImageItem(ctx context.Context, client *Client, p Photo) (ItemMedia, error) {
	dl, err := downloadMedia(ctx, client, p.URL, p.IsPhoto)
	if err != nil {
		return ItemMedia{}, err
	}
	data, ext := dl.data, dl.ext
	if dl.isVideo {
		// Album metadata says photo, but the bytes are video (e.g. Google
		// served a direct stream): trust the bytes for the primary asset.
		return ItemMedia{Kind: "video", Data: data, Ext: ext}, nil
	}
	if !dl.isLive {
		return ItemMedia{Kind: "image", Data: data, Ext: ext, SidecarErr: dl.sidecarErr}, nil
	}
	// Live photo: the image is the primary asset, and its =dv sidecar, fetched
	// to classify the item, is the paired video.
	return ItemMedia{Kind: "live", Data: data, Ext: ext, VideoData: dl.sidecar, VideoExt: dl.sidecarExt}, nil
}

// mediaDownload is the classified result of downloadMedia.
type mediaDownload struct {
	data            []byte
	ext             string
	isVideo, isLive bool
	// sidecar is the =dv video of a live photo. sidecarErr is set when it
	// could not be determined whether the item has one.
	sidecar    []byte
	sidecarExt string
	sidecarErr error
}

// DownloadMedia downloads original media from Google Photos.
// It always tries =d first so motion photos are fetched as their JPEG container
// (e.g. *.MP.jpg) instead of the short motion-video stream from =dv.
func DownloadMedia(ctx context.Context, client *Client, baseUrl string) ([]byte, string, bool, bool, error) {
	dl, err := downloadMedia(ctx, client, baseUrl, false)
	return dl.data, dl.ext, dl.isVideo, dl.isLive, err
}

// isPhoto is set when the album says the item is a photo. Its =dv video is then
// the motion part, also when Google has removed Apple's markers from it. Taking
// it for a standalone video imported the clip and lost the photo.
func downloadMedia(ctx context.Context, client *Client, baseUrl string, isPhoto bool) (mediaDownload, error) {
	// Always fetch =d first. For motion photos this is the image container file.
	resp, err := client.Get(ctx, baseUrl+"=d")
	if err != nil {
		return mediaDownload{}, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return mediaDownload{}, fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	// If =d is already a video response, avoid reading that whole body unless we
	// have to fall back to it. Prefer =dv for the actual playable payload.
	if strings.HasPrefix(strings.ToLower(ct), "video/") {
		resp2, err := client.Get(ctx, baseUrl+"=dv")
		if err != nil {
			return mediaDownload{}, fmt.Errorf("video re-download failed: %w", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode == 200 {
			videoCt := resp2.Header.Get("Content-Type")
			videoData, err := io.ReadAll(resp2.Body)
			if err != nil {
				return mediaDownload{}, fmt.Errorf("failed to read video response body: %w", err)
			}
			if err := checkMediaPayload(videoCt, videoData); err != nil {
				return mediaDownload{}, err
			}
			ext := extensionFromContentType(videoCt)
			return mediaDownload{data: videoData, ext: ext, isVideo: true}, nil
		}
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return mediaDownload{}, fmt.Errorf("failed to read response body: %w", err)
	}
	if err := checkMediaPayload(ct, data); err != nil {
		return mediaDownload{}, err
	}

	// If =d is actually a video item, prefer =dv for the original video stream.
	isVideo := isVideoBytes(data)
	if isVideo {
		resp2, err := client.Get(ctx, baseUrl+"=dv")
		if err != nil {
			return mediaDownload{}, fmt.Errorf("video re-download failed: %w", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode == 200 {
			videoCt := resp2.Header.Get("Content-Type")
			videoData, err := io.ReadAll(resp2.Body)
			if err != nil {
				return mediaDownload{}, fmt.Errorf("failed to read video response body: %w", err)
			}
			if err := checkMediaPayload(videoCt, videoData); err != nil {
				return mediaDownload{}, err
			}
			ext := extensionFromContentType(videoCt)
			return mediaDownload{data: videoData, ext: ext, isVideo: true}, nil
		}
		// =dv failed, fall through and use the =d data as-is
	}

	// Some Google Photos shared-album video items may return an image poster on =d.
	// Probe =dv and classify the result as either a live-photo sidecar or a standalone video.
	var sidecarErr error
	if !hasMotionPhotoXMP(data) {
		sidecarData, sidecarExt, err := DownloadMotionVideoSidecar(ctx, client, baseUrl)
		if err == nil {
			if (isPhoto && isImageMagicBytes(data)) || isLikelyLivePhotoSidecar(sidecarData) {
				return mediaDownload{data: data, ext: imageExtension(ct, data), isLive: true, sidecar: sidecarData, sidecarExt: sidecarExt}, nil
			}
			return mediaDownload{data: sidecarData, ext: sidecarExt, isVideo: true}, nil
		}
		if !errors.Is(err, ErrNoSidecar) {
			sidecarErr = err
		}
	}

	// Fallback: determine if this is video by checking both Content-Type and magic bytes.
	// If =dv retry failed but Content-Type indicated video, trust that classification.
	isVideoFinal := strings.HasPrefix(strings.ToLower(ct), "video/") || isVideoBytes(data)
	ext := extensionFromContentType(ct)
	if !isVideoFinal {
		ext = imageExtension(ct, data)
	}
	return mediaDownload{data: data, ext: ext, isVideo: isVideoFinal, sidecarErr: sidecarErr}, nil
}

// checkMediaPayload rejects a 200 response that is not media: an empty body,
// or an HTML/JSON/XML page such as a consent, sign-in or rate-limit
// interstitial. Without this check the page is uploaded to Immich as a .jpg,
// recorded in the dedup state and the real photo is never fetched again.
func checkMediaPayload(contentType string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("download returned an empty body")
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch {
	case strings.HasPrefix(ct, "text/"), ct == "application/json", strings.HasSuffix(ct, "+json"),
		ct == "application/xml", ct == "application/xhtml+xml":
		return fmt.Errorf("download returned %s instead of media", ct)
	}
	if isImageMagicBytes(data) || isVideoMagicBytes(data) {
		return nil
	}
	trimmed := bytes.TrimLeft(data, " \t\r\n\xef\xbb\xbf")
	if len(trimmed) > 0 && (trimmed[0] == '<' || trimmed[0] == '{' || trimmed[0] == '[') {
		return fmt.Errorf("download returned a web page instead of media")
	}
	return nil
}

// isVideoBytes reports whether a =d payload is a video container. HEIC, HEIF
// and AVIF images share the ISO BMFF ftyp box with MP4 and MOV, so a payload
// that matches an image brand is an image even though isVideoMagicBytes
// accepts it. Fixes iPhone HEIC Live Photos being imported as the .mov only.
func isVideoBytes(data []byte) bool {
	return isVideoMagicBytes(data) && !isImageMagicBytes(data)
}

func isLikelyLivePhotoSidecar(data []byte) bool {
	markers := [][]byte{
		[]byte("com.apple.quicktime.still-image-time"),
		[]byte("com.apple.quicktime.content.identifier"),
		[]byte("com.apple.quicktime.live-photo"),
	}
	for _, marker := range markers {
		if bytes.Contains(data, marker) {
			return true
		}
	}
	return false
}

// DownloadMotionVideoSidecar fetches the motion sidecar stream (if present) for
// an image item. The error wraps ErrNoSidecar when there is none; any other
// error means it could not be fetched now.
func DownloadMotionVideoSidecar(ctx context.Context, client *Client, baseUrl string) ([]byte, string, error) {
	resp, err := client.Get(ctx, baseUrl+"=dv")
	if err != nil {
		return nil, "", fmt.Errorf("sidecar download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("sidecar download returned status %d: %w", resp.StatusCode, ErrNoSidecar)
	}

	ct := resp.Header.Get("Content-Type")

	var data []byte
	if !strings.HasPrefix(strings.ToLower(ct), "video/") {
		// If it's not explicitly marked as video, sniff a small chunk before downloading fully
		buf := make([]byte, 512)
		n, err := io.ReadAtLeast(resp.Body, buf, 12)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, "", fmt.Errorf("failed to read sidecar body: %w", err)
		}
		if resp.ContentLength > int64(n) && n < 12 {
			// Cut off: this says nothing about whether there is a video.
			return nil, "", fmt.Errorf("sidecar ended after %d of %d bytes", n, resp.ContentLength)
		}
		if n > 0 && !isVideoMagicBytes(buf[:n]) {
			return nil, "", fmt.Errorf("sidecar is not a video payload (type: %s): %w", ct, ErrNoSidecar)
		}

		rest, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read sidecar body: %w", err)
		}
		data = append(buf[:n], rest...)
	} else {
		var err error
		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read sidecar body: %w", err)
		}
	}

	isVideo := strings.HasPrefix(strings.ToLower(ct), "video/") || isVideoMagicBytes(data)
	if !isVideo || len(data) <= 1024 {
		return nil, "", fmt.Errorf("sidecar is not a valid video payload: %w", ErrNoSidecar)
	}

	ext := extensionFromContentType(ct)
	if ext == "" || ext == ".jpg" {
		ext = ".mp4"
	}

	return data, ext, nil
}
