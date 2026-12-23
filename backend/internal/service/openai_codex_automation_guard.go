package service

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Codex 无人值守管控（分组开关，默认全部关闭），配合 Ultra / Persistent / Goal 过滤使用。
//
// 原则：不拒绝请求，也不回任何写死的文字，界面上看到的都是上游的回复。依据的是 codex-rs 0.179 的线上格式：
//   - Goal（「过滤 Goal」）：目标进行中时，客户端每轮结束后自动开新一轮（回合信息 turn_trigger=goal），输入末尾追加
//     <codex_internal_context source="goal"> 包着的续跑说明（ext/goal/templates/goals/continuation.md）；
//     用户 /goal 设定或恢复目标时追加 source="user_goal" 的消息。续跑说明由过滤改成「当作普通请求处理」并按选定档位
//     转发（openai_codex_mode_filter.go）；这里只负责停：只要目标还在进行中，客户端就会开下一轮，改写请求拦不住，
//     唯一不报错的停法是让客户端执行 update_goal。所以从最近一次用户操作算起，第二次续跑时网关回一个
//     goals.update_goal {"status":"paused"} 调用（不调上游），客户端执行后目标暂停、不再续跑；客户端把执行结果
//     发回来时，网关回一个不带任何内容的响应结束这一轮。
//   - codex exec：originator / User-Agent 为 codex_exec，或 turn_trigger=exec。同一 API Key 的多个 exec 请求依次转发。
//   - 子代理：x-openai-subagent=collab_spawn（回合信息 subagent_kind=thread_spawn）。同一主对话下的子代理请求依次转发。
//   - 上下文压缩：客户端把之前的输出换成一段摘要（本地压缩是一条以固定开头的 user 消息，远端压缩是 compaction 条目），
//     回合信息里 window_number / context_window_id 变化。只看请求体会从零数起，所以网关按对话记下压缩前数到的
//     目标续跑次数，接着往上加（CodexGuardWindowTracker）。
//
// 网关回的调用和结果只在客户端那边留在历史里，之后的请求转发前一律去掉（不论开关是否还开着），上游不会看到。

const (
	// codexGuardCallIDPrefix 标记网关自己回的工具调用；转发前按它去掉。
	codexGuardCallIDPrefix = "call_sub2api_guard_"
	codexGoalPauseCallTag  = "goalpause_"

	codexGoalContinuationText    = "Continue working toward the active thread goal."
	codexGoalObjectiveEditedText = "The active thread goal objective was edited by the user."
	codexInternalContextPrefix   = "<codex_internal_context"
	codexGoalSourceAttr          = ` source="goal">`
	codexUserGoalSourceAttr      = ` source="user_goal">`
	codexLegacyGoalContextTag    = "<goal_context>"
	codexHeartbeatTag            = "<heartbeat>"
	// codexCompactionSummaryPrefix 是本地压缩后那段摘要的开头（codex-rs prompts/templates/compact/summary_prefix.md）。
	codexCompactionSummaryPrefix = "Another language model started to solve this problem and produced a summary of its thinking process."
)

// codexHookPromptPrefix 是 Stop hook 不让这一轮结束时，客户端追加的 user 消息（codex-rs protocol/src/items.rs）。
const codexHookPromptPrefix = "<hook_prompt "

// codexInternalUserMessagePrefixes 是客户端自己写的 user 消息（codex-rs core/src/context/contextual_user_message.rs），
// 不是用户发的话。
var codexInternalUserMessagePrefixes = []string{
	"<environment_context>",
	"# AGENTS.md instructions",
	"<user_instructions>",
	"<skill>",
	"<user_shell_command>",
	"<turn_aborted>",
	"<subagent_notification>",
	"<agent_message_board_notification>",
	"<recommended_plugins>",
	"<image_resize_notice>",
	codexHookPromptPrefix,
	"Warning: ",
}

// codexHumanTurnTriggers 是用户自己发起的回合；没有 turn_trigger 的请求（如 app-server 的普通回合）也按用户算。
var codexHumanTurnTriggers = []string{
	"", "user", "composer", "composer_queue", "composer_queue_run_now", "queue", "edit_user_message",
	"automation_cron_run_now", "automation_heartbeat_run_now",
}

