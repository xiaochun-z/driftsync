package graph

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxErrorBodyBytes = 64 * 1024

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	return string(b)
}

type Client struct {
	HTTP *http.Client
	// UploadHTTP must not inject Graph authorization into preauthenticated URLs.
	UploadHTTP *http.Client
	Base       string
}

func NewClient(httpClient *http.Client) *Client {
	c := &Client{HTTP: httpClient, Base: "https://graph.microsoft.com/v1.0"}
	c.UploadHTTP = c.newPreauthClient()
	return c
}

func (c *Client) newPreauthClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if err := c.validatePreauthURL(req.URL.String()); err != nil {
				return fmt.Errorf("refusing redirect to untrusted preauthenticated URL: %w", err)
			}
			return nil
		},
	}
}

// validateSameOriginURL ensures pagination/delta links stay on the same scheme and host as Base.
func (c *Client) validateSameOriginURL(rawURL string) error {
	baseURL, err := url.Parse(c.Base)
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return fmt.Errorf("invalid graph base URL %q", c.Base)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid graph URL %q", rawURL)
	}
	if !strings.EqualFold(u.Scheme, baseURL.Scheme) || !strings.EqualFold(u.Host, baseURL.Host) {
		return fmt.Errorf("untrusted graph URL origin %s://%s (expected %s://%s)", u.Scheme, u.Host, baseURL.Scheme, baseURL.Host)
	}
	return nil
}

// validatePreauthURL ensures preauthenticated download/upload URLs use HTTPS
// and do not target loopback/private/link-local addresses in production
// (allowing loopback HTTP/HTTPS only when Base itself is a local HTTP test server).
func (c *Client) validatePreauthURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid preauthenticated URL %q", rawURL)
	}
	baseURL, baseErr := url.Parse(c.Base)
	isLocalTestBase := baseErr == nil && strings.EqualFold(baseURL.Scheme, "http")
	h := u.Hostname()

	if strings.EqualFold(u.Scheme, "https") {
		if !isLocalTestBase {
			if strings.EqualFold(h, "localhost") {
				return fmt.Errorf("refusing loopback preauthenticated URL: %s://%s", u.Scheme, u.Host)
			}
			if ip := net.ParseIP(h); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
				return fmt.Errorf("refusing non-public IP preauthenticated URL: %s://%s", u.Scheme, u.Host)
			}
		}
		return nil
	}
	if isLocalTestBase && strings.EqualFold(u.Scheme, "http") {
		if strings.EqualFold(u.Host, baseURL.Host) || h == "127.0.0.1" || h == "localhost" || h == "::1" {
			return nil
		}
	}
	return fmt.Errorf("refusing non-HTTPS preauthenticated URL: %s://%s", u.Scheme, u.Host)
}

type DriveItemHashes struct {
	Sha256Hash string `json:"sha256Hash"`
}

type DriveItemFile struct {
	MimeType string           `json:"mimeType"`
	Hashes   *DriveItemHashes `json:"hashes"`
}

type DriveItemFolder struct {
	ChildCount int `json:"childCount"`
}

type DriveItemParentReference struct {
	Path string `json:"path"`
	ID   string `json:"id"`
}

type DriveItem struct {
	ID                   string                    `json:"id"`
	Name                 string                    `json:"name"`
	Size                 int64                     `json:"size"`
	ETag                 string                    `json:"eTag"`
	CTag                 string                    `json:"cTag"`
	LastModifiedDateTime string                    `json:"lastModifiedDateTime"`
	File                 *DriveItemFile            `json:"file,omitempty"`
	Folder               *DriveItemFolder          `json:"folder,omitempty"`
	ParentReference      *DriveItemParentReference `json:"parentReference,omitempty"`
	Deleted              map[string]any            `json:"deleted,omitempty"`
	Root                 map[string]any            `json:"root,omitempty"`
}

func (c *Client) GetItemByID(ctx context.Context, id string) (*DriveItem, error) {
	u := c.Base + "/me/drive/items/" + url.PathEscape(id)
	resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	}, 3)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get item %s http %d", id, resp.StatusCode)
	}
	var item DriveItem
	if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
		return nil, err
	}
	if item.ID != id {
		return nil, fmt.Errorf("item ID mismatch: requested %s, received %s", id, item.ID)
	}
	return &item, nil
}

type DeltaResponse struct {
	Value     []DriveItem `json:"value"`
	DeltaLink string      `json:"@odata.deltaLink"`
	NextLink  string      `json:"@odata.nextLink"`
}

