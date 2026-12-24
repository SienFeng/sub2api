package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	privacyResponse = `{"id":"resp_p","object":"response","created_at":1700000000,"status":"completed","model":"gpt-5.1","user":"user-MARKuser0001","safety_identifier":"MARKsafety","access_programs":{"cyber":"MARKprogram"},"reasoning":{"effort":"xhigh","summary":"auto"},"metadata":{"client":"kept"},"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"mail bob@example.com or org-Keep12345678"}]}],"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`

	privacyRateLimits = `{"type":"codex.rate_limits","plan_type":"MARKplan","rate_limits":{"allowed":true,"primary":{"used_percent":42,"window_minutes":300,"reset_at":1700000000}},"credits":{"has_credits":true,"unlimited":false,"balance":"MARKbalance"}}`
	privacyMetadata   = `{"type":"codex.response.metadata","headers":{"openai-model":"gpt-5.1","x-codex-turn-state":"turn-kept","x-codex-plan-type":"MARKplan","x-codex-primary-used-percent":"MARK42","x-codex-bengalfox-secondary-reset-at":"MARKreset","x-codex-credits-balance":"MARKbalance","openai-organization":"MARKorg","chatgpt-account-id":"MARKacct"}}`
	privacyDelta      = `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"mail bob@example.com or org-Keep12345678"}`

	privacyErrorMessage = "Rate limit reached in organization org-MARKorg12345 for owner.MARK@example.com on tokens per min. Please try again in 11.054s."
	privacyMaskedText   = "Rate limit reached in organization org-*** for *** on tokens per min. Please try again in 11.054s."
	privacyFailed       = `{"type":"response.failed","sequence_number":3,"response":{"id":"resp_f","object":"response","created_at":1700000000,"status":"failed","user":"user-MARKuser0001","safety_identifier":"MARKsafety","reasoning":{"effort":"xhigh"},"error":{"code":"workspace_suspended","message":"` + privacyErrorMessage + `","plan_type":"MARKplan"}}}`
	privacyError        = `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"workspace_suspended","message":"` + privacyErrorMessage + `","plan_type":"MARKplan"},"headers":{"retry-after":"12","x-codex-primary-used-percent":"MARK100"}}`
)

func privacySuccessFrames() []string {
	return []string{
		privacyRateLimits,
		`{"type":"response.created","response":` + strings.Replace(privacyResponse, `"completed","model"`, `"in_progress","model"`, 1) + `}`,
		privacyMetadata,
		privacyDelta,
		`{"type":"response.completed","response":` + privacyResponse + `}`,
	}
}

// requirePrivacySuccessFrames checks a success turn as the client sees it: no
// account data, and everything Codex needs is still there.
func requirePrivacySuccessFrames(t *testing.T, frames []string) {
	t.Helper()
	all := strings.Join(frames, "\n")
	require.NotContains(t, all, "MARK")
	require.NotContains(t, all, "codex.rate_limits")
	require.NotContains(t, all, "xhigh")
	require.Contains(t, frames, privacyDelta, "model output must reach the client byte for byte")
	require.Contains(t, all, "turn-kept")
	completed := gjson.Get(frames[len(frames)-1], "response")
	require.Equal(t, "resp_p", completed.Get("id").String())
	require.Equal(t, int64(18), completed.Get("usage.total_tokens").Int())
	require.Equal(t, "auto", completed.Get("reasoning.summary").String())
	require.Equal(t, "kept", completed.Get("metadata.client").String())
	require.Equal(t, "mail bob@example.com or org-Keep12345678", completed.Get("output.0.content.0.text").String())
}

func requirePrivacyFailureFrame(t *testing.T, frame string) {
	t.Helper()
	require.NotContains(t, frame, "MARK")
	path := "error"
	if gjson.Get(frame, "type").String() == "response.failed" {
		path = "response.error"
	}
	require.Equal(t, "workspace_suspended", gjson.Get(frame, path+".code").String(), frame)
	require.Equal(t, privacyMaskedText, gjson.Get(frame, path+".message").String())
}