// CodexAutomationGuard 是分组上的 Codex 无人值守管控开关。
type CodexAutomationGuard struct {
	// GoalPause：打开「过滤 Goal」时，目标从最近一次用户操作算起只自动推进一轮，第二轮开始前网关让客户端暂停目标。
	GoalPause bool
	// ExecSerial：同一 API Key 的 codex exec 请求依次转发。
	ExecSerial bool
	// SubagentSerial：同一主对话下的子代理请求依次转发。
	SubagentSerial bool
	// TurnLimit 大于 0 时，同一轮从用户最近一次操作算起超过它就让模型总结收尾；TurnLimitEffort 是收尾时的转发档位。
	TurnLimit       time.Duration
	TurnLimitEffort string
	// DisableComputerUse：转发前去掉电脑和浏览器控制工具。
	DisableComputerUse bool
}

// CodexAutomationGuardForGroup 读取分组的管控开关；只有 OpenAI 与组合分组会接 Codex 请求。
func CodexAutomationGuardForGroup(group *Group) CodexAutomationGuard {
	if group == nil || !groupSupportsOpenAIFast(group.Platform) {
		return CodexAutomationGuard{}
	}
	guard := CodexAutomationGuard{
		GoalPause:          group.CodexFilterGoal,
		ExecSerial:         group.CodexExecSerial,
		SubagentSerial:     group.CodexSubagentSerial,
		DisableComputerUse: group.CodexDisableComputerUse,
	}
	if group.CodexTurnLimit {
		minutes := group.CodexTurnLimitMinutes
		if minutes <= 0 {
			minutes = CodexTurnLimitDefaultMinutes
		}
		guard.TurnLimit = time.Duration(minutes) * time.Minute
		guard.TurnLimitEffort = codexEffortWithinCeiling(codexModeFilterTarget(group.CodexTurnLimitEffort, codexDefaultTurnLimitEffort), group.MaxReasoningEffort)
	}
	return guard
}

// Enabled 报告是否打开了任一项管控。
func (g CodexAutomationGuard) Enabled() bool {
	return g.GoalPause || g.ExecSerial || g.SubagentSerial || g.TurnLimit > 0 || g.DisableComputerUse
}

// CodexGuardAction 是网关对一次请求的处理结果。
type CodexGuardAction int

const (
	// CodexGuardForward 照常转发（Body 可能去掉了网关回过的调用）。
	CodexGuardForward CodexGuardAction = iota
	// CodexGuardReplyGoalPause 网关回一个暂停目标的工具调用。
	CodexGuardReplyGoalPause
	// CodexGuardReplyEnd 网关回一个不带任何内容的响应，结束这一轮（暂停目标的调用执行完之后）。
	CodexGuardReplyEnd
)

// 网关回复的原因，写进日志。
const (
	CodexGuardReasonGoalSingleTurn = "goal_single_turn"
	CodexGuardReasonGoalTurnLimit  = "goal_turn_limit"
	CodexGuardReasonGoalPaused     = "goal_paused"
)

// 串行转发的范围，写进日志。
const (
	CodexSerialKindSubagent = "subagent"
	CodexSerialKindExec     = "exec"
)

// CodexGuardRequest 是判断所需的请求内容。Header 为入站请求头。
type CodexGuardRequest struct {
	Body     []byte
	Header   http.Header
	APIKeyID int64
	// Compact 为压缩请求：只去掉网关回过的调用，不做其它处理。
	Compact bool
	// Windows 记录压缩上下文之前数到的目标续跑次数；为 nil 时只看请求体。
	Windows *CodexGuardWindowTracker
	// Turns 记录每条对话这一轮的开始时间；为 nil 时不限单轮时长。
	Turns *CodexTurnLimitTracker
	// Now 为空时取当前时间（测试用）。
	Now time.Time
}

// CodexGuardDecision 是判断结果。
type CodexGuardDecision struct {
	Action CodexGuardAction
	Reason string
	// Body 是转发用的请求体；BodyChanged 表示去掉了网关回过的调用。
	Body        []byte
	BodyChanged bool
	// Trigger / GoalRounds 用于日志：GoalRounds 是最近一次用户操作之后的目标续跑次数（含压缩之前的）。
	Trigger    string
	GoalRounds int
	// SerialKey 非空时，这次请求要和同一 key 的请求依次转发。
	SerialKey  string
	SerialKind string
	// LoopKey 标识这条对话，用来限制网关连续回复的次数。
	LoopKey string
	// PauseRetried 表示之前暂停过目标但目标仍在续跑，这次改为照常转发。
	PauseRetried bool
	// PauseFailed 表示客户端没能执行网关回的暂停调用，这次去掉该调用后照常转发。
	PauseFailed bool
	// WrapUp 表示这一轮超过了时长上限，Body 里加了收尾要求；WrapUpInsisted 表示已经要求过多次，换成更明确的措辞。
	WrapUp         bool
	WrapUpInsisted bool
	// TurnElapsed 是这一轮已经用掉的时间，用于日志。
	TurnElapsed time.Duration
	// ComputerToolsRemoved 表示 Body 里去掉了电脑和浏览器控制工具。
	ComputerToolsRemoved bool
}

