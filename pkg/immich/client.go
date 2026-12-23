package immich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"warreth.dev/gphotos2immich/pkg/fsutil"
	"warreth.dev/gphotos2immich/pkg/stall"
	"warreth.dev/gphotos2immich/pkg/util"
)

const (
	apiMaxRetries    = 3
	apiRetryDelay    = 2 * time.Second
	uploadMaxRetries = 3
	// uploadResponseTimeout bounds the wait for an answer after a file was
	// sent completely. The transfer itself is bounded by transferIdle.
	uploadResponseTimeout = 5 * time.Minute
)

// transferIdle is how long an upload or download may move no data. It is a
// variable so tests can shorten it.
var transferIdle = stall.DefaultIdle

// uploadRetryDelay is the base delay between upload attempts. It is a
// variable so tests can shorten it.
var uploadRetryDelay = 3 * time.Second

// ErrAssetDownloadForbidden reports that the Immich API key lacks the
// asset.download permission. Immich v3 scopes API keys per action, so a key
// that works for imports can still refuse to hand back original files.
var ErrAssetDownloadForbidden = errors.New("the Immich API key used for the connection cannot download original photos; enable the asset.download permission on that key and try again")

type Album struct {
	AlbumName string       `json:"albumName"`
	Id        string       `json:"id"`
	Assets    []AlbumAsset `json:"assets"`
	// Truncated is set when the server stopped paginating before the end, so
	// Assets does not hold the whole album.
	Truncated bool `json:"-"`
}

// AlbumAsset is one asset inside an album listing.
type AlbumAsset struct {
	Id               string    `json:"id"`
	OriginalFileName string    `json:"originalFileName"`
	Type             string    `json:"type"`
	LivePhotoVideoID string    `json:"livePhotoVideoId"`
	FileCreatedAt    time.Time `json:"fileCreatedAt"`
	Checksum         string    `json:"checksum"`
	// OwnerID is the Immich user that owns the asset. It decides which Google
	// account an asset is uploaded with.
	OwnerID string `json:"ownerId"`
}

// User is one Immich user.
type User struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// HTTPError is returned when Immich responds with a non-2xx status code.
// Callers can use errors.As to distinguish client errors (e.g. an invalid API
// key) from transient connection failures.
type HTTPError struct {
	StatusCode int
	Status     string
	Body       string
}

// maxErrorBody bounds the response text in an error message. A proxy answers
// with whole HTML pages, and the message goes into the log and notifications.
const maxErrorBody = 500

func (e *HTTPError) Error() string {
	body := e.Body
	if len(body) > maxErrorBody {
		body = strings.ToValidUTF8(body[:maxErrorBody], "") + " ..."
	}
	return fmt.Sprintf("API error: %s - %s", e.Status, body)
}

// checkRedirect follows a redirect only when it is safe. net/http repeats a PUT
// or POST that is answered with 301, 302 or 303 as a GET without its body: the
// GET succeeds and the write counts as done although nothing was written. It
// also sends the x-api-key header along to any other host. A refused redirect
// ends as an HTTPError that names the address to use.
func checkRedirect(req *http.Request, via []*http.Request) error {
	first := via[0]
	if len(via) >= 10 || req.Method != first.Method || req.URL.Hostname() != first.URL.Hostname() ||
		(first.URL.Scheme == "https" && req.URL.Scheme != "https") {
		return http.ErrUseLastResponse
	}
	return nil
}

// redirectError describes a redirect that was not followed. Only the scheme and
// host of the target are shown; its query could hold a credential.
func redirectError(res *http.Response) *HTTPError {
	body := "Immich's address redirects elsewhere; use the final address as API URL"
	if target, err := res.Location(); err == nil {
		body = fmt.Sprintf("the request was redirected to %s://%s; use that address as API URL", target.Scheme, target.Host)
	}
	return &HTTPError{StatusCode: res.StatusCode, Status: res.Status, Body: body}
}

