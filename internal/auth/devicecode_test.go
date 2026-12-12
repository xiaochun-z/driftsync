package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaochun-z/driftsync/internal/store"
)

func openTestTokenStore(t *testing.T) *store.TokenStore {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return store.NewTokenStore(db)
}

func TestAuthRoundTripper_BlocksUntrustedHostAndRedirect(t *testing.T) {
	ctx := context.Background()
	ts := openTestTokenStore(t)
	if err := ts.Save(ctx, &store.Tokens{
		AccessToken:  "secret-bearer",
		RefreshToken: "secret-refresh",
		ExpiresAt:    time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	var evilReceivedAuth atomic.Bool
	evilServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			evilReceivedAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer evilServer.Close()

	var trustedReceivedAuth atomic.Bool
	trustedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, evilServer.URL+"/steal", http.StatusFound)
			return
		}
		if r.Header.Get("Authorization") == "Bearer secret-bearer" {
			trustedReceivedAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer trustedServer.Close()

	trustedURL, err := url.Parse(trustedServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	client := NewDeviceCodeClient("consumers", "client-id", ts)
	client.AllowedHost = trustedURL.Host
	httpClient := client.AuthorizedClient(ctx)

	// 1. Trusted host succeeds and receives Bearer token.
	resp, err := httpClient.Get(trustedServer.URL + "/ok")
	if err != nil {
		t.Fatalf("expected trusted request to succeed, got %v", err)
	}
	resp.Body.Close()
	if !trustedReceivedAuth.Load() {
		t.Fatal("trusted host did not receive Bearer token")
	}

	// 2. Direct request to untrusted host is refused.
	if resp, err := httpClient.Get(evilServer.URL + "/direct"); err == nil {
		resp.Body.Close()
		t.Fatal("expected untrusted direct request to be blocked")
	}

	// 3. Redirect from trusted host to untrusted host is blocked before leaking Bearer token.
	if resp, err := httpClient.Get(trustedServer.URL + "/redirect"); err == nil {
		resp.Body.Close()
		t.Fatal("expected cross-host redirect to be blocked")
	}
	if evilReceivedAuth.Load() {
		t.Fatal("Bearer token leaked to untrusted host")
	}

	// 4. Default production check enforces HTTPS and standard 443 port.
	prodClient := NewDeviceCodeClient("consumers", "client-id", ts)
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://graph.microsoft.com/v1.0/me/drive", true},
		{"https://graph.microsoft.com:443/v1.0/me/drive", true},
		{"https://graph.microsoft.com:8443/v1.0/me/drive", false},
		{"http://graph.microsoft.com/v1.0/me/drive", false},
	} {
		u, _ := url.Parse(tc.raw)
		if got := prodClient.isAllowedTokenURL(u); got != tc.want {
			t.Errorf("isAllowedTokenURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestGetValidToken_ConcurrentRefreshSingleFlight(t *testing.T) {
	ctx := context.Background()
	ts := openTestTokenStore(t)
	if err := ts.Save(ctx, &store.Tokens{
		AccessToken:  "expired-access",
		RefreshToken: "initial-refresh",
		ExpiresAt:    time.Now().Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"fresh-access","refresh_token":"rotated-refresh","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer oauthServer.Close()

	client := NewDeviceCodeClient("consumers", "client-id", ts)
	client.AuthBase = oauthServer.URL

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := client.getValidToken(ctx)
			if err != nil {
				errs <- err
				return
			}
			if tok.AccessToken != "fresh-access" {
				errs <- fmt.Errorf("unexpected access token %q", tok.AccessToken)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 refresh call across %d concurrent workers, got %d", workers, got)
	}
}

func TestRefresh_PreservesExistingRefreshTokenWhenOmitted(t *testing.T) {
	ctx := context.Background()
	ts := openTestTokenStore(t)
	if err := ts.Save(ctx, &store.Tokens{
		AccessToken:  "old-access",
		RefreshToken: "keep-me-refresh",
		ExpiresAt:    time.Now().Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Omit refresh_token as permitted by OAuth2 spec.
		fmt.Fprint(w, `{"access_token":"new-access","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer oauthServer.Close()

	client := NewDeviceCodeClient("consumers", "client-id", ts)
	client.AuthBase = oauthServer.URL

	tok, err := client.getValidToken(ctx)
	if err != nil {
		t.Fatalf("getValidToken: %v", err)
	}
	if tok.AccessToken != "new-access" {
		t.Fatalf("expected new-access, got %q", tok.AccessToken)
	}
	if tok.RefreshToken != "keep-me-refresh" {
		t.Fatalf("expected refresh token to be preserved, got %q", tok.RefreshToken)
	}
	stored, err := ts.Load(ctx)
	if err != nil {
		t.Fatalf("load stored token: %v", err)
	}
	if stored.RefreshToken != "keep-me-refresh" {
		t.Fatalf("stored refresh token was overwritten: got %q", stored.RefreshToken)
	}
}

func TestEnsureLogin_TransientRefreshFailureDoesNotStartDeviceCode(t *testing.T) {
	ctx := context.Background()
	ts := openTestTokenStore(t)
	if err := ts.Save(ctx, &store.Tokens{
		AccessToken:  "expired-access",
		RefreshToken: "valid-refresh",
		ExpiresAt:    time.Now().Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	var deviceCodeCalled atomic.Bool
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "devicecode") {
			deviceCodeCalled.Store(true)
		}
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer oauthServer.Close()

	client := NewDeviceCodeClient("consumers", "client-id", ts)
	client.AuthBase = oauthServer.URL

	err := client.EnsureLogin(ctx)
	if err == nil || !strings.Contains(err.Error(), "refresh http 503") {
		t.Fatalf("expected transient refresh 503 error, got %v", err)
	}
	if deviceCodeCalled.Load() {
		t.Fatal("transient refresh error should not trigger interactive device code flow")
	}
}

func TestDeviceCodeFlow_RejectsUntrustedVerificationURI(t *testing.T) {
	ctx := context.Background()
	ts := openTestTokenStore(t)
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"device_code":"dc","user_code":"UC","verification_uri":"file:///C:/Windows/calc.exe","expires_in":60,"interval":1}`)
	}))
	defer oauthServer.Close()

	client := NewDeviceCodeClient("consumers", "client-id", ts)
	client.AuthBase = oauthServer.URL
	if err := client.EnsureLogin(ctx); err == nil || !strings.Contains(err.Error(), "untrusted verification URI") {
		t.Fatalf("expected untrusted verification URI rejection, got %v", err)
	}
}