// IsCodexGuardClientRequest 报告请求头是否来自 Codex 客户端（带回合信息，或 User-Agent / originator 是官方客户端）。
func IsCodexGuardClientRequest(header http.Header) bool {
	if header == nil {
		return false
	}
	if strings.TrimSpace(header.Get(codexTurnMetadataHeader)) != "" {
		return true
	}
	return openai.IsCodexOfficialClientByHeaders(header.Get("User-Agent"), header.Get("originator"))
}

// codexGuardTurnContext 是从请求头和回合信息里读出的来源。
type codexGuardTurnContext struct {
	codex       bool
	ambiguous   bool
	trigger     string
	subagent    string // x-openai-subagent 或回合信息里的 subagent_kind
	requestKind string
	exec        bool
	threadKey   string
	// threadID / turnID / window 用来在压缩上下文后接着计数：window 由 window_number 和 context_window_id 组成，压缩时变化。
	threadID string
	turnID   string
	window   string
}

func readCodexGuardTurnContext(body []byte, header http.Header) codexGuardTurnContext {
	ctx := codexGuardTurnContext{}
	view := openAIRequestPayloadView(body)
	headerMeta := strings.TrimSpace(header.Get(codexTurnMetadataHeader))
	bodyMeta := strings.TrimSpace(view.Get("client_metadata." + codexTurnMetadataHeader).String())
	metas := make([]gjson.Result, 0, 2)
	for _, raw := range []string{headerMeta, bodyMeta} {
		if raw != "" && gjson.Valid(raw) {
			metas = append(metas, gjson.Parse(raw))
		}
	}
	pick := func(path string) string {
		value := ""
		for _, meta := range metas {
			candidate := strings.ToLower(strings.TrimSpace(meta.Get(path).String()))
			if candidate == "" {
				continue
			}
			if value != "" && value != candidate {
				ctx.ambiguous = true
			}
			value = candidate
		}
		return value
	}
	ctx.trigger = pick("turn_trigger")
	ctx.requestKind = pick("request_kind")
	subagentKind := pick("subagent_kind")
	// 这几项只用于跨压缩计数，取第一个非空值，不参与「来源不一致」的判断。
	first := func(path string) string {
		for _, meta := range metas {
			if value := strings.TrimSpace(meta.Get(path).String()); value != "" {
				return value
			}
		}
		return ""
	}
	// 这几个值会存进计时表和计数表；从正文视图里取出的短字符串连着整个正文，要复制一份。
	ctx.threadID = first("thread_id")
	if ctx.threadID == "" {
		ctx.threadID = strings.Clone(strings.TrimSpace(view.Get("client_metadata.thread_id").String()))
	}
	ctx.turnID = first("turn_id")
	if ctx.turnID == "" {
		ctx.turnID = strings.Clone(strings.TrimSpace(view.Get("client_metadata.turn_id").String()))
	}
	if number, windowID := first("window_number"), first("context_window_id"); number != "" || windowID != "" {
		ctx.window = number + "/" + windowID
	}

	subagentHeader := strings.ToLower(strings.TrimSpace(header.Get(openAISubagentHeader)))
	switch {
	case subagentHeader != "":
		ctx.subagent = subagentHeader
		if subagentKind == "thread_spawn" && subagentHeader != "collab_spawn" {
			ctx.ambiguous = true
		}
	case subagentKind == "thread_spawn":
		ctx.subagent = "collab_spawn"
	case subagentKind != "":
		ctx.subagent = subagentKind
	}

	userAgent := header.Get("User-Agent")
	originator := header.Get("originator")
	if originator == "" {
		originator = view.Get("client_metadata.originator").String()
	}
	ctx.codex = len(metas) > 0 || openai.IsCodexOfficialClientByHeaders(userAgent, originator)
	lowerUA := strings.ToLower(strings.TrimSpace(userAgent))
	ctx.exec = ctx.trigger == "exec" || strings.EqualFold(strings.TrimSpace(originator), "codex_exec") || strings.HasPrefix(lowerUA, "codex_exec")

	// 子代理共用主对话的 prompt_cache_key（codex-rs 用根对话的 thread id）；没有时退回父对话 id。
	ctx.threadKey = strings.TrimSpace(view.Get("prompt_cache_key").String())
	if ctx.threadKey == "" {
		ctx.threadKey = strings.TrimSpace(header.Get(codexParentThreadIDHeader))
	}
	if ctx.threadKey == "" {
		ctx.threadKey = strings.Clone(strings.TrimSpace(view.Get("client_metadata.thread_id").String()))
	}
	return ctx
}

