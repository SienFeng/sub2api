package service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 以下请求体照 codex-rs 0.178 实际发出的形状拼出：developer 消息带 internal_chat_message_metadata_passthrough，
// content_item_kinds / content_item_metadata 与 content 按下标对应。

const codexHostedMultiAgentGuidance = "Before calling any multi-agent tool, read the full multi-agent skill using its listed package locator. Skip the read only if the full skill text is already in your current context. If the read fails, make note of the blocker."

func codexFilterPart(kind, text string) [3]string {
	provenance := `{"provenance":{"type":"harness","hook":false}}`
	if strings.HasPrefix(kind, "multi_agent.") {
		provenance = `{"provenance":{"type":"tool","namespace":"collaboration"}}`
	}
	return [3]string{kind, string(appendCodexJSONString(nil, text)), provenance}
}

func codexFilterMessage(role string, parts ...[3]string) string {
	content, kinds, metadata := make([]string, 0, len(parts)), make([]string, 0, len(parts)), make([]string, 0, len(parts))
	for _, part := range parts {
		content = append(content, `{"type":"input_text","text":`+part[1]+`}`)
		kinds = append(kinds, `"`+part[0]+`"`)
		metadata = append(metadata, part[2])
	}
	return `{"type":"message","role":"` + role + `","content":[` + strings.Join(content, ",") +
		`],"internal_chat_message_metadata_passthrough":{"turn_id":"t1","create_time":1797498628.0,"content_item_kinds":[` +
		strings.Join(kinds, ",") + `],"content_item_metadata":[` + strings.Join(metadata, ",") + `]}}`
}

func codexFilterUpdate(effort string) string {
	return `{"type":"configuration_update","reasoning":{"effort":"` + effort + `"}}`
}