// isFinal reports whether an HTTP status will be the same on a retry.
func isFinal(status int) bool {
	return status >= 300 && status < 500 &&
		status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

// AssetIndex is an in-memory view of the assets uploaded by this tool. It is
// built from album details or from a metadata search and is used for dedup and
// for checking whether persistent state entries still exist in Immich.
type AssetIndex struct {
	Images       map[string]string // normalized Google item name -> image asset ID
	Videos       map[string]string // normalized Google item name -> video asset ID
	VideoFiles   map[string]string // full video filename -> video asset ID
	IDs          map[string]bool   // every asset ID in the index
	Types        map[string]string // asset ID -> IMAGE or VIDEO
	Descriptions map[string]string // asset ID -> current description (optional)
	Count        int
	// Truncated is set when the server stopped paginating before the end. A
	// hit is still valid, but an asset that is not in the index may exist.
	Truncated bool
}

// NewAssetIndex creates an empty asset index.
func NewAssetIndex() *AssetIndex {
	return &AssetIndex{
		Images:       make(map[string]string),
		Videos:       make(map[string]string),
		VideoFiles:   make(map[string]string),
		IDs:          make(map[string]bool),
		Types:        make(map[string]string),
		Descriptions: make(map[string]string),
	}
}

// NormalizeAssetName reduces an Immich filename to the stable Google item name
// used by this tool. It strips the extension and any compressor marker such as
// ".cmp" from "gp_<id>.cmp.jpg", yielding "gp_<id>".
func NormalizeAssetName(filename string) string {
	base := util.StripExtension(filename)
	if strings.HasPrefix(base, "gp_") {
		if dot := strings.Index(base, "."); dot > 0 {
			base = base[:dot]
		}
	}
	return base
}

// Add registers one asset in the index.
func (i *AssetIndex) Add(id, filename, assetType, deviceAssetID string) {
	if i == nil || id == "" {
		return
	}
	i.Count++
	i.IDs[id] = true
	if assetType == "" {
		if util.IsVideoFilename(filename) {
			assetType = "VIDEO"
		} else {
			assetType = "IMAGE"
		}
	}
	i.Types[id] = assetType
	if filename != "" {
		base := NormalizeAssetName(filename)
		if assetType == "VIDEO" {
			i.Videos[base] = id
			i.VideoFiles[filename] = id
		} else {
			i.Images[base] = id
		}
	}
	// Older Immich versions expose deviceAssetId; use it as a fallback for
	// images so old-format names such as "gp_<id>.jpg-12345" still match.
	if deviceAssetID != "" {
		daid := stripNumericSuffix(deviceAssetID)
		if !util.IsVideoFilename(daid) {
			base := NormalizeAssetName(daid)
			if _, exists := i.Images[base]; !exists {
				i.Images[base] = id
			}
		}
	}
}

// FindImage looks up an image by its normalized Google item name.
func (i *AssetIndex) FindImage(baseName string) (string, bool) {
	if i == nil {
		return "", false
	}
	id, ok := i.Images[baseName]
	return id, ok
}

// FindVideo looks up a video by its normalized Google item name or full filename.
func (i *AssetIndex) FindVideo(baseName, filename string) (string, bool) {
	if i == nil {
		return "", false
	}
	if filename != "" {
		if id, ok := i.VideoFiles[filename]; ok {
			return id, true
		}
	}
	id, ok := i.Videos[baseName]
	return id, ok
}

// FindReplacement looks up an existing asset of the same media type when the
// persistent state entry is stale.
func (i *AssetIndex) FindReplacement(baseName string, isVideo bool) (string, bool) {
	if isVideo {
		return i.FindVideo(baseName, "")
	}
	return i.FindImage(baseName)
}

// stripNumericSuffix removes an old-style "-<size>" suffix from a deviceAssetId.
func stripNumericSuffix(s string) string {
	if dash := strings.LastIndex(s, "-"); dash > 0 {
		suffix := s[dash+1:]
		allDigits := suffix != ""
		for _, c := range suffix {
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return s[:dash]
		}
	}
	return s
}

type Client struct {
	APIURL         string
	APIKey         string
	client         *http.Client
	uploadClient   *http.Client
	downloadClient *http.Client
}

// NewClient creates an Immich API client with connection pooling tuned to the given concurrency level
func NewClient(apiURL, apiKey string, maxConnsPerHost int) *Client {
	apiURL = strings.TrimSuffix(apiURL, "/")
	if maxConnsPerHost < 20 {
		maxConnsPerHost = 20
	}
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: maxConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	uploadTransport := transport.Clone()
	uploadTransport.ResponseHeaderTimeout = uploadResponseTimeout
	return &Client{
		APIURL: apiURL,
		APIKey: apiKey,
		client: &http.Client{
			Transport:     transport,
			Timeout:       120 * time.Second,
			CheckRedirect: checkRedirect,
		},
		// The API timeout covers sending the body, so a large video on a slow
		// link could never be uploaded: every attempt was cut off after two
		// minutes and started over. Uploads end when no data moves instead.
		uploadClient: &http.Client{Transport: uploadTransport, CheckRedirect: checkRedirect},
		// Original files can be large videos. API calls keep their timeout,
		// downloads rely on the caller's context instead.
		downloadClient: &http.Client{
			Transport:     transport,
			Timeout:       0,
			CheckRedirect: checkRedirect,
		},
	}
}

// doHTTP executes a single HTTP request and returns the response body, status code, and any error
func (c *Client) doHTTP(ctx context.Context, method, path string, body io.Reader, contentType string) ([]byte, int, error) {
	return c.doHTTPWith(c.client, ctx, method, path, body, contentType)
}

// doHTTPWith is doHTTP through a specific HTTP client.
func (c *Client) doHTTPWith(client *http.Client, ctx context.Context, method, path string, body io.Reader, contentType string) ([]byte, int, error) {
	url := fmt.Sprintf("%s/%s", c.APIURL, path)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, 0, err
	}

	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-api-key", c.APIKey)

	res, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	res.Body = stall.Body(res.Body, stall.NewWatchdog(cancel, transferIdle))
	defer res.Body.Close()

	respBody, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, res.StatusCode, err
	}

	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return respBody, res.StatusCode, redirectError(res)
	}
	if res.StatusCode >= 400 {
		return respBody, res.StatusCode, &HTTPError{
			StatusCode: res.StatusCode,
			Status:     res.Status,
			Body:       string(respBody),
		}
	}

	return respBody, res.StatusCode, nil
}