func (t codexGuardTurnContext) isAutomation() bool {
	switch t.trigger {
	case "automation", "mcp_event":
		return true
	}
	if strings.HasSuffix(t.trigger, "_run_now") {
		return false
	}
	return strings.HasPrefix(t.trigger, "automation_cron_") || strings.HasPrefix(t.trigger, "automation_heartbeat_")
}

// isMainTurn 报告请求是不是主对话或子代理的正常回合（而不是标题、审核、记忆整理等附属请求）。
func (t codexGuardTurnContext) isMainTurn() bool {
	if t.requestKind != "" && t.requestKind != "turn" {
		return false
	}
	if t.subagent != "" && t.subagent != "collab_spawn" {
		return false
	}
	return slices.Contains(codexHumanTurnTriggers, t.trigger) || t.trigger == "exec" || t.trigger == "goal" || t.isAutomation() ||
		t.trigger == "app_tool_create_thread" || t.trigger == "app_tool_send_message"
}

// codexGuardMessageKind 是 user 消息的来源。
type codexGuardMessageKind int

const (
	codexMessageInternal codexGuardMessageKind = iota
	codexMessageHuman
	codexMessageUserGoal
	codexMessageGoalContinuation
	codexMessageHeartbeat
	// codexMessageCompactionSummary 是压缩后替代之前输出的摘要，不算用户操作。
	codexMessageCompactionSummary
)

// classifyCodexUserMessage 判断一条 user 消息是用户发的话、目标相关的说明，还是客户端自己写的上下文。
// 认不出的一律按用户发的话算：宁可多给一轮，也不把用户的话当成自动续跑。
func classifyCodexUserMessage(item gjson.Result) codexGuardMessageKind {
	if kind, ok := classifyCodexUserKinds(item); ok {
		return kind
	}
	texts := codexUserMessageTexts(item)
	if len(texts) == 0 {
		// 只有图片等非文字内容，按用户输入算。
		return codexMessageHuman
	}
	kind := codexMessageInternal
	for _, text := range texts {
		switch partKind := classifyCodexUserText(text); partKind {
		case codexMessageHuman:
			return codexMessageHuman
		case codexMessageInternal:
		default:
			if kind == codexMessageInternal {
				kind = partKind
			}
		}
	}
	return kind
}

func classifyCodexUserText(text string) codexGuardMessageKind {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return codexMessageInternal
	}
	if strings.HasPrefix(trimmed, codexInternalContextPrefix) {
		header, body, _ := strings.Cut(trimmed, "\n")
		switch {
		case strings.HasSuffix(header, codexUserGoalSourceAttr):
			return codexMessageUserGoal
		case strings.HasSuffix(header, codexGoalSourceAttr):
			body = strings.TrimSpace(body)
			if strings.HasPrefix(body, codexGoalContinuationText) || strings.HasPrefix(body, codexGoalConvertedText) {
				return codexMessageGoalContinuation
			}
			if strings.HasPrefix(body, codexGoalObjectiveEditedText) {
				return codexMessageUserGoal
			}
		}
		return codexMessageInternal
	}
	if strings.HasPrefix(trimmed, codexLegacyGoalContextTag) {
		if strings.Contains(trimmed, codexGoalContinuationText) {
			return codexMessageGoalContinuation
		}
		return codexMessageInternal
	}
	if strings.HasPrefix(trimmed, codexHeartbeatTag) {
		return codexMessageHeartbeat
	}
	if strings.HasPrefix(trimmed, codexCompactionSummaryPrefix) {
		return codexMessageCompactionSummary
	}
	if isCodexExternalContextText(trimmed) {
		return codexMessageInternal
	}
	for _, prefix := range codexInternalUserMessagePrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return codexMessageInternal
		}
	}
	return codexMessageHuman
}

// isCodexExternalContextText 与 codex-rs 的 AdditionalContextState::matches_user_text 一致：客户端附带的上下文
// 以 <external_KEY>…</external_KEY> 的 user 消息发送（例如目标续跑时附带的 <external_goal_objective>），不是用户发的话。
func isCodexExternalContextText(text string) bool {
	rest, ok := strings.CutPrefix(text, "<external_")
	if !ok {
		return false
	}
	key, rest, ok := strings.Cut(rest, ">")
	return ok && strings.HasSuffix(rest, "</external_"+key+">")
}