func codexFilterBody(effort, selected string, items ...string) []byte {
	turnMetadata := `{"session_id":"s1","turn_id":"t1","reasoning_effort":"` + selected + `","turn_started_at_unix_ms":1797498627981}`
	return []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[` + strings.Join(items, ",") +
		`],"reasoning":{"effort":"` + effort + `","context":"all_turns"},"client_metadata":{"x-codex-turn-metadata":` +
		string(appendCodexJSONString(nil, turnMetadata)) + `,"thread_id":"th1"}}`)
}

func codexModeText(text string) string { return "<multi_agent_mode>" + text + "</multi_agent_mode>" }

var (
	codexFilterBase        = codexFilterMessage("developer", codexFilterPart("model.base_instructions", "You are Codex."))
	codexFilterPermissions = codexFilterPart("permissions.instructions", "<permissions instructions>sandbox</permissions instructions>")
	codexFilterUser        = codexFilterMessage("user", codexFilterPart("user.text", "fix the bug"))
	codexFilterExplicit    = codexFilterMessage("developer", codexFilterPart(codexContentKindMultiAgentMode, codexModeText(codexExplicitMultiAgentModeText)))
	codexFilterProactive   = codexFilterMessage("developer", codexFilterPart(codexContentKindMultiAgentMode, codexModeText(codexProactiveMultiAgentModeText)))
	codexFilterPersistent  = codexFilterPart("persistent_mode.instructions", "<persistent_mode>\n## Overview\n\nYou are now in persistent mode.\n</persistent_mode>")
	codexFilterBudget      = codexFilterMessage("developer", codexFilterPart("persistent_mode.turn_budget", "<developer_instructions># Instructions\n\nBe extremely persistent.</developer_instructions>\n\nThe task deadline is 2026-12-18 09:10:59 UTC."))
	codexFilterReminder    = codexFilterMessage("developer", codexFilterPart(codexContentKindCurrentTime, "<current_time_reminder>It is 2026-12-17 09:10:59 UTC.</current_time_reminder>"))
)

func codexFilterAll() CodexModeFilter {
	return CodexModeFilterForGroup(&Group{Platform: PlatformOpenAI, CodexFilterUltra: true, CodexFilterPersistent: true})
}

func TestApplyCodexModeFilter_UltraBecomesOfficialXHighRequest(t *testing.T) {
	ultra := codexFilterBody("xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"))
	xhigh := codexFilterBody("xhigh", "xhigh", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"))

	out, changed := ApplyCodexModeFilter(ultra, codexFilterAll())

	require.True(t, changed)
	require.Equal(t, string(xhigh), string(out), "过滤后应与官方选 xhigh 时发出的请求逐字节一致")
	require.NotContains(t, string(out), `\u003c`, "改写的文字沿用客户端的写法，不转义 < >")
}

func TestApplyCodexModeFilter_PersistentBecomesOfficialMediumRequest(t *testing.T) {
	persistent := codexFilterBody("disabled", "persistent",
		codexFilterBase,
		codexFilterMessage("developer", codexFilterPermissions, codexFilterPersistent),
		codexFilterExplicit, codexFilterBudget, codexFilterUser, codexFilterReminder, codexFilterUpdate("disabled"))
	medium := codexFilterBody("medium", "medium",
		codexFilterBase,
		codexFilterMessage("developer", codexFilterPermissions),
		codexFilterExplicit, codexFilterUser, codexFilterUpdate("medium"))

	out, changed := ApplyCodexModeFilter(persistent, codexFilterAll())

	require.True(t, changed)
	require.Equal(t, string(medium), string(out), "去掉持续模式三类内容后应与官方选 medium 时的请求逐字节一致")
}

func TestApplyCodexModeFilter_RewritesHistoryAfterSwitchingAway(t *testing.T) {
	// xhigh → Ultra → Persistent → xhigh：历史里的旧说明每轮都同样改写，换档时追加的那条消息里，
	// 持续模式片段去掉、多代理片段保留，kinds 与 metadata 跟着对齐。
	mixed := codexFilterMessage("developer", codexFilterPersistent,
		codexFilterPart(codexContentKindMultiAgentMode, codexModeText(codexExplicitMultiAgentModeText)))
	retired := codexFilterMessage("developer", codexFilterPart("persistent_mode.instructions", "<persistent_mode>\nThe previously provided persistent-mode instructions no longer apply.\n</persistent_mode>"))
	retiredBudget := codexFilterMessage("developer", codexFilterPart("persistent_mode.turn_budget", codexPersistentBudgetRetiredText))
	body := codexFilterBody("xhigh", "xhigh",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"),
		codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"),
		mixed, codexFilterBudget, codexFilterUser, codexFilterReminder, codexFilterUpdate("disabled"),
		retired, retiredBudget, codexFilterUser, codexFilterUpdate("xhigh"))

	out, changed := ApplyCodexModeFilter(body, codexFilterAll())

	require.True(t, changed)
	text := string(out)
	require.NotContains(t, text, "persistent_mode")
	require.NotContains(t, text, codexProactiveMultiAgentModeMarker)
	require.NotContains(t, text, "current_time_reminder")
	require.NotContains(t, text, `"disabled"`)
	// 16 条里去掉预算、时间提醒和两段撤销说明，剩 12 条。
	input := gjson.GetBytes(out, "input").Array()
	require.Len(t, input, 12)
	kept := input[7]
	require.Len(t, kept.Get("content").Array(), 1)
	require.Equal(t, []string{codexContentKindMultiAgentMode}, gjsonStrings(kept.Get("internal_chat_message_metadata_passthrough.content_item_kinds")))
	require.Len(t, kept.Get("internal_chat_message_metadata_passthrough.content_item_metadata").Array(), 1)
	require.Equal(t, "collaboration", kept.Get("internal_chat_message_metadata_passthrough.content_item_metadata.0.provenance.namespace").Str)
	require.Equal(t, "medium", input[9].Get("reasoning.effort").Str)
	require.Equal(t, "xhigh", gjson.Get(gjson.GetBytes(out, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str)
}

func TestApplyCodexModeFilter_IsStableAcrossTurnsAndIdempotent(t *testing.T) {
	turn1 := []string{codexFilterBase, codexFilterMessage("developer", codexFilterPermissions, codexFilterPersistent),
		codexFilterExplicit, codexFilterBudget, codexFilterUser, codexFilterReminder, codexFilterUpdate("disabled")}
	turn2 := append(append([]string(nil), turn1...), codexFilterUser, codexFilterReminder)

	out1, _ := ApplyCodexModeFilter(codexFilterBody("disabled", "persistent", turn1...), codexFilterAll())
	out2, _ := ApplyCodexModeFilter(codexFilterBody("disabled", "persistent", turn2...), codexFilterAll())

	input1, input2 := gjson.GetBytes(out1, "input").Raw, gjson.GetBytes(out2, "input").Raw
	require.True(t, strings.HasPrefix(input2, strings.TrimSuffix(input1, "]")), "上一轮过滤后的条目应原样出现在下一轮开头，提示缓存不受影响")

	again, changed := ApplyCodexModeFilter(out2, codexFilterAll())
	require.False(t, changed)
	require.Equal(t, string(out2), string(again))
}

func TestApplyCodexModeFilter_LeavesOtherRequestsUntouched(t *testing.T) {
	xhigh := codexFilterBody("xhigh", "xhigh", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"))
	out, changed := ApplyCodexModeFilter(xhigh, codexFilterAll())
	require.False(t, changed)
	require.Equal(t, &xhigh[0], &out[0], "没有可改的内容时返回原切片")

	ultra := codexFilterBody("xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"))
	out, changed = ApplyCodexModeFilter(ultra, CodexModeFilter{})
	require.False(t, changed)
	require.Equal(t, string(ultra), string(out), "开关关闭时不改")

	out, changed = ApplyCodexModeFilter(ultra, CodexModeFilterForGroup(&Group{Platform: PlatformOpenAI, CodexFilterPersistent: true}))
	require.False(t, changed, "只开 Persistent 时 Ultra 原样转发")
	require.Equal(t, string(ultra), string(out))

	quoted := codexFilterBody("xhigh", "xhigh", codexFilterBase, codexFilterExplicit,
		codexFilterMessage("user", codexFilterPart("user.text", codexModeText(codexProactiveMultiAgentModeText)+" <persistent_mode>")), codexFilterUpdate("xhigh"))
	out, changed = ApplyCodexModeFilter(quoted, codexFilterAll())
	require.False(t, changed, "用户自己贴进对话的同样文字不动")
	require.Equal(t, string(quoted), string(out))
}

func TestApplyCodexModeFilter_KeepsUserEnabledTimeReminderOutsidePersistent(t *testing.T) {
	body := codexFilterBody("high", "high", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterReminder, codexFilterUpdate("high"))

	out, changed := ApplyCodexModeFilter(body, codexFilterAll())

	require.False(t, changed, "没有持续模式时，用户自己在配置里打开的时间提醒保留")
	require.Equal(t, string(body), string(out))
}

func TestApplyCodexModeFilter_HostedMultiAgentVariantKeepsSuffix(t *testing.T) {
	hosted := func(policy string) string {
		return "<multi_agent_mode>\n" + policy + "\n\n" + codexHostedMultiAgentGuidance + "\n</multi_agent_mode>"
	}
	proactive := strings.Replace(codexProactiveMultiAgentModeText, "collaboration tools", "multi-agent tools", 1)
	body := codexFilterBody("xhigh", "ultra", codexFilterMessage("developer", codexFilterPart(codexContentKindMultiAgentMode, hosted(proactive))))
	want := codexFilterBody("xhigh", "xhigh", codexFilterMessage("developer", codexFilterPart(codexContentKindMultiAgentMode, hosted(codexExplicitMultiAgentModeText))))

	out, changed := ApplyCodexModeFilter(body, codexFilterAll())

	require.True(t, changed)
	require.Equal(t, string(want), string(out))
}

func TestApplyCodexModeFilter_PersistentEffortRespectsLowerCeiling(t *testing.T) {
	for ceiling, want := range map[string]string{"": "medium", "max": "medium", "high": "medium", "medium": "medium", "low": "low", "minimal": "minimal"} {
		filter := CodexModeFilterForGroup(&Group{Platform: PlatformOpenAI, CodexFilterPersistent: true, MaxReasoningEffort: ceiling})
		require.Equal(t, want, filter.PersistentEffort, "ceiling=%q", ceiling)
	}

	// 「超过上限时拒绝」不应挡住网关自己改出来的档位。
	group := &Group{Platform: PlatformOpenAI, CodexFilterPersistent: true, MaxReasoningEffort: "low", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny}
	body := codexFilterBody("disabled", "persistent", codexFilterUser, codexFilterUpdate("disabled"))
	filtered, _ := ApplyCodexModeFilter(body, CodexModeFilterForGroup(group))
	capped, _, err := ApplyOpenAIReasoningEffortPolicy(filtered, group.MaxReasoningEffort, nil, group.MaxReasoningEffortOverLimit)
	require.NoError(t, err)
	require.Equal(t, "low", gjson.GetBytes(capped, "reasoning.effort").Str)
	require.Equal(t, "low", gjson.GetBytes(capped, "input.1.reasoning.effort").Str)
}

func TestApplyCodexModeFilter_PublicPersistentReasoning(t *testing.T) {
	body := []byte(`{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"high","experimental":{"persistent":{"budget_seconds":86400}}}}`)

	out, changed := ApplyCodexModeFilter(body, codexFilterAll())

	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "reasoning.experimental").Exists())
	require.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").Str)
}

func TestApplyCodexModeFilter_UntaggedLegacyPersistentParts(t *testing.T) {
	untagged := func(role, text string) string {
		return `{"type":"message","role":"` + role + `","content":[{"type":"input_text","text":` + string(appendCodexJSONString(nil, text)) + `}]}`
	}
	body := codexFilterBody("disabled", "persistent",
		untagged("developer", "<persistent_mode>\nYou are now in persistent mode.\n</persistent_mode>"),
		untagged("developer", "<developer_instructions># Instructions</developer_instructions>\n\nThe task deadline is 2026-12-18 09:10:59 UTC."),
		untagged("user", "<persistent_mode> is what I typed"),
		untagged("developer", "<current_time_reminder>It is 2026-12-17 09:10:59 UTC.</current_time_reminder>"),
		codexFilterUpdate("disabled"))

	out, changed := ApplyCodexModeFilter(body, codexFilterAll())

	require.True(t, changed)
	input := gjson.GetBytes(out, "input").Array()
	require.Len(t, input, 2)
	require.Equal(t, "user", input[0].Get("role").Str)
	require.Equal(t, "medium", input[1].Get("reasoning.effort").Str)
}

func TestApplyCodexModeFilterToHeader(t *testing.T) {
	header := http.Header{}
	header.Set(codexTurnMetadataHeader, `{"session_id":"s1","reasoning_effort":"ultra","sandbox":"seatbelt"}`)

	require.True(t, ApplyCodexModeFilterToHeader(header, codexFilterAll()))
	require.Equal(t, `{"session_id":"s1","reasoning_effort":"xhigh","sandbox":"seatbelt"}`, header.Get(codexTurnMetadataHeader))

	header.Set(codexTurnMetadataHeader, `{"reasoning_effort":"persistent"}`)
	require.True(t, ApplyCodexModeFilterToHeader(header, CodexModeFilterForGroup(&Group{Platform: PlatformOpenAI, CodexFilterPersistent: true, MaxReasoningEffort: "low"})))
	require.Equal(t, `{"reasoning_effort":"low"}`, header.Get(codexTurnMetadataHeader))

	header.Set(codexTurnMetadataHeader, `{"reasoning_effort":"ultra"}`)
	require.True(t, ApplyCodexModeFilterToHeader(header, codexFilterWithCeiling("high")))
	require.Equal(t, `{"reasoning_effort":"high"}`, header.Get(codexTurnMetadataHeader))

	header.Set(codexTurnMetadataHeader, `{"reasoning_effort":"ultra"}`)
	require.False(t, ApplyCodexModeFilterToHeader(header, CodexModeFilter{}))
	require.Equal(t, `{"reasoning_effort":"ultra"}`, header.Get(codexTurnMetadataHeader))
}

func TestCodexModeFilterForGroup_OnlyOpenAIAndComposite(t *testing.T) {
	require.True(t, CodexModeFilterForGroup(&Group{Platform: PlatformComposite, CodexFilterUltra: true}).Enabled())
	require.False(t, CodexModeFilterForGroup(&Group{Platform: PlatformAnthropic, CodexFilterUltra: true}).Enabled())
	require.False(t, CodexModeFilterForGroup(nil).Enabled())
}

func TestOpenAIWSReasoningEffortPolicy_AppliesCodexModeFilterBeforeCeiling(t *testing.T) {
	hooks := &OpenAIWSIngressHooks{CodexModeFilter: codexFilterAll()}
	frame := []byte(`{"type":"response.create","previous_response_id":"resp_1","model":"gpt-6.3-astra","reasoning":{"effort":"medium"},"input":[` +
		codexFilterMessage("developer", codexFilterPersistent) + `,` + codexFilterUser + `,` + codexFilterUpdate("disabled") +
		`],"client_metadata":{"x-codex-turn-metadata":"{\"reasoning_effort\":\"persistent\"}"}}`)

	out, err := applyOpenAIWSReasoningEffortPolicy(frame, hooks)

	require.NoError(t, err)
	require.NotContains(t, string(out), "persistent_mode")
	require.Equal(t, "medium", gjson.GetBytes(out, "input.1.reasoning.effort").Str)
	require.Equal(t, "medium", gjson.Get(gjson.GetBytes(out, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str)
	require.Equal(t, "persistent", *CanonicalRequestedReasoningEffort(frame, "gpt-6.3-astra"), "所选档位从过滤前的帧读取")
}

func TestExtractOpenAIReasoningEffort_PrefersLatestConfigurationUpdate(t *testing.T) {
	// Codex 中途换档：顶层 effort 保持对话开始时的 medium，input 里追加 xhigh 的切换记录。
	body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"medium"},"input":[` +
		codexFilterUpdate("medium") + `,` + codexFilterUser + `,` + codexFilterUpdate("xhigh") + `]}`)

	require.Equal(t, "xhigh", *extractOpenAIReasoningEffortFromBody(body, "gpt-6.3-astra"))
	require.Equal(t, "xhigh", *extractOpenAIReasoningEffortFromView(newOpenAIRequestView(body), "gpt-6.3-astra"))
	reqBody, err := getOpenAIRequestBodyMap(nil, body)
	require.NoError(t, err)
	require.Equal(t, "xhigh", *extractOpenAIReasoningEffort(reqBody, "gpt-6.3-astra"))

	persistent := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"medium"},"input":[` + codexFilterUpdate("disabled") + `]}`)
	require.Nil(t, extractOpenAIReasoningEffortFromBody(persistent, "gpt-6.3-astra"), "未过滤的 Persistent 不是可计价的档位")
}

func TestExtractOpenAIWSFrameReasoningEffort_RemembersLatestSwitchOnConnection(t *testing.T) {
	var tracker openAIWSInputEffortTracker
	frame := func(previous bool, top string, items ...string) []byte {
		prefix := `{"type":"response.create",`
		if previous {
			prefix += `"previous_response_id":"resp_1",`
		}
		return []byte(prefix + `"reasoning":{"effort":"` + top + `"},"input":[` + strings.Join(items, ",") + `]}`)
	}
	model := "gpt-6.3-astra"

	require.Equal(t, "medium", *extractOpenAIWSFrameReasoningEffort(&tracker, frame(false, "medium", codexFilterUser, codexFilterUpdate("medium")), model))
	require.Equal(t, "xhigh", *extractOpenAIWSFrameReasoningEffort(&tracker, frame(true, "medium", codexFilterUser, codexFilterUpdate("xhigh")), model))
	require.Equal(t, "xhigh", *extractOpenAIWSFrameReasoningEffort(&tracker, frame(true, "medium", codexFilterUser), model), "没换档的增量帧沿用上一次换档")
	require.Equal(t, "high", *extractOpenAIWSFrameReasoningEffort(&tracker, frame(false, "high", codexFilterUser), model), "完整历史的新链以本帧为准")
	require.Equal(t, "high", *extractOpenAIWSFrameReasoningEffort(&tracker, frame(true, "high", codexFilterUser), model))
}

func gjsonStrings(value gjson.Result) []string {
	var out []string
	value.ForEach(func(_, item gjson.Result) bool {
		out = append(out, item.Str)
		return true
	})
	return out
}

func codexFilterWithCeiling(ceiling string) CodexModeFilter {
	return CodexModeFilterForGroup(&Group{
		Platform: PlatformOpenAI, CodexFilterUltra: true, CodexFilterPersistent: true, MaxReasoningEffort: ceiling,
	})
}

func TestCodexModeFilterForGroup_UltraEffortRespectsLowerCeiling(t *testing.T) {
	for ceiling, want := range map[string]string{"": "xhigh", "max": "xhigh", "xhigh": "xhigh", "high": "high", "medium": "medium", "low": "low"} {
		require.Equal(t, want, codexFilterWithCeiling(ceiling).UltraEffort, "ceiling=%q", ceiling)
	}
}

func TestApplyCodexModeFilter_UltraUnderLowerDenyCeilingIsNotRejected(t *testing.T) {
	filter := codexFilterWithCeiling("high")
	body := codexFilterBody("xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"))
	want := codexFilterBody("high", "high", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("high"))

	out, changed := ApplyCodexModeFilter(body, filter)

	require.True(t, changed)
	require.Equal(t, string(want), string(out), "Ultra 按上限 high 转发，与官方选 high 的请求一致")
	_, _, err := ApplyOpenAIReasoningEffortPolicy(out, "high", nil, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
	again, changed := ApplyCodexModeFilter(out, filter)
	require.False(t, changed)
	require.Equal(t, string(out), string(again))
}

func TestApplyCodexModeFilter_UltraClampKeepsUserSelectedXHigh(t *testing.T) {
	// 真选 xhigh → Ultra → Persistent → 真选 xhigh：只有 Ultra 那条换档记录压到 high，
	// 用户自己选的 xhigh 原样保留，照常被「超过上限时拒绝」挡下。
	body := codexFilterBody("xhigh", "xhigh",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"),
		codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"),
		codexFilterMessage("developer", codexFilterPersistent, codexFilterPart(codexContentKindMultiAgentMode, codexModeText(codexExplicitMultiAgentModeText))),
		codexFilterBudget, codexFilterUser, codexFilterReminder, codexFilterUpdate("disabled"),
		codexFilterUser, codexFilterUpdate("xhigh"))

	out, changed := ApplyCodexModeFilter(body, codexFilterWithCeiling("high"))

	require.True(t, changed)
	var efforts []string
	gjson.GetBytes(out, "input").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").Str == responsesConfigurationUpdate {
			efforts = append(efforts, item.Get("reasoning.effort").Str)
		}
		return true
	})
	require.Equal(t, []string{"xhigh", "high", "medium", "xhigh"}, efforts)
	require.Equal(t, "xhigh", gjson.GetBytes(out, "reasoning.effort").Str)
	_, _, err := ApplyOpenAIReasoningEffortPolicy(out, "high", nil, ReasoningEffortOverLimitDeny)
	require.Error(t, err, "用户真选的 xhigh 超过上限，照旧拒绝")

	// 下一轮带着同样的历史：已有条目的改法不变，公共前缀保持一致。
	next := codexFilterBody("xhigh", "xhigh",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"),
		codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"),
		codexFilterMessage("developer", codexFilterPersistent, codexFilterPart(codexContentKindMultiAgentMode, codexModeText(codexExplicitMultiAgentModeText))),
		codexFilterBudget, codexFilterUser, codexFilterReminder, codexFilterUpdate("disabled"),
		codexFilterUser, codexFilterUpdate("xhigh"), codexFilterUser)
	nextOut, _ := ApplyCodexModeFilter(next, codexFilterWithCeiling("high"))
	prev := gjson.GetBytes(out, "input").Raw
	require.True(t, strings.HasPrefix(gjson.GetBytes(nextOut, "input").Raw, strings.TrimSuffix(prev, "]")))
}

func TestApplyCodexModeFilter_ConversationStartedInUltraKeepsWorkingAfterSwitch(t *testing.T) {
	// 对话从 Ultra 开始，顶层档位停在 xhigh；切到 medium 后也不能因为这个旧值被拒。
	body := codexFilterBody("xhigh", "medium",
		codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"),
		codexFilterExplicit, codexFilterUser, codexFilterUpdate("medium"))

	out, changed := ApplyCodexModeFilter(body, codexFilterWithCeiling("high"))

	require.True(t, changed)
	require.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").Str)
	require.Equal(t, "high", gjson.GetBytes(out, "input.3.reasoning.effort").Str)
	require.Equal(t, "medium", gjson.GetBytes(out, "input.6.reasoning.effort").Str)
	require.Equal(t, "medium", gjson.Get(gjson.GetBytes(out, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str)
	_, _, err := ApplyOpenAIReasoningEffortPolicy(out, "high", nil, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
}

func TestOpenAIWSReasoningEffortPolicy_UltraFrameUnderLowerDenyCeiling(t *testing.T) {
	hooks := &OpenAIWSIngressHooks{
		CodexModeFilter:             codexFilterWithCeiling("high"),
		MaxReasoningEffort:          "high",
		MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
	}
	frame := func(selected string) []byte {
		return []byte(`{"type":"response.create","previous_response_id":"resp_1","model":"gpt-6.3-astra","reasoning":{"effort":"xhigh"},"input":[` +
			codexFilterUser + `,` + codexFilterUpdate("xhigh") +
			`],"client_metadata":{"x-codex-turn-metadata":"{\"reasoning_effort\":\"` + selected + `\"}"}}`)
	}

	out, err := applyOpenAIWSReasoningEffortPolicy(frame("ultra"), hooks)

	require.NoError(t, err, "增量帧里看不到前面的说明时按本轮所选 Ultra 处理")
	require.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").Str)
	require.Equal(t, "high", gjson.GetBytes(out, "input.1.reasoning.effort").Str)
	require.Equal(t, "high", gjson.Get(gjson.GetBytes(out, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str)
	require.Equal(t, "ultra", *CanonicalRequestedReasoningEffort(frame("ultra"), "gpt-6.3-astra"))

	_, err = applyOpenAIWSReasoningEffortPolicy(frame("xhigh"), hooks)
	require.Error(t, err, "用户真选 xhigh 时照旧拒绝")
}

// 压缩上下文的请求（codex-rs 0.180 compaction_responses_metadata）回合信息里不带 reasoning_effort，顶层是 Ultra
// 换算后的档位。使用记录要按历史里最近一段多代理说明认出 Ultra：客户端只在选 Ultra 时写主动派子代理的说明。
func TestCanonicalRequestedReasoningEffortReadsUltraForCompaction(t *testing.T) {
	const trigger = `{"type":"compaction_trigger"}`
	compaction := `{"request_kind":"compaction"}`
	body := func(turnMetadata string, items ...string) []byte {
		return []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":[` + strings.Join(append(items, trigger), ",") +
			`],"client_metadata":{"x-codex-turn-metadata":` + string(appendCodexJSONString(nil, turnMetadata)) + `}}`)
	}
	proactiveText := codexModeText(codexProactiveMultiAgentModeText)
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"ultra", body(compaction, codexFilterBase, codexFilterProactive, codexFilterUser), "ultra"},
		{"ultra_with_update", body(compaction, codexFilterProactive, codexFilterUser, codexFilterUpdate("max")), "ultra"},
		{"ultra_without_kinds", body(compaction, `{"type":"message","role":"developer","content":[{"type":"input_text","text":`+
			string(appendCodexJSONString(nil, proactiveText))+`}]}`, codexFilterUser), "ultra"},
		{"switched_to_ultra", body(compaction, codexFilterExplicit, codexFilterUser, codexFilterProactive, codexFilterUser), "ultra"},
		{"switched_from_ultra", body(compaction, codexFilterProactive, codexFilterUser, codexFilterExplicit, codexFilterUser), "max"},
		{"ordinary_max", body(compaction, codexFilterBase, codexFilterExplicit, codexFilterUser), "max"},
		{"no_mode_message", body(compaction, codexFilterUser), "max"},
		{"user_quotes_mode_text", body(compaction, codexFilterMessage("user", codexFilterPart("user.text", proactiveText))), "max"},
		{"own_selection_wins", body(`{"request_kind":"compaction","reasoning_effort":"max"}`, codexFilterProactive, codexFilterUser), "max"},
		{"not_compaction", body(`{"request_kind":"turn"}`, codexFilterProactive, codexFilterUser), "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, got := range map[string]*string{
				"body":   CanonicalRequestedReasoningEffort(tc.body, "gpt-6.3-astra"),
				"fields": CanonicalRequestedReasoningEffortWithFields(tc.body, "max", "", "", "gpt-6.3-astra"),
			} {
				require.NotNil(t, got, name)
				require.Equal(t, tc.want, *got, name)
			}
		})
	}
}

