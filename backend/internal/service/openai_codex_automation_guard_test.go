package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 以下请求照 codex-rs 0.179 实际发出的形状拼出（目标续跑说明取自 ext/goal/templates/goals/continuation.md）。
// 0.179 默认 code mode：请求里只列 functions / clock / collaboration 命名空间，不列目标工具，
// 目标说明以 <external_goal_objective> user 消息附带（core/src/context/world_state/additional_context.rs）。

const (
	guardGoalContinuation = "<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.\n\nUse the current goal_objective context as the task to pursue.\n</codex_internal_context>"
	guardGoalSet          = "<codex_internal_context source=\"user_goal\">\nUser set the goal: \"count to three\"\n</codex_internal_context>"
	guardGoalEdited       = "<codex_internal_context source=\"goal\">\nThe active thread goal objective was edited by the user.\n\nThe new objective below supersedes any previous thread goal objective.\n</codex_internal_context>"
	guardGoalBudget       = "<codex_internal_context source=\"goal\">\nThe active thread goal has reached its token budget.\n</codex_internal_context>"
	guardEnvContext       = "<environment_context>\n  <cwd>/work</cwd>\n</environment_context>"
	guardGoalObjective    = "<external_goal_objective>count to three</external_goal_objective>"
	guardGoalConverted    = "<codex_internal_context source=\"goal\">\n" + codexGoalConvertedBody + "\n</codex_internal_context>"
	guardGoalTools        = `{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec"},{"type":"function","name":"wait"}]},{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent"}]}]}`
)

func guardJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func guardUser(text string) string {
	return `{"type":"message","role":"user","content":[{"type":"input_text","text":` + guardJSON(text) + `}]}`
}

func guardAssistant(text string) string {
	return `{"type":"message","role":"assistant","content":[{"type":"output_text","text":` + guardJSON(text) + `}]}`
}

func guardCall(callID string) string {
	return `{"type":"function_call","name":"exec_command","arguments":"{}","call_id":` + guardJSON(callID) + `}`
}

func guardOutput(callID string) string {
	return `{"type":"function_call_output","call_id":` + guardJSON(callID) + `,"output":"ok"}`
}

func guardPauseCall(callID string) string {
	return `{"type":"function_call","name":"update_goal","namespace":"goals","arguments":"{\"status\":\"paused\"}","call_id":` + guardJSON(callID) + `}`
}

// guardPauseOutput 是 codex-rs 0.179 执行 update_goal 后发回的结果（成功时是目标的 JSON）。
func guardPauseOutput(callID, output string) string {
	return `{"type":"function_call_output","call_id":` + guardJSON(callID) + `,"output":` + guardJSON(output) + `}`
}

const guardPausedGoalJSON = `{"goal":{"threadId":"thread-1","objective":"count to three","status":"paused","tokensUsed":30,"timeUsedSeconds":0}}`

// guardSteps 生成 n 次模型输出：每次一个工具调用和它的执行结果。
func guardSteps(n int) []string {
	items := make([]string, 0, 2*n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("call_step_%d", i)
		items = append(items, guardCall(id), guardOutput(id))
	}
	return items
}

func guardBody(trigger string, items ...string) []byte {
	meta := map[string]any{"thread_id": "thread-1", "turn_id": "turn-1", "request_kind": "turn"}
	if trigger != "" {
		meta["turn_trigger"] = trigger
	}
	return guardBodyMeta(meta, items...)
}

// guardBodyMeta 按给定的回合信息拼请求。
func guardBodyMeta(meta map[string]any, items ...string) []byte {
	all := append([]string{guardGoalTools, guardUser(guardEnvContext)}, items...)
	return []byte(`{"model":"gpt-6.3-astra","stream":true,"prompt_cache_key":"thread-1","input":[` + strings.Join(all, ",") +
		`],"client_metadata":{"x-codex-turn-metadata":` + guardJSON(guardJSON(meta)) + `}}`)
}

// 压缩后的形状：本地压缩把之前的输出换成以固定开头的摘要（user 消息），远端压缩换成 compaction 条目。
const (
	guardCompactionSummary = codexCompactionSummaryPrefix + " You also have access to the state of the tools that were used by that language model.\n登录页的表单校验已经改好。"
	guardRemoteCompaction  = `{"type":"compaction","encrypted_content":"gAAAAB-compacted"}`
)