// DeltaGoneError is returned when the OneDrive delta link has expired (HTTP 410 Gone).
// The caller must discard the stored delta link and restart from a full sync.
type DeltaGoneError struct{}

func (e *DeltaGoneError) Error() string {
	return "OneDrive delta link expired (410 Gone); resetting to full sync"
}

func (c *Client) RootDelta(ctx context.Context, deltaLink string) (*DeltaResponse, error) {
	var u string
	if deltaLink != "" {
		if err := c.validateSameOriginURL(deltaLink); err != nil {
			return nil, err
		}
		u = deltaLink
	} else {
		u = c.Base + "/me/drive/root/delta"
	}
	resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return nil, fmt.Errorf("build delta request: %w", err)
		}
		return req, nil
	}, 3)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// 410 Gone: delta link has expired; caller must do a full sync
	if resp.StatusCode == 410 {
		return nil, &DeltaGoneError{}
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("delta http %d: %s", resp.StatusCode, readErrorBody(resp.Body))
	}
	var d DeltaResponse
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, err
	}
	return &d, nil
}

func escapePathSegments(rel string) string {
	if rel == "" || rel == "/" {
		return "/"
	}
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = url.PathEscape(p)
	}
	out := strings.Join(parts, "/")
	if !strings.HasPrefix(out, "/") {
		out = "/" + out
	}
	return out
}

func (c *Client) GetItemByPath(ctx context.Context, relPath string) (*DriveItem, error) {
	safe := escapePathSegments(relPath)
	u := fmt.Sprintf("%s/me/drive/root:%s", c.Base, safe)
	resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return nil, fmt.Errorf("build get-item request: %w", err)
		}
		return req, nil
	}, 3)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("get item by path http %d: %s", resp.StatusCode, readErrorBody(resp.Body))
	}
	var it DriveItem
	if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
		return nil, err
	}
	return &it, nil
}