func privacySSE(frames []string, eventLines bool) string {
	var b strings.Builder
	for _, frame := range frames {
		if eventLines {
			_, _ = b.WriteString("event: " + gjson.Get(frame, "type").String() + "\n")
		}
		_, _ = b.WriteString("data: " + frame + "\n\n")
	}
	return b.String()
}

func privacySSEData(body string) []string {
	var frames []string
	for _, line := range strings.Split(body, "\n") {
		if data, ok := extractOpenAISSEDataLine(line); ok && strings.TrimSpace(data) != "[DONE]" {
			frames = append(frames, data)
		}
	}
	return frames
}

func privacyUpstreamHeaders(contentType string) http.Header {
	h := http.Header{"Content-Type": []string{contentType}}
	for _, name := range []string{
		"X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-After-Seconds", "X-Codex-Primary-Window-Minutes",
		"X-Codex-Secondary-Used-Percent", "X-Codex-Secondary-Reset-After-Seconds", "X-Codex-Secondary-Window-Minutes",
		"X-Codex-Primary-Over-Secondary-Limit-Percent", "X-Codex-Plan-Type", "X-Codex-Credits-Balance",
		"Openai-Organization", "Chatgpt-Account-Id", "Set-Cookie",
	} {
		h.Set(name, "MARK1")
	}
	h.Set("X-Codex-Turn-State", "turn-kept")
	return h
}

func privacyHeaderDump(h http.Header) string {
	var b bytes.Buffer
	_ = h.Write(&b)
	return b.String()
}

func runPrivacyHTTPForward(t *testing.T, passthrough, stream bool, status int, contentType, body string) (*httptest.ResponseRecorder, *httpUpstreamRecorder) {
	t.Helper()
	return runPrivacyHTTPForwardOnPlatform(t, PlatformOpenAI, passthrough, stream, status, contentType, body)
}

// platform is what the handler records for the selected account.
func runPrivacyHTTPForwardOnPlatform(t *testing.T, platform string, passthrough, stream bool, status int, contentType, body string) (*httptest.ResponseRecorder, *httpUpstreamRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Platform, platform))
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: status, Header: privacyUpstreamHeaders(contentType), Body: io.NopCloser(strings.NewReader(body)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
	account := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"access_token": "t", "chatgpt_account_id": "acc"},
		Extra:       map[string]any{"openai_passthrough": passthrough},
	}
	streamJSON := "false"
	if stream {
		streamJSON = "true"
	}
	_, _ = svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.1","store":false,"instructions":"x","reasoning":{"effort":"xhigh"},"stream":`+streamJSON+`,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`))
	return rec, upstream
}