func codexFilterWithEfforts(ultra, persistent, ceiling string) CodexModeFilter {
	return CodexModeFilterForGroup(&Group{
		Platform: PlatformOpenAI, CodexFilterUltra: true, CodexFilterPersistent: true,
		CodexFilterUltraEffort: ultra, CodexFilterPersistentEffort: persistent, MaxReasoningEffort: ceiling,
	})
}

func TestCodexModeFilterForGroup_ConfiguredEfforts(t *testing.T) {
	for _, tc := range []struct{ ultra, persistent, ceiling, wantUltra, wantPersistent string }{
		{"", "", "", "xhigh", "medium"},
		{"medium", "high", "", "medium", "high"},
		{"max", "low", "", "max", "low"},
		{"MAX", " XHigh ", "", "max", "xhigh"},
		{"max", "max", "high", "high", "high"},
		{"low", "low", "high", "low", "low"},
		{"turbo", "minimal", "", "xhigh", "medium"},
	} {
		filter := codexFilterWithEfforts(tc.ultra, tc.persistent, tc.ceiling)
		require.Equal(t, tc.wantUltra, filter.UltraEffort, "%+v", tc)
		require.Equal(t, tc.wantPersistent, filter.PersistentEffort, "%+v", tc)
	}
}

func TestNormalizeCodexModeFilterEffort(t *testing.T) {
	for raw, want := range map[string]string{"": "", "  ": "", "low": "low", "Medium": "medium", "high": "high", "x-high": "xhigh", "max": "max"} {
		got, err := NormalizeCodexModeFilterEffort(raw)
		require.NoError(t, err, "raw=%q", raw)
		require.Equal(t, want, got, "raw=%q", raw)
	}
	for _, raw := range []string{"minimal", "none", "ultra", "persistent", "disabled", "turbo"} {
		_, err := NormalizeCodexModeFilterEffort(raw)
		require.Error(t, err, "raw=%q", raw)
	}
}

