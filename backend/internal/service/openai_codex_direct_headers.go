package service

import (
	"net/http"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// codexDirectExclusions 是客户端可以要求上游省略、而网关自己也不依赖的响应字段。清单以外的字段
// （例如 usage）不转发，否则客户端能借此让用量统计失效。
var codexDirectExclusions = []struct {
	header string
	fields []string
}{
	{header: "x-codex-exclude", fields: []string{"tools", "usage.attribution"}},
	{header: "x-codex-exclude-stream-fields", fields: []string{"delta.sequence_number", "reasoning.added.encrypted_content"}},
}

// usesCodexDirectHeaders 判断出站请求头是否采用官方客户端直连时的形态：账号为「仅设备」档，且请求
// 来自会发 session-id / thread-id 的官方客户端。其它档位、其它客户端沿用既有请求头。
func usesCodexDirectHeaders(c *gin.Context, account *Account) bool {
	if c == nil || c.Request == nil ||
		activeCodexFingerprintMode(codexAccountIdentitySource(c, account)) != codexFingerprintDevice {
		return false
	}
	return strings.TrimSpace(c.Request.Header.Get("session-id")) != "" ||
		strings.TrimSpace(c.Request.Header.Get("thread-id")) != ""
}

// applyCodexDirectHeaders 让请求头与官方客户端直连时一致（codex-rs core/src/client.rs、
// core/src/responses_metadata.rs）：补回白名单滤掉的官方请求头，去掉官方不发的下划线会话头。
// 编号与正文使用同一套账号换算，两处的引用仍然对得上；其余只转发客户端自己带来的。
// 旧版 compact 端点和 Messages 兼容桥接不是官方 /responses 请求，保持原样。
func applyCodexDirectHeaders(c *gin.Context, account *Account, headers http.Header) {
	if headers == nil || !usesCodexDirectHeaders(c, account) ||
		isOpenAIResponsesCompactPath(c) || isOpenAICompatMessagesBridgeContext(c) {
		return
	}
	client := c.Request.Header
	source, apiKeyID := codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c)
	for _, name := range [...]string{"session-id", "thread-id", "x-client-request-id", codexParentThreadIDHeader} {
		if value := strings.TrimSpace(client.Get(name)); value != "" {
			headers.Set(name, scopeCodexAccountIdentityValue(source, apiKeyID, "thread", value))
		}
	}
	for _, name := range [...]string{openAISubagentHeader, "x-openai-memgen-request"} {
		if value := strings.TrimSpace(client.Get(name)); value != "" {
			headers.Set(name, value)
		}
	}
	// 0.175 之前的官方客户端还不发省略字段的协商头。账号对外只有一个版本，缺了它们就和自报的版本对不上，因此补成
	// 新版的取值；旧版解析回复时本来就不读这些字段。
	olderClient := client.Get("x-codex-exclude") == "" && client.Get("x-codex-exclude-stream-fields") == "" &&
		openai.IsCodexOfficialClientByHeaders(client.Get("User-Agent"), client.Get("originator"))
	for _, exclusion := range codexDirectExclusions {
		requested := client.Get(exclusion.header)
		if olderClient {
			requested = strings.Join(exclusion.fields, ",")
		}
		fields := slices.DeleteFunc(strings.Split(requested, ","), func(field string) bool {
			return !slices.Contains(exclusion.fields, strings.TrimSpace(field))
		})
		if len(fields) > 0 {
			headers.Set(exclusion.header, strings.Join(fields, ","))
		}
	}
	headers.Del("session_id")
	headers.Del("conversation_id")
}

// codexImageTurnIDHeader 标明一次生图属于哪个回合，只有官方生图工具会发。
const codexImageTurnIDHeader = "x-codex-image-turn-id"

// applyCodexDirectImageHeaders 让「仅设备」档的生图请求头与官方客户端直连时一致：补回回合编号，去掉构造
// 对话请求时加上、官方生图不发的头（codex-rs ext/image-generation/src/backend.rs image_request_headers）。
// 第三方生图客户端不带回合编号，请求头保持原样。
func applyCodexDirectImageHeaders(c *gin.Context, account *Account, headers http.Header) {
	if headers == nil || c == nil || c.Request == nil {
		return
	}
	source := codexAccountIdentitySource(c, account)
	turnID := strings.TrimSpace(c.Request.Header.Get(codexImageTurnIDHeader))
	if turnID == "" || activeCodexFingerprintMode(source) != codexFingerprintDevice {
		return
	}
	headers.Set("Accept", codexDirectAccept)
	headers.Set(codexImageTurnIDHeader, scopeCodexAccountIdentityValue(source, getAPIKeyIDFromContext(c), "turn", turnID))
	for _, name := range [...]string{"session_id", "conversation_id", "x-codex-beta-features", openAICodexRoutingHintHeader} {
		headers.Del(name)
	}
}

// applyCodexBridgedTurnHeaders 处理 WebSocket 桥接成 HTTP 时的请求头。握手头属于整条连接，而桥接后每个
// 回合各发一次请求：回合与窗口信息改取当前这一帧的，WebSocket 专用的协商头不发给 HTTP 端点。
// 官方请求头里的 turn metadata 不含 tool_namespaces_info（长度不受控），这里同样去掉。
func applyCodexBridgedTurnHeaders(c *gin.Context, account *Account, headers http.Header, body []byte) {
	if headers == nil || !usesCodexDirectHeaders(c, account) {
		return
	}
	headers.Del("OpenAI-Beta")
	metadata := gjson.GetBytes(body, "client_metadata")
	if windowID := strings.TrimSpace(metadata.Get("x-codex-window-id").String()); windowID != "" {
		headers.Set("x-codex-window-id", windowID)
	}
	if turnMetadata := metadata.Get(codexTurnMetadataHeader).String(); turnMetadata != "" {
		if trimmed, err := sjson.Delete(turnMetadata, "tool_namespaces_info"); err == nil {
			headers.Set(codexTurnMetadataHeader, trimmed)
		}
	}
}
