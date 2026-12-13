package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

//go:embed models/deepai_models.json
var embeddedDeepAIModelsJSON []byte

type deepAIModelsStore struct {
	mu       sync.RWMutex
	models   []*ModelInfo
	rawJSON  []byte
	revision uint64
}

var deepAICatalogStore = &deepAIModelsStore{}

func init() {
	if _, err := loadDeepAIModelsFromBytes(embeddedDeepAIModelsJSON, "embed"); err != nil {
		log.Warnf("registry: failed to parse embedded deepai_models.json (will rely on static fallback and remote refresh): %v", err)
	}
}

// GetDeepAIModels returns the active DeepAI model catalog.
func GetDeepAIModels() []*ModelInfo {
	deepAICatalogStore.mu.RLock()
	models := deepAICatalogStore.models
	deepAICatalogStore.mu.RUnlock()
	if len(models) > 0 {
		return cloneModelInfos(models)
	}
	return cloneModelInfos(staticDeepAIModels)
}

// GetDeepAIModelsRevision returns the revision counter of the DeepAI catalog.
func GetDeepAIModelsRevision() uint64 {
	deepAICatalogStore.mu.RLock()
	defer deepAICatalogStore.mu.RUnlock()
	return deepAICatalogStore.revision
}

// GetDeepAIModelsSnapshot returns a copy of raw JSON and current catalog revision.
func GetDeepAIModelsSnapshot() ([]byte, uint64) {
	deepAICatalogStore.mu.RLock()
	defer deepAICatalogStore.mu.RUnlock()
	return append([]byte(nil), deepAICatalogStore.rawJSON...), deepAICatalogStore.revision
}

func loadDeepAIModelsFromBytes(data []byte, source string) (bool, error) {
	models, err := ValidateDeepAIModelsJSON(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}
	clonedData := append([]byte(nil), data...)
	deepAICatalogStore.mu.Lock()
	if bytes.Equal(deepAICatalogStore.rawJSON, clonedData) {
		deepAICatalogStore.mu.Unlock()
		return false, nil
	}
	deepAICatalogStore.models = models
	deepAICatalogStore.rawJSON = clonedData
	deepAICatalogStore.revision++
	deepAICatalogStore.mu.Unlock()
	return true, nil
}

type deepAIProviderModelsPayload struct {
	Object string                   `json:"object"`
	Data   []deepAIProviderModelRaw `json:"data"`
}

type deepAIProviderModelRaw struct {
	ID                 string   `json:"id"`
	Object             string   `json:"object"`
	Created            int64    `json:"created"`
	OwnedBy            string   `json:"owned_by"`
	Name               string   `json:"name"`
	DisplayName        string   `json:"display_name"`
	ContextLength      int      `json:"context_length"`
	ContextWindow      int      `json:"contextWindow"`
	MaxTokens          int      `json:"maxTokens"`
	MaxCompletionTokens int     `json:"max_completion_tokens"`
	Input              any      `json:"input"`
	SupportedEndpoints []string `json:"supported_endpoints"`
}

type deepAIModelsFilePayload struct {
	DeepAI []*ModelInfo `json:"deepai,omitempty"`
	Models []*ModelInfo `json:"models,omitempty"`
}

// ValidateDeepAIModelsJSON parses provider list / {deepai:[]} / array payloads.
func ValidateDeepAIModelsJSON(data []byte) ([]*ModelInfo, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty DeepAI models payload")
	}

	var providerPayload deepAIProviderModelsPayload
	if err := json.Unmarshal(trimmed, &providerPayload); err == nil && len(providerPayload.Data) > 0 {
		out := make([]*ModelInfo, 0, len(providerPayload.Data))
		seen := make(map[string]struct{}, len(providerPayload.Data))
		for _, raw := range providerPayload.Data {
			info := deepAIModelInfoFromProvider(raw)
			if info == nil {
				continue
			}
			id := strings.TrimSpace(info.ID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, info)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("DeepAI provider models payload contained no usable models")
		}
		return out, nil
	}

	var envelope deepAIModelsFilePayload
	if err := json.Unmarshal(trimmed, &envelope); err == nil {
		candidates := envelope.DeepAI
		if len(candidates) == 0 {
			candidates = envelope.Models
		}
		if len(candidates) > 0 {
			return normalizeDeepAIModelInfos(candidates)
		}
	}

	var direct []*ModelInfo
	if err := json.Unmarshal(trimmed, &direct); err == nil && len(direct) > 0 {
		return normalizeDeepAIModelInfos(direct)
	}
	return nil, fmt.Errorf("unrecognized DeepAI models payload")
}

