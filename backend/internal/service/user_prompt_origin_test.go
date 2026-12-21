package service

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 消息与回合信息的写法取自 Codex 0.179 实录。
func codexPromptMessage(turn string, kindAndText ...string) string {
	var kinds, blocks []string
	for i := 0; i < len(kindAndText); i += 2 {
		kinds = append(kinds, strconv.Quote(kindAndText[i]))
		blocks = append(blocks, `{"type":"input_text","text":`+strconv.Quote(kindAndText[i+1])+`}`)
	}
	return fmt.Sprintf(`{"type":"message","role":"user","content":[%s],"internal_chat_message_metadata_passthrough":{"turn_id":%q,"content_item_kinds":[%s]}}`,
		strings.Join(blocks, ","), turn, strings.Join(kinds, ","))
}

func codexPromptBody(turnMetadata string, items ...string) string {
	return fmt.Sprintf(`{"model":"gpt","input":[%s],"client_metadata":{"x-codex-turn-metadata":%s}}`, strings.Join(items, ","), strconv.Quote(turnMetadata))
}

const (
	promptAssistantItem = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
	promptToolItems     = `{"type":"function_call","call_id":"c","name":"sh","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"done"}`
	promptEnvironment   = "<environment_context>\n  <cwd>/tmp</cwd>\n</environment_context>"
)

func TestExtractLatestUserPromptSplitsClientContext(t *testing.T) {
	const instructions = "# AGENTS.md instructions for /tmp\n\n<INSTRUCTIONS>\nrules\n</INSTRUCTIONS>"
	user := func(text string) string { return `{"role":"user","content":` + strconv.Quote(text) + `}` }
	summary := user(codexCompactionSummaryPrefix + " It did things.")
	tests := []struct{ name, input, text, context, turn string }{
		{"codex first turn", codexPromptMessage("t1", "environments.environment_context", promptEnvironment) + "," + codexPromptMessage("t1", "user.text", "hello"), "hello", promptEnvironment, "t1"},
		{"tool loop returns to the same message", codexPromptMessage("t1", "user.text", "hello") + "," + promptToolItems, "hello", "", "t1"},
		{"kinds win over tags the user pasted", codexPromptMessage("t1", "user.text", promptEnvironment), promptEnvironment, "", "t1"},
		{"interrupted turn does not merge into the next", codexPromptMessage("t1", "user.text", "old") + "," + codexPromptMessage("t2", "user.text", "new"), "new", "", "t2"},
		{"older client without kinds", user(instructions) + "," + user(promptEnvironment) + "," + user("hello"), "hello", instructions + "\n\n" + promptEnvironment, ""},
		{"tags inside user text stay with the user", user("explain <environment_context>x</environment_context> please"), "explain <environment_context>x</environment_context> please", "", ""},
		{"text after a leading tag stays with the user", user("<system-reminder>a</system-reminder>\nreal words"), "<system-reminder>a</system-reminder>\nreal words", "", ""},
		{"text between two tags stays with the user", user("<system-reminder>a</system-reminder> words <system-reminder>b</system-reminder>"), "<system-reminder>a</system-reminder> words <system-reminder>b</system-reminder>", "", ""},
		{"unknown tag is shown as user text", user("<something_new>x</something_new>"), "<something_new>x</something_new>", "", ""},
		{"warning typed by the user", user("Warning: is this ok?"), "Warning: is this ok?", "", ""},
		{"answer to a model question", codexPromptMessage("t1", "additional_content.reply", "<send_user_message_question_reply>[]</send_user_message_question_reply>"), "<send_user_message_question_reply>[]</send_user_message_question_reply>", "", "t1"},
		{"goal continuation kind", codexPromptMessage("t1", "goal.internal_context", "<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.\n</codex_internal_context>"), "", "<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.\n</codex_internal_context>", "t1"},
		{"goal objective kind", codexPromptMessage("t1", "additional_content.goal_objective", "<external_goal_objective>x</external_goal_objective>"), "", "<external_goal_objective>x</external_goal_objective>", "t1"},
		{"unknown kind stays with the user", codexPromptMessage("t1", "future.kind", "real words"), "real words", "", "t1"},
		{"wrapped user message counts as client context", user("<system-reminder>a</system-reminder>"), "", "<system-reminder>a</system-reminder>", ""},
		{"heartbeat kind", codexPromptMessage("t1", "user.heartbeat", "tick"), "", "tick", "t1"},
		{"new input after a compaction summary", user("old1") + "," + user("old2") + "," + summary + "," + user("new"), "new", "", ""},
		{"turn resumed after compaction keeps one message", user("old1") + "," + user("old2") + "," + summary, "old2", "", ""},
		{"remote compaction keeps the current turn", codexPromptMessage("t1", "user.text", "old") + "," + codexPromptMessage("t2", "user.text", "now") + `,{"type":"compaction","encrypted_content":"x"}`, "now", "", "t2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractLatestUserPrompt([]byte(`{"input":[` + tt.input + `]}`))
			require.Equal(t, tt.text, got.Text.Text)
			require.Equal(t, tt.context, got.Context.Text)
			require.Equal(t, tt.turn, got.TurnID)
		})
	}
}

