package deepai

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// CreateAuthRecord builds a DeepAI OAuth credential record from an exchange result.
func CreateAuthRecord(result *ExchangeResult, apiBase string) (*coreauth.Auth, error) {
	if result == nil || strings.TrimSpace(result.APIKey) == "" {
		return nil, fmt.Errorf("deepai: api key is required")
	}
	apiKey := strings.TrimSpace(result.APIKey)
	username := strings.TrimSpace(result.Username)
	accountID := strings.TrimSpace(result.AccountID)
	if apiBase == "" {
		apiBase = ResolveAPIBase()
	}
	apiBase = strings.TrimRight(apiBase, "/")

	identifier := username
	if identifier == "" {
		identifier = accountID
	}
	if identifier == "" {
		digest := sha256.Sum256([]byte(apiKey))
		identifier = fmt.Sprintf("user-%x", digest[:8])
	}
	fileIdentifier := sanitizeFileIdentifier(identifier)
	fileName := fmt.Sprintf("deepai-%s.json", fileIdentifier)
	label := fmt.Sprintf("DeepAI (%s)", identifier)
	if result.IsPro {
		label = fmt.Sprintf("DeepAI Pro (%s)", identifier)
	}

	attributes := map[string]string{
		"api_key":   apiKey,
		"base_url":  apiBase,
		"auth_kind": "oauth",
		"username":  username,
		"account_id": accountID,
	}
	metadata := map[string]any{
		"type":             "deepai",
		"api_key":          apiKey,
		"base_url":         apiBase,
		"auth_kind":        "oauth",
		"username":         username,
		"account_id":       accountID,
		"is_pro":           result.IsPro,
		"authenticated_at": time.Now().UTC().Format(time.RFC3339),
	}
	if token := strings.TrimSpace(result.ConnectToken); token != "" {
		metadata["connect_token"] = token
		attributes["connect_token"] = token
	}
	if exp := strings.TrimSpace(result.ConnectExpiresAt); exp != "" {
		metadata["connect_expires_at"] = exp
	}
	if unavailable := strings.TrimSpace(result.ConnectUnavailable); unavailable != "" {
		metadata["connect_unavailable"] = unavailable
	}
	if len(result.LegacyAccountIDs) > 0 {
		metadata["legacy_account_ids"] = result.LegacyAccountIDs
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   "deepai",
		FileName:   fileName,
		Label:      label,
		Status:     coreauth.StatusActive,
		Attributes: attributes,
		Metadata:   metadata,
	}, nil
}

// CreateAuthRecordFromAPIKey builds a credential from a manually provided API key.
func CreateAuthRecordFromAPIKey(apiKey, username, accountID, apiBase string) (*coreauth.Auth, error) {
	return CreateAuthRecord(&ExchangeResult{
		APIKey:    apiKey,
		Username:  username,
		AccountID: accountID,
	}, apiBase)
}

// CredentialFileName returns a stable auth filename for a user identifier.
func CredentialFileName(username, accountID string) string {
	identifier := strings.TrimSpace(username)
	if identifier == "" {
		identifier = strings.TrimSpace(accountID)
	}
	if identifier == "" {
		return "deepai-oauth.json"
	}
	return fmt.Sprintf("deepai-%s.json", sanitizeFileIdentifier(identifier))
}

func sanitizeFileIdentifier(identifier string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '@' {
			return r
		}
		return '_'
	}, identifier)
	if safe == "" || safe != identifier || len(safe) > 160 {
		digest := sha256.Sum256([]byte(identifier))
		return fmt.Sprintf("user-%x", digest[:8])
	}
	return safe
}
