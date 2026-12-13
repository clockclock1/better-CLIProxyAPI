package auth

import (
	"context"
	"fmt"
	"strings"
	"time"

	deepaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deepai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// DeepAIAuthenticator implements browser desktop_auth OAuth for DeepAI Code.
type DeepAIAuthenticator struct {
	CallbackPort int
	AuthOrigin   string
	APIBase      string
}

// NewDeepAIAuthenticator constructs a DeepAI authenticator.
func NewDeepAIAuthenticator() *DeepAIAuthenticator {
	return &DeepAIAuthenticator{CallbackPort: 0}
}

// Provider returns the provider key for DeepAI.
func (a *DeepAIAuthenticator) Provider() string {
	return "deepai"
}

// RefreshLead disables scheduled refresh; DeepAI API keys do not expire via OAuth refresh.
func (a *DeepAIAuthenticator) RefreshLead() *time.Duration {
	return nil
}

// Login launches the browser desktop_auth flow and returns a persisted auth record.
func (a *DeepAIAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}

	authOrigin := strings.TrimSpace(a.AuthOrigin)
	if authOrigin == "" {
		authOrigin = deepaiauth.ResolveAuthOrigin()
	}
	apiBase := strings.TrimSpace(a.APIBase)
	if apiBase == "" {
		apiBase = deepaiauth.ResolveAPIBase()
	}

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		return nil, fmt.Errorf("deepai state generation failed: %w", errState)
	}
	pkce, errPKCE := deepaiauth.GeneratePKCE()
	if errPKCE != nil {
		return nil, errPKCE
	}

	callbackPort := a.CallbackPort
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
	}
	oauthServer := deepaiauth.NewOAuthServer(callbackPort, state)
	actualPort, errStart := oauthServer.Start()
	if errStart != nil {
		return nil, fmt.Errorf("failed to start deepai oauth callback server: %w", errStart)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = oauthServer.Stop(stopCtx)
	}()

	authURL := deepaiauth.BuildAuthURL(authOrigin, actualPort, state, pkce.Challenge)
	fmt.Println("Starting DeepAI authentication...")
	fmt.Printf("\nTo authenticate, please visit:\n%s\n\n", authURL)

	if opts.NoBrowser {
		if opts.Prompt == nil {
			return nil, fmt.Errorf("deepai authentication in no-browser mode requires an interactive prompt")
		}
		util.PrintSSHTunnelInstructions(actualPort)
		fmt.Println("Waiting for authorization callback...")
	} else if !browser.IsAvailable() {
		log.Warn("No browser available; please open the URL manually")
		util.PrintSSHTunnelInstructions(actualPort)
	} else if errOpen := browser.OpenURL(authURL); errOpen != nil {
		log.Warnf("Failed to open browser automatically: %v", errOpen)
		util.PrintSSHTunnelInstructions(actualPort)
	} else {
		fmt.Println("Browser opened automatically.")
	}

	fmt.Println("Waiting for authorization...")
	result, errWait := oauthServer.WaitForCallbackWithContext(ctx, 5*time.Minute)
	if errWait != nil {
		return nil, fmt.Errorf("deepai: %w", errWait)
	}
	if result.Error != "" {
		msg := result.Error
		if result.ErrorDesc != "" {
			msg = result.ErrorDesc
		}
		return nil, fmt.Errorf("deepai oauth error: %s", msg)
	}

	exchanged, errExchange := deepaiauth.ExchangeCode(ctx, apiBase, result.Code, pkce.Verifier, nil)
	if errExchange != nil {
		return nil, errExchange
	}
	record, errRecord := deepaiauth.CreateAuthRecord(exchanged, apiBase)
	if errRecord != nil {
		return nil, errRecord
	}
	fmt.Println("DeepAI authentication successful")
	return record, nil
}
