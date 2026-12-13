package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	deepaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deepai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	log "github.com/sirupsen/logrus"
)

// DeepAICallbackPayload is written by /deepai/callback (or /auth-callback) for pending sessions.
type DeepAICallbackPayload struct {
	Code      string `json:"code"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
	ErrorDesc string `json:"error_description,omitempty"`
}

type deepAIPendingPKCE struct {
	State    string `json:"state"`
	Verifier string `json:"verifier"`
	APIBase  string `json:"api_base,omitempty"`
}

// ImportDeepAIAPIKey saves a manually provided DeepAI API key.
// Prefer this path for remote Management UI deployments.
func (h *Handler) ImportDeepAIAPIKey(c *gin.Context) {
	var body struct {
		APIKey    string `json:"api_key"`
		APIKeyAlt string `json:"apiKey"`
		Username  string `json:"username"`
		AccountID string `json:"account_id"`
		BaseURL   string `json:"base_url"`
	}
	if c.Request != nil && c.Request.Body != nil {
		_ = c.ShouldBindJSON(&body)
	}
	apiKey := strings.TrimSpace(firstNonEmpty(body.APIKey, body.APIKeyAlt, c.Query("api_key"), c.Query("apiKey")))
	if apiKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "api_key is required",
			"hint":  "Paste an Api-Key from DeepAI Code, or run --deepai-login on a machine with a browser.",
		})
		return
	}
	apiBase := strings.TrimSpace(firstNonEmpty(body.BaseURL, c.Query("base_url")))
	if apiBase == "" {
		apiBase = deepaiauth.ResolveAPIBase()
	}
	username := strings.TrimSpace(firstNonEmpty(body.Username, c.Query("username")))
	accountID := strings.TrimSpace(firstNonEmpty(body.AccountID, c.Query("account_id")))
	record, errRecord := deepaiauth.CreateAuthRecordFromAPIKey(apiKey, username, accountID, apiBase)
	if errRecord != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errRecord.Error()})
		return
	}

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	RegisterOAuthSession(state, "deepai")

	ctx := PopulateAuthContext(context.Background(), c)
	savedPath, errSave := h.saveTokenRecord(ctx, record)
	if errSave != nil {
		SetOAuthSessionError(state, "Failed to save authentication tokens")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save authentication tokens"})
		return
	}
	CompleteOAuthSession(state)
	c.JSON(http.StatusOK, gin.H{
		"status":   "ok",
		"url":      deepaiauth.ResolveAuthOrigin() + "/deepai_code/desktop_auth/",
		"state":    state,
		"path":     savedPath,
		"filename": record.FileName,
		"label":    record.Label,
	})
}

// RequestDeepAIToken starts DeepAI desktop_auth for Management / TUI.
// Full PKCE browser login is most reliable via CLI --deepai-login; API key import is preferred for remote hosts.
func (h *Handler) RequestDeepAIToken(c *gin.Context) {
	cfg := h.configSnapshot()
	if h == nil || cfg == nil || cfg.Port <= 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "server port is not configured"})
		return
	}

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	pkce, errPKCE := deepaiauth.GeneratePKCE()
	if errPKCE != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE"})
		return
	}

	authOrigin := deepaiauth.ResolveAuthOrigin()
	apiBase := deepaiauth.ResolveAPIBase()
	authURL := deepaiauth.BuildAuthURL(authOrigin, cfg.Port, state, pkce.Challenge)

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	RegisterOAuthSessionWithProxy(state, "deepai", sessionProxyURL)

	authDir := cfg.AuthDir
	if errPending := writeDeepAIPendingPKCE(authDir, state, &deepAIPendingPKCE{
		State:    state,
		Verifier: pkce.Verifier,
		APIBase:  apiBase,
	}); errPending != nil {
		SetOAuthSessionError(state, "Failed to store PKCE verifier")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store PKCE verifier"})
		return
	}

	ctx := PopulateAuthContext(context.Background(), c)
	go h.completeDeepAIOAuth(ctx, authDir, state)
	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
		"url":    authURL,
		"state":  state,
		"hint":   "Prefer --deepai-login or paste api_key via deepai-import. Loopback callback: /deepai/callback or /auth-callback on this proxy port.",
	})
}

func (h *Handler) completeDeepAIOAuth(ctx context.Context, authDir, state string) {
	sessionProxyURL := GetOAuthSessionProxyURL(state)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	go watchOAuthSessionCancel(ctx, cancel, state, "deepai")

	waitFile := filepath.Join(authDir, fmt.Sprintf(".oauth-deepai-%s.oauth", state))
	pendingFile := filepath.Join(authDir, fmt.Sprintf(".oauth-deepai-%s.pending", state))
	defer func() {
		if errRemove := os.Remove(waitFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warn("failed to remove DeepAI OAuth callback file")
		}
		if errRemove := os.Remove(pendingFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warn("failed to remove DeepAI OAuth pending file")
		}
	}()

	pending, errPending := readDeepAIPendingPKCE(pendingFile)
	if errPending != nil || pending == nil || strings.TrimSpace(pending.Verifier) == "" {
		if IsOAuthSessionPending(state, "deepai") {
			SetOAuthSessionError(state, "Missing PKCE verifier for DeepAI session")
		}
		return
	}

	result, errWait := waitDeepAIOAuthCallback(ctx, waitFile, state)
	if errWait != nil {
		if IsOAuthSessionPending(state, "deepai") {
			SetOAuthSessionError(state, errWait.Error())
		}
		return
	}
	if !IsOAuthSessionPending(state, "deepai") {
		return
	}
	if result.State != state {
		SetOAuthSessionError(state, "State code error")
		return
	}
	if result.Error != "" {
		msg := result.Error
		if result.ErrorDesc != "" {
			msg = result.ErrorDesc
		}
		SetOAuthSessionError(state, msg)
		return
	}
	if strings.TrimSpace(result.Code) == "" {
		SetOAuthSessionError(state, "Missing authorization code from DeepAI callback")
		return
	}

	apiBase := strings.TrimSpace(pending.APIBase)
	if apiBase == "" {
		apiBase = deepaiauth.ResolveAPIBase()
	}
	exchanged, errExchange := deepaiauth.ExchangeCode(ctx, apiBase, result.Code, pending.Verifier, nil)
	if errExchange != nil {
		if IsOAuthSessionPending(state, "deepai") {
			SetOAuthSessionError(state, errExchange.Error())
		}
		return
	}
	record, errRecord := deepaiauth.CreateAuthRecord(exchanged, apiBase)
	if errRecord != nil {
		if IsOAuthSessionPending(state, "deepai") {
			SetOAuthSessionError(state, "Failed to create DeepAI authentication record")
		}
		return
	}
	applySessionProxyToAuthRecord(record, sessionProxyURL)
	if errGuard := claimOAuthSessionCommit(state, "deepai"); errGuard != nil {
		return
	}
	if _, errSave := h.saveTokenRecord(ctx, record); errSave != nil {
		FailOAuthSessionCommit(state, "Failed to save authentication tokens")
		return
	}
	CompleteOAuthSession(state)
	log.Info("DeepAI authentication successful")
}

func waitDeepAIOAuthCallback(ctx context.Context, path, state string) (*DeepAICallbackPayload, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !IsOAuthSessionPending(state, "deepai") {
			return nil, errOAuthSessionNotPending
		}
		if ctx.Err() != nil {
			return nil, errors.New("Timeout waiting for OAuth callback")
		}
		data, errRead := os.ReadFile(path)
		if errRead == nil {
			var result DeepAICallbackPayload
			if errDecode := json.Unmarshal(data, &result); errDecode != nil {
				return nil, errors.New("Invalid OAuth callback")
			}
			return &result, nil
		}
		if !errors.Is(errRead, os.ErrNotExist) {
			return nil, errors.New("Failed to read OAuth callback")
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("Timeout waiting for OAuth callback")
		case <-ticker.C:
		}
	}
}

// WriteDeepAIOAuthCallbackFile persists a desktop_auth callback for a pending session.
func WriteDeepAIOAuthCallbackFile(authDir, state string, payload *DeepAICallbackPayload) (string, error) {
	if payload == nil {
		return "", fmt.Errorf("callback payload is nil")
	}
	if err := ValidateOAuthState(state); err != nil {
		return "", err
	}
	if !IsOAuthSessionPending(state, "deepai") {
		return "", errOAuthSessionNotPending
	}
	if strings.TrimSpace(authDir) == "" {
		return "", fmt.Errorf("auth dir is empty")
	}
	payload.State = strings.TrimSpace(state)
	fileName := fmt.Sprintf(".oauth-deepai-%s.oauth", state)
	filePath := filepath.Join(authDir, fileName)
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		return "", fmt.Errorf("create oauth callback dir: %w", err)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal oauth callback payload: %w", err)
	}
	tmp, errCreate := os.CreateTemp(authDir, ".oauth-callback-*")
	if errCreate != nil {
		return "", fmt.Errorf("create oauth callback file: %w", errCreate)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()
	if _, errWrite := tmp.Write(data); errWrite != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write oauth callback file: %w", errWrite)
	}
	if errClose := tmp.Close(); errClose != nil {
		return "", fmt.Errorf("close oauth callback file: %w", errClose)
	}
	if errRename := os.Rename(tmpPath, filePath); errRename != nil {
		return "", fmt.Errorf("publish oauth callback file: %w", errRename)
	}
	return filePath, nil
}

func writeDeepAIPendingPKCE(authDir, state string, pending *deepAIPendingPKCE) error {
	if pending == nil {
		return fmt.Errorf("pending pkce is nil")
	}
	if strings.TrimSpace(authDir) == "" {
		return fmt.Errorf("auth dir is empty")
	}
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	path := filepath.Join(authDir, fmt.Sprintf(".oauth-deepai-%s.pending", state))
	return os.WriteFile(path, data, 0o600)
}

func readDeepAIPendingPKCE(path string) (*deepAIPendingPKCE, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var pending deepAIPendingPKCE
	if errDecode := json.Unmarshal(data, &pending); errDecode != nil {
		return nil, errDecode
	}
	return &pending, nil
}
