package service

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 用户输入记录的来源，只决定界面怎么展示；取值由客户端自报，不能用于放行或拦截。
const (
	UserPromptSourceUser      = "user"
	UserPromptSourceSubagent  = "subagent"
	UserPromptSourceAuxiliary = "auxiliary"

	promptRecordProtocolAlphaSearch = "openai_alpha_search"
)

// userPromptOrigin 是一次请求所属的对话、线程、轮次和来源。
type userPromptOrigin struct {
	SessionID string
	ThreadID  string
	TurnID    string
	Source    string
}

// resolveUserPromptOrigin 读取客户端声明的归属。回合信息以正文为先：WebSocket 一条连接承载多轮，
// 请求头里的回合信息停在建连那一刻；Codex 桌面版走 HTTP 时也只有正文里有。
func resolveUserPromptOrigin(c *gin.Context, protocol string, body []byte) userPromptOrigin {
	clientMetadata := gjson.GetBytes(body, "client_metadata")
	sources := []gjson.Result{
		gjson.Parse(clientMetadata.Get(openAIWSTurnMetadataHeader).String()),
		clientMetadata,
	}
	if c != nil && c.Request != nil {
		sources = append(sources, gjson.Parse(c.GetHeader(openAIWSTurnMetadataHeader)))
	}
	pick := func(name string) string {
		for _, source := range sources {
			if value := source.Get(name); value.Type == gjson.String && strings.TrimSpace(value.Str) != "" {
				return strings.TrimSpace(value.Str)
			}
		}
		return ""
	}

	origin := userPromptOrigin{
		SessionID: ExtractClientSessionID(c),
		ThreadID:  resolveOpenAIWSClientThreadID(c, body),
		TurnID:    pick("turn_id"),
		Source: classifyUserPromptSource(
			protocol,
			openAIWSExecutionSubagent(c, body),
			strings.ToLower(pick("subagent_kind")),
			strings.ToLower(pick("thread_source")),
			strings.ToLower(pick("request_kind")),
		),
	}
	if origin.SessionID == "" {
		origin.SessionID = sanitizeSessionID(pick("session_id"))
	}
	if origin.SessionID == "" && protocol == promptRecordProtocolAlphaSearch {
		// 联网搜索不带会话头，官方客户端把会话编号放在正文的 id。
		origin.SessionID = sanitizeSessionID(gjson.GetBytes(body, "id").String())
	}
	return origin
}

// classifyUserPromptSource 按 Codex 自带的标识归类；认不出的一律算用户，宁可多显示也不藏掉用户的话。
func classifyUserPromptSource(protocol, subagent, subagentKind, threadSource, requestKind string) string {
	if protocol == promptRecordProtocolAlphaSearch {
		// 搜索是一轮对话内部的工具调用，用户的话已随对话请求记录过。
		return UserPromptSourceAuxiliary
	}
	switch requestKind {
	case openAIWSRequestKindCompaction, "memory":
		return UserPromptSourceAuxiliary
	}
	switch threadSource {
	case "thread_title", "memory_consolidation", "guardian_review":
		return UserPromptSourceAuxiliary
	}
	for _, kind := range [...]string{subagent, subagentKind} {
		switch kind {
		case "":
		case codexGuardianSubagent, "compact", "memory_consolidation":
			return UserPromptSourceAuxiliary
		default:
			return UserPromptSourceSubagent
		}
	}
	if threadSource == "subagent" {
		return UserPromptSourceSubagent
	}
	return UserPromptSourceUser
}