func TestApplyCodexModeFilter_UltraForwardsAtConfiguredEffort(t *testing.T) {
	for _, target := range []string{"low", "medium", "high", "max"} {
		filter := codexFilterWithEfforts(target, "", "")
		ultra := codexFilterBody("xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"))
		want := codexFilterBody(target, target, codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate(target))

		out, changed := ApplyCodexModeFilter(ultra, filter)

		require.True(t, changed)
		require.Equal(t, string(want), string(out), "target=%s：与官方直接选这一档的请求逐字节一致", target)
		again, changedAgain := ApplyCodexModeFilter(out, filter)
		require.False(t, changedAgain, "target=%s", target)
		require.Equal(t, string(out), string(again))
	}
}

func TestApplyCodexModeFilter_UltraOnModelThatSendsMax(t *testing.T) {
	// gpt-6-sol 等没设 multi_agent_reasoning_effort 的模型，Ultra 在线上按 max 发送，同样要改成转发档位。
	ultra := codexFilterBody("max", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("max"))
	want := codexFilterBody("xhigh", "xhigh", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"))

	out, changed := ApplyCodexModeFilter(ultra, codexFilterAll())

	require.True(t, changed)
	require.Equal(t, string(want), string(out), "没选转发档位时按 xhigh 转发")

	// 对话从 Ultra 开始，之后用户自己选 max：历史里 Ultra 的换档记录照样改，用户自己的 max 换档记录不动。
	body := codexFilterBody("max", "max",
		codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("max"),
		codexFilterExplicit, codexFilterUser, codexFilterUpdate("max"))
	out, changed = ApplyCodexModeFilter(body, codexFilterWithEfforts("medium", "", ""))
	require.True(t, changed)
	require.Equal(t, "medium", gjson.GetBytes(out, "input.3.reasoning.effort").Str)
	require.Equal(t, "max", gjson.GetBytes(out, "input.6.reasoning.effort").Str)
	require.Equal(t, "max", *extractOpenAIReasoningEffortFromBody(out, "gpt-6-sol"), "实际档位取最后一次换档：用户自己选的 max")
}

func TestApplyCodexModeFilter_PersistentForwardsAtConfiguredEffort(t *testing.T) {
	for _, target := range []string{"low", "high", "max"} {
		persistent := codexFilterBody("disabled", "persistent",
			codexFilterBase,
			codexFilterMessage("developer", codexFilterPermissions, codexFilterPersistent),
			codexFilterExplicit, codexFilterBudget, codexFilterUser, codexFilterReminder, codexFilterUpdate("disabled"))
		want := codexFilterBody(target, target,
			codexFilterBase,
			codexFilterMessage("developer", codexFilterPermissions),
			codexFilterExplicit, codexFilterUser, codexFilterUpdate(target))

		out, changed := ApplyCodexModeFilter(persistent, codexFilterWithEfforts("", target, ""))

		require.True(t, changed)
		require.Equal(t, string(want), string(out), "target=%s：与官方直接选这一档的请求逐字节一致", target)
	}
}

func TestApplyCodexModeFilter_ConfiguredEffortAboveDenyCeilingIsNotRejected(t *testing.T) {
	filter := codexFilterWithEfforts("max", "xhigh", "high")
	bodies := map[string][]byte{
		"ultra":      codexFilterBody("xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh")),
		"ultra-max":  codexFilterBody("max", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser, codexFilterUpdate("max")),
		"persistent": codexFilterBody("disabled", "persistent", codexFilterUser, codexFilterUpdate("disabled")),
	}
	for name, body := range bodies {
		out, changed := ApplyCodexModeFilter(body, filter)

		require.True(t, changed, name)
		require.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").Str, name)
		require.Equal(t, "high", gjson.Get(gjson.GetBytes(out, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str, name)
		_, _, err := ApplyOpenAIReasoningEffortPolicy(out, "high", nil, ReasoningEffortOverLimitDeny)
		require.NoError(t, err, "%s：分组选的档位高于上限时按上限转发，不被拒绝", name)
	}
}

func TestOpenAIWSReasoningEffortPolicy_UltraFollowUpFrameWithoutUpdate(t *testing.T) {
	// 工具调用后的增量帧只有工具结果，看不到换档记录：顶层是 Ultra 实发值（xhigh / max）时改成转发档位，
	// 用户自己选的其它档位不动。
	hooks := &OpenAIWSIngressHooks{CodexModeFilter: codexFilterWithEfforts("medium", "", "")}
	frame := func(top string) []byte {
		return []byte(`{"type":"response.create","previous_response_id":"resp_1","model":"gpt-6-sol","reasoning":{"effort":"` + top + `"},"input":[` +
			`{"type":"function_call_output","call_id":"c1","output":"ok"}` +
			`],"client_metadata":{"x-codex-turn-metadata":"{\"reasoning_effort\":\"ultra\"}"}}`)
	}

	for top, want := range map[string]string{"max": "medium", "xhigh": "medium", "high": "high"} {
		out, err := applyOpenAIWSReasoningEffortPolicy(frame(top), hooks)
		require.NoError(t, err)
		require.Equal(t, want, gjson.GetBytes(out, "reasoning.effort").Str, "top=%s", top)
		require.Equal(t, "medium", gjson.Get(gjson.GetBytes(out, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str, "top=%s", top)
	}
}

func TestApplyCodexModeFilterToHeader_ConfiguredEffort(t *testing.T) {
	header := http.Header{}
	header.Set(codexTurnMetadataHeader, `{"reasoning_effort":"ultra"}`)
	require.True(t, ApplyCodexModeFilterToHeader(header, codexFilterWithEfforts("high", "low", "")))
	require.Equal(t, `{"reasoning_effort":"high"}`, header.Get(codexTurnMetadataHeader))

	header.Set(codexTurnMetadataHeader, `{"reasoning_effort":"persistent"}`)
	require.True(t, ApplyCodexModeFilterToHeader(header, codexFilterWithEfforts("high", "low", "")))
	require.Equal(t, `{"reasoning_effort":"low"}`, header.Get(codexTurnMetadataHeader))
}

// 以下用例对应 Codex App 等长会话（app-server）的形状：支持换档记录的模型上，顶层档位停在对话开始时的那一档，
// 客户端只在生效档位变了时追加换档记录。Ultra 解析出的档位与当前档位相同时，这一轮没有自己的换档记录。

var (
	codexFilterAnswer     = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}`
	codexFilterToolCall   = `{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"}`
	codexFilterToolOutput = `{"type":"function_call_output","call_id":"c1","output":"ok"}`
)

func codexFilterUpdates(body []byte) []string {
	var efforts []string
	gjson.GetBytes(body, "input").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").Str == responsesConfigurationUpdate {
			efforts = append(efforts, item.Get("reasoning.effort").Str)
		}
		return true
	})
	return efforts
}

func requireCodexFilterPrefix(t *testing.T, prev, next []byte) {
	t.Helper()
	prevInput, nextInput := gjson.GetBytes(prev, "input").Raw, gjson.GetBytes(next, "input").Raw
	require.True(t, strings.HasPrefix(nextInput, strings.TrimSuffix(prevInput, "]")), "上一次转发的条目应原样出现在下一次开头")
}

func TestApplyCodexModeFilter_LongLivedUltraTurnWithoutOwnUpdate(t *testing.T) {
	// 第一轮选 xhigh 追加了换档记录，第二轮选 Ultra 解析出的也是 xhigh，客户端不再追加：
	// 过滤后在 Ultra 这一段末尾补一条转发档位的换档记录，顶层仍是对话开始时的档位。
	filter := codexFilterWithEfforts("medium", "", "")
	ultra := codexFilterBody("xhigh", "ultra",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer,
		codexFilterProactive, codexFilterUser)
	want := codexFilterBody("xhigh", "medium",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer,
		codexFilterExplicit, codexFilterUser, codexFilterUpdate("medium"))

	out, changed := ApplyCodexModeFilter(ultra, filter)

	require.True(t, changed)
	require.Equal(t, string(want), string(out), "与用户手动从 xhigh 切到 medium 时客户端发出的请求一致")
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(out, "gpt-6.3-astra"))
	again, changedAgain := ApplyCodexModeFilter(out, filter)
	require.False(t, changedAgain)
	require.Equal(t, string(out), string(again))

	// 同一轮调用工具后的下一次请求：补的换档记录留在原位（模型输出之前），工具结果之后不再补。
	followUp := codexFilterBody("xhigh", "ultra",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer,
		codexFilterProactive, codexFilterUser, codexFilterToolCall, codexFilterToolOutput)
	followOut, _ := ApplyCodexModeFilter(followUp, filter)
	requireCodexFilterPrefix(t, out, followOut)
	require.Equal(t, []string{"xhigh", "medium"}, codexFilterUpdates(followOut))
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(followOut, "gpt-6.3-astra"))
}