// guardWindowClient 模拟同一条对话的连续请求：每次带上回合和窗口信息，交给同一个 tracker 判断。
type guardWindowClient struct {
	guard   CodexAutomationGuard
	tracker *CodexGuardWindowTracker
	now     time.Time
}

func newGuardWindowClient(guard CodexAutomationGuard) *guardWindowClient {
	return &guardWindowClient{guard: guard, tracker: NewCodexGuardWindowTracker(time.Hour), now: time.Unix(1_800_000_000, 0)}
}

func (c *guardWindowClient) decide(trigger, turnID string, window int, items ...string) CodexGuardDecision {
	meta := map[string]any{"thread_id": "thread-1", "turn_id": turnID, "request_kind": "turn", "turn_trigger": trigger,
		"window_number": window, "context_window_id": fmt.Sprintf("ctx-%d", window)}
	c.now = c.now.Add(time.Second)
	return DecideCodexAutomationGuard(c.guard, CodexGuardRequest{
		Body: guardBodyMeta(meta, items...), Header: guardHeader(), APIKeyID: 7, Windows: c.tracker, Now: c.now,
	})
}

// guardItems 把若干条目和条目组拼成一个列表。
func guardItems(groups ...[]string) []string {
	var items []string
	for _, group := range groups {
		items = append(items, group...)
	}
	return items
}

func guardHeader(kv ...string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", "codex_cli_rs/0.179.0 (Mac OS 15.6.0; arm64) iTerm.app/3.6.6 (codex-tui; 0.179.0)")
	h.Set("originator", "codex_cli_rs")
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func decideGuard(guard CodexAutomationGuard, body []byte, header http.Header) CodexGuardDecision {
	return DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: body, Header: header, APIKeyID: 7})
}

func TestClassifyCodexUserText(t *testing.T) {
	cases := map[string]codexGuardMessageKind{
		"把按钮改成蓝色":                         codexMessageHuman,
		"<div>pasted html</div>":          codexMessageHuman,
		guardGoalContinuation:             codexMessageGoalContinuation,
		guardGoalSet:                      codexMessageUserGoal,
		guardGoalEdited:                   codexMessageUserGoal,
		guardGoalBudget:                   codexMessageInternal,
		guardEnvContext:                   codexMessageInternal,
		"# AGENTS.md instructions for /x": codexMessageInternal,
		"<subagent_notification>\n{}\n</subagent_notification>":                                        codexMessageInternal,
		"<turn_aborted>\nThe user interrupted.\n</turn_aborted>":                                       codexMessageInternal,
		"<codex_internal_context source=\"extension\">\nsteer\n</codex_internal_context>":              codexMessageInternal,
		"<goal_context>\nContinue working toward the active thread goal.\n</goal_context>":             codexMessageGoalContinuation,
		"<heartbeat>\n  <automation_id>a1</automation_id>\n  <current_time_iso>now</current_time_iso>": codexMessageHeartbeat,
		guardGoalObjective: codexMessageInternal,
		"<external_selection>line 3</external_selection>": codexMessageInternal,
		"<external_note>没有结束标签":                           codexMessageHuman,
		"<external_a>x</external_b>":                      codexMessageHuman,
		guardCompactionSummary:                            codexMessageCompactionSummary,
		guardGoalConverted:                                codexMessageGoalContinuation,
	}
	for text, want := range cases {
		require.Equal(t, want, classifyCodexUserText(text), text)
	}
}

// codex-rs 带 kind 时按 kind 判断：用户贴进来的续跑说明（user.text）仍是用户的话。
func TestClassifyCodexUserMessageUsesKinds(t *testing.T) {
	cases := []struct {
		item string
		want codexGuardMessageKind
	}{
		{codexFilterMessage("user", codexFilterPart("user.text", guardGoalContinuation)), codexMessageHuman},
		{codexFilterMessage("user", codexFilterPart("goal.internal_context", guardGoalContinuation)), codexMessageGoalContinuation},
		{codexFilterMessage("user", codexFilterPart("user.goal", guardGoalSet)), codexMessageUserGoal},
		{codexFilterMessage("user", codexFilterPart("user.goal.omitted", guardGoalSet)), codexMessageUserGoal},
		{codexFilterMessage("user", codexFilterPart("user.heartbeat", "<heartbeat>\n  <automation_id>a1</automation_id>\n</heartbeat>")), codexMessageHeartbeat},
		{codexFilterMessage("user", codexFilterPart("environment_context", guardEnvContext)), codexMessageInternal},
		{codexFilterMessage("user", codexFilterPart("user.goal", guardGoalSet), codexFilterPart("user.text", "再补个测试")), codexMessageHuman},
		{codexFilterMessage("user", codexFilterPart("additional_content.goal_objective", guardGoalObjective)), codexMessageInternal},
		// 没确认过的 user.* kind 按文字判断。
		{codexFilterMessage("user", codexFilterPart("user.unknown_kind", guardGoalContinuation)), codexMessageGoalContinuation},
		{codexFilterMessage("user", codexFilterPart("user.unknown_kind", "帮我看下这个报错")), codexMessageHuman},
		{guardUser(guardGoalContinuation), codexMessageGoalContinuation},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, classifyCodexUserMessage(gjson.Parse(tc.item)), tc.item)
	}
}