// classifyCodexUserKinds 按 codex-rs 0.179 标的 kind 判断，只认源码里确认过的几种：user.text / user.image 是用户发的话
// （不看文字，用户贴进来的续跑说明也是用户的话），user.goal / user.goal.omitted 是设定或修改目标
// （core/src/context/user_goal.rs），user.heartbeat 是 App 自动化的心跳（history/src/heartbeat.rs）。
// 客户端自己写的上下文 kind 不以 user. 开头（如 goal.internal_context、additional_content.goal_objective）。
// 没有认识的 kind（或客户端没带 kind）时返回 false，按文字判断。
func classifyCodexUserKinds(item gjson.Result) (codexGuardMessageKind, bool) {
	kind, found := codexMessageInternal, false
	item.Get("internal_chat_message_metadata_passthrough.content_item_kinds").ForEach(func(_, value gjson.Result) bool {
		switch value.Str {
		case "user.text", "user.image":
			kind, found = codexMessageHuman, true
			return false
		case "user.goal", "user.goal.omitted":
			if !found {
				kind, found = codexMessageUserGoal, true
			}
		case "user.heartbeat":
			if !found {
				kind, found = codexMessageHeartbeat, true
			}
		}
		return true
	})
	return kind, found
}

func codexUserMessageTexts(item gjson.Result) []string {
	content := item.Get("content")
	if content.Type == gjson.String {
		return []string{content.Str}
	}
	texts := make([]string, 0, 2)
	hasOther := false
	content.ForEach(func(_, part gjson.Result) bool {
		switch part.Get("type").Str {
		case "input_text", "text", "output_text":
			texts = append(texts, part.Get("text").String())
		default:
			hasOther = true
		}
		return true
	})
	if hasOther {
		// 带图片、文件等内容的消息只可能是用户发的。
		return nil
	}
	return texts
}

func isCodexUserRoleMessage(item gjson.Result) bool {
	itemType := item.Get("type").Str
	return (itemType == "" || itemType == "message") && item.Get("role").Str == "user"
}

func isCodexGuardCallItem(item gjson.Result) bool {
	switch item.Get("type").Str {
	case "function_call", "function_call_output":
		return strings.HasPrefix(item.Get("call_id").Str, codexGuardCallIDPrefix)
	}
	return false
}

// isCodexCompactionItem 报告条目是不是远端压缩留下的摘要（codex-rs ResponseItem::Compaction / ContextCompaction）。
func isCodexCompactionItem(item gjson.Result) bool {
	switch item.Get("type").Str {
	case "compaction", "compaction_summary", "context_compaction":
		return true
	}
	return false
}

func isCodexHookPromptMessage(item gjson.Result) bool {
	if !isCodexUserRoleMessage(item) {
		return false
	}
	texts := codexUserMessageTexts(item)
	return len(texts) > 0 && strings.HasPrefix(strings.TrimSpace(texts[0]), codexHookPromptPrefix)
}

func isCodexGoalPauseCall(item gjson.Result) bool {
	return item.Get("type").Str == "function_call" && strings.HasPrefix(item.Get("call_id").Str, codexGuardCallIDPrefix+codexGoalPauseCallTag)
}

// codexGuardInputScan 是对 input 的一次扫描结果。
type codexGuardInputScan struct {
	// turnStart 是这一轮开头那条消息的位置（用户消息、目标续跑说明、自动化提示），没有时为 -1。
	turnStart     int
	turnStartKind codexGuardMessageKind
	// goalContinuations 是最近一次用户操作之后的目标续跑次数（含本轮）。
	goalContinuations int
	// pauseAttempted 表示最近一次用户操作之后网关已经回过暂停调用。
	pauseAttempted bool
	// goalPaused 表示那次暂停成功了，之后也没有新的续跑；这时还有请求来，是 Stop hook 不让这一轮结束。
	goalPaused bool
	// endsWithUser 表示最后一条是 user 消息（这一轮的第一次请求）。
	endsWithUser bool
	// awaitingPauseAck 表示最后一次模型输出是网关回的暂停调用，这次请求带着它的执行结果，之后没有开始新的一轮。
	awaitingPauseAck bool
	// pauseApplied 表示上述执行结果显示目标已暂停。
	pauseApplied bool
	// humanMarkerFresh 表示最近一次用户操作（用户消息或 /goal 设定、恢复）之后还没有模型输出，即用户刚刚操作过。
	humanMarkerFresh bool
	// goalTurnFresh 表示这是目标续跑刚开始的一轮，模型还没有输出。
	goalTurnFresh bool
	// humanAfterCompaction 表示最近一次用户操作排在压缩摘要之后（压缩保留下来的旧消息都在摘要之前）。
	humanAfterCompaction bool
	// hookPrompts 是最近一次用户操作之后 Stop hook 不让结束的次数。
	hookPrompts int
}