func TestApplyCodexModeFilter_RestoresUserEffortAfterUltraTurn(t *testing.T) {
	// Ultra 之后切回 xhigh：客户端眼里档位没变，不追加换档记录；上游停在转发档位，要补一条 xhigh 换回来。
	filter := codexFilterWithEfforts("medium", "", "")
	ultraTurn := []string{codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer,
		codexFilterProactive, codexFilterUser}
	ultraOut, _ := ApplyCodexModeFilter(codexFilterBody("xhigh", "ultra", ultraTurn...), filter)
	back := codexFilterBody("xhigh", "xhigh", append(append([]string(nil), ultraTurn...), codexFilterAnswer, codexFilterExplicit, codexFilterUser)...)

	out, changed := ApplyCodexModeFilter(back, filter)

	require.True(t, changed)
	requireCodexFilterPrefix(t, ultraOut, out)
	require.Equal(t, []string{"xhigh", "medium", "xhigh"}, codexFilterUpdates(out))
	require.Equal(t, "xhigh", gjson.GetBytes(out, "input.#.reasoning.effort|@reverse|0").Str)
	require.Equal(t, "xhigh", *extractOpenAIReasoningEffortFromBody(out, "gpt-6.3-astra"))
	require.Equal(t, "xhigh", gjson.GetBytes(out, "reasoning.effort").Str)

	// 连续两轮 Ultra：第二轮上游已经是转发档位，不再补。
	twice := codexFilterBody("xhigh", "ultra", append(append([]string(nil), ultraTurn...), codexFilterAnswer, codexFilterUser)...)
	twiceOut, _ := ApplyCodexModeFilter(twice, filter)
	requireCodexFilterPrefix(t, ultraOut, twiceOut)
	require.Equal(t, []string{"xhigh", "medium"}, codexFilterUpdates(twiceOut))
}

func TestApplyCodexModeFilter_LongLivedWithoutAnyUpdate(t *testing.T) {
	// 预热时定下 xhigh，之后几轮都没有换档记录（Codex App 实测形状）。
	filter := codexFilterWithEfforts("medium", "", "")
	turns := []string{codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterAnswer, codexFilterProactive, codexFilterUser}

	ultraOut, changed := ApplyCodexModeFilter(codexFilterBody("xhigh", "ultra", turns...), filter)
	require.True(t, changed)
	require.Equal(t, []string{"medium"}, codexFilterUpdates(ultraOut))
	require.Equal(t, "xhigh", gjson.GetBytes(ultraOut, "reasoning.effort").Str, "顶层是对话开始时用户自己的档位，不改")
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(ultraOut, "gpt-6.3-astra"))

	back := codexFilterBody("xhigh", "xhigh", append(append([]string(nil), turns...), codexFilterAnswer, codexFilterExplicit, codexFilterUser)...)
	backOut, _ := ApplyCodexModeFilter(back, filter)
	requireCodexFilterPrefix(t, ultraOut, backOut)
	require.Equal(t, []string{"medium", "xhigh"}, codexFilterUpdates(backOut))
	require.Equal(t, "xhigh", *extractOpenAIReasoningEffortFromBody(backOut, "gpt-6.3-astra"))

	// 默认转发档位 xhigh 与 Ultra 实发值相同：只换掉说明文字，不补换档记录。
	defaultOut, _ := ApplyCodexModeFilter(codexFilterBody("xhigh", "ultra", turns...), codexFilterAll())
	require.Empty(t, codexFilterUpdates(defaultOut))
	require.NotContains(t, string(defaultOut), codexProactiveMultiAgentModeMarker)
}

func TestApplyCodexModeFilter_LongLivedConversationStartedInUltra(t *testing.T) {
	// 对话从 Ultra 开始，顶层停在 Ultra 解析出的 xhigh：每次都改成转发档位；切回 xhigh 时补一条 xhigh。
	filter := codexFilterWithEfforts("medium", "", "")
	first := []string{codexFilterBase, codexFilterProactive, codexFilterUser}
	firstOut, _ := ApplyCodexModeFilter(codexFilterBody("xhigh", "ultra", first...), filter)
	require.Equal(t, string(codexFilterBody("medium", "medium", codexFilterBase, codexFilterExplicit, codexFilterUser)), string(firstOut),
		"与用户一开始就手动选 medium 时一致")

	back := codexFilterBody("xhigh", "xhigh", append(append([]string(nil), first...), codexFilterAnswer, codexFilterExplicit, codexFilterUser)...)
	backOut, _ := ApplyCodexModeFilter(back, filter)
	requireCodexFilterPrefix(t, firstOut, backOut)
	require.Equal(t, "medium", gjson.GetBytes(backOut, "reasoning.effort").Str, "顶层前后请求一致")
	require.Equal(t, []string{"xhigh"}, codexFilterUpdates(backOut))
	require.Equal(t, "xhigh", *extractOpenAIReasoningEffortFromBody(backOut, "gpt-6.3-astra"))
}

