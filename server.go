package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxRequestBodyBytes = 64 << 20

// Server serves the Anthropic Messages API backed by CodeBuddy.
type Server struct {
	cfg             Config
	httpClient      *http.Client
	credentialStore *CredentialStore
}

func NewServer(cfg Config) *Server {
	srv := &Server{
		cfg:        cfg,
		httpClient: &http.Client{},
	}
	if cfg.CredentialsPath != "" {
		srv.credentialStore = newCredentialStore(cfg.CredentialsPath, cfg.UpstreamBaseURL, srv.httpClient)
	}
	return srv
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", s.requireClientAuth(s.handleMessages))
	mux.HandleFunc("/v1/messages/count_tokens", s.requireClientAuth(s.handleCountTokens))
	mux.HandleFunc("/v1/models", s.requireClientAuth(s.handleModels))
	mux.HandleFunc("/healthz", handleHealth)
	return mux
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---------- Client authentication ----------

func (s *Server) requireClientAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.clientAuthorized(r) {
			writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "invalid proxy api key")
			return
		}
		next(w, r)
	}
}

func (s *Server) clientAuthorized(r *http.Request) bool {
	if s.cfg.ProxyAPIKey == "" {
		return true
	}
	token := clientToken(r)
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.ProxyAPIKey)) == 1
}

func clientToken(r *http.Request) string {
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if scheme, token, ok := strings.Cut(authorization, " "); ok && strings.EqualFold(scheme, "Bearer") {
		if token = strings.TrimSpace(token); token != "" {
			return token
		}
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

// ---------- Upstream credentials and requests ----------

type upstreamAuth struct {
	token  string
	userID string
	domain string
}

func (s *Server) resolveUpstreamAuth(ctx context.Context, r *http.Request) upstreamAuth {
	auth := upstreamAuth{
		token:  s.cfg.Token,
		userID: s.cfg.UserID,
		domain: s.cfg.Domain,
	}
	if auth.token == "" && s.credentialStore != nil {
		if token, uid, ok := s.credentialStore.AccessToken(ctx); ok {
			auth.token = token
			if auth.userID == "" {
				auth.userID = uid
			}
		}
	}
	if auth.token == "" && s.cfg.ProxyAPIKey == "" && r != nil {
		// Fall back to the credential sent by the client (e.g. ANTHROPIC_AUTH_TOKEN).
		auth.token = clientToken(r)
	}
	if auth.domain == "" && s.credentialStore != nil {
		auth.domain = s.credentialStore.SessionDomain()
	}
	if auth.domain == "" {
		auth.domain = hostFromURL(s.cfg.UpstreamBaseURL)
	}
	return auth
}

func (s *Server) requireUpstreamAuth(w http.ResponseWriter, r *http.Request) (upstreamAuth, bool) {
	auth := s.resolveUpstreamAuth(r.Context(), r)
	if auth.token == "" {
		writeAnthropicError(w, http.StatusUnauthorized, "authentication_error",
			"no CodeBuddy credentials: run `codebuddy-adapter -login`, pass -token, or let the Anthropic client send ANTHROPIC_AUTH_TOKEN / ANTHROPIC_API_KEY")
		return upstreamAuth{}, false
	}
	return auth, true
}

// setUpstreamIdentityHeaders adds the optional account headers shared by all
// CodeBuddy API requests.
func (s *Server) setUpstreamIdentityHeaders(headers http.Header, auth upstreamAuth) {
	if auth.userID != "" {
		headers.Set("X-User-Id", auth.userID)
	}
	if auth.domain != "" {
		headers.Set("X-Domain", auth.domain)
	}
	if s.cfg.EnterpriseID != "" {
		headers.Set("X-Enterprise-Id", s.cfg.EnterpriseID)
		headers.Set("X-Tenant-Id", s.cfg.EnterpriseID)
	}
	if s.cfg.DeviceToken != "" {
		headers.Set("X-Device-Token", s.cfg.DeviceToken)
	}
}

// sendChatRequest posts an OpenAI-compatible chat request to CodeBuddy.
// CodeBuddy always answers with an SSE stream.
func (s *Server) sendChatRequest(ctx context.Context, payload []byte, auth upstreamAuth) (*http.Response, error) {
	endpoint := s.cfg.UpstreamBaseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	headers := req.Header
	headers.Set("Authorization", "Bearer "+auth.token)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")
	headers.Set("User-Agent", "codebuddy-adapter/1.0")
	headers.Set("X-IDE-Type", "VSCode")
	headers.Set("X-IDE-Name", "VSCode")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("X-Product", "SaaS")
	s.setUpstreamIdentityHeaders(headers, auth)
	return s.httpClient.Do(req)
}

// ---------- Shared HTTP helpers ----------

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	return false
}

// readRequestBody reads the request body, writing an Anthropic error response
// and returning false when the body cannot be read or is too large.
func readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body: "+err.Error())
		return nil, false
	}
	if len(body) > maxRequestBodyBytes {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
		return nil, false
	}
	return body, true
}

func readUpstreamError(body io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(body, 8<<10))
	message := strings.TrimSpace(string(data))
	if message == "" {
		return "(empty response)"
	}
	return message
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// ---------- ID helpers ----------

func newUniqueID(id, prefix string, used map[string]bool) string {
	if id == "" || used[id] {
		id = prefix + randomHex(12)
	}
	used[id] = true
	return id
}

func randomHex(byteCount int) string {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func randomUUID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return randomHex(16)
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}