func TestCodexGuardGoalPause(t *testing.T) {
	guard := CodexAutomationGuard{GoalPause: true}
	header := guardHeader()

	// 用户设定目标后的第一轮照常转发，这一轮里的后续请求也照常转发。
	first := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalObjective), guardUser(guardGoalContinuation))
	require.Equal(t, CodexGuardForward, decideGuard(guard, first, header).Action)
	firstMid := guardBody("goal", append([]string{guardUser(guardGoalSet), guardUser(guardGoalObjective), guardUser(guardGoalContinuation)}, guardSteps(3)...)...)
	require.Equal(t, CodexGuardForward, decideGuard(guard, firstMid, header).Action)

	// 第二次续跑：网关回暂停调用。请求里没有列出 update_goal（0.179 的 code mode 就是这样），照样回。
	second := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalObjective), guardUser(guardGoalContinuation),
		guardAssistant("step one done"), guardUser(guardGoalContinuation))
	require.NotContains(t, string(second), `"update_goal"`)
	decision := decideGuard(guard, second, header)
	require.Equal(t, CodexGuardReplyGoalPause, decision.Action)
	require.Equal(t, CodexGuardReasonGoalSingleTurn, decision.Reason)
	require.Equal(t, "7:thread-1", decision.LoopKey)
	require.Equal(t, 2, decision.GoalRounds)

	// 过滤 Goal 改写过的续跑说明同样认得出。
	converted := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalConverted), guardAssistant("step one done"), guardUser(guardGoalConverted))
	require.Equal(t, CodexGuardReplyGoalPause, decideGuard(guard, converted, header).Action)

	// 目标说明（<external_goal_objective>）是客户端附带的上下文，再次出现也不算用户发话、不重新计数。
	objectiveAgain := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalObjective), guardUser(guardGoalContinuation),
		guardAssistant("step one done"), guardUser(guardGoalObjective), guardUser(guardGoalContinuation))
	require.Equal(t, CodexGuardReplyGoalPause, decideGuard(guard, objectiveAgain, header).Action)

	// 用户发过话之后重新计数：一轮续跑照常转发。
	afterHuman := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalContinuation), guardAssistant("x"),
		guardUser("继续把测试补上"), guardAssistant("ok"), guardUser(guardGoalContinuation))
	require.Equal(t, CodexGuardForward, decideGuard(guard, afterHuman, header).Action)

	// 用户改了目标也算用户操作。
	edited := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalContinuation), guardAssistant("x"),
		guardUser(guardGoalEdited), guardUser(guardGoalContinuation))
	require.Equal(t, CodexGuardForward, decideGuard(guard, edited, header).Action)

	// 预算提醒不是续跑，也不重新计数。
	budget := guardBody("goal", guardUser(guardGoalSet), guardUser(guardGoalContinuation), guardUser(guardGoalBudget), guardAssistant("x"))
	require.Equal(t, CodexGuardForward, decideGuard(guard, budget, header).Action)

	// 子代理里的目标不管（只有主对话会自动续跑）；没打开过滤 Goal 时第二轮照常转发。
	require.Equal(t, CodexGuardForward, decideGuard(guard, second, guardHeader("x-openai-subagent", "collab_spawn")).Action)
	require.Equal(t, CodexGuardForward, decideGuard(CodexAutomationGuard{ExecSerial: true, SubagentSerial: true}, second, header).Action)
}

