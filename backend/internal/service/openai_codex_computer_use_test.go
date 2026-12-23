package service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	cuaNamespace   = `{"type":"namespace","name":"mcp__cua_repl","description":"Tools in the mcp__cua_repl namespace.","tools":[{"type":"function","name":"js"},{"type":"function","name":"js_reset"}]}`
	storeNamespace = `{"type":"namespace","name":"mcp__computer_store","tools":[{"type":"function","name":"buy"}]}`
	execNamespace  = `{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","description":"Run JS"},{"type":"function","name":"wait"}]}`
	webSearchTool  = `{"type":"web_search"}`
	// codex-rs 0.180 的延迟工具清单（core/src/context/world_state/tools.rs）。
	deferredToolsText = "<tools>\nDeferred tool namespaces:\n- goals: Tools in the goals namespace.\n- mcp__computer_use\n- mcp__node_repl: Use `js` for `node_repl` execution.\n- mcp__other_tool\n</tools>"
)

func developerText(text string) string {
	return `{"type":"message","role":"developer","content":[{"type":"input_text","text":` + guardJSON(text) + `}]}`
}

func toolNames(tools gjson.Result) []string {
	names := []string{}
	for _, tool := range tools.Array() {
		names = append(names, firstNonEmpty(tool.Get("name").Str, tool.Get("type").Str))
	}
	return names
}

func TestStripCodexComputerUseTools(t *testing.T) {
	body := []byte(`{"model":"m","tools":[` + cuaNamespace + `,` + webSearchTool + `,{"type":"computer_use_preview"},{"type":"function","name":"mcp__node_repl__js"},` + storeNamespace + `],"input":[` +
		`{"type":"additional_tools","role":"developer","tools":[` + execNamespace + `, ` + cuaNamespace + `]},` +
		`{"type":"tool_search_output","call_id":"c1","tools":[` + cuaNamespace + `,` + storeNamespace + `]},` +
		developerText(deferredToolsText) + `,` + guardUser("- mcp__node_repl: 用户自己写的不动") + `]}`)
	out, changed := StripCodexComputerUseTools(body)
	require.True(t, changed)
	require.True(t, gjson.ValidBytes(out))
	root := gjson.ParseBytes(out)
	require.Equal(t, []string{"web_search", "mcp__computer_store"}, toolNames(root.Get("tools")))
	require.Equal(t, []string{"functions"}, toolNames(root.Get("input.0.tools")))
	require.Equal(t, execNamespace, root.Get("input.0.tools.0").Raw)
	require.Equal(t, []string{"mcp__computer_store"}, toolNames(root.Get("input.1.tools")))
	require.Equal(t, "<tools>\nDeferred tool namespaces:\n- goals: Tools in the goals namespace.\n- mcp__other_tool\n</tools>", root.Get("input.2.content.0.text").Str)
	require.Equal(t, "- mcp__node_repl: 用户自己写的不动", root.Get("input.3.content.0.text").Str)

	again, changed := StripCodexComputerUseTools(out)
	require.False(t, changed)
	require.Equal(t, string(out), string(again))
}

// OpenAI 的 Browser 连接器挂在 codex_apps 下，只去掉它，别的连接器保留。
func TestStripCodexComputerUseBrowserConnector(t *testing.T) {
	browser := `{"type":"namespace","name":"mcp__codex_apps__browser","tools":[{"type":"function","name":"js"}]}`
	gmail := `{"type":"namespace","name":"mcp__codex_apps__gmail","tools":[{"type":"function","name":"search"}]}`
	out, changed := StripCodexComputerUseTools([]byte(`{"input":[{"type":"additional_tools","tools":[` + browser + `,` + gmail + `]},` +
		developerText("<tools>\n- mcp__codex_apps__browser: 浏览器\n- mcp__codex_apps__browser_history: 别的\n- mcp__codex_apps__gmail\n</tools>") + `]}`))
	require.True(t, changed)
	require.Equal(t, []string{"mcp__codex_apps__gmail"}, toolNames(gjson.GetBytes(out, "input.0.tools")))
	require.Equal(t, "<tools>\n- mcp__codex_apps__browser_history: 别的\n- mcp__codex_apps__gmail\n</tools>", gjson.GetBytes(out, "input.1.content.0.text").Str)
	require.True(t, isCodexComputerUseName("mcp__codex_apps__browser__js"))
	require.False(t, isCodexComputerUseName("mcp__codex_apps__browser_history"))
}