func (c *Client) ListChildren(ctx context.Context, relPath string) ([]DriveItem, error) {
	var u string
	if relPath == "" || relPath == "/" {
		u = fmt.Sprintf("%s/me/drive/root/children", c.Base)
	} else {
		safe := escapePathSegments(relPath)
		u = fmt.Sprintf("%s/me/drive/root:%s:/children", c.Base, safe)
	}

	var allItems []DriveItem

	// Follow pagination
	for u != "" {
		pageURL := u
		resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, "GET", pageURL, nil)
			if err != nil {
				return nil, fmt.Errorf("build list-children request: %w", err)
			}
			return req, nil
		}, 3)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != 200 {
			b := readErrorBody(resp.Body)
			resp.Body.Close()
			return nil, fmt.Errorf("list children http %d: %s", resp.StatusCode, b)
		}

		var page struct {
			Value    []DriveItem `json:"value"`
			NextLink string      `json:"@odata.nextLink"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			resp.Body.Close()
			return nil, err
		}
		resp.Body.Close()

		allItems = append(allItems, page.Value...)
		if page.NextLink != "" {
			if err := c.validateSameOriginURL(page.NextLink); err != nil {
				return nil, err
			}
		}
		u = page.NextLink
	}

	return allItems, nil
}

func (c *Client) DeleteByPath(ctx context.Context, relPath string) error {
	safe := escapePathSegments(relPath)
	u := fmt.Sprintf("%s/me/drive/root:%s:", c.Base, safe)
	return c.deleteURL(ctx, u, "")
}

// DeleteByID deletes a drive item by its Graph ID. When ifMatch is non-empty,
// the If-Match header is sent so the server rejects the delete with HTTP 412
// if the cloud item has been modified since the caller last synced it.
func (c *Client) DeleteByID(ctx context.Context, itemID, ifMatch string) error {
	u := fmt.Sprintf("%s/me/drive/items/%s", c.Base, url.PathEscape(itemID))
	return c.deleteURL(ctx, u, ifMatch)
}

func (c *Client) deleteURL(ctx context.Context, u, ifMatch string) error {
	resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "DELETE", u, nil)
		if err != nil {
			return nil, fmt.Errorf("build delete request: %w", err)
		}
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		return req, nil
	}, 3)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 204 || resp.StatusCode == 404 || resp.StatusCode == 200 {
		return nil
	}
	return fmt.Errorf("delete http %d: %s", resp.StatusCode, readErrorBody(resp.Body))
}

func (c *Client) DownloadTo(ctx context.Context, itemID, destPath string) error {
	return c.DownloadToChecked(ctx, itemID, destPath, "", nil)
}

// DownloadToChecked verifies bytes and the caller's original local state before
// replacing the destination. Failed verification never removes the old file.
func (c *Client) DownloadToChecked(ctx context.Context, itemID, destPath, expectedSHA string, beforeReplace func() error) error {
	u := fmt.Sprintf("%s/me/drive/items/%s", c.Base, url.PathEscape(itemID))
	resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return nil, fmt.Errorf("build item-meta request: %w", err)
		}
		return req, nil
	}, 3)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("item meta http %d: %s", resp.StatusCode, readErrorBody(resp.Body))
	}
	var meta map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return err
	}
	dl, _ := meta["@microsoft.graph.downloadUrl"].(string)
	if dl == "" {
		return fmt.Errorf("no @microsoft.graph.downloadUrl on item %s", itemID)
	}
	if err := c.validatePreauthURL(dl); err != nil {
		return err
	}

	// Reuse shared unauthenticated client (Timeout: 0); rely on ctx cancellation for large files.
	resp2, err := doWithRetry(ctx, c.uploadClient(), func() (*http.Request, error) {
		req2, err := http.NewRequestWithContext(ctx, "GET", dl, nil)
		if err != nil {
			return nil, fmt.Errorf("build download request: %w", err)
		}
		return req2, nil
	}, 3)
	if err != nil {
		return err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		return fmt.Errorf("download http %d: %s", resp2.StatusCode, readErrorBody(resp2.Body))
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}

	// Use an exclusively-created name: destPath+".tmp" may be a user file.
	f, err := os.CreateTemp(filepath.Dir(destPath), ".driftsync-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	defer func() {
		f.Close()
		os.Remove(tmpPath)
	}()

	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(f, hash), resp2.Body)
	if err != nil {
		return err
	}
	// Detect truncated downloads: if the server advertised Content-Length, verify it.
	if cl := resp2.ContentLength; cl > 0 && written != cl {
		err = fmt.Errorf("download truncated for item %s: received %d of %d bytes", itemID, written, cl)
		return err
	}
	// Close explicitly before rename to ensure all bytes are flushed.
	if err = f.Close(); err != nil {
		return err
	}
	if expectedSHA != "" && !strings.EqualFold(fmt.Sprintf("%x", hash.Sum(nil)), expectedSHA) {
		return fmt.Errorf("integrity check failed for item %s: sha256 mismatch", itemID)
	}
	if beforeReplace != nil {
		if err := beforeReplace(); err != nil {
			return err
		}
	}

	// Atomic rename; retries handle Windows file-locking from AV scanners.
	return renameWithRetry(tmpPath, destPath)
}

func renameWithRetry(src, dest string) error {
	// 1. Try direct rename (atomic on POSIX, works on Windows if dest doesn't exist)
	if err := os.Rename(src, dest); err == nil {
		return nil
	}

	// 2. Windows-safe strategy: Rename Dest -> Backup, Src -> Dest, Delete Backup.
	// This prevents data loss if the final rename fails.
	backup, err := os.CreateTemp(filepath.Dir(dest), ".driftsync-tmp-*")
	if err != nil {
		return err
	}
	bak := backup.Name()
	if err := backup.Close(); err != nil {
		os.Remove(bak)
		return err
	}
	if err := os.Remove(bak); err != nil {
		return err
	}

	var lastErr error
	for i := 0; i < 3; i++ {
		// Attempt to move existing file out of the way
		if err := os.Rename(dest, bak); err != nil {
			if os.IsNotExist(err) {
				// Dest disappeared; try moving src -> dest again
				if err := os.Rename(src, dest); err == nil {
					return nil
				}
			}
			lastErr = fmt.Errorf("backup dest failed: %w", err)
			time.Sleep(200 * time.Millisecond)
			continue
		}

		// Move new file to dest
		if err := os.Rename(src, dest); err != nil {
			// CRITICAL: Rollback! Try to restore the backup.
			if rbErr := os.Rename(bak, dest); rbErr != nil {
				// Rollback failed. Original file is at 'bak' — user must recover manually.
				return fmt.Errorf("replace failed AND rollback failed; original file saved at %q — Error: %v | RollbackErr: %v", bak, err, rbErr)
			} else {
				lastErr = fmt.Errorf("replace dest failed (rollback succeeded): %w", err)
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}

		_ = os.Remove(bak)
		return nil
	}
	return fmt.Errorf("renameWithRetry failed: %w", lastErr)
}

func (c *Client) UploadSmall(ctx context.Context, relPath, localPath, ifMatch string) (*DriveItem, error) {
	return c.uploadSmall(ctx, relPath, localPath, ifMatch, false)
}

// UploadSmallCreate uploads a new small file with If-None-Match: * so an
// existing cloud file at relPath is not silently overwritten.
func (c *Client) UploadSmallCreate(ctx context.Context, relPath, localPath string) (*DriveItem, error) {
	return c.uploadSmall(ctx, relPath, localPath, "", true)
}

func (c *Client) uploadSmall(ctx context.Context, relPath, localPath, ifMatch string, ifNoneMatch bool) (*DriveItem, error) {
	safe := escapePathSegments(relPath)
	u := fmt.Sprintf("%s/me/drive/root:%s:/content", c.Base, safe)
	if ifNoneMatch {
		u += "?@microsoft.graph.conflictBehavior=fail"
	}

	var lastErr error
	var nextDelay time.Duration
	// Retry loop for network blips, 429/5xx, or Windows file locks
	for attempt := 0; attempt < 5; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt > 0 {
			delay := nextDelay
			if delay <= 0 {
				delay = time.Duration(attempt*500) * time.Millisecond
			}
			if err := waitRetry(ctx, delay); err != nil {
				return nil, err
			}
			nextDelay = 0
		}

		// Re-open file in each attempt to handle Windows file locking/sharing violations
		f, err := os.Open(localPath)
		if err != nil {
			lastErr = err
			continue
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			lastErr = err
			continue
		}

		req, err := http.NewRequestWithContext(ctx, "PUT", u, f)
		if err != nil {
			f.Close()
			return nil, err // Fatal: URL construction failed
		}
		req.ContentLength = fi.Size()
		req.Header.Set("Content-Type", "application/octet-stream")
		if ifNoneMatch {
			req.Header.Set("If-None-Match", "*")
		} else if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			f.Close()
			lastErr = err
			continue
		}

		// 429 Too Many Requests or 5xx Server Errors -> Retry
		// 412 Precondition Failed -> Do NOT retry (it's a logic conflict)
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			nextDelay = retryDelay(resp, attempt)
			b := readErrorBody(resp.Body)
			resp.Body.Close()
			f.Close()
			lastErr = fmt.Errorf("upload http %d: %s", resp.StatusCode, b)
			continue
		}

		if resp.StatusCode >= 300 {
			b := readErrorBody(resp.Body)
			resp.Body.Close()
			f.Close()
			return nil, fmt.Errorf("upload http %d: %s", resp.StatusCode, b)
		}

		var it DriveItem
		if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
			resp.Body.Close()
			f.Close()
			return nil, err
		}
		resp.Body.Close()
		f.Close()
		return &it, nil
	}
	return nil, fmt.Errorf("upload small failed after retries: %w", lastErr)
}

// UploadLarge preserves the parallel argument for config/API compatibility, but
// Graph requires fragments within one session to be sent sequentially. Different
// files can still upload concurrently through the syncer's upload workers.
func (c *Client) UploadLarge(ctx context.Context, relPath, localPath, ifMatch string, chunkMB, parallel int) (*DriveItem, error) {
	return c.uploadLarge(ctx, relPath, localPath, ifMatch, "replace", chunkMB, parallel)
}

// UploadLargeCreate uploads a new large file using conflictBehavior="fail" so an
// existing cloud file at relPath is not silently overwritten.
func (c *Client) UploadLargeCreate(ctx context.Context, relPath, localPath string, chunkMB, parallel int) (*DriveItem, error) {
	return c.uploadLarge(ctx, relPath, localPath, "", "fail", chunkMB, parallel)
}

func (c *Client) uploadLarge(ctx context.Context, relPath, localPath, ifMatch, conflictBehavior string, chunkMB, _ int) (*DriveItem, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := stat.Size()
	if size == 0 {
		if conflictBehavior == "fail" {
			return c.UploadSmallCreate(ctx, relPath, localPath)
		}
		return c.UploadSmall(ctx, relPath, localPath, ifMatch)
	}
	if chunkMB <= 0 {
		chunkMB = 8
	}
	// Each request must be strictly smaller than 60 MiB and aligned to 320 KiB.
	const fragment = int64(327680)
	const maxChunk = ((60*1024*1024 - 1) / fragment) * fragment
	chunk := maxChunk
	if chunkMB < 60 {
		chunk = (int64(chunkMB) * 1024 * 1024 / fragment) * fragment
	}
	if chunk < fragment {
		chunk = fragment
	}
	sessURL, err := c.createUploadSession(ctx, escapePathSegments(relPath), ifMatch, conflictBehavior)
	if err != nil {
		return nil, err
	}
	completed := false
	defer func() {
		if !completed {
			go c.cancelUploadSession(sessURL)
		}
	}()
	for start := int64(0); start < size; {
		length := min(chunk, size-start)
		var body []byte
		var status int
		for attempt := 0; ; attempt++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessURL, io.NewSectionReader(f, start, length))
			if err != nil {
				return nil, err
			}
			req.ContentLength = length
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size))
			// uploadUrl is preauthenticated: never send the Graph Bearer token.
			resp, requestErr := c.uploadClient().Do(req)
			status = 0
			if resp != nil {
				status = resp.StatusCode
				body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				if requestErr == nil {
					requestErr = err
				}
			}
			retry := requestErr != nil || status == 429 || status >= 500
			if retry && attempt < 4 {
				if err := waitRetry(ctx, retryDelay(resp, attempt)); err != nil {
					return nil, err
				}
				continue
			}
			if requestErr != nil {
				return nil, requestErr
			}
			break
		}
		start += length
		if status == http.StatusAccepted {
			if start == size {
				return nil, fmt.Errorf("upload session did not confirm completion")
			}
			continue
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return nil, fmt.Errorf("upload chunk http %d: %s", status, body)
		}
		if start != size {
			return nil, fmt.Errorf("upload session completed before all bytes were sent")
		}
		var item DriveItem
		if err := json.Unmarshal(body, &item); err != nil {
			return nil, err
		}
		if item.ID == "" {
			return nil, fmt.Errorf("upload completed without item ID")
		}
		completed = true
		return &item, nil
	}
	return nil, fmt.Errorf("upload session finished without final item response")
}

func waitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryDelay honors Retry-After on 429/503 responses (capped at 60s) and falls
// back to exponential backoff.
func retryDelay(resp *http.Response, attempt int) time.Duration {
	if resp != nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
				if secs > 60 {
					secs = 60
				}
				return time.Duration(secs) * time.Second
			}
			if t, err := http.ParseTime(ra); err == nil {
				d := time.Until(t)
				if d < 0 {
					d = 0
				}
				if d > 60*time.Second {
					d = 60 * time.Second
				}
				return d
			}
		}
	}
	return time.Duration(1<<attempt) * 200 * time.Millisecond
}

func doWithRetry(ctx context.Context, client *http.Client, buildReq func() (*http.Request, error), maxAttempts int) (*http.Response, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt+1 < maxAttempts && ctx.Err() == nil {
				if werr := waitRetry(ctx, retryDelay(nil, attempt)); werr != nil {
					return nil, werr
				}
				continue
			}
			return nil, lastErr
		}
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt+1 < maxAttempts {
			delay := retryDelay(resp, attempt)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if werr := waitRetry(ctx, delay); werr != nil {
				return nil, werr
			}
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

func (c *Client) uploadClient() *http.Client {
	if c.UploadHTTP != nil {
		return c.UploadHTTP
	}
	return http.DefaultClient
}

// cancelUploadSession sends a DELETE to the session URL to free OneDrive quota
// for orphaned upload sessions. Called asynchronously on fatal upload failure.
func (c *Client) cancelUploadSession(sessURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "DELETE", sessURL, nil)
	if err != nil {
		return
	}
	if resp, err := c.uploadClient().Do(req); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func (c *Client) createUploadSession(ctx context.Context, safePath, ifMatch, conflictBehavior string) (string, error) {
	if conflictBehavior == "" {
		conflictBehavior = "replace"
	}
	u := fmt.Sprintf("%s/me/drive/root:%s:/createUploadSession", c.Base, safePath)
	payload := fmt.Sprintf(`{"item":{"@microsoft.graph.conflictBehavior":%q}}`, conflictBehavior)
	resp, err := doWithRetry(ctx, c.HTTP, func() (*http.Request, error) {
		body := strings.NewReader(payload)
		req, err := http.NewRequestWithContext(ctx, "POST", u, body)
		if err != nil {
			return nil, fmt.Errorf("build createUploadSession request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		return req, nil
	}, 3)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return "", fmt.Errorf("createUploadSession http %d: %s", resp.StatusCode, readErrorBody(resp.Body))
	}
	var out struct {
		UploadURL string `json:"uploadUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.UploadURL == "" {
		return "", fmt.Errorf("empty uploadUrl")
	}
	if err := c.validatePreauthURL(out.UploadURL); err != nil {
		return "", err
	}
	return out.UploadURL, nil
}