func normalizeDeepAIModelInfos(in []*ModelInfo) ([]*ModelInfo, error) {
	out := make([]*ModelInfo, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, m := range in {
		if m == nil {
			continue
		}
		id := ensureDeepAIModelID(strings.TrimSpace(m.ID))
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		cloned := cloneModelInfo(m)
		cloned.ID = id
		if cloned.Object == "" {
			cloned.Object = "model"
		}
		if cloned.OwnedBy == "" {
			cloned.OwnedBy = "deepai"
		}
		cloned.Type = "deepai"
		if cloned.DisplayName == "" {
			cloned.DisplayName = deepAIDisplayName(id)
		}
		if cloned.ContextLength <= 0 {
			cloned.ContextLength = 1000000
		}
		if cloned.InputTokenLimit <= 0 {
			cloned.InputTokenLimit = cloned.ContextLength
		}
		if cloned.OutputTokenLimit <= 0 {
			cloned.OutputTokenLimit = 65536
		}
		if cloned.MaxCompletionTokens <= 0 {
			cloned.MaxCompletionTokens = cloned.OutputTokenLimit
		}
		if len(cloned.SupportedEndpoints) == 0 {
			cloned.SupportedEndpoints = []string{"/chat/completions"}
		}
		if len(cloned.SupportedInputModalities) == 0 {
			cloned.SupportedInputModalities = []string{"text"}
		}
		if len(cloned.SupportedOutputModalities) == 0 {
			cloned.SupportedOutputModalities = []string{"text"}
		}
		if len(cloned.SupportedGenerationMethods) == 0 {
			cloned.SupportedGenerationMethods = []string{"generateContent"}
		}
		out = append(out, cloned)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("DeepAI models payload contained no usable models")
	}
	return out, nil
}

func deepAIModelInfoFromProvider(raw deepAIProviderModelRaw) *ModelInfo {
	id := ensureDeepAIModelID(strings.TrimSpace(raw.ID))
	if id == "" {
		return nil
	}
	display := strings.TrimSpace(raw.DisplayName)
	if display == "" {
		display = strings.TrimSpace(raw.Name)
	}
	if display == "" {
		display = deepAIDisplayName(id)
	}
	ctxLen := raw.ContextLength
	if ctxLen <= 0 {
		ctxLen = raw.ContextWindow
	}
	outTokens := raw.MaxCompletionTokens
	if outTokens <= 0 {
		outTokens = raw.MaxTokens
	}
	info := &ModelInfo{
		ID:                         id,
		Object:                     "model",
		Created:                    raw.Created,
		OwnedBy:                    firstNonEmptyString(strings.TrimSpace(raw.OwnedBy), "deepai"),
		Type:                       "deepai",
		DisplayName:                display,
		ContextLength:              ctxLen,
		MaxCompletionTokens:        outTokens,
		InputTokenLimit:            ctxLen,
		OutputTokenLimit:           outTokens,
		SupportedEndpoints:         append([]string(nil), raw.SupportedEndpoints...),
		SupportedInputModalities:   deepAIInputModalities(raw.Input),
		SupportedOutputModalities:  []string{"text"},
		SupportedGenerationMethods: []string{"generateContent"},
	}
	if info.ContextLength <= 0 {
		info.ContextLength = 1000000
		info.InputTokenLimit = info.ContextLength
	}
	if info.MaxCompletionTokens <= 0 {
		info.MaxCompletionTokens = 65536
		info.OutputTokenLimit = info.MaxCompletionTokens
	}
	if len(info.SupportedEndpoints) == 0 {
		info.SupportedEndpoints = []string{"/chat/completions"}
	}
	return info
}

func deepAIInputModalities(input any) []string {
	switch v := input.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		if len(out) > 0 {
			return out
		}
	case []string:
		if len(v) > 0 {
			return append([]string(nil), v...)
		}
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{strings.TrimSpace(v)}
		}
	}
	return []string{"text"}
}

func ensureDeepAIModelID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	lower := strings.ToLower(id)
	if strings.HasPrefix(lower, "deepai/") || strings.HasPrefix(lower, "deepai-code/") || strings.HasPrefix(lower, "deepai_code/") {
		return id
	}
	return "deepai/" + id
}