func TestOpenAIClientAccountPrivacy_HTTP(t *testing.T) {
	for _, mode := range []struct {
		name        string
		passthrough bool
	}{{"normal", false}, {"passthrough", true}} {
		t.Run(mode.name, func(t *testing.T) {
			for _, eventLines := range []bool{true, false} {
				rec, _ := runPrivacyHTTPForward(t, mode.passthrough, true, 200, "text/event-stream", privacySSE(privacySuccessFrames(), eventLines))
				require.NotContains(t, privacyHeaderDump(rec.Header()), "MARK")
				require.Equal(t, "turn-kept", rec.Header().Get("X-Codex-Turn-State"))
				require.NotContains(t, rec.Body.String(), "codex.rate_limits", "the event: line must go with its data")
				requirePrivacySuccessFrames(t, privacySSEData(rec.Body.String()))
			}
			t.Run("non_stream", func(t *testing.T) {
				for contentType, body := range map[string]string{
					"text/event-stream": privacySSE(privacySuccessFrames(), true),
					"application/json":  privacyResponse,
				} {
					rec, _ := runPrivacyHTTPForward(t, mode.passthrough, false, 200, contentType, body)
					out := rec.Body.String()
					require.NotContains(t, privacyHeaderDump(rec.Header())+out, "MARK")
					require.NotContains(t, out, "xhigh")
					require.Equal(t, "resp_p", gjson.Get(out, "id").String(), out)
					require.Equal(t, int64(18), gjson.Get(out, "usage.total_tokens").Int())
					require.Equal(t, "mail bob@example.com or org-Keep12345678", gjson.Get(out, "output.0.content.0.text").String())
				}
			})
			t.Run("stream_failures", func(t *testing.T) {
				for _, frames := range [][]string{
					{privacyDelta, privacyFailed},
					{privacyDelta, privacyError}, // synthesized response.failed
				} {
					rec, _ := runPrivacyHTTPForward(t, mode.passthrough, true, 200, "text/event-stream", privacySSE(frames, true))
					out := privacySSEData(rec.Body.String())
					require.NotEmpty(t, out)
					require.Equal(t, "response.failed", gjson.Get(out[len(out)-1], "type").String())
					requirePrivacyFailureFrame(t, out[len(out)-1])
				}
			})
			t.Run("http_errors", func(t *testing.T) {
				for _, code := range []string{"invalid_value", "cyber_policy", "context_length_exceeded"} {
					rec, _ := runPrivacyHTTPForward(t, mode.passthrough, true, 400, "application/json",
						`{"error":{"type":"invalid_request_error","code":"`+code+`","param":"input","message":"`+privacyErrorMessage+`","plan_type":"MARKplan"}}`)
					require.Equal(t, 400, rec.Code, rec.Body.String())
					require.NotContains(t, privacyHeaderDump(rec.Header())+rec.Body.String(), "MARK")
					if !mode.passthrough {
						require.Equal(t, code, gjson.Get(rec.Body.String(), "error.code").String())
						require.Equal(t, "input", gjson.Get(rec.Body.String(), "error.param").String())
						require.Equal(t, privacyMaskedText, gjson.Get(rec.Body.String(), "error.message").String())
					}
				}
			})
		})
	}
}

func TestOpenAIClientAccountPrivacy_CompactSSEBridge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	MarkOpenAICompactClientStream(c)
	body := strings.Replace(privacyResponse, `"output":[`, `"output":[{"type":"compaction","encrypted_content":"enc-kept"},`, 1)

	require.True(t, writeOpenAICompactSSEBridge(c, 200, []byte(body)))
	out := rec.Body.String()
	require.NotContains(t, out, "MARK")
	require.NotContains(t, out, "xhigh")
	require.Contains(t, out, "enc-kept")
	frames := privacySSEData(out)
	require.Equal(t, "resp_p", gjson.Get(frames[len(frames)-1], "response.id").String())
}

func readPrivacyWSFrames(t *testing.T, serve func(ctx context.Context, r *http.Request, conn *coderws.Conn), first string) []string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		serve(r.Context(), r, conn)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer func() { _ = client.CloseNow() }()
	if first != "" {
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(first)))
	}
	var frames []string
	for {
		_, message, readErr := client.Read(ctx)
		if readErr != nil {
			return frames
		}
		frames = append(frames, string(message))
		switch gjson.GetBytes(message, "type").String() {
		case "response.completed", "response.failed", "error":
			return frames
		}
	}
}

func TestOpenAIClientAccountPrivacy_WebSocketPassthrough(t *testing.T) {
	run := func(upstream []string) []string {
		return readPrivacyWSFrames(t, func(ctx context.Context, _ *http.Request, conn *coderws.Conn) {
			fc := &openAIWSClientFrameConn{conn: conn, interTurnStarted: make(chan struct{}, 1)}
			for _, frame := range upstream {
				if fc.WriteFrame(ctx, coderws.MessageText, []byte(frame)) != nil {
					return
				}
			}
		}, "")
	}
	requirePrivacySuccessFrames(t, run(privacySuccessFrames()))
	for _, frame := range []string{privacyFailed, privacyError} {
		frames := run([]string{frame})
		require.Len(t, frames, 1)
		requirePrivacyFailureFrame(t, frames[0])
	}
	require.Equal(t, "12", gjson.Get(run([]string{privacyError})[0], "headers.retry-after").String())
}

