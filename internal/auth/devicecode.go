package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/xiaochun-z/driftsync/internal/store"
)

const maxErrorBodyBytes = 64 * 1024

var errAuthRequired = errors.New("no valid token")

func readLimited(r io.Reader) []byte {
	b, _ := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	return b
}

// DeviceCodeClient authenticates with Microsoft identity via the device code flow
// and injects Bearer tokens into every outgoing HTTP request.
type DeviceCodeClient struct {
	Tenant     string
	ClientID   string
	Store      *store.TokenStore
	httpClient *http.Client

	// Optional overrides for testing. Empty values default to Microsoft's production endpoints.
	AuthBase    string
	AllowedHost string

	OnDeviceCode func(userCode, verificationURI string)

	mu        sync.RWMutex
	refreshMu sync.Mutex
	cached    *store.Tokens
}

func NewDeviceCodeClient(tenant, clientID string, st *store.TokenStore) *DeviceCodeClient {
	c := &DeviceCodeClient{
		Tenant:     tenant,
		ClientID:   clientID,
		Store:      st,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
	if t, err := st.Load(context.Background()); err == nil {
		c.setCached(t)
	}
	return c
}

func (c *DeviceCodeClient) setCached(t *store.Tokens) { c.mu.Lock(); c.cached = t; c.mu.Unlock() }
func (c *DeviceCodeClient) getCached() *store.Tokens {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cached
}

func (c *DeviceCodeClient) authBase() string {
	if c.AuthBase != "" {
		return strings.TrimRight(c.AuthBase, "/")
	}
	return "https://login.microsoftonline.com"
}

func (c *DeviceCodeClient) tokenEndpoint() string {
	return fmt.Sprintf("%s/%s/oauth2/v2.0/token", c.authBase(), url.PathEscape(c.Tenant))
}
func (c *DeviceCodeClient) deviceEndpoint() string {
	return fmt.Sprintf("%s/%s/oauth2/v2.0/devicecode", c.authBase(), url.PathEscape(c.Tenant))
}

// isAllowedTokenURL ensures Bearer tokens are only sent to the intended Graph API host.
func (c *DeviceCodeClient) isAllowedTokenURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	if c.AllowedHost != "" {
		if !strings.EqualFold(u.Host, c.AllowedHost) {
			return false
		}
		if strings.EqualFold(u.Scheme, "https") {
			return true
		}
		h := u.Hostname()
		return strings.EqualFold(u.Scheme, "http") && (h == "127.0.0.1" || h == "localhost" || h == "::1")
	}
	port := u.Port()
	return strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Hostname(), "graph.microsoft.com") &&
		(port == "" || port == "443")
}

// authRoundTripper injects an up-to-date Bearer token before each request.
type authRoundTripper struct {
	base http.RoundTripper
	c    *DeviceCodeClient
}

func (rt *authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !rt.c.isAllowedTokenURL(req.URL) {
		return nil, fmt.Errorf("refusing to send authorization token to untrusted URL: %s://%s", req.URL.Scheme, req.URL.Host)
	}
	ctx := req.Context()
	tok, err := rt.c.getValidToken(ctx)
	if err != nil {
		return nil, err
	}
	req2 := req.Clone(ctx)
	req2.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	return rt.base.RoundTrip(req2)
}

// AuthorizedClient returns an *http.Client whose every request carries a valid Bearer token.
func (c *DeviceCodeClient) AuthorizedClient(ctx context.Context) *http.Client {
	base := &http.Transport{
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
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: &authRoundTripper{base: base, c: c},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !c.isAllowedTokenURL(req.URL) {
				return fmt.Errorf("refusing redirect to untrusted URL: %s://%s", req.URL.Scheme, req.URL.Host)
			}
			return nil
		},
	}
}

// EnsureLogin verifies that a valid token is available, starting an interactive
// device-code flow only when no token exists or the refresh token is rejected.
// Transient network/server errors during refresh are returned without forcing re-login.
func (c *DeviceCodeClient) EnsureLogin(ctx context.Context) error {
	_, err := c.getValidToken(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errAuthRequired) {
		return err
	}
	log.Println("Starting device code flow...")
	return c.deviceCodeFlow(ctx)
}

func (c *DeviceCodeClient) getValidToken(ctx context.Context) (*store.Tokens, error) {
	if t := c.getCached(); t != nil && time.Until(t.ExpiresAt) > 2*time.Minute {
		return t, nil
	}

	// Serialize refresh attempts across concurrent workers to avoid thundering herd
	// and refresh-token rotation races.
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	if t := c.getCached(); t != nil && time.Until(t.ExpiresAt) > 2*time.Minute {
		return t, nil
	}
	t, err := c.Store.Load(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errAuthRequired
		}
		return nil, err
	}
	if time.Until(t.ExpiresAt) > 2*time.Minute {
		c.setCached(t)
		return t, nil
	}
	// Token exists but is near expiry — attempt silent refresh.
	if t.RefreshToken == "" {
		return nil, errAuthRequired
	}
	return c.refresh(ctx, t.RefreshToken)
}