// request performs a JSON API call with automatic retry on transient errors
func (c *Client) request(ctx context.Context, method, path string, payload []byte, contentType string) ([]byte, error) {
	var lastErr error
	var lastBody []byte

	for attempt := 0; attempt <= apiMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(apiRetryDelay * time.Duration(attempt)):
			}
		}

		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}

		respBody, statusCode, err := c.doHTTP(ctx, method, path, body, contentType)
		if err == nil {
			return respBody, nil
		}

		lastErr = err
		lastBody = respBody

		// Redirects and client errors stay the same (except timeout and rate limit).
		if isFinal(statusCode) {
			return respBody, err
		}
	}

	if lastErr != nil {
		return lastBody, fmt.Errorf("request %s %s failed after %d retries: %w", method, path, apiMaxRetries, lastErr)
	}
	return lastBody, nil
}

func (c *Client) GetAlbums(ctx context.Context) ([]Album, error) {
	body, err := c.request(ctx, "GET", "albums", nil, "")
	if err != nil {
		return nil, err
	}
	var albums []Album
	if err := json.Unmarshal(body, &albums); err != nil {
		return nil, fmt.Errorf("parse album list: %w", err)
	}
	// "null" is not an empty library. Treating it as one creates every album
	// a second time.
	if albums == nil {
		return nil, errors.New("Immich returned no album list")
	}
	return albums, nil
}

// ListAlbums returns every album owned by the API key's user.
func (c *Client) ListAlbums(ctx context.Context) ([]Album, error) {
	body, err := c.request(ctx, "GET", "albums", nil, "")
	if err != nil {
		return nil, err
	}
	var albums []Album
	if err := json.Unmarshal(body, &albums); err != nil {
		return nil, err
	}
	return albums, nil
}

// GetAlbum fetches a single album with its full asset list. Immich v3 removed
// the assets field from album responses, so an empty response falls back to
// POST /search/metadata with an albumIds filter.
func (c *Client) GetAlbum(ctx context.Context, albumId string) (*Album, error) {
	body, err := c.request(ctx, "GET", fmt.Sprintf("albums/%s", albumId), nil, "")
	if err != nil {
		return nil, err
	}
	var album Album
	if err := json.Unmarshal(body, &album); err != nil {
		return nil, err
	}
	if len(album.Assets) == 0 {
		assets, truncated, err := c.listAlbumAssets(ctx, albumId)
		if err != nil {
			return nil, fmt.Errorf("read album assets: %w", err)
		}
		album.Assets = assets
		album.Truncated = truncated
	}
	return &album, nil
}

// ListAlbumAssets returns the assets in an album through the metadata search
// endpoint. Immich v3 removed the assets field from AlbumResponseDto.
func (c *Client) ListAlbumAssets(ctx context.Context, albumId string) ([]AlbumAsset, error) {
	assets, _, err := c.listAlbumAssets(ctx, albumId)
	return assets, err
}

// listAlbumAssets also reports whether the server stopped paginating early, so
// the list may be incomplete.
func (c *Client) listAlbumAssets(ctx context.Context, albumId string) ([]AlbumAsset, bool, error) {
	albumId = strings.TrimSpace(albumId)
	if albumId == "" {
		return nil, false, nil
	}
	seen := make(map[string]bool)
	var assets []AlbumAsset
	cursor := ""
	page := 1
	for iterations := 0; iterations < 10000; iterations++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		payload := map[string]interface{}{
			"albumIds": []string{albumId},
			"size":     1000,
			"withExif": true,
		}
		if cursor != "" {
			payload["cursor"] = cursor
		} else if page > 1 {
			payload["page"] = page
		}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, false, fmt.Errorf("failed to marshal album search payload: %w", err)
		}
		body, err := c.request(ctx, "POST", "search/metadata", jsonPayload, "")
		if err != nil {
			return nil, false, err
		}
		var resp assetSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, fmt.Errorf("failed to parse album search response: %w", err)
		}
		added := 0
		for _, item := range resp.Assets.Items {
			if item.Id == "" || seen[item.Id] {
				continue
			}
			seen[item.Id] = true
			assets = append(assets, AlbumAsset{
				Id:               item.Id,
				OriginalFileName: item.OriginalFileName,
				Type:             item.Type,
				LivePhotoVideoID: item.LivePhotoVideoID,
				FileCreatedAt:    item.FileCreatedAt.Time,
				Checksum:         item.Checksum,
				OwnerID:          item.OwnerID,
			})
			added++
		}
		nextCursor := ""
		if resp.Assets.NextCursor != nil {
			nextCursor = strings.TrimSpace(*resp.Assets.NextCursor)
		}
		if nextCursor == "" && (resp.Assets.NextPage == nil || resp.Assets.NextPage == "") {
			return assets, false, nil
		}
		// Some v3 releases ignore pagination parameters and return the same
		// page forever. Stop when a page adds nothing new.
		if added == 0 {
			return assets, len(resp.Assets.Items) > 0, nil
		}
		if nextCursor != "" {
			if nextCursor == cursor {
				return assets, true, nil
			}
			cursor = nextCursor
			continue
		}
		next := page + 1
		if raw := fmt.Sprint(resp.Assets.NextPage); raw != "" && raw != "<nil>" {
			if n, err := strconv.Atoi(raw); err == nil && n > page {
				next = n
			}
		}
		page = next
	}
	return assets, true, nil
}