func TestOpenAIClientAccountPrivacy_WebSocketIngress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(upstream ...string) []string {
		svc, account := newSafetyReviewForwardV2Service(t, upstream...)
		svc.accountRepo = &openAIWSIngressCapacityShedRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{*account}}}
		svc.rateLimitService = &RateLimitService{accountRepo: svc.accountRepo}
		return readPrivacyWSFrames(t, func(ctx context.Context, r *http.Request, conn *coderws.Conn) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = r.Clone(ctx)
			_, first, err := conn.Read(ctx)
			if err != nil {
				return
			}
			_ = svc.ProxyResponsesWebSocketFromClient(ctx, c, conn, account, "sk-test", first, nil)
		}, `{"type":"response.create","model":"gpt-5.1","stream":true,"input":[]}`)
	}
	requirePrivacySuccessFrames(t, run(privacySuccessFrames()...))
	for _, frame := range []string{privacyFailed, privacyError} {
		// The delta commits the turn: before any output this error switches accounts.
		frames := run(privacyDelta, frame)
		require.Len(t, frames, 2)
		requirePrivacyFailureFrame(t, frames[1])
	}
}

func TestOpenAIClientAccountPrivacy_WebSocketHTTPBridge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(status int, contentType, body string) []string {
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: status, Header: privacyUpstreamHeaders(contentType), Body: io.NopCloser(strings.NewReader(body)),
		}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
		account := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1}
		payload := []byte(`{"type":"response.create","model":"gpt-5","input":"hi"}`)
		return readPrivacyWSFrames(t, func(ctx context.Context, r *http.Request, conn *coderws.Conn) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = r.Clone(ctx)
			_, _ = svc.proxyOpenAIWSHTTPBridgeTurn(ctx, c, account, "sk-test", payload, len(payload), "gpt-5", "", "", "", "", 2, nil,
				func(message []byte) error {
					return writeOpenAIWSClientMessage(ctx, c, conn, nil, time.Second, message)
				})
		}, "")
	}
	requirePrivacySuccessFrames(t, run(200, "text/event-stream", privacySSE(privacySuccessFrames(), true)))
	for _, frame := range []string{privacyFailed, privacyError} {
		frames := run(200, "text/event-stream", privacySSE([]string{privacyDelta, frame}, true))
		requirePrivacyFailureFrame(t, frames[len(frames)-1])
	}
	frames := run(400, "application/json", `{"error":{"type":"invalid_request_error","message":"`+privacyErrorMessage+`"}}`)
	require.Len(t, frames, 1)
	require.Equal(t, privacyMaskedText, gjson.Get(frames[0], "error.message").String(), frames[0])
}

func TestOpenAIClientAccountPrivacy_HTTPClientOverUpstreamWebSocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(stream string, upstream ...string) string {
		svc, account := newSafetyReviewForwardV2Service(t, upstream...)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
		_, _ = svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.1","stream":`+stream+`,"input":"hello"}`))
		return rec.Body.String()
	}
	requirePrivacySuccessFrames(t, privacySSEData(run("true", privacySuccessFrames()...)))
	for _, frame := range []string{privacyFailed, privacyError} {
		frames := privacySSEData(run("true", privacyDelta, frame))
		requirePrivacyFailureFrame(t, frames[len(frames)-1])
	}
	out := run("false", privacySuccessFrames()...)
	require.NotContains(t, out, "MARK")
	require.NotContains(t, out, "xhigh")
	require.Equal(t, int64(18), gjson.Get(out, "usage.total_tokens").Int(), out)
	for _, frame := range []string{privacyFailed, privacyError} {
		out = run("false", frame)
		require.NotEmpty(t, out)
		require.NotContains(t, out, "MARK")
	}
}