// codexGoalPauseApplied 判断 update_goal 的执行结果是否显示目标已暂停。
// codex-rs 0.179 成功时返回 {"goal":{...,"status":"paused",...}}；不支持或执行失败时返回错误文字。
func codexGoalPauseApplied(output gjson.Result) bool {
	text := output.String()
	if output.IsArray() {
		var b strings.Builder
		output.ForEach(func(_, part gjson.Result) bool {
			_, _ = b.WriteString(part.Get("text").String())
			return true
		})
		text = b.String()
	}
	parsed := gjson.Parse(strings.TrimSpace(text))
	status := parsed.Get("goal.status").String()
	if status == "" {
		status = parsed.Get("status").String()
	}
	return strings.EqualFold(status, "paused")
}

func scanCodexGuardInput(items []gjson.Result) codexGuardInputScan {
	scan := codexGuardInputScan{turnStart: -1}
	humanMarker, compaction := -1, -1
	for i, item := range items {
		if isCodexCompactionItem(item) {
			compaction = i
			scan.turnStart, scan.turnStartKind = i, codexMessageCompactionSummary
			continue
		}
		if !isCodexUserRoleMessage(item) {
			continue
		}
		switch kind := classifyCodexUserMessage(item); kind {
		case codexMessageHuman, codexMessageUserGoal:
			humanMarker = i
			scan.turnStart, scan.turnStartKind = i, kind
		case codexMessageGoalContinuation, codexMessageHeartbeat, codexMessageCompactionSummary:
			scan.turnStart, scan.turnStartKind = i, kind
			if kind == codexMessageCompactionSummary {
				compaction = i
			}
		}
	}
	scan.humanAfterCompaction = compaction >= 0 && humanMarker > compaction
	lastModelOutput, lastHookPrompt, pauseCallID := -1, -1, ""
	for i, item := range items {
		if i > humanMarker {
			if isCodexUserRoleMessage(item) && classifyCodexUserMessage(item) == codexMessageGoalContinuation {
				scan.goalContinuations++
				scan.goalPaused = false
			}
			if isCodexHookPromptMessage(item) {
				scan.hookPrompts++
				lastHookPrompt = i
			}
			if isCodexGoalPauseCall(item) {
				scan.pauseAttempted = true
				pauseCallID = item.Get("call_id").Str
			}
			if pauseCallID != "" && item.Get("type").Str == "function_call_output" && item.Get("call_id").Str == pauseCallID {
				scan.goalPaused = codexGoalPauseApplied(item.Get("output"))
			}
		}
		if isCodexModelOutputItem(item) {
			lastModelOutput = i
		}
	}
	scan.humanMarkerFresh = humanMarker >= 0 && humanMarker > lastModelOutput
	scan.goalTurnFresh = scan.turnStartKind == codexMessageGoalContinuation && scan.turnStart > lastModelOutput
	if n := len(items); n > 0 {
		scan.endsWithUser = isCodexUserRoleMessage(items[n-1])
		if lastModelOutput >= 0 && lastModelOutput < n-1 && isCodexGoalPauseCall(items[lastModelOutput]) {
			// 暂停调用之后又开始了一轮（用户发话、设定或恢复目标等）或被 Stop hook 拉回来就不是回执，要照常转发。不能只看最后一条是不是
			// user 消息：过滤 Goal 会在用户消息后面补一条换档记录（用户所选档位高于 Goal 的转发档位时）。
			scan.awaitingPauseAck = !scan.endsWithUser && max(scan.turnStart, lastHookPrompt) < lastModelOutput
			callID := items[lastModelOutput].Get("call_id").Str
			for _, item := range items[lastModelOutput+1:] {
				if item.Get("type").Str == "function_call_output" && item.Get("call_id").Str == callID {
					scan.pauseApplied = codexGoalPauseApplied(item.Get("output"))
					break
				}
			}
		}
	}
	return scan
}

