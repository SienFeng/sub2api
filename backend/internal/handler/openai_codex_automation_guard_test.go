package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

func codexGuardTestHandler() *OpenAIGatewayHandler {
	return &OpenAIGatewayHandler{
		codexSerialLanes:  service.NewCodexSerialLanes(),
		codexGuardReplies: service.NewCodexGuardReplyLimiter(codexGuardReplyWindow, codexGuardReplyMax),
		concurrencyHelper: &ConcurrencyHelper{pingFormat: SSEPingFormatComment, pingInterval: 10 * time.Millisecond},
	}
}

func codexGuardTestContext(body []byte, header http.Header) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	for key, values := range header {
		for _, value := range values {
			c.Request.Header.Add(key, value)
		}
	}
	return c, recorder
}

// codexGuardGoalBody 生成目标续跑的请求：用户设定目标后已经自动续跑了 rounds 轮，extra 接在最后。
func codexGuardGoalBody(rounds int, extra ...string) []byte {
	continuation := `{"type":"message","role":"user","content":[{"type":"input_text","text":"<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.\n</codex_internal_context>"}]}`
	items := []string{`{"type":"message","role":"user","content":[{"type":"input_text","text":"<codex_internal_context source=\"user_goal\">\nUser set the goal: \"修一下登录页\"\n</codex_internal_context>"}]}`}
	for i := 0; i < rounds; i++ {
		if i > 0 {
			items = append(items, fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"round %d done"}]}`, i))
		}
		items = append(items, continuation)
	}
	items = append(items, extra...)
	return []byte(`{"model":"gpt-6.3-astra","stream":true,"prompt_cache_key":"thread-9","input":[` + strings.Join(items, ",") +
		`],"client_metadata":{"x-codex-turn-metadata":"{\"turn_trigger\":\"goal\",\"request_kind\":\"turn\"}"}}`)
}

func codexGuardTestHeader() http.Header {
	h := http.Header{}
	h.Set("User-Agent", "codex_cli_rs/0.179.0 (Mac OS 15.6.0; arm64) iTerm.app/3.6.6 (codex-tui; 0.179.0)")
	h.Set("originator", "codex_cli_rs")
	return h
}

func TestApplyCodexAutomationGuardRepliesWithoutUpstream(t *testing.T) {
	h := codexGuardTestHandler()
	apiKey := &service.APIKey{ID: 3, Group: &service.Group{Platform: service.PlatformOpenAI, CodexFilterGoal: true}}

	// 第二次自动续跑：网关回暂停目标的调用，没有任何文字。
	c, recorder := codexGuardTestContext(nil, codexGuardTestHeader())
	_, decision, handled := h.applyCodexAutomationGuard(c, zap.NewNop(), apiKey, codexGuardGoalBody(2), "gpt-6.3-astra", false)
	require.True(t, handled)
	require.Equal(t, service.CodexGuardReasonGoalSingleTurn, decision.Reason)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	body := recorder.Body.String()
	require.Contains(t, body, "event: response.completed\n")
	completed := gjson.Get(strings.TrimSpace(body[strings.LastIndex(body, "data: ")+len("data: "):]), "response")
	require.Equal(t, "update_goal", completed.Get("output.0.name").String())
	require.Equal(t, int64(1), completed.Get("output.#").Int())
	require.NotContains(t, body, "output_text", "网关不回任何文字")
	callID := completed.Get("output.0.call_id").String()

	// 客户端执行后把结果发回来：网关回一个不带任何条目的响应结束这一轮。
	pause := `{"type":"function_call","name":"update_goal","namespace":"goals","arguments":"{\"status\":\"paused\"}","call_id":"` + callID + `"}`
	ack := `{"type":"function_call_output","call_id":"` + callID + `","output":"{\"goal\":{\"status\":\"paused\"}}"}`
	c, recorder = codexGuardTestContext(nil, codexGuardTestHeader())
	_, decision, handled = h.applyCodexAutomationGuard(c, zap.NewNop(), apiKey, codexGuardGoalBody(2, pause, ack), "gpt-6.3-astra", false)
	require.True(t, handled)
	require.Equal(t, service.CodexGuardReplyEnd, decision.Action)
	body = recorder.Body.String()
	completed = gjson.Get(strings.TrimSpace(body[strings.LastIndex(body, "data: ")+len("data: "):]), "response")
	require.Equal(t, "completed", completed.Get("status").String())
	require.Equal(t, "[]", completed.Get("output").Raw)
	require.NotContains(t, body, "response.output_item")

	// 第一轮照常转发，网关不写任何内容。
	c, recorder = codexGuardTestContext(nil, codexGuardTestHeader())
	forward, _, handled := h.applyCodexAutomationGuard(c, zap.NewNop(), apiKey, codexGuardGoalBody(1), "gpt-6.3-astra", false)
	require.False(t, handled)
	require.Equal(t, codexGuardGoalBody(1), forward)
	require.Zero(t, recorder.Body.Len())
}

func TestApplyCodexAutomationGuardStopsReplyingWhenRepeatedTooOften(t *testing.T) {
	h := codexGuardTestHandler()
	apiKey := &service.APIKey{ID: 3, Group: &service.Group{Platform: service.PlatformOpenAI, CodexFilterGoal: true}}
	body := codexGuardGoalBody(2)
	for i := 0; i < codexGuardReplyMax; i++ {
		c, _ := codexGuardTestContext(nil, codexGuardTestHeader())
		_, _, handled := h.applyCodexAutomationGuard(c, zap.NewNop(), apiKey, body, "m", false)
		require.True(t, handled, "reply %d", i)
	}
	// 同一条对话一分钟内回复太多次：改为照常转发，不和客户端来回空转。
	c, recorder := codexGuardTestContext(nil, codexGuardTestHeader())
	forward, decision, handled := h.applyCodexAutomationGuard(c, zap.NewNop(), apiKey, body, "m", false)
	require.False(t, handled)
	require.Equal(t, service.CodexGuardForward, decision.Action)
	require.Equal(t, body, forward)
	require.Zero(t, recorder.Body.Len())
}

func TestApplyCodexAutomationGuardStripsGatewayItemsEvenWhenDisabled(t *testing.T) {
	h := codexGuardTestHandler()
	apiKey := &service.APIKey{ID: 3, Group: &service.Group{Platform: service.PlatformOpenAI}}
	pause := `{"type":"function_call","name":"update_goal","namespace":"goals","arguments":"{\"status\":\"paused\"}","call_id":"call_sub2api_guard_goalpause_1"}`
	output := `{"type":"function_call_output","call_id":"call_sub2api_guard_goalpause_1","output":"{}"}`
	human := `{"type":"message","role":"user","content":[{"type":"input_text","text":"继续"}]}`
	body := codexGuardGoalBody(2, pause, output, human)

	c, _ := codexGuardTestContext(nil, codexGuardTestHeader())
	forward, _, handled := h.applyCodexAutomationGuard(c, zap.NewNop(), apiKey, body, "m", false)
	require.False(t, handled)
	require.NotContains(t, string(forward), "call_sub2api_guard_")
	require.Contains(t, string(forward), "继续")
}

func TestWaitCodexSerialLaneRunsOneRequestAtATime(t *testing.T) {
	h := codexGuardTestHandler()
	decision := service.CodexGuardDecision{SerialKey: "subagent:3:thread-9", SerialKind: service.CodexSerialKindSubagent}

	c1, _ := codexGuardTestContext(nil, codexGuardTestHeader())
	started := false
	release1 := h.waitCodexSerialLane(c1, zap.NewNop(), decision, true, &started)
	require.False(t, started, "no wait, no heartbeat")

	c2, recorder2 := codexGuardTestContext(nil, codexGuardTestHeader())
	started2 := false
	acquired := make(chan func(), 1)
	go func() {
		acquired <- h.waitCodexSerialLane(c2, zap.NewNop(), decision, true, &started2)
	}()
	select {
	case <-acquired:
		t.Fatal("second sub-agent request must wait for the first")
	case <-time.After(80 * time.Millisecond):
	}
	release1()
	var release2 func()
	select {
	case release2 = <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("second request did not proceed after the first finished")
	}
	require.True(t, started2, "waiting streams keep the connection alive with heartbeats")
	require.Contains(t, recorder2.Body.String(), ":")
	release2()

	// 客户端断开时不再等。
	release3 := h.waitCodexSerialLane(c1, zap.NewNop(), decision, false, &started)
	ctx, cancel := context.WithCancel(context.Background())
	c4, _ := codexGuardTestContext(nil, codexGuardTestHeader())
	c4.Request = c4.Request.WithContext(ctx)
	done := make(chan struct{})
	go func() {
		started4 := false
		h.waitCodexSerialLane(c4, zap.NewNop(), decision, false, &started4)()
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled request must stop waiting")
	}
	release3()

	// 不需要排队的请求直接返回。
	h.waitCodexSerialLane(c1, zap.NewNop(), service.CodexGuardDecision{}, true, &started)()
}

func TestRejectCodexWebSocketForAutomationGuard(t *testing.T) {
	enabled := &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI, CodexFilterGoal: true}}
	serialOnly := &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI, CodexExecSerial: true}}
	disabled := &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI}}

	c, _ := codexGuardTestContext(nil, codexGuardTestHeader())
	require.True(t, rejectCodexWebSocketForAutomationGuard(c, enabled))
	require.True(t, rejectCodexWebSocketForAutomationGuard(c, serialOnly), "串行排队只在 HTTP 路径上做")
	require.False(t, rejectCodexWebSocketForAutomationGuard(c, disabled))

	other := http.Header{}
	other.Set("User-Agent", "my-ws-client/1.0")
	c, _ = codexGuardTestContext(nil, other)
	require.False(t, rejectCodexWebSocketForAutomationGuard(c, enabled), "only Codex clients are moved to HTTP")
}

// 让 Codex 改走 HTTP 的 426 是预期内的协商，不进运维错误记录；同一中间件下别的 426 照常记录。
func TestCodexWebSocketHTTPFallbackIsNotRecordedAsOpsError(t *testing.T) {
	setupOpsErrorLogTestQueue(t, 4)
	gin.SetMode(gin.TestMode)
	ops := service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := &OpenAIGatewayHandler{opsService: ops}
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.GET("/v1/responses", h.respondCodexWebSocketHTTPFallback)
	router.GET("/openai/v1/responses", func(c *gin.Context) {
		h.errorResponse(c, http.StatusUpgradeRequired, "invalid_request_error", "WebSocket upgrade required (Upgrade: websocket)")
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/responses", nil))
	require.Equal(t, http.StatusUpgradeRequired, rec.Code)
	require.Equal(t, "WebSocket is not used for this group; use HTTP", gjson.Get(rec.Body.String(), "error.message").String())
	require.Zero(t, OpsErrorLogEnqueuedTotal(), "the HTTP fallback is not a failed request")

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openai/v1/responses", nil))
	require.Equal(t, http.StatusUpgradeRequired, rec.Code)
	require.Equal(t, int64(1), OpsErrorLogEnqueuedTotal(), "other 426 responses are still recorded")
}
