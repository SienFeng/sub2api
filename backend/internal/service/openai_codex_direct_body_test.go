package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// HTTP→WebSocket 的帧与请求正文共用 client_metadata 这个 map；写 WebSocket 专用项前要先复制，
// 否则重试或回落时正文会带着上一次写进去的值。
func TestStampCodexDirectWSClientMetadataLeavesRequestMetadataAlone(t *testing.T) {
	requestMetadata := map[string]any{"turn_id": "turn-1"}
	reqBody := map[string]any{"client_metadata": requestMetadata}
	payload := map[string]any{"client_metadata": reqBody["client_metadata"]}

	stampCodexDirectWSClientMetadata(payload, true, "turn-state-1", time.UnixMilli(1797575465520))

	require.Equal(t, map[string]any{"turn_id": "turn-1"}, requestMetadata)
	require.Equal(t, map[string]any{
		"turn_id":                            "turn-1",
		responsesLiteWSMetadataKey:           "true",
		openAIWSTurnStateHeader:              "turn-state-1",
		"x-codex-ws-stream-request-start-ms": "1797575465520",
	}, payload["client_metadata"])
}

// 官方客户端发出的 additional_tools 编号是带连字符的 UUID（at_<8-4-4-4-12>），HTTP 和 WebSocket 都一样。
// 「仅设备」档的官方客户端按原样转发；其它请求照旧压缩成 32 位（#8754）。上游 #9503 实测：WebSocket 上
// 预热之后编号被压缩的回合会被后端断开。
func TestCodexDirectBodyKeepsAdditionalToolsIDs(t *testing.T) {
	const declared = "at_01a287d9-1b33-7ac2-90f0-0997cdfa7315"
	frame := []byte(`{"type":"response.create","model":"gpt-6.1-sol","input":[{"type":"additional_tools","id":"` + declared + `","role":"developer","tools":[]},{"type":"item_reference","id":"` + declared + `"}]}`)
	svc := &OpenAIGatewayService{}
	account := codexWireAccount(9001, codexFingerprintDevice, nil)

	official := codexWireGinContext(http.Header{"Session-Id": {"019b0000-0000-7000-8000-000000000001"}})
	got, _, err := svc.normalizeOpenAIWSFrameCompatibility(official, account, frame, false)
	require.NoError(t, err)
	require.Equal(t, declared, gjson.GetBytes(got, "input.0.id").String())
	require.Equal(t, declared, gjson.GetBytes(got, "input.1.id").String())

	other := codexWireGinContext(http.Header{})
	got, _, err = svc.normalizeOpenAIWSFrameCompatibility(other, account, frame, false)
	require.NoError(t, err)
	require.Equal(t, "at_01a287d91b337ac290f00997cdfa7315", gjson.GetBytes(got, "input.0.id").String())
}

// 与官方 header_turn_state_value_from_json 相同：名称不分大小写，值可以是字符串或字符串数组的第一项。
func TestCodexResponseMetadataTurnState(t *testing.T) {
	for _, tc := range []struct{ event, want string }{
		{`{"type":"response.metadata","headers":{"x-codex-turn-state":"ts-1"}}`, "ts-1"},
		{`{"type":"response.metadata","headers":{"X-Codex-Turn-State":["ts-2","ts-3"]}}`, "ts-2"},
		{`{"type":"response.metadata","headers":{"openai-model":"gpt-6.1-sol"}}`, ""},
		{`{"type":"response.metadata"}`, ""},
		{`{"type":"response.metadata","headers":{"x-codex-turn-state":7}}`, ""},
	} {
		require.Equal(t, tc.want, codexResponseMetadataTurnState([]byte(tc.event)), tc.event)
	}
}

// HTTP 转 WebSocket 时帧按官方 WebSocket 请求的样子写出：type 在最前，其余字段与电脑的 HTTP 正文同序，
// 没改过的值逐字节沿用（含 < > & 和 U+2028 等），改过的值原位重新编码，删掉的不留，新增的排在后面。
func TestEncodeCodexDirectWSFrameKeepsClientBytes(t *testing.T) {
	clientBody := []byte(`{"model":"gpt-6.1-sol","stream":true,"input":[{"type":"reasoning","summary":[],"content":null,"encrypted_content":"bad"},{"type":"message","role":"user","content":[{"type":"input_text","text":"<cwd>/tmp/a&b</cwd>` + "\u2028" + `"}]}],"tool_choice":"auto","store":false,"include":["reasoning.encrypted_content"],"background":false,"client_metadata":{"x-codex-window-id":"w:0","session_id":"s","x-codex-installation-id":"real"}}`)
	payload, err := getOpenAIRequestBodyMap(nil, clientBody)
	require.NoError(t, err)
	payload["type"] = "response.create"
	delete(payload, "background")
	input, ok := payload["input"].([]any)
	require.True(t, ok)
	payload["input"] = input[1:]
	metadata, ok := payload["client_metadata"].(map[string]any)
	require.True(t, ok)
	metadata["x-codex-installation-id"] = "converged"
	metadata["x-codex-ws-stream-request-start-ms"] = "1"

	frame, err := encodeCodexDirectWSFrame(payload, clientBody)
	require.NoError(t, err)
	require.Equal(t, `{"type":"response.create","model":"gpt-6.1-sol","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"<cwd>/tmp/a&b</cwd>`+"\u2028"+`"}]}],"tool_choice":"auto","store":false,"include":["reasoning.encrypted_content"],"client_metadata":{"x-codex-window-id":"w:0","session_id":"s","x-codex-installation-id":"converged","x-codex-ws-stream-request-start-ms":"1"}}`, string(frame))
}