func TestCodexGuardGoalPauseAckAndLoopBreaker(t *testing.T) {
	header := guardHeader()
	pauseID := codexGuardCallIDPrefix + codexGoalPauseCallTag + "abc"
	history := []string{guardUser(guardGoalSet), guardUser(guardGoalContinuation), guardAssistant("x"), guardUser(guardGoalContinuation), guardPauseCall(pauseID)}

	// 暂停调用的结果发回来、目标已暂停：回一个空响应结束这一轮；开关已经关掉也一样，不能把网关的调用发给上游。
	ack := guardBody("goal", append(history, guardPauseOutput(pauseID, guardPausedGoalJSON))...)
	for _, guard := range []CodexAutomationGuard{{GoalPause: true}, {}} {
		decision := decideGuard(guard, ack, header)
		require.Equal(t, CodexGuardReplyEnd, decision.Action)
		require.Equal(t, CodexGuardReasonGoalPaused, decision.Reason)
		require.False(t, decision.PauseFailed)
	}
	// 暂停之后用户接着发话、或恢复目标：开始了新的一轮，照常转发并去掉网关的调用，不能回空响应。
	// 过滤 Goal 会在用户消息后面补一条换档记录（用户所选档位高于 Goal 的转发档位时），最后一条不是 user 消息也一样。
	paused := append(append([]string(nil), history...), guardPauseOutput(pauseID, guardPausedGoalJSON))
	configurationUpdate := `{"type":"configuration_update","reasoning":{"effort":"xhigh"}}`
	resumeGoal := guardUser("<codex_internal_context source=\"user_goal\">\nUser set goal status: \"active\".\n</codex_internal_context>")
	for _, tc := range []struct {
		trigger string
		tail    []string
	}{
		{"", []string{guardUser("暂停之后我接着说")}},
		{"", []string{guardUser("暂停之后我接着说"), configurationUpdate}},
		{"goal", []string{resumeGoal, guardUser(guardGoalContinuation), configurationUpdate}},
	} {
		decision := decideGuard(CodexAutomationGuard{GoalPause: true}, guardBody(tc.trigger, append(append([]string(nil), paused...), tc.tail...)...), header)
		require.Equal(t, CodexGuardForward, decision.Action, tc.tail)
		require.False(t, decision.PauseFailed, tc.tail)
		require.True(t, decision.BodyChanged, tc.tail)
		require.NotContains(t, string(decision.Body), pauseID, tc.tail)
	}

	// 目标已暂停、这一轮被 Stop hook 拉回来：照常转发，不算客户端没接受暂停。
	hooked := decideGuard(CodexAutomationGuard{GoalPause: true}, guardBody("goal", append(append([]string(nil), paused...), guardUser(guardHookPrompt))...), header)
	require.Equal(t, CodexGuardForward, hooked.Action)
	require.Equal(t, 2, hooked.GoalRounds)
	require.False(t, hooked.PauseRetried)

	// 结果以内容数组发回也能认出。
	arrayOutput := `{"type":"function_call_output","call_id":` + guardJSON(pauseID) + `,"output":[{"type":"input_text","text":` + guardJSON(guardPausedGoalJSON) + `}]}`
	require.Equal(t, CodexGuardReplyEnd, decideGuard(CodexAutomationGuard{GoalPause: true}, guardBody("goal", append(history, arrayOutput)...), header).Action)

	// 客户端没能执行暂停（不支持目标工具、目标已结束等）：去掉网关的调用后照常转发。
	for _, failed := range []string{"unsupported call: update_goal", `{"goal":{"status":"complete"}}`, "ok"} {
		decision := decideGuard(CodexAutomationGuard{GoalPause: true}, guardBody("goal", append(history, guardPauseOutput(pauseID, failed))...), header)
		require.Equal(t, CodexGuardForward, decision.Action, failed)
		require.True(t, decision.PauseFailed, failed)
		require.True(t, decision.BodyChanged, failed)
		require.NotContains(t, string(decision.Body), pauseID, failed)
	}

	// 暂停过一次目标仍在续跑：照常转发，不再重复暂停，并且转发的请求里去掉了网关的调用。
	again := guardBody("goal", append(history, guardPauseOutput(pauseID, "unsupported call: update_goal"), guardAssistant("继续做"), guardUser(guardGoalContinuation))...)
	decision := decideGuard(CodexAutomationGuard{GoalPause: true}, again, header)
	require.Equal(t, CodexGuardForward, decision.Action)
	require.True(t, decision.PauseRetried)
	require.True(t, decision.BodyChanged)
	require.NotContains(t, string(decision.Body), pauseID)
	require.Contains(t, string(decision.Body), "继续做")

	// 用户恢复目标后重新计数：恢复后的第一轮照常转发，第二轮再暂停。网关结束那一轮的空响应不会留下任何条目。
	resumed := append(history, guardPauseOutput(pauseID, guardPausedGoalJSON),
		guardUser("<codex_internal_context source=\"user_goal\">\nUser set goal status: \"active\".\n</codex_internal_context>"),
		guardUser(guardGoalContinuation))
	require.Equal(t, CodexGuardForward, decideGuard(CodexAutomationGuard{GoalPause: true}, guardBody("goal", resumed...), header).Action)
	resumedSecond := append(resumed, guardAssistant("y"), guardUser(guardGoalContinuation))
	require.Equal(t, CodexGuardReplyGoalPause, decideGuard(CodexAutomationGuard{GoalPause: true}, guardBody("goal", resumedSecond...), header).Action)
}