func deepAIDisplayName(id string) string {
	base := id
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	parts := strings.FieldsFunc(base, func(r rune) bool { return r == '-' || r == '_' })
	for i, p := range parts {
		if p == "" {
			continue
		}
		if strings.ToUpper(p) == p && len(p) <= 3 {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

// UpdateDeepAIModelsFromRemote fetches {apiBase}/deepai_code/models and refreshes the catalog.
// Lane headers mirror deepaiauth.ApplyLaneHeaders without importing that package (avoids an import cycle
// through config → registry → auth).
func UpdateDeepAIModelsFromRemote(ctx context.Context, apiBase, apiKey string, httpClient *http.Client) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if apiBase == "" {
		apiBase = deepAIDefaultAPIBase()
	}
	url := apiBase + "/deepai_code/models"
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if errReq != nil {
		return errReq
	}
	applyDeepAILaneHeaders(req, apiKey)
	resp, errDo := httpClient.Do(req)
	if errDo != nil {
		return errDo
	}
	defer resp.Body.Close()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if errRead != nil {
		return errRead
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("deepai models: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	// Prefer OpenAI-style list; also accept a raw catalog array of {id,name,contextWindow,...}.
	if _, err := ValidateDeepAIModelsJSON(raw); err == nil {
		_, errLoad := loadDeepAIModelsFromBytes(raw, "remote")
		return errLoad
	}

	var catalog []deepAIProviderModelRaw
	if err := json.Unmarshal(bytes.TrimSpace(raw), &catalog); err != nil {
		return fmt.Errorf("deepai models: decode catalog: %w", err)
	}
	wrapped, errWrap := json.Marshal(deepAIProviderModelsPayload{Object: "list", Data: catalog})
	if errWrap != nil {
		return errWrap
	}
	_, errLoad := loadDeepAIModelsFromBytes(wrapped, "remote")
	return errLoad
}

func deepAIDefaultAPIBase() string {
	if v := strings.TrimSpace(os.Getenv("DEEPAI_API_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("T3CODE_DEEPAI_API2")), "false") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("DEEPAI_API2")), "false") {
		return "https://api.deepai.org"
	}
	return "https://api2.deepai.org"
}

func applyDeepAILaneHeaders(req *http.Request, apiKey string) {
	if req == nil {
		return
	}
	req.Header.Set("X-DeepAI-Code-Theos", "9")
	req.Header.Set("X-DeepAI-Code-Instance", deepAICatalogInstanceID())
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Api-Key", apiKey)
	}
}

var (
	deepAICatalogInstanceOnce sync.Once
	deepAICatalogInstance     string
)

func deepAICatalogInstanceID() string {
	deepAICatalogInstanceOnce.Do(func() {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			deepAICatalogInstance = fmt.Sprintf("%d", time.Now().UnixNano())
			return
		}
		deepAICatalogInstance = hex.EncodeToString(raw)
	})
	return deepAICatalogInstance
}

// staticDeepAIModels is the last-resort hardcoded fallback if embed/remote catalogs are unavailable.
var staticDeepAIModels = []*ModelInfo{
	{
		ID:                         "deepai/glm-5.3-flash",
		Object:                     "model",
		Created:                    1765000000,
		OwnedBy:                    "deepai",
		Type:                       "deepai",
		DisplayName:                "GLM-5.3 Flash",
		ContextLength:              1048576,
		MaxCompletionTokens:        65536,
		InputTokenLimit:            1048576,
		OutputTokenLimit:           65536,
		SupportedEndpoints:         []string{"/chat/completions"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
		SupportedGenerationMethods: []string{"generateContent"},
	},
	{
		ID:                         "deepai/deepseek-v4.1-flash",
		Object:                     "model",
		Created:                    1765000000,
		OwnedBy:                    "deepai",
		Type:                       "deepai",
		DisplayName:                "DeepSeek V4.1 Flash",
		ContextLength:              1000000,
		MaxCompletionTokens:        65536,
		InputTokenLimit:            1000000,
		OutputTokenLimit:           65536,
		SupportedEndpoints:         []string{"/chat/completions"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
		SupportedGenerationMethods: []string{"generateContent"},
	},
	{
		ID:                         "deepai/deepseek-v4.1-flash-fast",
		Object:                     "model",
		Created:                    1765000000,
		OwnedBy:                    "deepai",
		Type:                       "deepai",
		DisplayName:                "DeepSeek V4.1 Flash Fast",
		ContextLength:              1000000,
		MaxCompletionTokens:        65536,
		InputTokenLimit:            1000000,
		OutputTokenLimit:           65536,
		SupportedEndpoints:         []string{"/chat/completions"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
		SupportedGenerationMethods: []string{"generateContent"},
	},
	{
		ID:                         "deepai/minimax-m3",
		Object:                     "model",
		Created:                    1765000000,
		OwnedBy:                    "deepai",
		Type:                       "deepai",
		DisplayName:                "MiniMax M3",
		ContextLength:              1000000,
		MaxCompletionTokens:        65536,
		InputTokenLimit:            1000000,
		OutputTokenLimit:           65536,
		SupportedEndpoints:         []string{"/chat/completions"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
		SupportedGenerationMethods: []string{"generateContent"},
	},
}
