package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	deepaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deepai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var (
	_ cliproxyauth.ProviderExecutor = (*DeepAIExecutor)(nil)
)

const deepAIStreamKeepAlive = 15 * time.Second

// DeepAIExecutor routes OpenAI-compatible chat requests through DeepAI Code
// (/deepai_code/chat/completions).
type DeepAIExecutor struct {
	cfg *config.Config
}

// NewDeepAIExecutor constructs a DeepAI Code executor.
func NewDeepAIExecutor(cfg *config.Config) *DeepAIExecutor {
	return &DeepAIExecutor{cfg: cfg}
}

func (e *DeepAIExecutor) Identifier() string { return "deepai" }

func (e *DeepAIExecutor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatOpenAI
}

func (e *DeepAIExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	_, apiKey := deepaiCreds(auth)
	deepaiauth.ApplyLaneHeaders(req, apiKey)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

func (e *DeepAIExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("deepai executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

func (e *DeepAIExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

func (e *DeepAIExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, statusErr{code: http.StatusNotImplemented, msg: "deepai: count tokens not supported"}
}

func (e *DeepAIExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	parsedThinking := thinking.ParseSuffix(req.Model)
	baseModel := parsedThinking.ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := deepaiCreds(auth)
	if apiKey == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "deepai executor: missing API key"}
		return resp, err
	}

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FormatOpenAI

	wireModel := stripDeepAIModelPrefix(baseModel)
	translated := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, false)
	if len(translated) == 0 {
		translated = req.Payload
	}
	translated = helps.SetStringIfDifferent(translated, "model", wireModel)
	translated, _ = sjson.SetBytes(translated, "stream", false)

	httpResp, body, errDo := e.doDeepAIChat(ctx, auth, baseURL, apiKey, wireModel, translated, false, reporter, false, req, opts)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("deepai executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		err = statusErr{code: httpResp.StatusCode, msg: string(body)}
		return resp, err
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	reporter.ObserveResponseModel(body)
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))

	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, body, &param)
	if len(out) == 0 {
		out = body
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *DeepAIExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	parsedThinking := thinking.ParseSuffix(req.Model)
	baseModel := parsedThinking.ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := deepaiCreds(auth)
	if apiKey == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "deepai executor: missing API key"}
		return nil, err
	}

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FormatOpenAI

	wireModel := stripDeepAIModelPrefix(baseModel)
	translated := sdktranslator.TranslateRequest(from, to, baseModel, req.Payload, true)
	if len(translated) == 0 {
		translated = req.Payload
	}
	translated = helps.SetStringIfDifferent(translated, "model", wireModel)
	translated, _ = sjson.SetBytes(translated, "stream", true)

	httpResp, errBody, errDo := e.doDeepAIChat(ctx, auth, baseURL, apiKey, wireModel, translated, true, reporter, true, req, opts)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return nil, errDo
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.AppendAPIResponseChunk(ctx, e.cfg, errBody)
		_ = httpResp.Body.Close()
		err = statusErr{code: httpResp.StatusCode, msg: string(errBody)}
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("deepai executor: close response body error: %v", errClose)
			}
		}()
		var param any
		emitOpenAI := func(openaiChunk []byte) bool {
			streamLine := append([]byte("data: "), openaiChunk...)
			chunks := sdktranslator.TranslateStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, streamLine, &param)
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					return false
				}
			}
			return true
		}
		emitDone := func() {
			doneLine := []byte("data: [DONE]")
			chunks := sdktranslator.TranslateStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, doneLine, &param)
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					return
				}
			}
		}
		streamDeepAIOpenAI(ctx, httpResp.Body, emitOpenAI, emitDone, reporter, out)
	}()

	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *DeepAIExecutor) doDeepAIChat(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	baseURL, apiKey, wireModel string,
	openaiPayload []byte,
	stream bool,
	reporter *helps.UsageReporter,
	roundTripOnly bool,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (*http.Response, []byte, error) {
	body := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), wireModel, sdktranslator.FormatOpenAI.String(), "", openaiPayload, req, opts)(openaiPayload)
	url := strings.TrimRight(baseURL, "/") + "/deepai_code/chat/completions"

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	checkInHeaders, _ := deepaiauth.EnsureCheckedIn(ctx, baseURL, apiKey, httpClient)
	proof := deepaiauth.CallProofHeader(ctx, body)

	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		return nil, nil, errReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream, application/json")
	}
	deepaiauth.ApplyLaneHeaders(httpReq, apiKey)
	if strings.TrimSpace(apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range checkInHeaders {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			httpReq.Header.Set(k, v)
		}
	}
	if proof != "" {
		httpReq.Header.Set("X-DeepAI-Code-Proof", proof)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	if roundTripOnly {
		httpClient = reporter.TrackHTTPClientRoundTripOnly(httpClient)
	} else {
		httpClient = reporter.TrackHTTPClient(httpClient)
	}
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		return nil, nil, errDo
	}
	if httpResp.StatusCode >= 200 && httpResp.StatusCode < 300 && stream {
		return httpResp, nil, nil
	}
	respBody, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil && httpResp.StatusCode >= 200 && httpResp.StatusCode < 300 {
		_ = httpResp.Body.Close()
		return nil, nil, errRead
	}
	if stream {
		// Error path for streaming: caller closes after reading err body.
		_ = httpResp.Body.Close()
		httpResp.Body = io.NopCloser(bytes.NewReader(respBody))
		return httpResp, respBody, nil
	}
	// Non-stream: replace body so deferred Close still works, return bytes.
	_ = httpResp.Body.Close()
	httpResp.Body = io.NopCloser(bytes.NewReader(respBody))
	return httpResp, respBody, nil
}