// 压缩会去掉之前的续跑说明；续跑次数要接着压缩前的往上加，直到用户再次操作。
func TestCodexGuardGoalCountSurvivesCompaction(t *testing.T) {
	c := newGuardWindowClient(CodexAutomationGuard{GoalPause: true})
	start := []string{guardUser(guardGoalSet), guardUser(guardGoalObjective), guardUser(guardGoalContinuation)}

	// 设定目标后的第一轮续跑，跑到一半本地压缩：目标说明、续跑说明和之前的输出都换成了摘要。
	require.Equal(t, CodexGuardForward, c.decide("goal", "g1", 0, start...).Action)
	require.Equal(t, CodexGuardForward, c.decide("goal", "g1", 0, guardItems(start, guardSteps(3))...).Action)
	require.Equal(t, CodexGuardForward, c.decide("goal", "g1", 1, guardUser(guardCompactionSummary)).Action)
	afterCompaction := guardItems([]string{guardUser(guardCompactionSummary)}, guardSteps(2))
	require.Equal(t, CodexGuardForward, c.decide("goal", "g1", 1, afterCompaction...).Action)

	// 第二次续跑：请求体里只看得到一次续跑，加上压缩前的那次就是第二次，网关回暂停调用。
	second := guardItems(afterCompaction, []string{guardAssistant("done"), guardUser(guardGoalContinuation)})
	require.Equal(t, CodexGuardReplyGoalPause, c.decide("goal", "g2", 1, second...).Action)
	// 只看请求体时会多放过一轮。
	bodyOnly := guardBodyMeta(map[string]any{"thread_id": "thread-1", "turn_id": "g2", "request_kind": "turn", "turn_trigger": "goal"}, second...)
	require.Equal(t, CodexGuardForward, decideGuard(c.guard, bodyOnly, guardHeader()).Action)

	// 用户回了话：重新计数，下一次续跑照常转发。
	replied := guardItems(second, []string{guardAssistant("已暂停"), guardUser("接着把测试补上")})
	require.Equal(t, CodexGuardForward, c.decide("user", "h1", 1, replied...).Action)
	require.Equal(t, CodexGuardForward, c.decide("goal", "g3", 1, guardItems(replied, []string{guardAssistant("ok"), guardUser(guardGoalContinuation)})...).Action)

	// 下一次续跑开始前又压缩了一次：保留下来的用户消息之后没有模型输出，但这不是用户刚操作，不重新计数。
	require.Equal(t, CodexGuardReplyGoalPause, c.decide("goal", "g4", 2, guardUser("接着把测试补上"), guardUser(guardCompactionSummary), guardUser(guardGoalContinuation)).Action)

	// 用户 /goal resume（新的 user_goal 说明）：重新计数，恢复后照常推进一轮。
	resumed := []string{guardUser("接着把测试补上"), guardUser(guardCompactionSummary), guardAssistant("已暂停"), guardUser(guardGoalSet), guardUser(guardGoalContinuation)}
	require.Equal(t, CodexGuardForward, c.decide("goal", "g5", 2, resumed...).Action)

	// 用户先 /compact 再恢复目标：恢复排在压缩摘要之后，是新的操作，照常推进一轮，再下一轮才暂停。
	for i, summary := range []string{guardUser(guardCompactionSummary), `{"type":"compaction","encrypted_content":"x"}`} {
		afterCompact := []string{guardUser("接着把测试补上"), summary, guardUser(guardGoalSet), guardUser(guardGoalContinuation)}
		require.Equal(t, CodexGuardForward, c.decide("goal", fmt.Sprintf("r%d", i), 3+i, afterCompact...).Action, i)
		next := guardItems(afterCompact, []string{guardAssistant("ok"), guardUser(guardGoalContinuation)})
		require.Equal(t, CodexGuardReplyGoalPause, c.decide("goal", fmt.Sprintf("s%d", i), 3+i, next...).Action, i)
	}
}