func TestApplyCodexModeFilter_NoUpdateModelOnlyRewritesTopLevel(t *testing.T) {
	// gpt-6-sol 等模型不发换档记录，顶层就是本轮档位：网关也不补换档记录。
	filter := codexFilterWithEfforts("medium", "", "")
	sol := func(top, selected string, items ...string) []byte {
		return []byte(strings.Replace(string(codexFilterBody(top, selected, items...)), `"model":"gpt-6.3-astra"`, `"model":"gpt-6-sol"`, 1))
	}
	turns := []string{codexFilterBase, codexFilterProactive, codexFilterUser}

	out, _ := ApplyCodexModeFilter(sol("max", "ultra", turns...), filter)
	require.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").Str)
	require.Empty(t, codexFilterUpdates(out))

	out, _ = ApplyCodexModeFilter(sol("max", "max", append(append([]string(nil), turns...), codexFilterAnswer, codexFilterExplicit, codexFilterUser)...), filter)
	require.Equal(t, "max", gjson.GetBytes(out, "reasoning.effort").Str, "用户自己选的 max 不动")
	require.Empty(t, codexFilterUpdates(out))
}

func TestApplyCodexModeFilter_PrewarmFrameIsNotPadded(t *testing.T) {
	body := []byte(strings.Replace(string(codexFilterBody("xhigh", "ultra",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer, codexFilterProactive)),
		`"stream":true`, `"stream":true,"generate":false`, 1))

	out, _ := ApplyCodexModeFilter(body, codexFilterWithEfforts("medium", "", ""))

	require.Equal(t, []string{"xhigh"}, codexFilterUpdates(out), "预热帧不采样，不补换档记录")
}