func TestClassifyUserPromptSource(t *testing.T) {
	tests := []struct{ name, protocol, subagent, subagentKind, threadSource, requestKind, want string }{
		{"plain client", "", "", "", "", "", UserPromptSourceUser},
		{"codex user turn", "", "", "", "user", "turn", UserPromptSourceUser},
		{"prewarm", "", "", "", "user", "prewarm", UserPromptSourceUser},
		{"unknown markers fail open", "", "", "", "future", "future", UserPromptSourceUser},
		{"spawned subagent", "", "collab_spawn", "thread_spawn", "subagent", "turn", UserPromptSourceSubagent},
		{"guardian", "", "guardian", "", "", "turn", UserPromptSourceAuxiliary},
		{"guardian by metadata only", "", "", "guardian", "subagent", "turn", UserPromptSourceAuxiliary},
		{"title", "", "", "", "thread_title", "turn", UserPromptSourceAuxiliary},
		{"compaction", "", "", "", "user", "compaction", UserPromptSourceAuxiliary},
		{"memory", "", "", "", "memory_consolidation", "memory", UserPromptSourceAuxiliary},
		{"web search", promptRecordProtocolAlphaSearch, "", "", "", "", UserPromptSourceAuxiliary},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, classifyUserPromptSource(tt.protocol, tt.subagent, tt.subagentKind, tt.threadSource, tt.requestKind))
		})
	}
}

func TestResolveUserPromptOrigin(t *testing.T) {
	const stale = `{"session_id":"s","thread_id":"th","turn_id":"old","thread_source":"user"}`
	const current = `{"session_id":"s","thread_id":"th","turn_id":"new","thread_source":"user"}`

	// WebSocket 请求头里的回合信息停在建连时，正文才是当前这一轮。
	got := resolveUserPromptOrigin(promptRecordContext(map[string]string{"session-id": "s", "thread-id": "th", "x-codex-turn-metadata": stale}),
		ContentModerationProtocolOpenAIResponses, []byte(codexPromptBody(current)))
	require.Equal(t, userPromptOrigin{SessionID: "s", ThreadID: "th", TurnID: "new", Source: UserPromptSourceUser}, got)

	got = resolveUserPromptOrigin(promptRecordContext(nil), ContentModerationProtocolOpenAIResponses, []byte(codexPromptBody(current)))
	require.Equal(t, "s", got.SessionID, "没有会话头时从正文取")

	got = resolveUserPromptOrigin(promptRecordContext(map[string]string{"X-Claude-Code-Session-Id": "claude"}), "anthropic", []byte(`{"messages":[]}`))
	require.Equal(t, userPromptOrigin{SessionID: "claude", Source: UserPromptSourceUser}, got)

	got = resolveUserPromptOrigin(promptRecordContext(nil), promptRecordProtocolAlphaSearch, []byte(`{"id":"s"}`))
	require.Equal(t, userPromptOrigin{SessionID: "s", Source: UserPromptSourceAuxiliary}, got)

	got = resolveUserPromptOrigin(promptRecordContext(nil), ContentModerationProtocolOpenAIResponses, []byte(`{"id":"not-a-session","input":"x"}`))
	require.Empty(t, got.SessionID)
	got = resolveUserPromptOrigin(promptRecordContext(map[string]string{"session-id": strings.Repeat("x", 300)}), "", []byte(`{}`))
	require.Empty(t, got.SessionID, "超过列宽的会话 ID 不能截断，否则不同对话会混在一起")
}