func TestCodexGuardWindowTracker(t *testing.T) {
	var none *CodexGuardWindowTracker
	require.Equal(t, 1, none.observe(codexGuardWindowObservation{key: "7:a", window: "0/x", goalRounds: 1}, time.Now()))

	tracker := NewCodexGuardWindowTracker(time.Hour)
	now := time.Unix(1_800_000_000, 0)
	// 缺少对话或窗口信息时不记录。
	require.Equal(t, 1, tracker.observe(codexGuardWindowObservation{key: "7:a", goalRounds: 1}, now))
	require.Equal(t, 1, tracker.observe(codexGuardWindowObservation{window: "0/x", goalRounds: 1}, now))
	require.Zero(t, tracker.size())

	// 同一请求重试（同一窗口、同样的次数）不会重复累计；换窗口时加上之前窗口里的次数。
	tracker.observe(codexGuardWindowObservation{key: "7:a", window: "0/x", goalRounds: 1}, now)
	tracker.observe(codexGuardWindowObservation{key: "7:a", window: "0/x", goalRounds: 1}, now)
	require.Equal(t, 2, tracker.observe(codexGuardWindowObservation{key: "7:a", window: "1/y", goalRounds: 1}, now.Add(time.Minute)))
	// 用户发起的回合从头数。
	require.Zero(t, tracker.observe(codexGuardWindowObservation{key: "7:a", window: "1/y", humanTurn: true}, now.Add(2*time.Minute)))
	// 别的 API Key 或对话互不影响。
	require.Equal(t, 1, tracker.observe(codexGuardWindowObservation{key: "8:a", window: "1/y", goalRounds: 1}, now.Add(time.Minute)))
	require.Equal(t, 2, tracker.size())
	// 超过 ttl 没有新请求的对话会被清掉。
	tracker.observe(codexGuardWindowObservation{key: "9:b", window: "0/x"}, now.Add(3*time.Hour))
	require.Equal(t, 1, tracker.size())
}

func TestCodexGuardExecAndSubagentSerial(t *testing.T) {
	execHeader := guardHeader("User-Agent", "codex_exec/0.170.0 (Ubuntu 24.4.0; x86_64) unknown (codex_exec; 0.170.0)", "originator", "codex_exec")
	guard := CodexAutomationGuard{ExecSerial: true, SubagentSerial: true}

	// 0.170 的 exec 没有 turn_trigger，按 User-Agent / originator 认出；只排队，跑多少步都照常转发。
	execBody := guardBody("", append([]string{guardUser("跑一遍测试")}, guardSteps(300)...)...)
	decision := decideGuard(guard, execBody, execHeader)
	require.Equal(t, "exec:7", decision.SerialKey)
	require.Equal(t, CodexSerialKindExec, decision.SerialKind)
	require.Equal(t, CodexGuardForward, decision.Action)
	require.Equal(t, "exec:7", decideGuard(guard, guardBody("exec", guardUser("x")), guardHeader()).SerialKey, "0.179 带 turn_trigger=exec")

	// 子代理按主对话排队；同一请求只排一个队。
	child := guardBody("user", guardUser("task for child"))
	decision = decideGuard(guard, child, guardHeader("x-openai-subagent", "collab_spawn", "x-codex-parent-thread-id", "thread-1"))
	require.Equal(t, "subagent:7:thread-1", decision.SerialKey)
	require.Equal(t, CodexSerialKindSubagent, decision.SerialKind)
	require.Equal(t, CodexGuardForward, decision.Action)
	execChild := decideGuard(guard, child, func() http.Header {
		h := execHeader.Clone()
		h.Set("x-openai-subagent", "collab_spawn")
		return h
	}())
	require.Equal(t, "exec:7", execChild.SerialKey)

	// 主对话和审核、压缩、标题等附属请求不排队。
	require.Empty(t, decideGuard(guard, child, guardHeader()).SerialKey)
	review := guardBody("user", append([]string{guardUser("review")}, guardSteps(200)...)...)
	decision = decideGuard(CodexAutomationGuard{SubagentSerial: true}, review, guardHeader("x-openai-subagent", "review"))
	require.Equal(t, CodexGuardForward, decision.Action)
	require.Empty(t, decision.SerialKey)
	// 开关关着时不排队。
	require.Empty(t, decideGuard(CodexAutomationGuard{GoalPause: true}, execBody, execHeader).SerialKey)
}