func (c *DeviceCodeClient) isAllowedVerificationURI(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Scheme, "https") {
		return true
	}
	if c.AuthBase != "" && strings.EqualFold(u.Scheme, "http") {
		h := u.Hostname()
		return h == "127.0.0.1" || h == "localhost" || h == "::1"
	}
	return false
}

func (c *DeviceCodeClient) deviceCodeFlow(ctx context.Context) error {
	vals := url.Values{}
	vals.Set("client_id", c.ClientID)
	vals.Set("scope", "offline_access Files.ReadWrite User.Read")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.deviceEndpoint(), bytes.NewBufferString(vals.Encode()))
	if err != nil {
		return fmt.Errorf("build device code request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b := readLimited(resp.Body)
		return fmt.Errorf("device code http %d: %s", resp.StatusCode, string(b))
	}

	var d struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
		Message                 string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return err
	}

	uri := d.VerificationURIComplete
	if uri == "" {
		uri = d.VerificationURI
	}
	if !c.isAllowedVerificationURI(uri) {
		return fmt.Errorf("refusing untrusted verification URI %q", uri)
	}

	if c.OnDeviceCode != nil {
		c.OnDeviceCode(d.UserCode, uri)
	} else {
		if d.VerificationURIComplete != "" {
			log.Printf("Visit: %s", d.VerificationURIComplete)
		} else {
			log.Printf("Go to: %s and enter code: %s", d.VerificationURI, d.UserCode)
		}
		if d.Message != "" {
			fmt.Println(d.Message)
		}
	}

	interval := d.Interval
	if interval <= 0 {
		interval = 5
	}
	deadline := time.Now().Add(time.Duration(d.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(interval) * time.Second):
		}

		nt, done, slowDown, err := c.pollToken(ctx, d.DeviceCode)
		if err != nil {
			return err
		}
		if slowDown {
			interval += 5
		}
		if done {
			if err := c.Store.Save(ctx, nt); err != nil {
				return err
			}
			c.setCached(nt)
			return nil
		}
	}
	return errors.New("device code expired before authorization")
}

// tokenResponse is the JSON shape returned by both the poll and refresh token endpoints.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

func (t tokenResponse) toTokens() (*store.Tokens, error) {
	if !strings.EqualFold(t.TokenType, "Bearer") {
		return nil, fmt.Errorf("unexpected token_type %q (want Bearer)", t.TokenType)
	}
	if t.AccessToken == "" {
		return nil, errors.New("empty access_token in token response")
	}
	return &store.Tokens{
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(t.ExpiresIn) * time.Second),
	}, nil
}

func (c *DeviceCodeClient) pollToken(ctx context.Context, deviceCode string) (*store.Tokens, bool, bool, error) {
	vals := url.Values{}
	vals.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	vals.Set("client_id", c.ClientID)
	vals.Set("device_code", deviceCode)

	req, err := http.NewRequestWithContext(ctx, "POST", c.tokenEndpoint(), bytes.NewBufferString(vals.Encode()))
	if err != nil {
		return nil, false, false, fmt.Errorf("build poll request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 200 {
		var t tokenResponse
		if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
			return nil, false, false, err
		}
		tok, err := t.toTokens()
		return tok, err == nil, false, err
	}

	b := readLimited(resp.Body)
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	if e.Error == "slow_down" {
		return nil, false, true, nil // still waiting, increase polling interval
	}
	if e.Error == "authorization_pending" {
		return nil, false, false, nil // still waiting
	}
	return nil, false, false, fmt.Errorf("token poll http %d: %s", resp.StatusCode, string(b))
}

func (c *DeviceCodeClient) refresh(ctx context.Context, refreshToken string) (*store.Tokens, error) {
	vals := url.Values{}
	vals.Set("grant_type", "refresh_token")
	vals.Set("client_id", c.ClientID)
	vals.Set("refresh_token", refreshToken)
	vals.Set("scope", "offline_access Files.ReadWrite User.Read")

	req, err := http.NewRequestWithContext(ctx, "POST", c.tokenEndpoint(), bytes.NewBufferString(vals.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b := readLimited(resp.Body)
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		switch e.Error {
		case "invalid_grant", "interaction_required", "invalid_client", "unauthorized_client":
			return nil, fmt.Errorf("%w: refresh http %d: %s", errAuthRequired, resp.StatusCode, string(b))
		}
		return nil, fmt.Errorf("refresh http %d: %s", resp.StatusCode, string(b))
	}

	var t tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return nil, err
	}
	nt, err := t.toTokens()
	if err != nil {
		return nil, err
	}
	// OAuth2 servers may omit refresh_token when the existing one remains valid.
	if nt.RefreshToken == "" {
		nt.RefreshToken = refreshToken
	}
	if err := c.Store.Save(ctx, nt); err != nil {
		return nil, err
	}
	c.setCached(nt)
	return nt, nil
}