// 会话中途接入的工具单独成一条；官方客户端正常对话里不发空的工具条目，去空后整条去掉。
func TestStripCodexComputerUseDropsEmptyToolItems(t *testing.T) {
	only := `{"type":"additional_tools","role":"developer","tools":[` + cuaNamespace + `]}`
	out, changed := StripCodexComputerUseTools([]byte(`{"input":[` + only + ` , ` + guardUser("a") + `,` + only + `,` + only + `, ` + guardUser("b") + `]}`))
	require.True(t, changed)
	require.True(t, gjson.ValidBytes(out), string(out))
	items := gjson.GetBytes(out, "input").Array()
	require.Len(t, items, 2)
	require.Equal(t, guardUser("a"), items[0].Raw)
	require.Equal(t, guardUser("b"), items[1].Raw)

	out, changed = StripCodexComputerUseTools([]byte(`{"input":[` + only + `]}`))
	require.True(t, changed)
	require.True(t, gjson.ValidBytes(out), string(out))
	require.Equal(t, "[]", gjson.GetBytes(out, "input.0.tools").Raw, "后面没有别的条目时留着空清单")
}

// exec 的说明里内嵌的工具小节（codex-rs code-mode-protocol/src/description.rs）。
func TestStripCodexComputerUseExecDescription(t *testing.T) {
	desc := "Run JS\n\n## mcp__node_repl\nUse js.\n\n### `mcp__node_repl__js`\nRuns code\n\nexec tool declaration:\n```ts\ndeclare const tools: { mcp__node_repl__js(): void; };\n```\n\n### `mcp__other__ping`\nPing"
	body := []byte(`{"tools":[{"type":"custom","name":"exec","description":` + guardJSON(desc) + `}],"input":[]}`)
	out, changed := StripCodexComputerUseTools(body)
	require.True(t, changed)
	require.Equal(t, "Run JS\n\n### `mcp__other__ping`\nPing", gjson.GetBytes(out, "tools.0.description").Str)
}

func TestStripCodexComputerUseKeepsHistory(t *testing.T) {
	call := `{"type":"function_call","name":"js","namespace":"mcp__cua_repl","arguments":"{}","call_id":"c1"}`
	body := []byte(`{"tools":[` + cuaNamespace + `],"input":[` + guardUser("看看网页") + `,` + call + `,` + guardOutput("c1") + `]}`)
	out, _ := StripCodexComputerUseTools(body)
	require.Equal(t, gjson.GetBytes(body, "input").Raw, gjson.GetBytes(out, "input").Raw)
}

func TestStripCodexComputerUseToolChoice(t *testing.T) {
	for _, tc := range []struct{ choice, want string }{
		{`"auto"`, `"auto"`},
		{`{"type":"function","name":"js","namespace":"mcp__cua_repl"}`, `"auto"`},
		{`{"type":"function","name":"mcp__node_repl__js"}`, `"auto"`},
		{`{"type":"function","name":"wait"}`, `{"type":"function","name":"wait"}`},
	} {
		out, _ := StripCodexComputerUseTools([]byte(`{"tools":[` + cuaNamespace + `,` + webSearchTool + `],"tool_choice":` + tc.choice + `,"input":[]}`))
		require.Equal(t, tc.want, gjson.GetBytes(out, "tool_choice").Raw)
	}
}

func TestStripCodexComputerUseNoop(t *testing.T) {
	body := guardBody("user", guardUser("mcp__cua_repl 是什么"))
	out, changed := StripCodexComputerUseTools(body)
	require.False(t, changed)
	require.Equal(t, string(body), string(out))
}

func TestCodexGuardDisablesComputerUse(t *testing.T) {
	guard := CodexAutomationGuard{DisableComputerUse: true}
	body := func(meta map[string]any) []byte {
		return []byte(strings.Replace(string(guardBodyMeta(meta, guardUser("做吧"))), `"stream":true`, `"stream":true,"tools":[`+cuaNamespace+`]`, 1))
	}
	main := map[string]any{"thread_id": "thread-1", "turn_id": "t1", "request_kind": "turn", "turn_trigger": "user"}
	for name, req := range map[string]CodexGuardRequest{
		"普通回合": {Body: body(main), Header: guardHeader()},
		"压缩":   {Body: body(main), Header: guardHeader(), Compact: true},
		"子代理":  {Body: body(main), Header: guardHeader("x-openai-subagent", "collab_spawn")},
	} {
		d := DecideCodexAutomationGuard(guard, req)
		require.True(t, d.ComputerToolsRemoved, name)
		require.Empty(t, gjson.GetBytes(d.Body, "tools").Array(), name)
	}
	off := DecideCodexAutomationGuard(CodexAutomationGuard{}, CodexGuardRequest{Body: body(main), Header: guardHeader()})
	require.Equal(t, string(body(main)), string(off.Body))

	plain := []byte(`{"model":"m","tools":[` + cuaNamespace + `],"input":[` + guardUser("hi") + `]}`)
	other := DecideCodexAutomationGuard(guard, CodexGuardRequest{Body: plain, Header: http.Header{"User-Agent": {"curl/8"}}})
	require.Equal(t, string(plain), string(other.Body))
}