func TestCodexGuardOnlyAnswersRecognisedStreamingTurns(t *testing.T) {
	guard := CodexAutomationGuard{GoalPause: true}
	items := []string{guardUser(guardGoalSet), guardUser(guardGoalContinuation), guardAssistant("x"), guardUser(guardGoalContinuation)}
	body := guardBody("goal", items...)
	require.Equal(t, CodexGuardReplyGoalPause, decideGuard(guard, body, guardHeader()).Action)

	// 不是 Codex 客户端。
	plain := []byte(`{"model":"gpt-5","stream":true,"input":[` + strings.Join(items, ",") + `]}`)
	other := http.Header{}
	other.Set("User-Agent", "python-requests/2.32")
	require.Equal(t, CodexGuardForward, decideGuard(guard, plain, other).Action)

	// 非流式、要求结构化输出、不是目标续跑的回合、压缩请求。
	require.Equal(t, CodexGuardForward, decideGuard(guard, []byte(strings.Replace(string(body), `"stream":true`, `"stream":false`, 1)), guardHeader()).Action)
	structured := []byte(strings.Replace(string(body), `"stream":true`, `"stream":true,"text":{"format":{"type":"json_schema","name":"x","schema":{}}}`, 1))
	require.Equal(t, CodexGuardForward, decideGuard(guard, structured, guardHeader()).Action)
	require.Equal(t, CodexGuardForward, decideGuard(guard, guardBody("thread_title", items...), guardHeader()).Action)
	require.Equal(t, CodexGuardForward, decideGuard(guard, guardBody("user", items...), guardHeader()).Action)
	require.Equal(t, CodexGuardForward, DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: body, Header: guardHeader(), Compact: true}).Action)

	// 请求头和请求体里的回合信息不一致时不处理。
	h := guardHeader(codexTurnMetadataHeader, `{"turn_trigger":"user"}`)
	require.Equal(t, CodexGuardForward, decideGuard(guard, body, h).Action)
}

func TestStripCodexGuardItems(t *testing.T) {
	pauseID := codexGuardCallIDPrefix + codexGoalPauseCallTag + "1"
	body := guardBody("user", guardUser("a"), guardPauseCall(pauseID), guardOutput(pauseID), guardAssistant("paused"), guardCall("call_x"), guardOutput("call_x"))
	stripped, changed := StripCodexGuardItems(body)
	require.True(t, changed)
	require.NotContains(t, string(stripped), pauseID)
	require.Equal(t, int64(6), gjson.GetBytes(stripped, "input.#").Int())
	require.Equal(t, "call_x", gjson.GetBytes(stripped, "input.4.call_id").String())
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(stripped, "model").String())

	untouched := guardBody("user", guardUser("a"))
	same, changed := StripCodexGuardItems(untouched)
	require.False(t, changed)
	require.Equal(t, untouched, same)

	// 压缩请求同样去掉。
	decision := DecideCodexAutomationGuard(CodexAutomationGuard{}, CodexGuardRequest{Body: body, Header: guardHeader(), Compact: true})
	require.True(t, decision.BodyChanged)
	require.NotContains(t, string(decision.Body), pauseID)
}

func TestCodexGuardSyntheticResponseSSE(t *testing.T) {
	now := time.Unix(1797653696, 0)
	pause := BuildCodexGuardSyntheticResponse(CodexGuardDecision{Action: CodexGuardReplyGoalPause}, "gpt-6.3-astra", now)
	events := parseGuardSSE(t, pause.SSE())
	require.Equal(t, []string{"response.created", "response.in_progress", "response.output_item.added", "response.output_item.done", "response.completed"}, guardEventTypes(events))
	done := events[3].Get("item")
	require.Equal(t, "function_call", done.Get("type").String())
	require.Equal(t, "update_goal", done.Get("name").String())
	require.Equal(t, "goals", done.Get("namespace").String())
	require.Equal(t, `{"status":"paused"}`, done.Get("arguments").String())
	require.True(t, strings.HasPrefix(done.Get("call_id").String(), codexGuardCallIDPrefix+codexGoalPauseCallTag))
	require.False(t, done.Get("id").Exists(), "items must not carry ids the upstream would not know")
	completed := events[4].Get("response")
	require.Equal(t, "completed", completed.Get("status").String())
	require.Equal(t, done.Raw, completed.Get("output.0").Raw)
	require.False(t, completed.Get("usage").Exists())

	// 结束这一轮的响应不带任何条目：没有文字，也没有工具调用。
	end := BuildCodexGuardSyntheticResponse(CodexGuardDecision{Action: CodexGuardReplyEnd}, "gpt-6.3-astra", now)
	endEvents := parseGuardSSE(t, end.SSE())
	require.Equal(t, []string{"response.created", "response.in_progress", "response.completed"}, guardEventTypes(endEvents))
	require.Equal(t, "completed", endEvents[2].Get("response.status").String())
	require.Equal(t, "[]", endEvents[2].Get("response.output").Raw)
	require.Equal(t, "completed", gjson.ParseBytes(end.JSON()).Get("status").String())
}

