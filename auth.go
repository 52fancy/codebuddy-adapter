package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	loginTimeout            = 5 * time.Minute
	refreshTimeout          = 15 * time.Second
	autoRefreshMinInterval  = 5 * time.Minute
	autoRefreshMaxInterval  = 30 * time.Minute
	accessTokenExpiryMargin = 60_000 // unix milliseconds
)

// loginPollInterval is a variable so tests can poll faster.
var loginPollInterval = time.Second

// credentials is the session persisted by `codebuddy-adapter -login`.
type credentials struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"` // unix milliseconds
	UID          string `json:"uid,omitempty"`
	Domain       string `json:"domain,omitempty"`
}

// authTokenPayload is the token payload returned by CodeBuddy's auth endpoints.
type authTokenPayload struct {
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	ExpiresIn        int64  `json:"expiresIn"`
	ExpiresAt        int64  `json:"expiresAt"`
	RefreshExpiresIn int64  `json:"refreshExpiresIn"`
	RefreshExpiresAt int64  `json:"refreshExpiresAt"`
	Domain           string `json:"domain"`
}

type loginStatePayload struct {
	State   string `json:"state"`
	AuthURL string `json:"authUrl"`
}

type accountInfo struct {
	UID       string `json:"uid"`
	LastLogin bool   `json:"lastLogin"`
}

type apiEnvelope[T any] struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data T      `json:"data"`
}

func defaultCredentialsPath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		homeDir, _ := os.UserHomeDir()
		configDir = filepath.Join(homeDir, ".config")
	}
	return filepath.Join(configDir, "codebuddy-adapter", "credentials.json")
}

func loadCredentials(path string) credentials {
	data, err := os.ReadFile(path)
	if err != nil {
		return credentials{}
	}
	var creds credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return credentials{}
	}
	return creds
}

func saveCredentials(path string, creds credentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	tempPath := path + ".tmp"
	if err := os.WriteFile(tempPath, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

func hostFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return parsed.Host
}

// pluginHeaders mirrors the headers the CodeBuddy extension adds to API calls.
func pluginHeaders(domain string) http.Header {
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("X-IDE-Type", "VSCode")
	headers.Set("X-IDE-Name", "VSCode")
	if domain != "" {
		headers.Set("X-Domain", domain)
	}
	return headers
}

func unauthenticatedPluginHeaders(domain string) http.Header {
	headers := pluginHeaders(domain)
	headers.Set("X-No-Authorization", "true")
	headers.Set("X-No-User-Id", "true")
	headers.Set("X-No-Enterprise-Id", "true")
	headers.Set("X-No-Department-Info", "true")
	return headers
}

func doAuthRequest(ctx context.Context, client *http.Client, method, endpoint string, headers http.Header, body []byte) (statusCode int, responseBody []byte, err error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header = headers.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	responseBody, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, responseBody, err
}

// CredentialStore loads the saved CodeBuddy session and refreshes tokens.
type CredentialStore struct {
	mu          sync.Mutex
	path        string
	creds       credentials
	httpClient  *http.Client
	baseURL     string
	baseDomain  string
	fileModTime time.Time
	fileSize    int64
}

func newCredentialStore(path, baseURL string, client *http.Client) *CredentialStore {
	modTime, size := credentialsFileInfo(path)
	return &CredentialStore{
		path:        path,
		creds:       loadCredentials(path),
		httpClient:  client,
		baseURL:     strings.TrimRight(baseURL, "/"),
		baseDomain:  hostFromURL(baseURL),
		fileModTime: modTime,
		fileSize:    size,
	}
}

func credentialsFileInfo(path string) (time.Time, int64) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, 0
	}
	return info.ModTime(), info.Size()
}

// reloadIfChangedLocked picks up credentials rewritten by another process
// (for example a fresh `-login` or a token refresh from another adapter).
func (store *CredentialStore) reloadIfChangedLocked() {
	modTime, size := credentialsFileInfo(store.path)
	if modTime.IsZero() || (modTime.Equal(store.fileModTime) && size == store.fileSize) {
		return
	}
	loaded := loadCredentials(store.path)
	if loaded.AccessToken == "" && loaded.RefreshToken == "" {
		return
	}
	store.creds = loaded
	store.fileModTime = modTime
	store.fileSize = size
}

