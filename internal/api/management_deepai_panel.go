package api

import (
	"strings"
)

// patchManagementHTMLForDeepAI injects DeepAI into the upstream CPAMC control panel.
// Call after patchManagementHTMLForCommandCode.
func patchManagementHTMLForDeepAI(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	out := string(raw)

	hasOAuthCard := strings.Contains(out, "kind:`builtin`,id:`deepai`") ||
		strings.Contains(out, `kind:"builtin",id:"deepai"`)
	if !hasOAuthCard {
		anchor := "kind:`builtin`,id:`commandcode`"
		if !strings.Contains(out, anchor) {
			anchor = "kind:`builtin`,id:`devin`"
		}
		if idx := strings.Index(out, anchor); idx >= 0 {
			// Find end of the anchor card object.
			end := strings.Index(out[idx:], "}")
			if end >= 0 {
				insertAt := idx + end + 1
				deepaiCard := ",{kind:`builtin`,id:`deepai`,label:`DeepAI`,titleKey:`auth_login.deepai_oauth_title`,icon:{light:xx,dark:Sx},flow:`browser`}"
				out = out[:insertAt] + deepaiCard + out[insertAt:]
			}
		}
	}

	out = ensureDeepAIInProviderSets(out)

	zhKeys := "deepai_oauth_title:`DeepAI Code 登录`,deepai_oauth_button:`开始 DeepAI 登录`,deepai_oauth_hint:`浏览器完成 DeepAI Code desktop_auth（也可 POST /v0/management/deepai-import 粘贴 api_key）。`,deepai_oauth_status_waiting:`等待 DeepAI 授权...`,deepai_oauth_status_success:`DeepAI 登录成功！`,deepai_oauth_status_error:`DeepAI 登录失败：`,deepai_oauth_start_error:`启动 DeepAI 登录失败：`"
	enKeys := "deepai_oauth_title:`DeepAI Code Login`,deepai_oauth_button:`Start DeepAI Login`,deepai_oauth_hint:`Complete DeepAI Code desktop_auth in the browser (or POST /v0/management/deepai-import with api_key).`,deepai_oauth_status_waiting:`Waiting for DeepAI authorization...`,deepai_oauth_status_success:`DeepAI login successful!`,deepai_oauth_status_error:`DeepAI login failed: `,deepai_oauth_start_error:`Failed to start DeepAI login: `"

	out = injectOnceIfMissing(
		out,
		"devin_oauth_title:`Devin OAuth`,devin_oauth_button:`开始 Devin 登录`",
		"devin_oauth_title:`Devin OAuth`,"+zhKeys+",devin_oauth_button:`开始 Devin 登录`",
		"deepai_oauth_title",
	)
	out = injectOnceIfMissing(
		out,
		"devin_oauth_title:`Devin OAuth`,devin_oauth_button:`Start Devin Login`",
		"devin_oauth_title:`Devin OAuth`,"+enKeys+",devin_oauth_button:`Start Devin Login`",
		"deepai_oauth_title",
	)
	if strings.Contains(out, "commandcode_oauth_title") && !strings.Contains(out, "deepai_oauth_title") {
		out = strings.Replace(out, "commandcode_oauth_title:", enKeys+",commandcode_oauth_title:", 1)
	}

	devinFilter := "{id:`devin`,label:`Devin`,patterns:[]}"
	deepaiFilter := "{id:`deepai`,label:`DeepAI`,patterns:[/^deepai\\//i,/glm-5\\.3/i,/deepseek-v4/i,/minimax-m3/i]}"
	if strings.Contains(out, devinFilter) && !strings.Contains(out, "{id:`deepai`,label:`DeepAI`") {
		out = strings.Replace(out, devinFilter, deepaiFilter+","+devinFilter, 1)
	}

	return []byte(out)
}

func ensureDeepAIInProviderSets(out string) string {
	replacements := [][2]string{
		{"[`codex`,`anthropic`,`antigravity`,`xai`,`devin`,`commandcode`]", "[`codex`,`anthropic`,`antigravity`,`xai`,`devin`,`commandcode`,`deepai`]"},
		{"[`codex`,`claude`,`antigravity`,`xai`,`devin`,`commandcode`]", "[`codex`,`claude`,`antigravity`,`xai`,`devin`,`commandcode`,`deepai`]"},
		{"[`codex`,`anthropic`,`antigravity`,`xai`,`devin`]", "[`codex`,`anthropic`,`antigravity`,`xai`,`devin`,`deepai`]"},
		{"[`codex`,`claude`,`antigravity`,`xai`,`devin`]", "[`codex`,`claude`,`antigravity`,`xai`,`devin`,`deepai`]"},
	}
	for _, pair := range replacements {
		if strings.Contains(out, pair[0]) && !strings.Contains(out, pair[1]) {
			out = strings.ReplaceAll(out, pair[0], pair[1])
		}
	}
	return out
}