func parseGuardSSE(t *testing.T, raw []byte) []gjson.Result {
	t.Helper()
	var events []gjson.Result
	for _, block := range strings.Split(strings.TrimSpace(string(raw)), "\n\n") {
		lines := strings.Split(block, "\n")
		require.Len(t, lines, 2)
		require.True(t, strings.HasPrefix(lines[0], "event: "))
		data := strings.TrimPrefix(lines[1], "data: ")
		require.True(t, gjson.Valid(data))
		event := gjson.Parse(data)
		require.Equal(t, strings.TrimPrefix(lines[0], "event: "), event.Get("type").String())
		events = append(events, event)
	}
	return events
}

func guardEventTypes(events []gjson.Result) []string {
	types := make([]string, 0, len(events))
	for _, event := range events {
		types = append(types, event.Get("type").String())
	}
	return types
}

func TestCodexAutomationGuardSettings(t *testing.T) {
	group := &Group{Platform: PlatformOpenAI, CodexFilterGoal: true, CodexSubagentSerial: true}
	guard := CodexAutomationGuardForGroup(group)
	require.True(t, guard.Enabled())
	require.True(t, guard.GoalPause, "过滤 Goal 打开时暂停第二次自动续跑")
	require.False(t, guard.ExecSerial)
	require.True(t, guard.SubagentSerial)
	require.True(t, CodexAutomationGuardForGroup(&Group{Platform: PlatformComposite, CodexExecSerial: true}).ExecSerial)
	require.False(t, CodexAutomationGuardForGroup(&Group{Platform: PlatformAnthropic, CodexFilterGoal: true}).Enabled())
	require.False(t, CodexAutomationGuardForGroup(nil).Enabled())
	require.False(t, CodexAutomationGuard{}.Enabled())
}

func TestCodexSerialLanes(t *testing.T) {
	lanes := NewCodexSerialLanes()
	first := lanes.Join("k")
	first.Slot() <- struct{}{}
	first.MarkHeld()

	second := lanes.Join("k")
	select {
	case second.Slot() <- struct{}{}:
		t.Fatal("second request must wait while the first holds the lane")
	default:
	}
	other := lanes.Join("other")
	select {
	case other.Slot() <- struct{}{}:
		other.MarkHeld()
	default:
		t.Fatal("another key must not wait")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	acquired := make(chan struct{})
	go func() {
		defer wg.Done()
		second.Slot() <- struct{}{}
		second.MarkHeld()
		close(acquired)
	}()
	first.Release()
	first.Release() // 重复调用无副作用
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("second request did not get the lane after release")
	}
	wg.Wait()
	second.Release()
	other.Release()
	require.Zero(t, lanes.size())

	// 等太久放弃的请求离开队列后不占位置。
	held := lanes.Join("k")
	held.Slot() <- struct{}{}
	held.MarkHeld()
	gaveUp := lanes.Join("k")
	gaveUp.Release()
	require.False(t, gaveUp.Held())
	held.Release()
	require.Zero(t, lanes.size())
}

func TestCodexGuardReplyLimiter(t *testing.T) {
	limiter := NewCodexGuardReplyLimiter(time.Minute, 2)
	now := time.Unix(1000, 0)
	require.True(t, limiter.Allow("a", now))
	require.True(t, limiter.Allow("a", now.Add(time.Second)))
	require.False(t, limiter.Allow("a", now.Add(2*time.Second)))
	require.True(t, limiter.Allow("b", now.Add(2*time.Second)))
	require.True(t, limiter.Allow("a", now.Add(61*time.Second)))
	require.True(t, limiter.Allow("", now))
	var nilLimiter *CodexGuardReplyLimiter
	require.True(t, nilLimiter.Allow("a", now))
}
