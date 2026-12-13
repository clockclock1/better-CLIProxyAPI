// Package deepai implements DeepAI Code desktop_auth OAuth and credential helpers.
package deepai

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// DefaultAuthOrigin hosts the browser desktop_auth page.
	DefaultAuthOrigin = "https://api.deepai.org"
	// DefaultAPIBaseURL is the model API origin (DeepAI Code defaults to api2).
	DefaultAPIBaseURL = "https://api2.deepai.org"
	// DefaultDesktopVersion is reported in beacon / proof payloads.
	DefaultDesktopVersion = "0.3.59"
	oauthTimeout          = 5 * time.Minute
)

// CallbackPayload is returned by the local desktop_auth loopback callback.
type CallbackPayload struct {
	Code      string `json:"code"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
	ErrorDesc string `json:"error_description,omitempty"`
}

// ExchangeResult is the desktop_auth exchange response.
type ExchangeResult struct {
	APIKey              string   `json:"api_key"`
	AccountID           string   `json:"account_id"`
	LegacyAccountIDs    []string `json:"legacy_account_ids"`
	ConnectToken        string   `json:"connect_token"`
	ConnectExpiresAt    string   `json:"connect_expires_at"`
	ConnectUnavailable  string   `json:"connect_unavailable"`
	Username            string   `json:"username"`
	IsPro               bool     `json:"is_pro"`
}

// PKCE holds a verifier/challenge pair for desktop_auth.
type PKCE struct {
	Verifier  string
	Challenge string
}

// GeneratePKCE creates an S256 PKCE pair.
func GeneratePKCE() (*PKCE, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("deepai: pkce entropy: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	return &PKCE{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}, nil
}

// ResolveAuthOrigin returns the browser auth origin (always api.deepai.org in production).
func ResolveAuthOrigin() string {
	if v := strings.TrimSpace(os.Getenv("DEEPAI_AUTH_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultAuthOrigin
}

// ResolveAPIBase returns the model API origin.
func ResolveAPIBase() string {
	if v := strings.TrimSpace(os.Getenv("DEEPAI_API_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	// Match DeepAI Code: T3CODE_DEEPAI_API2=false forces api.deepai.org.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("T3CODE_DEEPAI_API2")), "false") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("DEEPAI_API2")), "false") {
		return DefaultAuthOrigin
	}
	return DefaultAPIBaseURL
}

// ModelBase returns {origin}/deepai_code.
func ModelBase(apiBase string) string {
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if base == "" {
		base = ResolveAPIBase()
	}
	return base + "/deepai_code"
}

// BuildAuthURL constructs the desktop_auth authorize URL.
func BuildAuthURL(authOrigin string, port int, state, challenge string) string {
	origin := strings.TrimRight(strings.TrimSpace(authOrigin), "/")
	if origin == "" {
		origin = DefaultAuthOrigin
	}
	q := url.Values{}
	q.Set("state", state)
	q.Set("port", fmt.Sprintf("%d", port))
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	return origin + "/deepai_code/desktop_auth/?" + q.Encode()
}

// ExchangeCode swaps an authorization code for an api_key.
func ExchangeCode(ctx context.Context, apiBase, code, verifier string, httpClient *http.Client) (*ExchangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, fmt.Errorf("deepai: authorization code is required")
	}
	bodyObj := map[string]string{"code": code}
	if strings.TrimSpace(verifier) != "" {
		bodyObj["code_verifier"] = verifier
	}
	payload, errJSON := json.Marshal(bodyObj)
	if errJSON != nil {
		return nil, errJSON
	}

	base := ModelBase(apiBase)
	endpoints := []string{base + "/desktop_auth/exchange/v2/", base + "/desktop_auth/exchange/"}
	var lastErr error
	for i, endpoint := range endpoints {
		req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
		if errReq != nil {
			return nil, errReq
		}
		req.Header.Set("Content-Type", "application/json")
		resp, errDo := httpClient.Do(req)
		if errDo != nil {
			lastErr = errDo
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound && i == 0 {
			lastErr = fmt.Errorf("deepai: exchange v2 not found")
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("deepai: exchange status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			continue
		}
		var result ExchangeResult
		if errUnmarshal := json.Unmarshal(raw, &result); errUnmarshal != nil {
			return nil, fmt.Errorf("deepai: decode exchange: %w", errUnmarshal)
		}
		if strings.TrimSpace(result.APIKey) == "" {
			return nil, fmt.Errorf("deepai: exchange response missing api_key")
		}
		return &result, nil
	}
	if lastErr == nil {
		lastErr = errors.New("deepai: exchange failed")
	}
	return nil, lastErr
}

// OAuthServer handles local loopback callbacks for DeepAI desktop_auth.
type OAuthServer struct {
	server     *http.Server
	listener   net.Listener
	port       int
	expected   string
	resultChan chan *CallbackPayload
	errorChan  chan error
	mu         sync.Mutex
	running    bool
}

// NewOAuthServer creates a local loopback server for DeepAI OAuth.
func NewOAuthServer(port int, expectedState string) *OAuthServer {
	return &OAuthServer{
		port:       port,
		expected:   expectedState,
		resultChan: make(chan *CallbackPayload, 1),
		errorChan:  make(chan error, 1),
	}
}

// Start initiates the local HTTP server. Port 0 selects an ephemeral port.
func (s *OAuthServer) Start() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return s.port, nil
	}
	ln, errLn := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.port))
	if errLn != nil {
		return 0, fmt.Errorf("deepai: bind oauth callback: %w", errLn)
	}
	s.listener = ln
	s.port = ln.Addr().(*net.TCPAddr).Port

	mux := http.NewServeMux()
	mux.HandleFunc("/auth-callback", s.handleCallback)
	mux.HandleFunc("/callback", s.handleCallback)

	s.server = &http.Server{
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}
	s.running = true
	go func() {
		if errServe := s.server.Serve(ln); errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			log.Debugf("deepai oauth server error: %v", errServe)
			select {
			case s.errorChan <- errServe:
			default:
			}
		}
	}()
	return s.port, nil
}

// Stop gracefully stops the server.
func (s *OAuthServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return nil
	}
	s.running = false
	if s.server != nil {
		return s.server.Shutdown(ctx)
	}
	return nil
}

// WaitForCallbackWithContext waits for the browser callback, context cancel, or timeout.
func (s *OAuthServer) WaitForCallbackWithContext(ctx context.Context, timeout time.Duration) (*CallbackPayload, error) {
	if timeout <= 0 {
		timeout = oauthTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-s.resultChan:
		return res, nil
	case err := <-s.errorChan:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("deepai authentication timed out")
	}
}

func (s *OAuthServer) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	if errStr := strings.TrimSpace(q.Get("error")); errStr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		msg := errStr
		if desc != "" {
			msg = desc
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fmt.Sprintf(loginFailureHTML, html.EscapeString(msg))))
		s.emit(&CallbackPayload{Error: errStr, ErrorDesc: desc})
		return
	}
	payload := &CallbackPayload{
		Code:  strings.TrimSpace(q.Get("code")),
		State: strings.TrimSpace(q.Get("state")),
	}
	if payload.Code == "" || payload.State != s.expected {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(fmt.Sprintf(loginFailureHTML, "Invalid OAuth callback payload")))
		s.emit(&CallbackPayload{Error: "invalid_callback"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(loginSuccessHTML))
	s.emit(payload)
}

func (s *OAuthServer) emit(payload *CallbackPayload) {
	select {
	case s.resultChan <- payload:
	default:
	}
}

const loginSuccessHTML = `<!DOCTYPE html>
<html lang="en"><head><meta charset="UTF-8"><title>Authentication Successful</title>
<style>body{font-family:system-ui,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;background:#0f172a;color:#e2e8f0}
.card{background:#1e293b;padding:2rem 2.5rem;border-radius:12px;text-align:center;max-width:420px}
h1{margin:0 0 .75rem;font-size:1.4rem;color:#4ade80}p{margin:0;opacity:.85}</style></head>
<body><div class="card"><h1>DeepAI login success</h1><p>You can close this window and return to the terminal.</p></div></body></html>`

const loginFailureHTML = `<!DOCTYPE html>
<html lang="en"><head><meta charset="UTF-8"><title>Authentication Failed</title>
<style>body{font-family:system-ui,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;background:#0f172a;color:#e2e8f0}
.card{background:#1e293b;padding:2rem 2.5rem;border-radius:12px;text-align:center;max-width:420px}
h1{margin:0 0 .75rem;font-size:1.4rem;color:#f87171}p{margin:0;opacity:.85}</style></head>
<body><div class="card"><h1>DeepAI auth failed</h1><p>%s</p></div></body></html>`