func TestApplyCodexModeFilter_ExecResumeUltraUnderDenyCeiling(t *testing.T) {
	// codex exec resume 每次启动都把顶层定在本轮档位，Ultra 这一轮顶层是 xhigh：高于上限时改成上限，不被拒绝。
	body := codexFilterBody("xhigh", "ultra",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("medium"), codexFilterAnswer,
		codexFilterProactive, codexFilterUser, codexFilterUpdate("xhigh"))

	out, changed := ApplyCodexModeFilter(body, codexFilterWithEfforts("low", "", "high"))

	require.True(t, changed)
	require.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").Str)
	require.Equal(t, []string{"medium", "low"}, codexFilterUpdates(out))
	_, _, err := ApplyOpenAIReasoningEffortPolicy(out, "high", nil, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
}

func codexFilterFrame(prev, top, selected string, items ...string) []byte {
	prefix := `{"type":"response.create",`
	if prev != "" {
		prefix += `"previous_response_id":"` + prev + `",`
	}
	return []byte(prefix + `"model":"gpt-6.3-astra","reasoning":{"effort":"` + top + `"},"input":[` + strings.Join(items, ",") +
		`],"client_metadata":{"x-codex-turn-metadata":"{\"reasoning_effort\":\"` + selected + `\"}"}}`)
}

func TestOpenAIWSReasoningEffortPolicy_CarriesCodexModeFilterStateAcrossDeltaFrames(t *testing.T) {
	hooks := &OpenAIWSIngressHooks{CodexModeFilter: codexFilterWithEfforts("medium", "", "")}
	var tracker openAIWSInputEffortTracker
	send := func(frame []byte) []byte {
		t.Helper()
		out, err := applyOpenAIWSReasoningEffortPolicy(frame, hooks)
		require.NoError(t, err)
		return out
	}
	actual := func(out []byte) string {
		return *extractOpenAIWSFrameReasoningEffort(&tracker, out, "gpt-6.3-astra")
	}

	first := send(codexFilterFrame("", "xhigh", "xhigh", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh")))
	require.Equal(t, "xhigh", actual(first))

	ultra := send(codexFilterFrame("resp_1", "xhigh", "ultra", codexFilterProactive, codexFilterUser))
	require.Equal(t, []string{"medium"}, codexFilterUpdates(ultra), "增量帧里的 Ultra 回合补换档记录")
	require.Equal(t, "medium", actual(ultra))

	tool := send(codexFilterFrame("resp_2", "xhigh", "ultra", codexFilterToolOutput))
	require.Empty(t, codexFilterUpdates(tool), "同一轮的工具结果不再补")
	require.Equal(t, "medium", actual(tool))

	backFrame := codexFilterFrame("resp_3", "xhigh", "xhigh", codexFilterExplicit, codexFilterUser)
	back := send(backFrame)
	require.Equal(t, []string{"xhigh"}, codexFilterUpdates(back), "切回 xhigh 时补一条换回来")
	require.Equal(t, "xhigh", actual(back))

	retried := send(backFrame)
	require.Equal(t, string(back), string(retried), "同一个 previous_response_id 重发时按上一帧开始前的状态算")

	next := send(codexFilterFrame("resp_4", "xhigh", "xhigh", codexFilterUser))
	require.Empty(t, codexFilterUpdates(next))
	require.Equal(t, "xhigh", actual(next))

	// 新的完整历史重新算起，结果与逐帧转发的内容一致。
	full := send(codexFilterFrame("", "xhigh", "xhigh",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer,
		codexFilterProactive, codexFilterUser, codexFilterToolCall, codexFilterToolOutput, codexFilterAnswer,
		codexFilterExplicit, codexFilterUser))
	require.Equal(t, []string{"xhigh", "medium", "xhigh"}, codexFilterUpdates(full))
}

func TestOpenAIWSReasoningEffortPolicy_GatewayRetryKeepsClientState(t *testing.T) {
	// 网关换账号重放当前回合时带的是已经过滤过的完整历史，不能把它当成客户端的状态记下来。
	hooks := &OpenAIWSIngressHooks{CodexModeFilter: codexFilterWithEfforts("medium", "", "")}
	_, err := applyOpenAIWSReasoningEffortPolicy(codexFilterFrame("", "xhigh", "xhigh", codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh")), hooks)
	require.NoError(t, err)
	ultra, err := applyOpenAIWSReasoningEffortPolicy(codexFilterFrame("resp_1", "xhigh", "ultra", codexFilterProactive, codexFilterUser), hooks)
	require.NoError(t, err)

	hooks.holdCodexModeFilterChainForRetry()
	replay := codexFilterFrame("", "xhigh", "medium",
		codexFilterBase, codexFilterExplicit, codexFilterUser, codexFilterUpdate("xhigh"), codexFilterAnswer,
		gjson.GetBytes(ultra, "input.0").Raw, codexFilterUser, codexFilterUpdate("medium"))
	replayed, err := applyOpenAIWSReasoningEffortPolicy(replay, hooks)
	require.NoError(t, err)
	require.Equal(t, string(replay), string(replayed), "重放的内容已经过滤过，原样转发")

	back, err := applyOpenAIWSReasoningEffortPolicy(codexFilterFrame("resp_2b", "xhigh", "xhigh", codexFilterExplicit, codexFilterUser), hooks)
	require.NoError(t, err)
	require.Equal(t, []string{"xhigh"}, codexFilterUpdates(back), "客户端随后切回 xhigh 时仍按客户端的状态补换档记录")
}

func codexFilterPrewarmFrame(top, selected string) []byte {
	return []byte(strings.Replace(string(codexFilterFrame("", top, selected)), `"input":[]`, `"input":[],"generate":false`, 1))
}

func TestOpenAIWSReasoningEffortPolicy_PrewarmThenConversationStartedInUltra(t *testing.T) {
	// 新对话默认选的就是 Ultra：预热帧按当时所选定下顶层档位，顶层改成转发档位；第一轮 Ultra 不用再补，切回 xhigh 时补一条。
	hooks := &OpenAIWSIngressHooks{CodexModeFilter: codexFilterWithEfforts("medium", "", "")}
	send := func(frame []byte) []byte {
		t.Helper()
		out, err := applyOpenAIWSReasoningEffortPolicy(frame, hooks)
		require.NoError(t, err)
		return out
	}

	warm := send(codexFilterPrewarmFrame("xhigh", "ultra"))
	require.Equal(t, "medium", gjson.GetBytes(warm, "reasoning.effort").Str, "顶层档位在预热帧定下")
	require.Empty(t, codexFilterUpdates(warm))

	first := send(codexFilterFrame("resp_warm", "xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser))
	require.Equal(t, "medium", gjson.GetBytes(first, "reasoning.effort").Str)
	require.Empty(t, codexFilterUpdates(first), "顶层已是转发档位，不用再补")

	back := send(codexFilterFrame("resp_1", "xhigh", "xhigh", codexFilterExplicit, codexFilterUser))
	require.Equal(t, "medium", gjson.GetBytes(back, "reasoning.effort").Str, "顶层前后帧一致")
	require.Equal(t, []string{"xhigh"}, codexFilterUpdates(back))
}

func TestOpenAIWSReasoningEffortPolicy_PrewarmPinsUserEffortBeforeUltraTurn(t *testing.T) {
	// 新对话默认是 xhigh，预热帧按 xhigh 定档；第一轮才选 Ultra，客户端看档位没变不追加换档记录。
	// 用户手动选 medium 时顶层仍是预热定下的 xhigh，末尾追加 medium，网关照此补齐，顶层不改。
	hooks := &OpenAIWSIngressHooks{CodexModeFilter: codexFilterWithEfforts("medium", "", "")}
	send := func(frame []byte) []byte {
		t.Helper()
		out, err := applyOpenAIWSReasoningEffortPolicy(frame, hooks)
		require.NoError(t, err)
		return out
	}

	warm := send(codexFilterPrewarmFrame("xhigh", "xhigh"))
	require.Equal(t, "xhigh", gjson.GetBytes(warm, "reasoning.effort").Str)

	first := send(codexFilterFrame("resp_warm", "xhigh", "ultra", codexFilterBase, codexFilterProactive, codexFilterUser))
	require.Equal(t, "xhigh", gjson.GetBytes(first, "reasoning.effort").Str, "顶层是用户自己选的 xhigh 定下的")
	require.Equal(t, []string{"medium"}, codexFilterUpdates(first))

	back := send(codexFilterFrame("resp_1", "xhigh", "xhigh", codexFilterExplicit, codexFilterUser))
	require.Equal(t, "xhigh", gjson.GetBytes(back, "reasoning.effort").Str)
	require.Equal(t, []string{"xhigh"}, codexFilterUpdates(back), "切回 xhigh 时补一条，恢复用户的档位")
}

// 以下用例对应 codex-rs 0.179 的目标续跑（ext/goal）：续跑说明是 kind 为 goal.internal_context 的 user 消息，
// 用户设定目标是 kind 为 user.goal 的 user 消息（core/src/context/internal_model_context.rs、user_goal.rs）。
// 每轮续跑说明里的预算数字不同。

func codexFilterGoalContinuation(tokensUsed string) string {
	text := "<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.\n\n" +
		"Use the current goal_objective context as the task to pursue. If the objective is missing or truncated, retrieve the full objective with get_goal.\n\n" +
		"Continuation behavior:\n- This goal persists across turns. Ending this turn does not require shrinking the objective to what fits now.\n\n" +
		"Budget:\n- Tokens used: " + tokensUsed + "\n- Token budget: none\n- Tokens remaining: unbounded\n\n</codex_internal_context>"
	return codexFilterMessage("user", codexFilterPart("goal.internal_context", text))
}

var (
	codexFilterGoalSet       = codexFilterMessage("user", codexFilterPart("user.goal", "<codex_internal_context source=\"user_goal\">\nUser set the goal: \"fix the login page\"\n</codex_internal_context>"))
	codexFilterGoalObjective = codexFilterMessage("user", codexFilterPart("additional_content.goal_objective", "<external_goal_objective>fix the login page</external_goal_objective>"))
)

// codexFilterTurnBody 和 codexFilterBody 一样，回合信息里另带 turn_trigger。
func codexFilterTurnBody(model, top, selected, trigger string, items ...string) []byte {
	turnMetadata := `{"session_id":"s1","turn_id":"t1","turn_trigger":"` + trigger + `","reasoning_effort":"` + selected + `"}`
	return []byte(`{"model":"` + model + `","stream":true,"input":[` + strings.Join(items, ",") +
		`],"reasoning":{"effort":"` + top + `","context":"all_turns"},"client_metadata":{"x-codex-turn-metadata":` +
		string(appendCodexJSONString(nil, turnMetadata)) + `,"thread_id":"th1"}}`)
}

func codexFilterGoal(effort, ceiling string) CodexModeFilter {
	return CodexModeFilterForGroup(&Group{Platform: PlatformOpenAI, CodexFilterGoal: true, CodexFilterGoalEffort: effort, MaxReasoningEffort: ceiling})
}

func codexFilterTurnEffort(body []byte) string {
	return gjson.Get(gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").Str, "reasoning_effort").Str
}

func TestApplyCodexModeFilter_GoalContinuationBecomesOrdinaryRequest(t *testing.T) {
	filter := codexFilterGoal("", "")
	require.Equal(t, "medium", filter.GoalEffort, "没选时默认 medium")
	round1 := []string{codexFilterBase, codexFilterExplicit, codexFilterGoalSet, codexFilterGoalContinuation("0"), codexFilterGoalObjective}

	out, changed := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", round1...), filter)

	require.True(t, changed)
	continuation := gjson.GetBytes(out, "input.3.content.0.text").Str
	require.Equal(t, "<codex_internal_context source=\"goal\">\n"+codexGoalConvertedBody+"\n</codex_internal_context>", continuation)
	require.NotContains(t, string(out), "This goal persists across turns")
	require.Equal(t, "goal.internal_context", gjson.GetBytes(out, "input.3.internal_chat_message_metadata_passthrough.content_item_kinds.0").Str)
	require.Contains(t, string(out), "fix the login page", "目标内容原样保留")
	// 支持换档记录的模型：顶层停在启动时那一档不动，在续跑末尾补一条转发档位的换档记录。
	require.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").Str)
	require.Equal(t, []string{"medium"}, codexFilterUpdates(out))
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(out, "gpt-6.3-astra"))
	require.Equal(t, "medium", codexFilterTurnEffort(out), "回合信息和实际发送的档位一致")
	again, changedAgain := ApplyCodexModeFilter(out, filter)
	require.False(t, changedAgain, "重复执行结果不变")
	require.Equal(t, string(out), string(again))

	// 同一轮调用工具后的下一次请求：前面转发过的条目原样不变，补的换档记录留在原位。
	mid := append(append([]string(nil), round1...), codexFilterToolCall, codexFilterToolOutput)
	midOut, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", mid...), filter)
	requireCodexFilterPrefix(t, out, midOut)
	require.Equal(t, []string{"medium"}, codexFilterUpdates(midOut))
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(midOut, "gpt-6.3-astra"))

	// 第二轮续跑：预算数字不同，改写后的说明相同；上游已经是转发档位，不再补。
	round2 := append(append([]string(nil), mid...), codexFilterAnswer, codexFilterGoalContinuation("5300"))
	round2Out, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", round2...), filter)
	requireCodexFilterPrefix(t, midOut, round2Out)
	require.Equal(t, continuation, gjson.GetBytes(round2Out, "input.#(content.0.text%\"*goal_objective context*\")#.content.0.text|@reverse|0").Str)
	require.Equal(t, []string{"medium"}, codexFilterUpdates(round2Out))

	// 用户接着发话：回到用户所选的 high，补一条 high 换回来；之前转发过的条目不变。
	human := append(append([]string(nil), round2...), codexFilterAnswer, codexFilterUser)
	humanOut, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "user", human...), filter)
	requireCodexFilterPrefix(t, round2Out, humanOut)
	require.Equal(t, []string{"medium", "high"}, codexFilterUpdates(humanOut))
	require.Equal(t, "high", *extractOpenAIReasoningEffortFromBody(humanOut, "gpt-6.3-astra"))
	require.Equal(t, "high", codexFilterTurnEffort(humanOut))
}

func TestApplyCodexModeFilter_GoalNeverRaisesEffort(t *testing.T) {
	items := []string{codexFilterBase, codexFilterGoalSet, codexFilterGoalContinuation("0")}
	out, changed := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "low", "low", "goal", items...), codexFilterGoal("", ""))
	require.True(t, changed, "续跑说明照样改写")
	require.Empty(t, codexFilterUpdates(out), "用户选的 low 低于转发档位，不调高")
	require.Equal(t, "low", *extractOpenAIReasoningEffortFromBody(out, "gpt-6.3-astra"))
	require.Equal(t, "low", codexFilterTurnEffort(out))
}

func TestApplyCodexModeFilter_GoalOnModelWithoutUpdates(t *testing.T) {
	// gpt-6-sol 等模型不发换档记录，顶层就是本轮档位：续跑时改顶层，用户回合不动。
	filter := codexFilterGoal("", "")
	goalItems := []string{codexFilterBase, codexFilterGoalSet, codexFilterGoalContinuation("0")}
	out, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6-sol", "max", "max", "goal", goalItems...), filter)
	require.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").Str)
	require.Empty(t, codexFilterUpdates(out))

	human := append(append([]string(nil), goalItems...), codexFilterAnswer, codexFilterUser)
	humanOut, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6-sol", "max", "max", "user", human...), filter)
	require.Equal(t, "max", gjson.GetBytes(humanOut, "reasoning.effort").Str, "用户自己发起的回合不动")
	require.Empty(t, codexFilterUpdates(humanOut))
}

func TestApplyCodexModeFilter_GoalEffortConfiguredAndCeiling(t *testing.T) {
	items := []string{codexFilterBase, codexFilterGoalSet, codexFilterGoalContinuation("0")}
	low, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6-sol", "xhigh", "xhigh", "goal", items...), codexFilterGoal("low", ""))
	require.Equal(t, "low", gjson.GetBytes(low, "reasoning.effort").Str)
	// 分组推理上限低于转发档位时用上限，免得被「超过上限时拒绝」挡掉。
	capped := codexFilterGoal("high", "medium")
	require.Equal(t, "medium", capped.GoalEffort)
	out, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6-sol", "xhigh", "xhigh", "goal", items...), capped)
	require.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").Str)
}

func TestApplyCodexModeFilter_GoalWithUltraAndPersistent(t *testing.T) {
	filter := CodexModeFilterForGroup(&Group{Platform: PlatformOpenAI, CodexFilterUltra: true, CodexFilterPersistent: true, CodexFilterGoal: true})
	// Ultra 同时开着目标：Ultra 的转发档位 xhigh 再降到 Goal 的 medium，主动派子代理的说明照样换掉。
	ultra := []string{codexFilterBase, codexFilterProactive, codexFilterGoalSet, codexFilterGoalContinuation("0")}
	out, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "xhigh", "ultra", "goal", ultra...), filter)
	require.NotContains(t, string(out), codexProactiveMultiAgentModeMarker)
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(out, "gpt-6.3-astra"))
	require.Equal(t, "medium", codexFilterTurnEffort(out))

	// 只开 Goal 时，续跑里的 Persistent（disabled）也按 Goal 的转发档位发送。
	persistent := []string{codexFilterBase, codexFilterMessage("developer", codexFilterPersistent), codexFilterGoalSet, codexFilterGoalContinuation("0")}
	goalOnly, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6-sol", "disabled", "persistent", "goal", persistent...), codexFilterGoal("", ""))
	require.Equal(t, "medium", gjson.GetBytes(goalOnly, "reasoning.effort").Str)
	require.Equal(t, "medium", codexFilterTurnEffort(goalOnly))
}