// CreateAlbum creates an album. Creating is not idempotent, so unlike other
// calls it is sent once and never retried blindly: when the outcome is unknown
// (timeout, dropped connection, 5xx), the album list is read back and an album
// with that exact name created by the failed attempt is returned instead of
// creating a second one.
func (c *Client) CreateAlbum(ctx context.Context, name string) (*Album, error) {
	payload := map[string]string{"albumName": name}
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal create album payload: %w", err)
	}
	before := time.Now()
	body, status, err := c.doHTTP(ctx, "POST", "albums", bytes.NewReader(jsonPayload), "")
	if err != nil {
		if status >= 300 && status < 500 {
			// The server rejected the request, so nothing was created.
			return nil, err
		}
		if album, ok := c.findCreatedAlbum(ctx, name, before); ok {
			return album, nil
		}
		return nil, err
	}
	var album Album
	if err := json.Unmarshal(body, &album); err != nil {
		return nil, fmt.Errorf("parse created album: %w", err)
	}
	if album.Id == "" {
		return nil, fmt.Errorf("created album has no ID (response: %s)", string(body))
	}
	return &album, nil
}

// findCreatedAlbum looks for an album named name that a create request whose
// response was lost may have made. It matches the exact name and, when the
// server reports it, a creation time no earlier than the request.
func (c *Client) findCreatedAlbum(ctx context.Context, name string, since time.Time) (*Album, bool) {
	body, err := c.request(ctx, "GET", "albums", nil, "")
	if err != nil {
		return nil, false
	}
	var albums []struct {
		Album
		CreatedAt time.Time `json:"createdAt"`
	}
	if err := json.Unmarshal(body, &albums); err != nil {
		return nil, false
	}
	for _, candidate := range albums {
		if candidate.AlbumName != name || candidate.Id == "" {
			continue
		}
		if !candidate.CreatedAt.IsZero() && candidate.CreatedAt.Before(since.Add(-time.Minute)) {
			continue
		}
		album := candidate.Album
		return &album, true
	}
	return nil, false
}

// AlbumAddError lists the assets Immich refused to add to an album. The
// request itself succeeded, so every other asset of the call is in the album.
type AlbumAddError struct {
	Failed map[string]string // asset ID -> Immich's reason
}

func (e *AlbumAddError) Error() string {
	reasons := make(map[string]int)
	for _, reason := range e.Failed {
		reasons[reason]++
	}
	parts := make([]string, 0, len(reasons))
	for reason, n := range reasons {
		parts = append(parts, fmt.Sprintf("%s: %d", reason, n))
	}
	sort.Strings(parts)
	return fmt.Sprintf("Immich did not add %d asset(s) to the album (%s)", len(e.Failed), strings.Join(parts, ", "))
}