func TestMaskOpenAIAccountIdentifiersForClient(t *testing.T) {
	for in, want := range map[string]string{
		privacyErrorMessage: privacyMaskedText,
		"project proj_AbC123xyz789 and user-Q1w2E3r4T5y6":                                      "project proj_*** and user-***",
		"account 6f1b2c3d-1111-2222-3333-444455556666 is disabled":                             "account *** is disabled",
		"include the request ID 6f1b2c3d-1111-2222-3333-444455556666":                          "include the request ID 6f1b2c3d-1111-2222-3333-444455556666",
		"Unknown parameter: 'user_location'. Set user-agent, account_id or org-level settings": "Unknown parameter: 'user_location'. Set user-agent, account_id or org-level settings",
		"No tool output found for function call call_AbC123xyz789 in resp_AbC123":              "No tool output found for function call call_AbC123xyz789 in resp_AbC123",
		"Item 'ws_67c9fa0502748190' not found; tool user_getProfile, workspace_readFile":       "Item 'ws_67c9fa0502748190' not found; tool user_getProfile, workspace_readFile",
		"chatgpt_account_id=6f1b2c3d-1111-2222-3333-444455556666 is disabled":                  "chatgpt_account_id=*** is disabled",
		"for user-Q1w2E3r4T5y6__6f1b2c3d-1111-2222-3333-444455556666.":                         "for user-***.",
		"The model gpt-5.1-codex does not exist":                                               "The model gpt-5.1-codex does not exist",
	} {
		require.Equal(t, want, maskOpenAIAccountIdentifiers(in))
	}
}

func TestStripOpenAIAccountInfoFromClientEventLeavesOtherPayloadsAlone(t *testing.T) {
	for _, payload := range []string{
		privacyDelta,
		`{"type":"response.output_item.done","item":{"type":"message","role":"user","user":"kept","reasoning":{"effort":"kept"}}}`,
		`{"type":"response.completed","response":{"id":"r","user":null,"safety_identifier":null,"reasoning":{"effort":null},"output":[]}}`,
		`{"type":"codex.response.metadata","headers":{"x-models-etag":"e","openai-model":"m","x-codex-safety-buffering-enabled":"true","x-reasoning-included":"true"}}`,
		`[DONE]`, ``,
	} {
		out, keep := stripOpenAIAccountInfoFromClientEvent(nil, []byte(payload), "")
		require.True(t, keep)
		require.Equal(t, payload, string(out))
	}
}

func TestOpenAIClientAccountPrivacy_ChatAndMessagesErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// A rate-limit wording would switch accounts instead of reaching the client.
	invalid := strings.NewReplacer("workspace_suspended", "content_policy_violation", "Rate limit reached", "Invalid prompt").Replace(privacyFailed)
	for _, upstream := range []struct{ name, body string }{
		{"failed_before_output", privacySSE([]string{invalid}, true)},
		{"failed_after_output", privacySSE([]string{privacyDelta, invalid}, true)},
		{"cyber", privacySSE([]string{strings.Replace(invalid, "content_policy_violation", "cyber_policy", 1)}, true)},
	} {
		for _, stream := range []string{"true", "false"} {
			for _, api := range []string{"chat", "messages"} {
				t.Run(upstream.name+"/"+api+"/stream="+stream, func(t *testing.T) {
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+api, nil)
					svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector(), httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
						StatusCode: 200, Header: privacyUpstreamHeaders("text/event-stream"), Body: io.NopCloser(strings.NewReader(upstream.body)),
					}}}
					account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
						Credentials: map[string]any{"access_token": "t", "chatgpt_account_id": "acc"}}
					body := []byte(`{"model":"gpt-5.4","max_tokens":100,"stream":` + stream + `,"messages":[{"role":"user","content":"hi"}]}`)
					var err error
					if api == "chat" {
						_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
					} else {
						_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
					}
					var failover *UpstreamFailoverError
					if errors.As(err, &failover) {
						t.Fatalf("expected a client-visible error, got failover: %v", err)
					}
					require.NotContains(t, rec.Body.String(), "MARK")
					require.Contains(t, rec.Body.String(), "Invalid prompt in organization org-*** for *** on tokens per min.")
				})
			}
		}
	}
}

const privacyImageError = `{"type":"error","error":{"type":"image_generation_user_error","code":"moderation_blocked","message":"` + privacyErrorMessage + `","plan_type":"MARKplan","headers":{"x-codex-primary-used-percent":"MARK1"}}}`