// StripCodexGuardItems 去掉网关回过的工具调用及其执行结果，转发给上游的请求里不能有它们。
// input 为数组时才处理；没有这些条目时原样返回。
func StripCodexGuardItems(body []byte) ([]byte, bool) {
	if !bytes.Contains(body, []byte(codexGuardCallIDPrefix)) {
		return body, false
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, false
	}
	items := input.Array()
	kept := make([]string, 0, len(items))
	removed := false
	for _, item := range items {
		if isCodexGuardCallItem(item) {
			removed = true
			continue
		}
		kept = append(kept, item.Raw)
	}
	if !removed {
		return body, false
	}
	updated, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(kept, ",")+"]"))
	if err != nil {
		return body, false
	}
	return updated, true
}

// DecideCodexAutomationGuard 判断一次 Responses 请求是照常转发，还是由网关回复；照常转发时按分组开关改写转发的请求体
// （去掉电脑和浏览器控制工具、超过单轮时长上限时要求收尾，后者会同步改 req.Header 里回合信息的档位）。
// 超过时长上限后目标又自动开新一轮时，改为由网关回复暂停目标。
func DecideCodexAutomationGuard(guard CodexAutomationGuard, req CodexGuardRequest) CodexGuardDecision {
	decision := decideCodexGuardAction(guard, req)
	if decision.Action != CodexGuardForward {
		return decision
	}
	if guard.DisableComputerUse && readCodexGuardTurnContext(req.Body, req.Header).codex {
		decision.Body, decision.ComputerToolsRemoved = StripCodexComputerUseTools(decision.Body)
	}
	applyCodexTurnLimit(guard, req, &decision)
	return decision
}