func TestApplyCodexModeFilter_GoalAfterCompaction(t *testing.T) {
	// 压缩把之前的续跑说明换成了摘要；回合信息说这是目标续跑，最后一处压缩之后按续跑处理。
	filter := codexFilterGoal("", "")
	summary := codexFilterMessage("user", codexFilterPart("compaction.summary", codexCompactionSummaryPrefix+" 登录页的表单校验已经改好。"))
	items := []string{codexFilterBase, codexFilterUser, summary, codexFilterToolCall, codexFilterToolOutput}
	out, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", items...), filter)
	require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(out, "gpt-6.3-astra"))

	// 不是目标续跑的回合不受影响。
	userOut, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "user", items...), filter)
	require.Equal(t, "high", *extractOpenAIReasoningEffortFromBody(userOut, "gpt-6.3-astra"))
}

func TestApplyCodexModeFilter_GoalLeavesUserTextAndOtherRequests(t *testing.T) {
	filter := codexFilterGoal("", "")
	// 用户自己贴的同样文字 kind 是 user.text，不改。
	pasted := codexFilterMessage("user", codexFilterPart("user.text", "<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.\n</codex_internal_context>"))
	body := codexFilterTurnBody("gpt-6.3-astra", "high", "high", "user", codexFilterBase, pasted)
	out, changed := ApplyCodexModeFilter(body, filter)
	require.False(t, changed)
	require.Equal(t, string(body), string(out))

	// 只开 Ultra / Persistent 时不碰目标续跑。
	goal := codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", codexFilterBase, codexFilterGoalSet, codexFilterGoalContinuation("0"))
	same, changed := ApplyCodexModeFilter(goal, codexFilterAll())
	require.False(t, changed)
	require.Equal(t, string(goal), string(same))
}

func TestApplyCodexModeFilterToHeader_Goal(t *testing.T) {
	filter := codexFilterGoal("", "")
	cases := []struct{ in, want string }{
		{`{"turn_trigger":"goal","reasoning_effort":"xhigh"}`, `{"turn_trigger":"goal","reasoning_effort":"medium"}`},
		{`{"turn_trigger":"goal","reasoning_effort":"ultra"}`, `{"turn_trigger":"goal","reasoning_effort":"medium"}`},
		{`{"turn_trigger":"goal","reasoning_effort":"low"}`, ""},
		{`{"turn_trigger":"user","reasoning_effort":"xhigh"}`, ""},
	}
	for _, tc := range cases {
		header := http.Header{}
		header.Set(codexTurnMetadataHeader, tc.in)
		changed := ApplyCodexModeFilterToHeader(header, filter)
		if tc.want == "" {
			require.False(t, changed, tc.in)
			require.Equal(t, tc.in, header.Get(codexTurnMetadataHeader))
			continue
		}
		require.True(t, changed, tc.in)
		require.Equal(t, tc.want, header.Get(codexTurnMetadataHeader))
	}
}

// 过滤之后的请求交给无人值守管控：改写过的续跑说明仍能认出，第二次续跑由网关暂停目标。
func TestCodexGoalFilterThenGuardPausesSecondRound(t *testing.T) {
	filter := codexFilterGoal("", "")
	guard := CodexAutomationGuardForGroup(&Group{Platform: PlatformOpenAI, CodexFilterGoal: true})
	header := http.Header{}
	header.Set("originator", "codex_cli_rs")
	header.Set("User-Agent", "codex_cli_rs/0.179.0 (Mac OS 15.6.0; arm64) iTerm.app/3.6.6 (codex-tui; 0.179.0)")

	round1 := []string{codexFilterBase, codexFilterGoalSet, codexFilterGoalContinuation("0"), codexFilterGoalObjective}
	first, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", round1...), filter)
	require.Equal(t, CodexGuardForward, DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: first, Header: header, APIKeyID: 7}).Action)

	round2 := append(append([]string(nil), round1...), codexFilterAnswer, codexFilterGoalContinuation("5300"), codexFilterGoalObjective)
	second, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "high", "high", "goal", round2...), filter)
	decision := DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: second, Header: header, APIKeyID: 7})
	require.Equal(t, CodexGuardReplyGoalPause, decision.Action)
	require.Equal(t, 2, decision.GoalRounds)
}

// 实测（codex-rs 0.179 app-server）：用户选 xhigh，Goal 按 medium 转发。目标暂停后用户发的话，过滤在用户消息后面
// 补一条换档记录回到 xhigh；无人值守管控要把它当成新的一轮照常转发，不能当成暂停调用的回执回空响应。
func TestCodexGoalFilterThenGuardForwardsHumanMessageAfterPause(t *testing.T) {
	filter := codexFilterGoal("", "")
	guard := CodexAutomationGuardForGroup(&Group{Platform: PlatformOpenAI, CodexFilterGoal: true})
	header := http.Header{}
	header.Set("originator", "codex_cli_rs")
	header.Set("User-Agent", "codex_cli_rs/0.179.0 (Mac OS 15.6.0; arm64) iTerm.app/3.6.6 (codex-tui; 0.179.0)")
	pauseID := codexGuardCallIDPrefix + codexGoalPauseCallTag + "abc"
	human := codexFilterMessage("user", codexFilterPart("user.text", "暂停之后我接着说"))

	// 暂停调用的执行结果：客户端还在目标续跑那一轮里，照常回空响应结束。
	paused := []string{codexFilterBase, codexFilterGoalSet, codexFilterGoalContinuation("0"), codexFilterGoalObjective,
		codexFilterAnswer, codexFilterGoalContinuation("5300"), codexFilterGoalObjective,
		guardPauseCall(pauseID), guardPauseOutput(pauseID, guardPausedGoalJSON)}
	ack, _ := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "xhigh", "xhigh", "goal", paused...), filter)
	require.Equal(t, CodexGuardReplyEnd, DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: ack, Header: header, APIKeyID: 7}).Action)

	// 用户接着发话：过滤补了换档记录（最后一条不再是 user 消息），仍要照常转发。
	followUp, changed := ApplyCodexModeFilter(codexFilterTurnBody("gpt-6.3-astra", "xhigh", "xhigh", "", append(paused, human)...), filter)
	require.True(t, changed)
	input := gjson.GetBytes(followUp, "input").Array()
	require.Equal(t, "configuration_update", input[len(input)-1].Get("type").Str)
	require.Equal(t, "xhigh", input[len(input)-1].Get("reasoning.effort").Str)
	decision := DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: followUp, Header: header, APIKeyID: 7})
	require.Equal(t, CodexGuardForward, decision.Action)
	require.NotContains(t, string(decision.Body), pauseID)
	require.Contains(t, string(decision.Body), "暂停之后我接着说")
}