func TestOpenAIClientAccountPrivacy_ImageStreamErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	completed := `{"type":"image_generation.completed","b64_json":"QUJD","output_format":"png","usage":{"input_tokens":5,"output_tokens":9,"total_tokens":14}}`
	for name, direct := range map[string]*OpenAIImagesRequest{
		"codex_direct": {Endpoint: openAIImagesGenerationsEndpoint, Stream: true},
		"api_key":      nil,
	} {
		for _, raw := range []string{privacyImageError, strings.Replace(privacyImageError, `"type":"error",`, "", 1)} {
			t.Run(name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader("event: image_generation.completed\ndata: " + completed + "\n\nevent: error\ndata: " + raw + "\n\n"))}
				usage, count, _, _, _ := (&OpenAIGatewayService{cfg: &config.Config{}}).handleOpenAIImagesStreamingResponse(resp, c, time.Now(), direct)
				require.Equal(t, 1, count)
				require.Equal(t, 5, usage.InputTokens)
				frames := privacySSEData(rec.Body.String())
				require.Len(t, frames, 2, rec.Body.String())
				require.Equal(t, "QUJD", gjson.Get(frames[0], "b64_json").String())
				require.NotContains(t, frames[1], "MARK")
				require.Equal(t, privacyMaskedText, gjson.Get(frames[1], "error.message").String())
				require.Equal(t, "moderation_blocked", gjson.Get(frames[1], "error.code").String())
			})
		}
	}
}

func privacyRuleContext(t *testing.T, passthroughBody bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	c, rec := newCompactBridgeTestContext(t, true)
	rule := newNonFailoverPassthroughRule(http.StatusBadRequest, "rate limit reached", http.StatusBadRequest, "请联系 help@example.com")
	rule.PassthroughBody = passthroughBody
	rules := &ErrorPassthroughService{}
	rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
	BindErrorPassthroughService(c, rules)
	return c, rec
}

func privacyErrorResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"` + privacyErrorMessage + `"}}`))}
}

func TestOpenAIClientAccountPrivacy_AdminMessageIsKept(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	for passthroughBody, want := range map[bool]string{false: "请联系 help@example.com", true: privacyMaskedText} {
		c, rec := privacyRuleContext(t, passthroughBody)
		_, err := (&OpenAIGatewayService{cfg: &config.Config{}}).handleOpenAIImagesErrorResponse(context.Background(), privacyErrorResponse(), c, account)
		require.Error(t, err)
		require.Equal(t, want, gjson.Get(rec.Body.String(), "error.message").String())

		c, rec = privacyRuleContext(t, passthroughBody)
		stop := StartOpenAICompactSSEKeepalive(c, keepaliveTestInterval)
		waitForKeepaliveBeats()
		resp := privacyErrorResponse()
		body, _ := io.ReadAll(resp.Body)
		require.Error(t, (&OpenAIGatewayService{cfg: &config.Config{}}).handleErrorResponsePassthrough(context.Background(), resp, c, account, nil, body))
		stop()
		frames := privacySSEData(rec.Body.String())
		require.Len(t, frames, 1, rec.Body.String())
		require.Equal(t, want, gjson.Get(frames[0], "response.error.message").String())
	}
}

func TestOpenAIClientAccountPrivacy_ModelRefusalIsKept(t *testing.T) {
	refusal := openAIImagesTextFallbackErrorForText("This violates our content policy, so I can't draw bob@example.com")
	c, rec := newCompactBridgeTestContext(t, false)
	require.True(t, writeOpenAIImagesUpstreamErrorResponse(c, refusal))
	require.Contains(t, rec.Body.String(), "bob@example.com")
	require.Contains(t, string(buildOpenAIImagesStreamErrorBodyFromUpstream(refusal)), "bob@example.com")
}

func TestOpenAIClientAccountPrivacy_ErrorRuleOnlyMasksOpenAI(t *testing.T) {
	for platform, want := range map[string]string{PlatformOpenAI: privacyMaskedText, PlatformAnthropic: privacyErrorMessage} {
		c, _ := privacyRuleContext(t, true)
		_, _, message, matched := applyErrorPassthroughRule(c, platform, 400, []byte(`{"error":{"message":"`+privacyErrorMessage+`"}}`), 502, "e", "m")
		require.True(t, matched)
		require.Equal(t, want, message)
	}
}

func TestOpenAIClientAccountPrivacy_StandaloneErrorBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{
		`{"detail":"` + privacyErrorMessage + `"}`, `{"detail":{"message":"` + privacyErrorMessage + `"}}`,
		`{"message":"` + privacyErrorMessage + `"}`, `{"error":{"message":"` + privacyErrorMessage + `"}}`, privacyErrorMessage,
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		(&OpenAIGatewayService{}).WriteAlphaSearchResponse(c, http.StatusBadRequest, http.Header{}, []byte(body))
		require.Equal(t, strings.Replace(body, privacyErrorMessage, privacyMaskedText, 1), rec.Body.String())

		rec = httptest.NewRecorder()
		c, _ = gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil)
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: &httpUpstreamRecorder{resp: &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}}}
		_, err := svc.ForwardEmbeddings(context.Background(), c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "k"}}, []byte(`{"model":"text-embedding-3-small","input":"x"}`), "")
		require.Error(t, err)
		require.Equal(t, strings.Replace(body, privacyErrorMessage, privacyMaskedText, 1), rec.Body.String())
	}
}

func TestOpenAIClientAccountPrivacy_UpstreamRequestUnchanged(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		_, upstream := runPrivacyHTTPForward(t, passthrough, true, 200, "text/event-stream", privacySSE(privacySuccessFrames(), true))
		require.NotNil(t, upstream.lastReq)
		require.Equal(t, "xhigh", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
	}
}

// Grok and other platforms share the response writers; their responses stay as they were.
func TestOpenAIClientAccountPrivacy_OtherPlatformsUnchanged(t *testing.T) {
	for _, stream := range []bool{true, false} {
		contentType, body := "application/json", privacyResponse
		if stream {
			contentType, body = "text/event-stream", privacySSE(privacySuccessFrames(), true)
		}
		rec, _ := runPrivacyHTTPForwardOnPlatform(t, PlatformGrok, false, stream, 200, contentType, body)
		for _, kept := range []string{"user-MARKuser0001", "MARKsafety", `"effort":"xhigh"`} {
			require.Contains(t, rec.Body.String(), kept)
		}
		require.Equal(t, stream, strings.Contains(rec.Body.String(), "codex.rate_limits"))
	}
	rec, _ := runPrivacyHTTPForwardOnPlatform(t, PlatformGrok, false, true, 400, "application/json", strings.Replace(privacyError, "workspace_suspended", "invalid_value", 1))
	require.Contains(t, rec.Body.String(), privacyErrorMessage)
	c, _ := privacyRuleContext(t, true)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Platform, PlatformGrok))
	_, _, message, matched := applyErrorPassthroughRule(c, PlatformOpenAI, 400, []byte(`{"error":{"message":"`+privacyErrorMessage+`"}}`), 502, "e", "m")
	require.True(t, matched)
	require.Equal(t, privacyErrorMessage, message)
}

func TestOpenAIClientAccountPrivacy_ModelsManifestError(t *testing.T) {
	raw := `{"error":{"message":"` + privacyErrorMessage + `","plan_type":"MARKplan"}}`
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}}
	_, err := newCodexModelsAPIKeyTestService(upstream).FetchCodexModelsManifest(context.Background(), newCodexModelsAPIKeyTestAccount("https://upstream.example"), "0.180.0", "")
	require.Error(t, err)
	require.NotContains(t, infraerrors.Message(err), "MARK")
	require.Contains(t, infraerrors.Message(err), privacyMaskedText)
	var upstreamErr *codexModelsManifestUpstreamError
	require.ErrorAs(t, err, &upstreamErr)
	require.Equal(t, raw, string(upstreamErr.body), "account state checks need the original body")
}

func TestOpenAIClientAccountPrivacy_WebSocketFallbackError(t *testing.T) {
	c, rec := newCompactBridgeTestContext(t, false)
	err := &openAIWSFallbackError{Reason: "upgrade_required", Err: &openAIWSDialError{StatusCode: http.StatusUpgradeRequired, Err: errors.New(privacyErrorMessage)}}
	require.True(t, (&OpenAIGatewayService{}).writeOpenAIWSFallbackErrorResponse(c, &Account{ID: 1, Platform: PlatformOpenAI}, err))
	require.Equal(t, privacyMaskedText, gjson.Get(rec.Body.String(), "error.message").String())
}