// decideCodexGuardAction 决定照常转发还是由网关回复。
// 不认识的请求一律照常转发；只去掉网关回过的调用。
func decideCodexGuardAction(guard CodexAutomationGuard, req CodexGuardRequest) CodexGuardDecision {
	decision := CodexGuardDecision{Action: CodexGuardForward, Body: req.Body}
	if stripped, changed := StripCodexGuardItems(req.Body); changed {
		decision.Body, decision.BodyChanged = stripped, true
	}
	if req.Compact {
		return decision
	}
	input := gjson.GetBytes(req.Body, "input")
	if !input.IsArray() {
		return decision
	}
	header := req.Header
	if header == nil {
		header = http.Header{}
	}
	turn := readCodexGuardTurnContext(req.Body, header)
	decision.Trigger = turn.trigger
	if turn.threadKey != "" {
		decision.LoopKey = fmt.Sprintf("%d:%s", req.APIKeyID, turn.threadKey)
	}
	items := input.Array()
	scan := scanCodexGuardInput(items)

	// 网关回的暂停调用执行完了：目标确实暂停了，就回一个不带内容的响应结束这一轮（不论开关现在是否打开）；
	// 没暂停成功（客户端不支持或执行出错），就去掉网关的调用照常转发，之后这条对话的续跑不再尝试暂停。
	if scan.awaitingPauseAck && turn.codex && canSynthesizeCodexGuardReply(req.Body, turn) {
		if scan.pauseApplied {
			decision.Action, decision.Reason = CodexGuardReplyEnd, CodexGuardReasonGoalPaused
		} else {
			decision.PauseFailed = true
		}
		return decision
	}
	if !guard.Enabled() || !turn.codex || turn.ambiguous || !turn.isMainTurn() {
		return decision
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	// 客户端压缩过上下文时，请求体里只剩压缩之后的部分，加上压缩前数到的续跑次数。
	decision.GoalRounds = req.Windows.observe(codexGuardWindowObservation{
		key:             codexGuardWindowKey(req.APIKeyID, turn.threadID),
		window:          turn.window,
		humanTurn:       slices.Contains(codexHumanTurnTriggers, turn.trigger),
		markerFresh:     scan.humanMarkerFresh,
		afterCompaction: scan.humanAfterCompaction,
		goalRounds:      scan.goalContinuations,
	}, now)

	// 串行转发：codex exec 按 API Key，子代理按主对话。一次请求只排一个队，避免互相等待。
	switch {
	case guard.ExecSerial && turn.exec:
		decision.SerialKey, decision.SerialKind = fmt.Sprintf("exec:%d", req.APIKeyID), CodexSerialKindExec
	case guard.SubagentSerial && turn.subagent == "collab_spawn" && turn.threadKey != "":
		decision.SerialKey, decision.SerialKind = fmt.Sprintf("subagent:%d:%s", req.APIKeyID, turn.threadKey), CodexSerialKindSubagent
	}

	// 不要求请求里列出 update_goal：codex-rs 0.179 在 code mode 或延迟暴露（tool search）时不把目标工具放进请求，
	// 但仍会执行直接发来的 update_goal 调用。客户端执行不了时，上面的回执判断会改为照常转发。
	if guard.GoalPause && turn.subagent == "" && turn.trigger == "goal" && scan.turnStartKind == codexMessageGoalContinuation &&
		decision.GoalRounds >= 2 && canSynthesizeCodexGuardReply(req.Body, turn) {
		if scan.pauseAttempted {
			// 暂停过一次目标仍在续跑（客户端没接受暂停），不再重复，免得和客户端来回空转。
			decision.PauseRetried = !scan.goalPaused
		} else {
			decision.Action, decision.Reason = CodexGuardReplyGoalPause, CodexGuardReasonGoalSingleTurn
		}
	}
	return decision
}

// canSynthesizeCodexGuardReply 只在网关回的内容客户端一定能处理时才回复：流式、没有要求结构化输出。
func canSynthesizeCodexGuardReply(body []byte, turn codexGuardTurnContext) bool {
	if !gjson.GetBytes(body, "stream").Bool() {
		return false
	}
	if format := gjson.GetBytes(body, "text.format.type").String(); format != "" && format != "text" {
		return false
	}
	return turn.subagent == "" || turn.subagent == "collab_spawn"
}

// CodexGuardSyntheticResponse 是网关自己回的一次完整响应。
type CodexGuardSyntheticResponse struct {
	ID     string
	Model  string
	Output []map[string]any
	// Created 是响应创建时间（Unix 秒）。
	Created int64
}

// BuildCodexGuardSyntheticResponse 按判断结果生成网关的回复：暂停目标时是一个 update_goal 调用，结束这一轮时
// 不带任何条目。条目不带 id：客户端会把带 id 的条目原样发回，上游可能认不出网关编的 id。
func BuildCodexGuardSyntheticResponse(decision CodexGuardDecision, model string, now time.Time) CodexGuardSyntheticResponse {
	resp := CodexGuardSyntheticResponse{ID: "resp_" + codexGuardRandomHex(16), Model: model, Created: now.Unix()}
	if decision.Action == CodexGuardReplyGoalPause {
		resp.Output = []map[string]any{{
			"type":      "function_call",
			"status":    "completed",
			"name":      "update_goal",
			"namespace": "goals",
			"arguments": `{"status":"paused"}`,
			"call_id":   codexGuardCallIDPrefix + codexGoalPauseCallTag + codexGuardRandomHex(12),
		}}
	}
	return resp
}

func (r CodexGuardSyntheticResponse) responseObject(status string, output []map[string]any) map[string]any {
	if output == nil {
		output = []map[string]any{}
	}
	return map[string]any{
		"id":         r.ID,
		"object":     "response",
		"created_at": r.Created,
		"status":     status,
		"model":      r.Model,
		"output":     output,
	}
}

// SSE 返回流式事件：response.created → 每个条目的 output_item.added / done → response.completed。
// 不带 usage：这次没有调用模型，客户端的上下文用量保持不变。
func (r CodexGuardSyntheticResponse) SSE() []byte {
	var out strings.Builder
	seq := 0
	write := func(event map[string]any) {
		event["sequence_number"] = seq
		seq++
		raw, _ := json.Marshal(event)
		eventType, _ := event["type"].(string)
		_, _ = out.WriteString("event: ")
		_, _ = out.WriteString(eventType)
		_, _ = out.WriteString("\ndata: ")
		_, _ = out.Write(raw)
		_, _ = out.WriteString("\n\n")
	}
	write(map[string]any{"type": "response.created", "response": r.responseObject("in_progress", nil)})
	write(map[string]any{"type": "response.in_progress", "response": r.responseObject("in_progress", nil)})
	for i, item := range r.Output {
		added := make(map[string]any, len(item))
		for k, v := range item {
			added[k] = v
		}
		added["status"] = "in_progress"
		write(map[string]any{"type": "response.output_item.added", "output_index": i, "item": added})
		write(map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})
	}
	write(map[string]any{"type": "response.completed", "response": r.responseObject("completed", r.Output)})
	return []byte(out.String())
}

// JSON 返回非流式响应体。
func (r CodexGuardSyntheticResponse) JSON() []byte {
	raw, _ := json.Marshal(r.responseObject("completed", r.Output))
	return raw
}

func codexGuardRandomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