// albumAddFailures reads the per-asset results of an album add. Immich answers
// 200 even when it refused every asset. An asset that is already in the album
// is a success; a body in another format reports nothing.
func albumAddFailures(body []byte, failed map[string]string) {
	var results []struct {
		ID      string `json:"id"`
		Success *bool  `json:"success"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(body, &results) != nil {
		return
	}
	for _, r := range results {
		if r.Success == nil || *r.Success || r.Error == "duplicate" {
			continue
		}
		reason := r.Error
		if reason == "" {
			reason = "unknown"
		}
		failed[r.ID] = reason
	}
}

// AddAssetsToAlbum adds assets to an album. Adding is idempotent. Assets that
// Immich refuses individually are returned as an *AlbumAddError.
func (c *Client) AddAssetsToAlbum(ctx context.Context, albumId string, assetIds []string) error {
	const batchSize = 100
	failed := make(map[string]string)
	for i := 0; i < len(assetIds); i += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}

		end := i + batchSize
		if end > len(assetIds) {
			end = len(assetIds)
		}

		chunk := assetIds[i:end]
		payload := map[string]interface{}{"ids": chunk}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("failed to marshal add assets payload: %w", err)
		}
		body, err := c.request(ctx, "PUT", fmt.Sprintf("albums/%s/assets", albumId), jsonPayload, "")
		if err != nil {
			return err
		}
		albumAddFailures(body, failed)
	}
	if len(failed) > 0 {
		return &AlbumAddError{Failed: failed}
	}
	return nil
}

// UploadAsset uploads a file to Immich with automatic retry on transient errors
func (c *Client) UploadAsset(ctx context.Context, data []byte, filename string, createdAt time.Time, description string) (string, bool, error) {
	return c.uploadAssetWithOptions(ctx, data, filename, createdAt, description, "", "")
}

// UploadAssetWithLive uploads an asset and optionally links it to a live photo video, with retry
func (c *Client) UploadAssetWithLive(ctx context.Context, data []byte, filename string, createdAt time.Time, description string, livePhotoVideoId string) (string, bool, error) {
	return c.uploadAssetWithOptions(ctx, data, filename, createdAt, description, livePhotoVideoId, "")
}

// UploadAssetWithVisibility uploads an asset with optional custom visibility (e.g. "hidden").
func (c *Client) UploadAssetWithVisibility(ctx context.Context, data []byte, filename string, createdAt time.Time, description string, visibility string) (string, bool, error) {
	return c.uploadAssetWithOptions(ctx, data, filename, createdAt, description, "", visibility)
}

func (c *Client) uploadAssetWithOptions(ctx context.Context, data []byte, filename string, createdAt time.Time, description string, livePhotoVideoId string, visibility string) (string, bool, error) {
	return c.uploadWithRetry(ctx, func() (io.Reader, error) {
		return bytes.NewReader(data), nil
	}, filename, createdAt, description, livePhotoVideoId, visibility)
}

// UploadAssetFromFile uploads a file without reading it into memory. The file
// is reopened for each retry so a transient failure does not send an empty body.
func (c *Client) UploadAssetFromFile(ctx context.Context, path, filename string, createdAt time.Time, description string) (string, bool, error) {
	if filename == "" {
		filename = filepath.Base(path)
	}
	return c.uploadWithRetry(ctx, func() (io.Reader, error) {
		return os.Open(path)
	}, filename, createdAt, description, "", "")
}

func (c *Client) uploadWithRetry(ctx context.Context, open func() (io.Reader, error), filename string, createdAt time.Time, description string, livePhotoVideoId string, visibility string) (string, bool, error) {
	var lastErr error
	// uncertain is set once an attempt may have reached Immich without us
	// seeing the answer. A "duplicate" on a later attempt is then most likely
	// the asset that attempt created, not a pre-existing one.
	uncertain := false
	for attempt := 0; attempt <= uploadMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", false, ctx.Err()
			case <-time.After(uploadRetryDelay * time.Duration(attempt)):
			}
		}
		source, err := open()
		if err != nil {
			return "", false, err
		}
		id, isDup, uploadErr := c.doUpload(ctx, source, filename, createdAt, description, livePhotoVideoId, visibility)
		if closer, ok := source.(io.Closer); ok {
			_ = closer.Close()
		}
		if uploadErr == nil {
			if isDup && uncertain {
				isDup = false
			}
			return id, isDup, nil
		}
		lastErr = uploadErr
		var httpErr *HTTPError
		if !errors.As(uploadErr, &httpErr) || httpErr.StatusCode >= 500 {
			uncertain = true
		}
		// A rejected file (bad key, too large, unsupported type) is rejected
		// again, so sending it three more times only wastes the transfer.
		if IsRejected(uploadErr) {
			return "", false, fmt.Errorf("upload of %s was rejected: %w", filename, uploadErr)
		}
	}
	return "", false, fmt.Errorf("upload of %s failed after %d retries: %w", filename, uploadMaxRetries, lastErr)
}

// IsRejected reports whether Immich refused a request for a reason that a
// retry cannot change: a redirect, or a 4xx other than a timeout or rate limit.
func IsRejected(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && isFinal(httpErr.StatusCode)
}

// doUpload performs a single multipart upload attempt. The caller owns source.
func (c *Client) doUpload(ctx context.Context, source io.Reader, filename string, createdAt time.Time, description string, livePhotoVideoId string, visibility string) (string, bool, error) {
	pr, pw := io.Pipe()
	multipartWriter := multipart.NewWriter(pw)

	go func() {
		defer pw.Close()
		defer multipartWriter.Close()

		_ = multipartWriter.WriteField("deviceAssetId", filename)
		_ = multipartWriter.WriteField("deviceId", "gphotos2immich-go")

		creationTime := time.Now()
		if !createdAt.IsZero() {
			creationTime = createdAt
		}

		_ = multipartWriter.WriteField("fileCreatedAt", creationTime.Format(time.RFC3339))
		_ = multipartWriter.WriteField("fileModifiedAt", creationTime.Format(time.RFC3339))
		_ = multipartWriter.WriteField("isFavorite", "false")
		if description != "" {
			_ = multipartWriter.WriteField("description", description)
		}
		if livePhotoVideoId != "" {
			_ = multipartWriter.WriteField("livePhotoVideoId", livePhotoVideoId)
		}
		if visibility != "" {
			_ = multipartWriter.WriteField("visibility", visibility)
		}

		part, err := multipartWriter.CreateFormFile("assetData", filename)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, source); err != nil {
			pw.CloseWithError(err)
			return
		}
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := stall.NewWatchdog(cancel, transferIdle)
	defer watchdog.Pause()
	// The transport closes the pipe when it is done with it, which also ends
	// the writer goroutine after a failed request.
	requestBody := struct {
		io.Reader
		io.Closer
	}{stall.Source(pr, watchdog), pr}
	resp, _, err := c.doHTTPWith(c.uploadClient, ctx, "POST", "assets", requestBody, multipartWriter.FormDataContentType())
	if err != nil {
		return "", false, watchdog.Err(err)
	}

	var res map[string]interface{}
	json.Unmarshal(resp, &res)

	isDup := false
	if d, ok := res["duplicate"].(bool); ok && d {
		isDup = true
	}
	// Newer Immich versions use "status": "duplicate" instead of "duplicate": true
	if s, ok := res["status"].(string); ok && s == "duplicate" {
		isDup = true
	}

	if id, ok := res["id"].(string); ok && id != "" {
		return id, isDup, nil
	}

	if msg, ok := res["message"].(string); ok {
		return "", false, fmt.Errorf("upload failed: %s", msg)
	}

	return "", false, fmt.Errorf("upload returned no ID (response: %s)", string(resp))
}

func (c *Client) GetUser(ctx context.Context) (string, string, error) {
	body, err := c.request(ctx, "GET", "users/me", nil, "")
	if err != nil {
		return "", "", err
	}
	var user struct {
		Id   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return "", "", fmt.Errorf("parse Immich user: %w", err)
	}
	if user.Id == "" {
		return "", "", errors.New("the server answered but returned no Immich user; check the API URL")
	}
	return user.Id, user.Name, nil
}

// GetUserOnce performs a single users/me request without the API retry loop.
// The web UI connection test uses it so a wrong host fails fast.
func (c *Client) GetUserOnce(ctx context.Context) (string, string, error) {
	body, _, err := c.doHTTP(ctx, "GET", "users/me", nil, "")
	if err != nil {
		return "", "", err
	}
	var user struct {
		Id   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return "", "", err
	}
	return user.Id, user.Name, nil
}

// ErrAPIKeyInfoUnsupported is returned by MyAPIKeyPermissions when the Immich
// server has no endpoint that describes the calling API key (older versions).
var ErrAPIKeyInfoUnsupported = errors.New("immich server does not report API key permissions")

// MyAPIKeyPermissions returns the permissions of the API key used by this
// client, as reported by GET /api-keys/me. A key with every permission reports
// "all". It returns ErrAPIKeyInfoUnsupported when the server has no such
// endpoint. It makes a single request without the retry loop.
func (c *Client) MyAPIKeyPermissions(ctx context.Context) ([]string, error) {
	body, status, err := c.doHTTP(ctx, http.MethodGet, "api-keys/me", nil, "")
	if err != nil {
		// Without the endpoint, "me" is either an unknown route (404) or is
		// rejected as an invalid key id by GET /api-keys/{id} (400).
		if status == http.StatusNotFound || status == http.StatusBadRequest {
			return nil, ErrAPIKeyInfoUnsupported
		}
		return nil, err
	}
	var key struct {
		Permissions []string `json:"permissions"`
	}
	if err := json.Unmarshal(body, &key); err != nil {
		return nil, fmt.Errorf("decode api key: %w", err)
	}
	return key.Permissions, nil
}

// ListUsers returns every user on the Immich server.
func (c *Client) ListUsers(ctx context.Context) ([]User, error) {
	body, err := c.request(ctx, "GET", "users", nil, "")
	if err != nil {
		return nil, err
	}
	var users []User
	if err := json.Unmarshal(body, &users); err != nil {
		return nil, err
	}
	return users, nil
}

// LinkLivePhotoToAsset associates an existing image asset with a motion video asset.
func (c *Client) LinkLivePhotoToAsset(ctx context.Context, assetId string, livePhotoVideoId string) error {
	if assetId == "" || livePhotoVideoId == "" {
		return fmt.Errorf("assetId and livePhotoVideoId are required")
	}

	payload := map[string]string{"livePhotoVideoId": livePhotoVideoId}
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal live photo link payload: %w", err)
	}

	_, err = c.request(ctx, "PUT", fmt.Sprintf("assets/%s", assetId), jsonPayload, "")
	if err != nil {
		return fmt.Errorf("failed to link live photo video to asset %s: %w", assetId, err)
	}

	return nil
}

type assetSearchItem struct {
	Id               string      `json:"id"`
	OriginalFileName string      `json:"originalFileName"`
	DeviceAssetId    string      `json:"deviceAssetId"`
	Type             string      `json:"type"`
	LivePhotoVideoID string      `json:"livePhotoVideoId"`
	FileCreatedAt    lenientTime `json:"fileCreatedAt"`
	Checksum         string      `json:"checksum"`
	OwnerID          string      `json:"ownerId"`
	ExifInfo         struct {
		Description string `json:"description"`
	} `json:"exifInfo"`
}

type assetSearchResponse struct {
	Assets struct {
		Items      []assetSearchItem `json:"items"`
		NextPage   interface{}       `json:"nextPage"`
		NextCursor *string           `json:"nextCursor"`
	} `json:"assets"`
}

// SearchAssets fetches the assets uploaded by this tool. Immich v3 removed
// deviceId from the search API, so it first tries the filename filter
// ("gp_...") and falls back to the legacy deviceId search for older servers.
func (c *Client) SearchAssets(ctx context.Context, deviceId string) (*AssetIndex, error) {
	index, filtered, err := c.searchAssetsFiltered(ctx)
	if err == nil && filtered {
		return index, nil
	}

	legacy, legacyErr := c.searchAssetsLegacy(ctx, deviceId)
	if legacyErr == nil {
		return legacy, nil
	}
	if err != nil {
		return nil, fmt.Errorf("filtered search failed (%v); legacy search failed: %w", err, legacyErr)
	}
	return nil, legacyErr
}

// searchAssetsFiltered uses the Immich v3.2+ metadata filter. The bool result
// reports whether the server honoured the filter; older servers ignore it and
// return the whole library, in which case the caller must use the legacy path.
func (c *Client) searchAssetsFiltered(ctx context.Context) (*AssetIndex, bool, error) {
	index := NewAssetIndex()
	cursor := ""

	for page := 0; page < 10000; page++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		payload := map[string]interface{}{
			"filter": map[string]interface{}{
				"originalFileName": map[string]interface{}{"startsWith": "gp_"},
			},
			"size":     1000,
			"withExif": true,
		}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, false, fmt.Errorf("failed to marshal search payload: %w", err)
		}

		body, err := c.request(ctx, "POST", "search/metadata", jsonPayload, "")
		if err != nil {
			return nil, false, err
		}

		var resp assetSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, fmt.Errorf("failed to parse search response: %w", err)
		}

		if page == 0 {
			for _, asset := range resp.Assets.Items {
				if asset.OriginalFileName != "" && !strings.HasPrefix(asset.OriginalFileName, "gp_") {
					// The filter was ignored; this is an older Immich server.
					return nil, false, nil
				}
			}
		}

		added := addSearchPage(index, resp.Assets.Items)

		if resp.Assets.NextCursor != nil && *resp.Assets.NextCursor != "" {
			// A repeated cursor or a page with nothing new means the server
			// is looping; stop instead of fetching the same page 10,000 times.
			// The index is then incomplete, which callers must know: an asset
			// that is missing from it was not necessarily deleted.
			if *resp.Assets.NextCursor == cursor || added == 0 {
				index.Truncated = true
				break
			}
			cursor = *resp.Assets.NextCursor
			continue
		}
		// A server that returns nextPage instead of nextCursor does not support
		// cursor pagination; let the legacy path handle it.
		if resp.Assets.NextPage != nil {
			return nil, false, nil
		}
		break
	}

	return index, true, nil
}

// addSearchPage adds one search page to index and returns how many assets were
// new. Assets already in the index are not counted twice.
func addSearchPage(index *AssetIndex, items []assetSearchItem) int {
	added := 0
	for _, asset := range items {
		if asset.Id == "" || index.IDs[asset.Id] {
			continue
		}
		index.Add(asset.Id, asset.OriginalFileName, asset.Type, asset.DeviceAssetId)
		index.Descriptions[asset.Id] = asset.ExifInfo.Description
		added++
	}
	return added
}

// searchAssetsLegacy uses the pre-v3 deviceId filter with page pagination.
func (c *Client) searchAssetsLegacy(ctx context.Context, deviceId string) (*AssetIndex, error) {
	index := NewAssetIndex()
	page := 1
	const pageSize = 1000

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		payload := map[string]interface{}{
			"deviceId": deviceId,
			"page":     page,
			"size":     pageSize,
			"withExif": true,
		}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal search payload: %w", err)
		}

		body, err := c.request(ctx, "POST", "search/metadata", jsonPayload, "")
		if err != nil {
			return nil, fmt.Errorf("search metadata failed on page %d: %w", page, err)
		}

		var resp assetSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("failed to parse search response: %w", err)
		}

		if page == 1 && len(resp.Assets.Items) == 0 {
			var raw map[string]interface{}
			if json.Unmarshal(body, &raw) == nil {
				if _, hasAssets := raw["assets"]; !hasAssets && len(raw) > 0 {
					return nil, fmt.Errorf("unexpected search response format (missing 'assets' key)")
				}
			}
		}

		added := addSearchPage(index, resp.Assets.Items)
		// Servers that ignore the page parameter return the same full page
		// forever. Without this guard the loop never ends and the index grows
		// until the container runs out of memory.
		if added == 0 {
			index.Truncated = page > 1 && len(resp.Assets.Items) > 0
			break
		}

		nextPageEmpty := resp.Assets.NextPage == nil
		if np, ok := resp.Assets.NextPage.(string); ok && np == "" {
			nextPageEmpty = true
		}
		if nextPageEmpty || len(resp.Assets.Items) < pageSize {
			break
		}
		page++
	}

	return index, nil
}

// Asset is the subset of an Immich asset needed for description updates.
type Asset struct {
	Id               string    `json:"id"`
	OriginalFileName string    `json:"originalFileName"`
	Type             string    `json:"type"`
	HasMetadata      bool      `json:"hasMetadata"`
	LivePhotoVideoID string    `json:"livePhotoVideoId"`
	FileCreatedAt    time.Time `json:"fileCreatedAt"`
	Checksum         string    `json:"checksum"`
	OwnerID          string    `json:"ownerId"`
	ExifInfo         struct {
		Description string `json:"description"`
	} `json:"exifInfo"`
}

// lenientTime reads an Immich timestamp without failing the document around
// it. Immich serializes the date of a file with broken EXIF data in forms Go
// rejects (year 0, or a six-digit year), and one such asset would otherwise
// make the listing of the whole library or album unreadable. An unusable date
// is the zero time.
type lenientTime struct{ time.Time }

func (t *lenientTime) UnmarshalJSON(data []byte) error {
	var value string
	if json.Unmarshal(data, &value) != nil {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		t.Time = parsed
	}
	return nil
}

// UnmarshalJSON decodes an album asset with a lenientTime date.
func (a *AlbumAsset) UnmarshalJSON(data []byte) error {
	type plain AlbumAsset
	aux := struct {
		*plain
		FileCreatedAt lenientTime `json:"fileCreatedAt"`
	}{plain: (*plain)(a)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	a.FileCreatedAt = aux.FileCreatedAt.Time
	return nil
}

// UnmarshalJSON decodes an asset with a lenientTime date.
func (a *Asset) UnmarshalJSON(data []byte) error {
	type plain Asset
	aux := struct {
		*plain
		FileCreatedAt lenientTime `json:"fileCreatedAt"`
	}{plain: (*plain)(a)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	a.FileCreatedAt = aux.FileCreatedAt.Time
	return nil
}

// GetAsset fetches a single asset.
func (c *Client) GetAsset(ctx context.Context, assetID string) (*Asset, error) {
	body, err := c.request(ctx, "GET", fmt.Sprintf("assets/%s", assetID), nil, "")
	if err != nil {
		return nil, err
	}
	var asset Asset
	if err := json.Unmarshal(body, &asset); err != nil {
		return nil, err
	}
	return &asset, nil
}

// DownloadAssetToFile streams an asset's original bytes to path. It uses a
// separate client without an overall timeout so large videos can finish.
func (c *Client) DownloadAssetToFile(ctx context.Context, assetID, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := stall.NewWatchdog(cancel, transferIdle)
	defer watchdog.Pause()
	url := fmt.Sprintf("%s/assets/%s/original", c.APIURL, assetID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create download request: %w", err)
	}
	req.Header.Set("x-api-key", c.APIKey)

	resp, err := c.downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("download asset %s: %w", assetID, watchdog.Err(err))
	}
	resp.Body = stall.Body(resp.Body, watchdog)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		detail := strings.TrimSpace(string(body))
		if resp.StatusCode == http.StatusForbidden && strings.Contains(detail, "asset.download") {
			return ErrAssetDownloadForbidden
		}
		return fmt.Errorf("download asset %s: %w", assetID, &HTTPError{StatusCode: resp.StatusCode, Status: resp.Status, Body: detail})
	}

	// Written through a .part file, so a cut-off transfer or a killed
	// process never leaves a truncated file that gotohp would upload.
	if _, err := fsutil.CopyToFile(path, resp.Body, 0644); err != nil {
		return fmt.Errorf("write asset %s: %w", assetID, err)
	}
	return nil
}

// UpdateAssetDescription replaces an asset's description. Immich v3 no longer
// accepts description on upload, so this is called after metadata extraction.
func (c *Client) UpdateAssetDescription(ctx context.Context, assetID, description string) error {
	payload, err := json.Marshal(map[string]string{"description": description})
	if err != nil {
		return fmt.Errorf("failed to marshal description payload: %w", err)
	}
	_, err = c.request(ctx, "PUT", fmt.Sprintf("assets/%s", assetID), payload, "")
	if err != nil {
		return fmt.Errorf("failed to update description for asset %s: %w", assetID, err)
	}
	return nil
}