func streamDeepAIOpenAI(
	ctx context.Context,
	body io.Reader,
	emit func([]byte) bool,
	emitDone func(),
	reporter *helps.UsageReporter,
	out chan<- cliproxyexecutor.StreamChunk,
) {
	type lineResult struct {
		line []byte
		err  error
	}
	lines := make(chan lineResult, 8)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(nil, 52_428_800)
		for scanner.Scan() {
			dup := append([]byte(nil), scanner.Bytes()...)
			select {
			case lines <- lineResult{line: dup}:
			case <-ctx.Done():
				return
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			select {
			case lines <- lineResult{err: errScan}:
			case <-ctx.Done():
			}
		}
	}()

	ticker := time.NewTicker(deepAIStreamKeepAlive)
	defer ticker.Stop()
	sawDone := false
	var lastUsage []byte

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			keepalive := []byte(`{"id":"chatcmpl-keepalive","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":""},"finish_reason":null}]}`)
			if !emit(keepalive) {
				return
			}
		case lr, ok := <-lines:
			if !ok {
				if lastUsage != nil {
					reporter.Publish(ctx, helps.ParseOpenAIUsage(lastUsage))
					_ = emit(lastUsage)
				}
				if !sawDone {
					emitDone()
				}
				return
			}
			if lr.err != nil {
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: lr.err}:
				case <-ctx.Done():
				}
				return
			}
			ticker.Reset(deepAIStreamKeepAlive)
			trimmed := bytes.TrimSpace(lr.line)
			if len(trimmed) == 0 || bytes.HasPrefix(trimmed, []byte(":")) {
				continue
			}
			payload := trimmed
			if bytes.HasPrefix(payload, []byte("data:")) {
				payload = bytes.TrimSpace(bytes.TrimPrefix(payload, []byte("data:")))
			}
			if bytes.Equal(payload, []byte("[DONE]")) {
				sawDone = true
				emitDone()
				return
			}
			if !json.Valid(payload) {
				continue
			}
			if gjson.GetBytes(payload, "usage").Exists() {
				lastUsage = append([]byte(nil), payload...)
				reporter.Publish(ctx, helps.ParseOpenAIUsage(payload))
			}
			if !emit(payload) {
				return
			}
		}
	}
}

func stripDeepAIModelPrefix(model string) string {
	model = strings.TrimSpace(model)
	lower := strings.ToLower(model)
	for _, prefix := range []string{"deepai/", "deepai-code/", "deepai_code/"} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(model[len(prefix):])
		}
	}
	return model
}

func deepaiCreds(a *cliproxyauth.Auth) (baseURL, apiKey string) {
	baseURL = deepaiauth.ResolveAPIBase()
	if a == nil {
		return baseURL, ""
	}
	if a.Attributes != nil {
		if b := strings.TrimSpace(a.Attributes["base_url"]); b != "" {
			baseURL = b
		}
		if k := strings.TrimSpace(a.Attributes["api_key"]); k != "" {
			apiKey = k
		}
	}
	if a.Metadata != nil {
		if apiKey == "" {
			if k, ok := a.Metadata["api_key"].(string); ok {
				apiKey = strings.TrimSpace(k)
			}
		}
		if b, ok := a.Metadata["base_url"].(string); ok && strings.TrimSpace(b) != "" {
			// Prefer metadata base_url only when attributes did not already set a custom one.
			if a.Attributes == nil || strings.TrimSpace(a.Attributes["base_url"]) == "" {
				baseURL = strings.TrimSpace(b)
			}
		}
	}
	return strings.TrimRight(baseURL, "/"), apiKey
}