// 同一对话、同一轮、同一句话才算同一条。
func TestRecordUserPromptIdentity(t *testing.T) {
	record := func(session, turn string, items ...string) UserPromptRecord {
		repo := &promptRecordTestRepo{}
		svc := NewContentModerationService(&contentModerationTestSettingRepo{values: map[string]string{
			SettingKeyRiskControlEnabled: "true", SettingKeyContentModerationConfig: `{"prompt_record_enabled":true}`,
		}}, repo, nil, nil, nil, nil, nil, nil)
		meta := fmt.Sprintf(`{"session_id":%q,"thread_id":%q,"turn_id":%q}`, session, session, turn)
		svc.RecordUserPrompt(promptRecordContext(map[string]string{"session-id": session, "thread-id": session}),
			promptRecordInput(ContentModerationProtocolOpenAIResponses, codexPromptBody(meta, items...)))
		svc.Stop()
		require.Len(t, repo.records, 1)
		return repo.records[0]
	}
	first := codexPromptMessage("t1", "user.text", "继续")
	second := codexPromptMessage("t2", "user.text", "继续")

	base := record("a", "t1", first)
	require.Equal(t, "a", base.SessionID)
	require.Equal(t, UserPromptSourceUser, base.Source)
	require.Equal(t, base.ContentHash, record("a", "t1", first, promptToolItems).ContentHash, "工具往返合并")
	require.NotEqual(t, base.ContentHash, record("a", "t2", first, promptAssistantItem, second).ContentHash, "下一轮说同一句话另记")
	require.NotEqual(t, base.ContentHash, record("b", "t1", first).ContentHash, "另一个对话另记")

	contextOnly := record("a", "t1", codexPromptMessage("t1", "environments.environment_context", promptEnvironment))
	require.Empty(t, contextOnly.Content)
	require.Equal(t, promptEnvironment, contextOnly.ClientContext)
	require.Equal(t, UserPromptSourceAuxiliary, contextOnly.Source)
	require.Contains(t, contextOnly.Preview, "environment_context", "折叠时要能看出是什么")

	require.NotEqual(t, promptRecordHash(userPromptOrigin{SessionID: "ab", ThreadID: "c"}, "x"), promptRecordHash(userPromptOrigin{SessionID: "a", ThreadID: "bc"}, "x"))
}

func TestListPromptMessagesClipsLongContent(t *testing.T) {
	long := strings.Repeat("字", promptRecordMessageRunes+1)
	repo := &promptRecordTestRepo{records: []UserPromptRecord{{ID: 1, Content: long}, {ID: 2, Content: "short"}}}
	svc := NewContentModerationService(&contentModerationTestSettingRepo{values: map[string]string{}}, repo, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	page, err := svc.ListPromptMessages(t.Context(), UserPromptMessageFilter{UserID: 1})
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("字", promptRecordMessageRunes), page.Items[0].Content)
	require.True(t, page.Items[0].ContentClipped)
	require.False(t, page.Items[1].ContentClipped)
}
