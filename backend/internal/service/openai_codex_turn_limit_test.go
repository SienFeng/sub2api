package service

import (
	"net/http"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// turnLimitClient 模拟同一把 API Key 的连续请求：时间由测试推进，计时表共用。
type turnLimitClient struct {
	guard   CodexAutomationGuard
	tracker *CodexTurnLimitTracker
	now     time.Time
	header  http.Header
}

func newTurnLimitClient() *turnLimitClient {
	return &turnLimitClient{
		guard:   CodexAutomationGuard{TurnLimit: 30 * time.Minute, TurnLimitEffort: "low"},
		tracker: NewCodexTurnLimitTracker(24 * time.Hour),
		now:     time.Unix(1_800_000_000, 0),
		header:  guardHeader(),
	}
}

func (c *turnLimitClient) send(body []byte) CodexGuardDecision {
	return DecideCodexAutomationGuard(c.guard, CodexGuardRequest{
		Body: body, Header: c.header, APIKeyID: 7, Turns: c.tracker, Now: c.now,
	})
}

func turnLimitMeta(turnID, trigger string, extra ...string) map[string]any {
	meta := map[string]any{"thread_id": "thread-1", "turn_id": turnID, "request_kind": "turn", "turn_trigger": trigger,
		"window_number": 0, "context_window_id": "ctx-0", "reasoning_effort": "high"}
	for i := 0; i+1 < len(extra); i += 2 {
		meta[extra[i]] = extra[i+1]
	}
	return meta
}

func turnLimitTurn(turnID, prompt string, steps int) []byte {
	return guardBodyMeta(turnLimitMeta(turnID, "user"), guardItems([]string{guardUser(prompt)}, guardSteps(steps))...)
}

func TestCodexTurnLimitWrapsUpAfterLimit(t *testing.T) {
	c := newTurnLimitClient()
	require.False(t, c.send(turnLimitTurn("t1", "持续开发两小时", 0)).WrapUp)

	c.now = c.now.Add(30*time.Minute - time.Second)
	body := turnLimitTurn("t1", "持续开发两小时", 1)
	before := c.send(body)
	require.False(t, before.WrapUp)
	require.False(t, before.BodyChanged)
	require.Equal(t, string(body), string(before.Body))

	c.now = c.now.Add(time.Second)
	body = turnLimitTurn("t1", "持续开发两小时", 2)
	after := c.send(body)
	require.True(t, after.WrapUp)
	require.False(t, after.WrapUpInsisted)
	require.Equal(t, 30*time.Minute, after.TurnElapsed)
	require.Equal(t, CodexGuardForward, after.Action)

	was, now := gjson.GetBytes(body, "input").Array(), gjson.GetBytes(after.Body, "input").Array()
	require.Len(t, now, len(was)+2)
	for i, item := range was {
		require.Equal(t, item.Raw, now[i].Raw, "原有条目不能动，否则提示缓存失效")
	}
	note := now[len(was)]
	require.Equal(t, "developer", note.Get("role").Str)
	require.Equal(t, `完成当前这一步后，向用户总结已完成的内容、未完成的内容和需要用户补充的材料，并告诉用户回复"继续"即可接着做，然后结束本轮。`,
		note.Get("content.0.text").Str)
	require.Equal(t, "configuration_update", now[len(was)+1].Get("type").Str)
	require.Equal(t, "low", now[len(was)+1].Get("reasoning.effort").Str)
}

// 真实上游在 tool_choice=none 时，想调工具的模型会一直产出推理、不结束，所以只换更明确的措辞，不禁工具。
func TestCodexTurnLimitInsistsAfterGrace(t *testing.T) {
	c := newTurnLimitClient()
	c.send(turnLimitTurn("t1", "做吧", 0))
	c.now = c.now.Add(31 * time.Minute)
	note := func(d CodexGuardDecision) string {
		items := gjson.GetBytes(d.Body, "input").Array()
		return items[len(items)-2].Get("content.0.text").Str
	}
	for i := 1; i <= 4; i++ {
		d := c.send(turnLimitTurn("t1", "做吧", i))
		require.True(t, d.WrapUp, i)
		require.False(t, d.WrapUpInsisted, i)
		require.Contains(t, note(d), "完成当前这一步后", i)
		// 断线重发同一请求不占宽限次数。
		require.False(t, c.send(turnLimitTurn("t1", "做吧", i)).WrapUpInsisted, i)
	}
	for i := 5; i <= 7; i++ {
		body := turnLimitTurn("t1", "做吧", i)
		d := c.send(body)
		require.True(t, d.WrapUp && d.WrapUpInsisted, i)
		require.Contains(t, note(d), "不要再调用任何工具", i)
		require.Equal(t, gjson.GetBytes(body, "tool_choice").Raw, gjson.GetBytes(d.Body, "tool_choice").Raw, i)
	}
}

func TestCodexTurnLimitResets(t *testing.T) {
	first := guardItems([]string{guardUser("继续")}, guardSteps(1))
	cases := []struct {
		name  string
		body  []byte
		reset bool
	}{
		{"新的一轮", guardBodyMeta(turnLimitMeta("t2", "user"), guardItems(first, []string{guardAssistant("好"), guardUser("下一步")})...), true},
		{"连续两次一样的继续", guardBodyMeta(turnLimitMeta("t2", "user"), guardItems(first, []string{guardAssistant("好"), guardUser("继续")})...), true},
		{"同一轮里插话", guardBodyMeta(turnLimitMeta("t1", "user"), guardItems(first, []string{guardUser("先改登录页")})...), true},
		{"同一请求重发", guardBodyMeta(turnLimitMeta("t1", "user"), guardUser("继续")), false},
		{"同一轮继续调工具", guardBodyMeta(turnLimitMeta("t1", "user"), guardItems([]string{guardUser("继续")}, guardSteps(3))...), false},
		{"Goal 自动续跑", guardBodyMeta(turnLimitMeta("t2", "goal"), guardItems(first, []string{guardAssistant("好"), guardUser(guardGoalConverted)}, guardSteps(1))...), false},
		{"Stop hook 不让结束", guardBodyMeta(turnLimitMeta("t1", "user"), guardItems(first, []string{guardAssistant("好"), guardUser(guardHookPrompt)})...), false},
		{"压缩期间插话", guardBodyMeta(turnLimitMeta("t1", "user", "context_window_id", "ctx-1"), guardUser("继续"), guardUser(guardCompactionSummary), guardUser("先改登录页")), true},
		{"压缩后恢复目标", guardBodyMeta(turnLimitMeta("t2", "goal", "context_window_id", "ctx-1"), guardUser("继续"), `{"type":"compaction","encrypted_content":"x"}`, guardUser(guardGoalSet)), true},
		{"压缩后只剩旧的用户消息", guardBodyMeta(turnLimitMeta("t1", "user", "context_window_id", "ctx-1"), guardUser("更早的话"), guardUser("继续"), guardUser(guardCompactionSummary)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTurnLimitClient()
			c.send(guardBodyMeta(turnLimitMeta("t1", "user"), guardUser("继续")))
			c.now = c.now.Add(31 * time.Minute)
			require.Equal(t, !tc.reset, c.send(tc.body).WrapUp)
		})
	}
}

const guardHookPrompt = `<hook_prompt hook_run_id="stop:0">测试没过，不许停</hook_prompt>`

// 只拦一次的 Stop hook（比如结束前先跑一遍测试）很常见，拉回来后仍要求总结；一直拦的，第二次起不再要求总结，
// 否则会一直总结、一直被拉回来。
func TestCodexTurnLimitStopHookDoesNotLoop(t *testing.T) {
	c := newTurnLimitClient()
	c.send(turnLimitTurn("t1", "做吧", 0))
	c.now = c.now.Add(31 * time.Minute)
	turn := func(items ...string) []byte {
		return guardBodyMeta(turnLimitMeta("t1", "user"), guardItems([]string{guardUser("做吧")}, items)...)
	}
	// 到点之前就被 hook 拉回来过一次，不影响到点时要求总结。
	before := []string{guardAssistant("好了"), guardUser(guardHookPrompt)}
	require.True(t, c.send(turn(before...)).WrapUp)

	once := guardItems(before, []string{guardAssistant("总结"), guardUser(guardHookPrompt)})
	require.True(t, c.send(turn(once...)).WrapUp, "只被拉回来一次，仍要求总结")
	require.True(t, c.send(turn(guardItems(once, guardSteps(6))...)).WrapUp)

	after := guardItems(once, []string{guardAssistant("总结"), guardUser(guardHookPrompt)})
	for i, items := range [][]string{after, guardItems(after, guardSteps(6)), before} {
		d := c.send(turn(items...))
		require.False(t, d.WrapUp, i)
		require.NotContains(t, string(d.Body), "结束本轮", i)
		require.NotEqual(t, "none", gjson.GetBytes(d.Body, "tool_choice").String(), i)
		items := gjson.GetBytes(d.Body, "input").Array()
		require.Equal(t, "low", items[len(items)-1].Get("reasoning.effort").Str, "仍用收尾档位")
	}
	// 用户再发话后恢复正常。
	c.send(turnLimitTurn("t2", "继续", 0))
	c.now = c.now.Add(31 * time.Minute)
	require.True(t, c.send(turnLimitTurn("t2", "继续", 1)).WrapUp)
}

// 计时表要保存一天，存进去的短字符串不能连着整个请求正文。
func TestCodexTurnLimitTrackerDoesNotRetainBody(t *testing.T) {
	c := newTurnLimitClient()
	body := []byte(`{"stream":true,"client_metadata":{"thread_id":"thread-9","turn_id":"turn-9"},"input":[` + guardUser("做吧") + `]}`)
	c.send(body)
	entry := c.tracker.entries[codexGuardWindowKey(7, "thread-9")]
	require.NotNil(t, entry)
	require.Equal(t, "turn-9", entry.turnID)
	at := uintptr(unsafe.Pointer(unsafe.StringData(entry.turnID)))
	from := uintptr(unsafe.Pointer(&body[0]))
	require.False(t, at >= from && at < from+uintptr(len(body)))
}

// 目标还没完成时，客户端每结束一轮就自动再开一轮。超时后若仍只要求总结，就会变成一轮接一轮地总结，
// 所以改为让客户端把目标设为已暂停。
func TestCodexTurnLimitPausesGoalInsteadOfLooping(t *testing.T) {
	first := guardItems([]string{guardUser(guardGoalSet)}, guardSteps(1))
	nextRound := guardItems(first, []string{guardAssistant("总结"), guardUser(guardGoalContinuation)})
	goalTurn := func(items ...string) []byte {
		return guardBodyMeta(turnLimitMeta("t2", "goal"), items...)
	}
	start := func(after time.Duration) *turnLimitClient {
		c := newTurnLimitClient()
		c.send(guardBodyMeta(turnLimitMeta("t1", "goal"), first...))
		c.now = c.now.Add(after)
		return c
	}

	d := start(31 * time.Minute).send(goalTurn(nextRound...))
	require.Equal(t, CodexGuardReplyGoalPause, d.Action)
	require.Equal(t, CodexGuardReasonGoalTurnLimit, d.Reason)
	require.False(t, d.WrapUp)

	c := start(29 * time.Minute)
	require.Equal(t, CodexGuardForward, c.send(goalTurn(nextRound...)).Action, "没到时间照常续跑")
	c.now = c.now.Add(2 * time.Minute)
	d = c.send(goalTurn(guardItems(nextRound, guardSteps(1))...))
	require.Equal(t, CodexGuardForward, d.Action)
	require.True(t, d.WrapUp, "续跑到一半才超时，先让模型总结")

	callID := codexGuardCallIDPrefix + "goalpause_1"
	pause, failed := guardPauseCall(callID), guardPauseOutput(callID, "unsupported call")
	d = start(31 * time.Minute).send(goalTurn(guardItems(nextRound, []string{pause, failed})...))
	require.Equal(t, CodexGuardForward, d.Action)
	require.False(t, d.WrapUp, "目标暂停不了时照常转发，不一轮接一轮地总结")
}

// 恢复目标的文字每次都一样，上一次恢复又被压缩去掉了：换了窗口、排在压缩摘要之后就是新的操作，要重新计时。
func TestCodexTurnLimitResumeAfterEachCompaction(t *testing.T) {
	c := newTurnLimitClient()
	resume := []string{guardUser("做吧"), guardUser(guardCompactionSummary), guardUser(guardGoalSet), guardUser(guardGoalContinuation)}
	for _, id := range []string{"1", "2", "3"} {
		body := guardBodyMeta(turnLimitMeta("t"+id, "goal", "context_window_id", "ctx-"+id), resume...)
		for range 2 { // 断线重发也一样
			d := c.send(body)
			require.Equal(t, CodexGuardForward, d.Action, id)
			require.False(t, d.WrapUp, id)
		}
		c.now = c.now.Add(31 * time.Minute)
		require.Equal(t, CodexGuardReplyGoalPause, c.send(body).Action, "同一窗口里重发不重新计时")
	}
}

// 目标已经暂停，这一轮又被 Stop hook 拉回来：和普通回合一样收尾、降档，不能当成客户端没接受暂停。
func TestCodexTurnLimitGoalPausedThenStopHook(t *testing.T) {
	callID := codexGuardCallIDPrefix + codexGoalPauseCallTag + "1"
	first := guardItems([]string{guardUser(guardGoalSet)}, guardSteps(1))
	fresh := guardItems(first, []string{guardAssistant("总结"), guardUser(guardGoalContinuation)})
	paused := guardItems(fresh, []string{guardPauseCall(callID), guardPauseOutput(callID, guardPausedGoalJSON)})
	hooked := guardItems(paused, []string{guardUser(guardHookPrompt)})
	hookedTwice := guardItems(hooked, []string{guardAssistant("总结"), guardUser(guardHookPrompt)})

	for _, goalPause := range []bool{false, true} {
		c := newTurnLimitClient()
		c.guard.GoalPause = goalPause
		send := func(items []string) CodexGuardDecision {
			return c.send(guardBodyMeta(turnLimitMeta("t2", "goal"), items...))
		}
		c.send(guardBodyMeta(turnLimitMeta("t1", "goal"), first...))
		c.now = c.now.Add(31 * time.Minute)
		require.Equal(t, CodexGuardReplyGoalPause, send(fresh).Action)
		require.Equal(t, CodexGuardReplyEnd, send(paused).Action)
		// 过滤 Goal 可能在最后补一条换档记录，也不能当成暂停的回执再回空响应，否则会和 hook 来回空转。
		withUpdate := guardItems(hooked, []string{`{"type":"configuration_update","reasoning":{"effort":"high"}}`})
		for i, step := range []struct {
			items  []string
			wrapUp bool
		}{
			{hooked, true}, {withUpdate, true}, {guardItems(hooked, guardSteps(2)), true}, {hookedTwice, false},
		} {
			d := send(step.items)
			require.Equal(t, CodexGuardForward, d.Action, i)
			require.False(t, d.PauseRetried, i)
			require.Equal(t, step.wrapUp, d.WrapUp, i)
			require.Equal(t, "low", codexFrameTurnWireEffort(d.Body), i)
			require.NotContains(t, string(d.Body), callID, i)
		}
	}
}

func TestCodexTurnLimitSubagentSharesRootClock(t *testing.T) {
	c := newTurnLimitClient()
	c.send(turnLimitTurn("t1", "做吧", 0))
	c.now = c.now.Add(31 * time.Minute)

	sub := newTurnLimitClient()
	sub.tracker, sub.now, sub.header = c.tracker, c.now, guardHeader("x-openai-subagent", "collab_spawn")
	d := sub.send(guardBodyMeta(turnLimitMeta("sub-turn", "", "thread_id", "thread-sub", "subagent_kind", "thread_spawn"), guardUser("子任务")))
	require.True(t, d.WrapUp)
	require.True(t, c.send(turnLimitTurn("t1", "做吧", 1)).WrapUp, "子代理不能让主对话重新计时")
}

func TestCodexTurnLimitEffort(t *testing.T) {
	run := func(target, model, body string) gjson.Result {
		c := newTurnLimitClient()
		c.guard.TurnLimitEffort = target
		raw := []byte(strings.Replace(body, "gpt-6.3-astra", model, 1))
		c.send(raw)
		c.now = c.now.Add(31 * time.Minute)
		d := c.send(raw)
		require.True(t, d.WrapUp)
		return gjson.ParseBytes(d.Body)
	}
	withTop := func(effort string) string {
		return strings.Replace(string(turnLimitTurn("t1", "做吧", 1)), `"stream":true`, `"stream":true,"reasoning":{"effort":"`+effort+`"}`, 1)
	}
	effortOf := func(root gjson.Result) string { return *extractOpenAIReasoningEffortFromBody([]byte(root.Raw)) }
	metaOf := func(root gjson.Result) string {
		return gjson.Get(root.Get("client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str
	}

	down := run("low", "gpt-6.3-astra", withTop("high"))
	require.Equal(t, "low", effortOf(down))
	require.Equal(t, "high", down.Get("reasoning.effort").Str, "用换档记录的模型不动顶层档位，保住提示缓存")
	require.Equal(t, "low", metaOf(down))

	require.Equal(t, "low", effortOf(run("medium", "gpt-6.3-astra", withTop("low"))), "只降不升")
	require.Equal(t, "none", run("low", "gpt-6.3-astra", withTop("none")).Get("reasoning.effort").Str)

	legacy := run("low", "gpt-5.5", withTop("high"))
	require.Equal(t, "low", legacy.Get("reasoning.effort").Str)
	require.NotContains(t, legacy.Raw, "configuration_update")
}

func TestCodexTurnLimitSyncsHeaderEffort(t *testing.T) {
	c := newTurnLimitClient()
	c.header.Set("x-codex-turn-metadata", guardJSON(turnLimitMeta("t1", "user")))
	c.send(turnLimitTurn("t1", "做吧", 0))
	require.Equal(t, "high", gjson.Get(c.header.Get("x-codex-turn-metadata"), "reasoning_effort").Str)
	c.now = c.now.Add(31 * time.Minute)
	c.send(turnLimitTurn("t1", "做吧", 1))
	require.Equal(t, "low", gjson.Get(c.header.Get("x-codex-turn-metadata"), "reasoning_effort").Str)
}

func TestCodexTurnLimitSkipsAuxiliary(t *testing.T) {
	plain := http.Header{}
	plain.Set("User-Agent", "curl/8")
	cases := map[string]struct {
		body   []byte
		header http.Header
	}{
		"压缩":      {guardBodyMeta(turnLimitMeta("t1", "user", "request_kind", "compaction"), guardUser("做吧")), guardHeader()},
		"自动审核":    {guardBodyMeta(turnLimitMeta("t1", "user"), guardUser("做吧")), guardHeader("x-openai-subagent", "guardian")},
		"非 Codex": {[]byte(`{"model":"gpt-6.3-astra","stream":true,"input":[` + guardUser("做吧") + `]}`), plain},
		"没有对话标识":  {guardBodyMeta(map[string]any{"turn_id": "t1", "request_kind": "turn"}, guardUser("做吧")), guardHeader()},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newTurnLimitClient()
			c.header = tc.header
			c.send(tc.body)
			c.now = c.now.Add(time.Hour)
			d := c.send(tc.body)
			require.False(t, d.WrapUp)
			require.Equal(t, string(tc.body), string(d.Body))
		})
	}
}

func TestCodexTurnLimitTrackerForgetsIdleConversations(t *testing.T) {
	c := newTurnLimitClient()
	c.send(turnLimitTurn("t1", "做吧", 0))
	require.Equal(t, 1, c.tracker.size())
	c.now = c.now.Add(49 * time.Hour)
	c.send(guardBodyMeta(turnLimitMeta("t9", "user", "thread_id", "thread-9"), guardUser("新对话")))
	require.Equal(t, 1, c.tracker.size())
}

func TestCodexAutomationGuardTurnLimitSettings(t *testing.T) {
	group := &Group{Platform: PlatformOpenAI, CodexTurnLimit: true, CodexTurnLimitMinutes: 45}
	guard := CodexAutomationGuardForGroup(group)
	require.True(t, guard.Enabled())
	require.Equal(t, 45*time.Minute, guard.TurnLimit)
	require.Equal(t, "low", guard.TurnLimitEffort)

	group.CodexTurnLimitEffort, group.MaxReasoningEffort = "xhigh", "medium"
	require.Equal(t, "medium", CodexAutomationGuardForGroup(group).TurnLimitEffort)
	group.CodexTurnLimitMinutes = 0
	require.Equal(t, 30*time.Minute, CodexAutomationGuardForGroup(group).TurnLimit)
	group.CodexTurnLimit = false
	require.False(t, CodexAutomationGuardForGroup(group).Enabled())
	require.True(t, CodexAutomationGuardForGroup(&Group{Platform: PlatformOpenAI, CodexDisableComputerUse: true}).DisableComputerUse)
	require.False(t, CodexAutomationGuardForGroup(&Group{Platform: PlatformAnthropic, CodexTurnLimit: true, CodexDisableComputerUse: true}).Enabled())
}
