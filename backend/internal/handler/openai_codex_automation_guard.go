package handler

import (
	"fmt"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const (
	// codexSerialLaneMaxWait 是串行排队的最长等待，到时直接转发，不报错。
	// Codex 收到响应头后 300 秒内没有正式事件就断开重试（SSE 注释不算），排队必须明显短于它。
	codexSerialLaneMaxWait = 150 * time.Second
	// 网关对同一条对话一分钟内最多回复 6 次（暂停一次目标用 2 次：暂停调用和结束这一轮），超过就照常转发。
	codexGuardReplyWindow = time.Minute
	codexGuardReplyMax    = 6
	// 一条对话两小时没有新请求，就不再记它压缩前的续跑次数。
	codexGuardWindowTTL = 2 * time.Hour
	// 单轮时长上限最多设 24 小时；计时表按最近一次请求算过期，一天没有新请求的对话不再记。
	codexTurnLimitTTL = 24 * time.Hour
)

// applyCodexAutomationGuard 在转发前执行分组的 Codex 无人值守管控：去掉网关回过的调用；目标需要暂停时由网关回一个
// 暂停调用（或在暂停之后回一个空响应结束这一轮），返回 handled=true，调用方直接结束。forwardBody 是照常转发时使用的请求体。
func (h *OpenAIGatewayHandler) applyCodexAutomationGuard(
	c *gin.Context,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	body []byte,
	model string,
	compact bool,
) (forwardBody []byte, decision service.CodexGuardDecision, handled bool) {
	guard := service.CodexAutomationGuard{}
	if apiKey != nil {
		guard = service.CodexAutomationGuardForGroup(apiKey.Group)
	}
	apiKeyID := int64(0)
	if apiKey != nil {
		apiKeyID = apiKey.ID
	}
	decision = service.DecideCodexAutomationGuard(guard, service.CodexGuardRequest{
		Body:     body,
		Header:   c.Request.Header,
		APIKeyID: apiKeyID,
		Compact:  compact,
		Windows:  h.codexGuardWindows,
		Turns:    h.codexTurnLimits,
	})
	if decision.BodyChanged {
		reqLog.Info("openai.codex_automation_guard_items_stripped")
	}
	if decision.WrapUp {
		reqLog.Info("openai.codex_turn_limit",
			zap.Int64("elapsed_s", int64(decision.TurnElapsed.Seconds())),
			zap.Bool("insisted", decision.WrapUpInsisted),
			zap.String("trigger", decision.Trigger),
		)
	}
	if decision.PauseRetried {
		reqLog.Warn("openai.codex_automation_guard",
			zap.String("action", "forward"),
			zap.String("reason", "goal_pause_not_applied"),
			zap.String("trigger", decision.Trigger),
		)
	}
	if decision.PauseFailed {
		reqLog.Warn("openai.codex_automation_guard",
			zap.String("action", "forward"),
			zap.String("reason", "goal_pause_failed"),
			zap.String("trigger", decision.Trigger),
		)
	}
	if decision.Action == service.CodexGuardForward {
		return decision.Body, decision, false
	}
	if !h.codexGuardReplies.Allow(decision.LoopKey, time.Now()) {
		reqLog.Warn("openai.codex_automation_guard",
			zap.String("action", "forward"),
			zap.String("reason", "reply_rate_exceeded"),
			zap.String("skipped_reason", decision.Reason),
			zap.String("trigger", decision.Trigger),
		)
		decision.Action = service.CodexGuardForward
		return decision.Body, decision, false
	}
	resp := service.BuildCodexGuardSyntheticResponse(decision, model, time.Now())
	writeCodexGuardSyntheticResponse(c, resp)
	action := "end_turn"
	if decision.Action == service.CodexGuardReplyGoalPause {
		action = "goal_pause"
	}
	reqLog.Info("openai.codex_automation_guard",
		zap.String("action", action),
		zap.String("reason", decision.Reason),
		zap.String("trigger", decision.Trigger),
		zap.Int("goal_rounds", decision.GoalRounds),
	)
	return nil, decision, true
}

// writeCodexGuardSyntheticResponse 按流式响应写出网关的回复（只对流式请求回复）。
func writeCodexGuardSyntheticResponse(c *gin.Context, resp service.CodexGuardSyntheticResponse) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(resp.SSE())
	if flusher, ok := c.Writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// waitCodexSerialLane 让同一 key 的请求依次转发（子代理按主对话、codex exec 按 API Key）。等待期间按并发排队的方式
// 发心跳；等太久或客户端已断开时不再等，直接转发。返回的函数在请求结束时调用。
func (h *OpenAIGatewayHandler) waitCodexSerialLane(
	c *gin.Context,
	reqLog *zap.Logger,
	decision service.CodexGuardDecision,
	reqStream bool,
	streamStarted *bool,
) func() {
	if decision.SerialKey == "" || h.codexSerialLanes == nil {
		return func() {}
	}
	ticket := h.codexSerialLanes.Join(decision.SerialKey)
	select {
	case ticket.Slot() <- struct{}{}:
		ticket.MarkHeld()
		return ticket.Release
	default:
	}

	startedAt := time.Now()
	timer := time.NewTimer(codexSerialLaneMaxWait)
	defer timer.Stop()
	var pingCh <-chan time.Time
	var flusher http.Flusher
	if helper := h.concurrencyHelper; reqStream && helper != nil && helper.pingFormat != "" && helper.pingInterval > 0 {
		if f, ok := c.Writer.(http.Flusher); ok {
			flusher = f
			ticker := time.NewTicker(helper.pingInterval)
			defer ticker.Stop()
			pingCh = ticker.C
		}
	}
	for {
		select {
		case ticket.Slot() <- struct{}{}:
			ticket.MarkHeld()
			reqLog.Info("openai.codex_serial_lane_acquired",
				zap.String("kind", decision.SerialKind),
				zap.Int64("waited_ms", time.Since(startedAt).Milliseconds()),
			)
			return ticket.Release
		case <-pingCh:
			if !*streamStarted {
				c.Header("Content-Type", "text/event-stream")
				c.Header("Cache-Control", "no-cache")
				c.Header("Connection", "keep-alive")
				c.Header("X-Accel-Buffering", "no")
				*streamStarted = true
			}
			written, err := fmt.Fprint(c.Writer, string(h.concurrencyHelper.pingFormat))
			if err != nil {
				ticket.Release()
				return func() {}
			}
			recordGatewayStreamHeartbeat(c, written)
			flusher.Flush()
		case <-timer.C:
			reqLog.Warn("openai.codex_serial_lane_wait_timeout",
				zap.String("kind", decision.SerialKind),
				zap.Duration("max_wait", codexSerialLaneMaxWait),
			)
			ticket.Release()
			return func() {}
		case <-c.Request.Context().Done():
			ticket.Release()
			return func() {}
		}
	}
}

// rejectCodexWebSocketForAutomationGuard 在分组打开了任一项 Codex 管控时，让 Codex 改用 HTTP：codex-rs 0.179
// 收到 426 后本会话不再尝试 WebSocket，改走 HTTP（core/src/client.rs force_http_fallback），请求照常完成。
// 暂停目标的调用只在 HTTP 路径上生成：WebSocket 增量帧接着上一个响应发，网关编的响应 id 上游不认识；
// 串行排队也只在 HTTP 路径上做。
func rejectCodexWebSocketForAutomationGuard(c *gin.Context, apiKey *service.APIKey) bool {
	if apiKey == nil || !service.CodexAutomationGuardForGroup(apiKey.Group).Enabled() {
		return false
	}
	return service.IsCodexGuardClientRequest(c.Request.Header)
}

// respondCodexWebSocketHTTPFallback 回上面说的 426。它是预期内的传输协商，不是失败的请求：客户端不提示用户，
// 接着改走 HTTP（Codex App 每开一个会话会同时试连几条 WebSocket，各收到一次）。所以不计入运维错误记录，
// 免得错误列表和错误率被它刷满；排查时看 openai.codex_automation_guard_ws_fallback 日志。
func (h *OpenAIGatewayHandler) respondCodexWebSocketHTTPFallback(c *gin.Context) {
	c.Set(service.OpsSkipPassthroughKey, true)
	h.errorResponse(c, http.StatusUpgradeRequired, "invalid_request_error", "WebSocket is not used for this group; use HTTP")
}