func (store *CredentialStore) HasCredentials() bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.creds.AccessToken != "" || store.creds.RefreshToken != ""
}

// SessionDomain returns the domain tied to the saved session, falling back to
// the host of -base-url.
func (store *CredentialStore) SessionDomain() string {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.creds.Domain != "" {
		return store.creds.Domain
	}
	return store.baseDomain
}

// AccessToken returns a usable access token, refreshing it first when the saved
// token has expired.
func (store *CredentialStore) AccessToken(ctx context.Context) (accessToken, uid string, ok bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.reloadIfChangedLocked()
	if store.creds.AccessToken != "" &&
		(store.creds.ExpiresAt == 0 || time.Now().UnixMilli() < store.creds.ExpiresAt-accessTokenExpiryMargin) {
		return store.creds.AccessToken, store.creds.UID, true
	}
	if store.creds.RefreshToken != "" {
		if err := store.refreshLocked(ctx); err != nil {
			log.Printf("CodeBuddy token refresh failed: %v", err)
		} else {
			return store.creds.AccessToken, store.creds.UID, true
		}
	}
	if store.creds.AccessToken != "" {
		return store.creds.AccessToken, store.creds.UID, true
	}
	return "", "", false
}

// RunAutoRefresh periodically refreshes the saved session using the refresh
// token at randomized intervals to keep it valid before it expires.
func (store *CredentialStore) RunAutoRefresh(ctx context.Context) {
	for {
		timer := time.NewTimer(randomAutoRefreshInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		store.refreshProactively(ctx)
	}
}

func (store *CredentialStore) refreshProactively(ctx context.Context) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.reloadIfChangedLocked()
	if store.creds.RefreshToken == "" {
		return
	}
	refreshCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	if err := store.refreshLocked(refreshCtx); err != nil {
		log.Printf("proactive CodeBuddy token refresh failed: %v", err)
		return
	}
	log.Printf("CodeBuddy token refreshed proactively")
}

func randomAutoRefreshInterval() time.Duration {
	span := int64(autoRefreshMaxInterval - autoRefreshMinInterval)
	return autoRefreshMinInterval + time.Duration(rand.Int64N(span+1))
}

func (store *CredentialStore) refreshLocked(ctx context.Context) error {
	domain := store.creds.Domain
	if domain == "" {
		domain = store.baseDomain
	}
	headers := pluginHeaders(domain)
	headers.Set("X-Refresh-Token", store.creds.RefreshToken)
	headers.Set("X-Auth-Refresh-Source", "plugin")
	statusCode, responseBody, err := doAuthRequest(ctx, store.httpClient, http.MethodPost, store.baseURL+"/plugin/auth/token/refresh", headers, []byte("{}"))
	if err != nil {
		return err
	}
	if statusCode != http.StatusOK {
		return fmt.Errorf("http %d: %s", statusCode, strings.TrimSpace(string(responseBody)))
	}
	var envelope apiEnvelope[authTokenPayload]
	if err := json.Unmarshal(responseBody, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		return fmt.Errorf("code %d: %s", envelope.Code, envelope.Msg)
	}
	if envelope.Data.AccessToken == "" {
		return errors.New("empty access token in refresh response")
	}
	store.creds = applyTokenPayload(store.creds, envelope.Data)
	if err := saveCredentials(store.path, store.creds); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	store.fileModTime, store.fileSize = credentialsFileInfo(store.path)
	return nil
}

func applyTokenPayload(creds credentials, token authTokenPayload) credentials {
	creds.AccessToken = token.AccessToken
	if token.RefreshToken != "" {
		creds.RefreshToken = token.RefreshToken
	}
	switch {
	case token.ExpiresAt > 0:
		creds.ExpiresAt = token.ExpiresAt
	case token.ExpiresIn > 0:
		creds.ExpiresAt = time.Now().UnixMilli() + token.ExpiresIn*1000
	default:
		creds.ExpiresAt = 0
	}
	if token.Domain != "" {
		creds.Domain = token.Domain
	}
	return creds
}

