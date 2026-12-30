package cmd

import (
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// newAuthManager creates a new authentication manager instance with all supported
// authenticators and a file-based token store. It initializes authenticators for
// Codex, Claude, Antigravity, Kimi, xAI, Devin, Meta, Command Code, and DeepAI providers.
//
// Returns:
//   - *sdkAuth.Manager: A configured authentication manager instance
func newAuthManager() *sdkAuth.Manager {
	return sdkAuth.NewDefaultManager(sdkAuth.GetTokenStore())
}
