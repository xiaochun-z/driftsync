package graph

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEscapePathSegments(t *testing.T) {
	got := escapePathSegments("dir/子/space file.txt")
	want := "/dir/%E5%AD%90/space%20file.txt"
	if got != want {
		t.Fatalf("escapePathSegments got %s want %s", got, want)
	}
}

func TestEscapePathSegments_Empty(t *testing.T) {
	if got := escapePathSegments(""); got != "/" {
		t.Fatalf("empty path: got %q, want %q", got, "/")
	}
}

func TestEscapePathSegments_Root(t *testing.T) {
	if got := escapePathSegments("/"); got != "/" {
		t.Fatalf("root: got %q, want %q", got, "/")
	}
}

func TestEscapePathSegments_Simple(t *testing.T) {
	got := escapePathSegments("docs/readme.md")
	want := "/docs/readme.md"
	if got != want {
		t.Fatalf("simple path: got %q, want %q", got, want)
	}
}

func TestRenameWithRetry_Success(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.txt")
	dst := filepath.Join(tmp, "dst.txt")

	os.WriteFile(src, []byte("hello"), 0644)

	if err := renameWithRetry(src, dst); err != nil {
		t.Fatalf("renameWithRetry: %v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatal("dst should exist after rename")
	}
	if _, err := os.Stat(src); err == nil {
		t.Fatal("src should be gone after rename")
	}
}

func TestRenameWithRetry_OverwritesExisting(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "new.txt")
	dst := filepath.Join(tmp, "existing.txt")

	os.WriteFile(src, []byte("new content"), 0644)
	os.WriteFile(dst, []byte("old content"), 0644)

	if err := renameWithRetry(src, dst); err != nil {
		t.Fatalf("renameWithRetry: %v", err)
	}

	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(data) != "new content" {
		t.Fatalf("dst should contain new content, got %q", string(data))
	}
}

func TestRenameWithRetry_SourceMissing(t *testing.T) {
	tmp := t.TempDir()
	err := renameWithRetry(filepath.Join(tmp, "missing.txt"), filepath.Join(tmp, "dst.txt"))
	if err == nil {
		t.Fatal("expected error when source does not exist")
	}
}

func TestRootDelta_RejectsUntrustedDeltaLink(t *testing.T) {
	c := NewClient(http.DefaultClient)
	if _, err := c.RootDelta(context.Background(), "https://evil.example/v1.0/delta"); err == nil {
		t.Fatal("expected untrusted deltaLink host to be rejected")
	}
	if _, err := c.RootDelta(context.Background(), "http://graph.microsoft.com/v1.0/delta"); err == nil {
		t.Fatal("expected HTTP downgrade deltaLink to be rejected")
	}
}

func TestListChildren_RejectsUntrustedNextLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"value":[],"@odata.nextLink":"https://evil.example/next"}`))
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	c.Base = srv.URL
	if _, err := c.ListChildren(context.Background(), ""); err == nil {
		t.Fatal("expected untrusted nextLink to be rejected")
	}
}

func TestValidatePreauthURL_RequiresHTTPSInProduction(t *testing.T) {
	c := NewClient(http.DefaultClient)
	if err := c.validatePreauthURL("https://public.dm.files.1drv.com/item"); err != nil {
		t.Fatalf("expected HTTPS preauth URL to pass, got %v", err)
	}
	if err := c.validatePreauthURL("http://public.dm.files.1drv.com/item"); err == nil {
		t.Fatal("expected HTTP preauth URL to be rejected in production")
	}
}

func TestRootDelta_RetriesOn429WithRetryAfter(t *testing.T) {
	attempts := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + srv.URL + `/next"}`))
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	c.Base = srv.URL
	resp, err := c.RootDelta(context.Background(), "")
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if attempts != 2 || resp.DeltaLink != srv.URL+"/next" {
		t.Fatalf("unexpected retry result: attempts=%d link=%q", attempts, resp.DeltaLink)
	}
}

func TestUploadSmall_SetsContentLength(t *testing.T) {
	var gotContentLength int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentLength = r.ContentLength
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"1","size":11}`))
	}))
	defer srv.Close()

	p := filepath.Join(t.TempDir(), "small.txt")
	if err := os.WriteFile(p, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewClient(srv.Client())
	c.Base = srv.URL
	if _, err := c.UploadSmall(context.Background(), "/small.txt", p, ""); err != nil {
		t.Fatalf("UploadSmall: %v", err)
	}
	if gotContentLength != 11 {
		t.Fatalf("expected explicit Content-Length 11, got %d", gotContentLength)
	}
}

func TestPreauthClientRejectsRedirectDowngradeAndPrivateIPs(t *testing.T) {
	c := NewClient(http.DefaultClient)
	if c.UploadHTTP == nil || c.UploadHTTP == http.DefaultClient {
		t.Fatal("expected NewClient to initialize a dedicated UploadHTTP client")
	}
	for _, bad := range []string{
		"https://127.0.0.1/file",
		"https://localhost/file",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/internal",
		"http://public.dm.files.1drv.com/item",
	} {
		if err := c.validatePreauthURL(bad); err == nil {
			t.Errorf("expected validatePreauthURL(%q) to fail in production", bad)
		}
	}
	// CheckRedirect must reject a redirect to an untrusted/HTTP URL.
	req, _ := http.NewRequest(http.MethodGet, "http://evil.example/file", nil)
	prev, _ := http.NewRequest(http.MethodGet, "https://public.dm.files.1drv.com/item", nil)
	if err := c.UploadHTTP.CheckRedirect(req, []*http.Request{prev}); err == nil {
		t.Fatal("expected UploadHTTP.CheckRedirect to reject HTTP downgrade redirect")
	}
}

func TestDriveItemOmitsNilFolderInJSON(t *testing.T) {
	b, err := json.Marshal(DriveItem{ID: "f1", Name: "doc.txt", File: &DriveItemFile{}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"folder"`) {
		t.Fatalf("expected nil Folder to be omitted from JSON, got %s", string(b))
	}
}