// runLogin implements the same external-link login flow as the CodeBuddy
// extension: create an auth state, print the login URL, poll until the browser
// login completes, then save the returned token.
func runLogin(ctx context.Context, baseURL, credentialsPath string, client *http.Client, output io.Writer) (credentials, error) {
	base := strings.TrimRight(baseURL, "/")
	domain := hostFromURL(base)

	statusCode, responseBody, err := doAuthRequest(ctx, client, http.MethodPost, base+"/plugin/auth/state?platform=VSCode", unauthenticatedPluginHeaders(domain), []byte("{}"))
	if err != nil {
		return credentials{}, err
	}
	if statusCode != http.StatusOK {
		return credentials{}, fmt.Errorf("auth/state http %d: %s", statusCode, strings.TrimSpace(string(responseBody)))
	}
	var stateEnvelope apiEnvelope[loginStatePayload]
	if err := json.Unmarshal(responseBody, &stateEnvelope); err != nil {
		return credentials{}, fmt.Errorf("auth/state: %w", err)
	}
	if stateEnvelope.Code != 0 {
		return credentials{}, fmt.Errorf("auth/state code %d: %s", stateEnvelope.Code, stateEnvelope.Msg)
	}
	loginState := stateEnvelope.Data
	if loginState.State == "" || loginState.AuthURL == "" {
		return credentials{}, fmt.Errorf("auth/state returned no login url: %s", strings.TrimSpace(string(responseBody)))
	}

	fmt.Fprintf(output, "Open this URL in a browser to log in to CodeBuddy:\n\n  %s\n\nWaiting for login...\n", loginState.AuthURL)

	tokenPayload, err := pollLoginToken(ctx, client, base, domain, loginState.State)
	if err != nil {
		return credentials{}, err
	}
	creds := applyTokenPayload(credentials{Domain: domain}, tokenPayload)
	if uid := fetchAccountUID(ctx, client, base, creds.AccessToken, creds.Domain); uid != "" {
		creds.UID = uid
	}
	if err := saveCredentials(credentialsPath, creds); err != nil {
		return credentials{}, fmt.Errorf("save credentials: %w", err)
	}
	return creds, nil
}

func pollLoginToken(ctx context.Context, client *http.Client, baseURL, domain, state string) (authTokenPayload, error) {
	loginCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	ticker := time.NewTicker(loginPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-loginCtx.Done():
			if ctx.Err() != nil {
				return authTokenPayload{}, ctx.Err()
			}
			return authTokenPayload{}, errors.New("timed out waiting for login")
		case <-ticker.C:
		}
		statusCode, responseBody, err := doAuthRequest(loginCtx, client, http.MethodGet,
			baseURL+"/plugin/auth/token?state="+url.QueryEscape(state), unauthenticatedPluginHeaders(domain), nil)
		if err != nil || statusCode != http.StatusOK {
			continue
		}
		var envelope apiEnvelope[authTokenPayload]
		if json.Unmarshal(responseBody, &envelope) != nil || envelope.Data.AccessToken == "" {
			continue
		}
		return envelope.Data, nil
	}
}

func fetchAccountUID(ctx context.Context, client *http.Client, baseURL, accessToken, domain string) string {
	headers := pluginHeaders(domain)
	headers.Set("Authorization", "Bearer "+accessToken)
	headers.Set("X-No-User-Id", "true")
	headers.Set("X-No-Enterprise-Id", "true")
	headers.Set("X-No-Department-Info", "true")
	statusCode, responseBody, err := doAuthRequest(ctx, client, http.MethodGet, baseURL+"/plugin/accounts", headers, nil)
	if err != nil || statusCode != http.StatusOK {
		return ""
	}
	var envelope apiEnvelope[struct {
		Accounts []accountInfo `json:"accounts"`
	}]
	if json.Unmarshal(responseBody, &envelope) != nil {
		return ""
	}
	firstUID := ""
	for _, account := range envelope.Data.Accounts {
		if account.UID == "" {
			continue
		}
		if account.LastLogin {
			return account.UID
		}
		if firstUID == "" {
			firstUID = account.UID
		}
	}
	return firstUID
}
