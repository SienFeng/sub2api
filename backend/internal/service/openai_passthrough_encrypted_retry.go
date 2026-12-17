package service

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 自动透传模式下，上游拒收密文（invalid_encrypted_content）后的恢复。
//
// 官方客户端每次都发送完整历史，其中的推理、子代理消息等是密文，只有生成它们的账号能解开。对话中途换号后，
// 新账号会拒收整个请求，而且之后每一次都会。这里去掉读不到的密文，用同一个账号重试一次；重试成功就按
// 「账号 + 会话」记下来，后续请求发出前先去掉。
//
// 对话的压缩内容例外：它是压缩前内容的唯一副本，不能去掉，读不了就换下一个账号，其中包括当初压缩它的那个。

const (
	// openAIUnreadableContentNotice 顶替去掉的密文，让模型知道这里缺了内容，而不是无声地少一段。
	openAIUnreadableContentNotice = "[Encrypted content omitted because it can no longer be decrypted.]"
	openAIUnreadableContentPart   = `{"type":"input_text","text":"` + openAIUnreadableContentNotice + `"}`

	openAIEncryptedContentRetryContextKey = "openai_passthrough_encrypted_content_retry"

	// OpenAIEncryptedContentErrorCode 是上游拒收密文时的错误码。
	OpenAIEncryptedContentErrorCode = "invalid_encrypted_content"
	// OpenAIEncryptedContentUnreadableReason 表示这个账号读不了对话的压缩内容，需要换到压缩它的那个账号。
	OpenAIEncryptedContentUnreadableReason = GatewayFailureReason("openai_encrypted_content_unreadable")
)

// openAIEncryptedContentRetry 是一次透传请求的重试状态。流式处理函数通过 gin 上下文读取它，
// 因为 200 之后才在事件流里报出的拒收只有它能看到。
type openAIEncryptedContentRetry struct {
	groupID int64
	session string   // 记录所用的键；为空时只重试、不记录
	sent    []byte   // 最近一次发给上游的正文
	removed []string // 重试时去掉的密文摘要；不为空表示这个账号已经重试过
}

// openAIEncryptedContentRetrySignal 由流式处理函数返回，要求外层用 body 重发一次。
type openAIEncryptedContentRetrySignal struct{ body []byte }

func (*openAIEncryptedContentRetrySignal) Error() string {
	return "upstream rejected encrypted content before any output"
}

// beginOpenAIEncryptedContentRetry 为使用 Codex 协议的账号准备重试状态，并先去掉已知这个账号读不到的密文。
// 其它账号没有重试状态，行为不变。
func (s *OpenAIGatewayService) beginOpenAIEncryptedContentRetry(c *gin.Context, account *Account, body []byte) (*openAIEncryptedContentRetry, []byte) {
	if c == nil {
		return nil, body
	}
	// 换号时同一个 gin 上下文会用于下一个账号，先清掉上一个账号留下的状态。
	var state *openAIEncryptedContentRetry
	if account.UsesOpenAICodexProtocol() {
		state = &openAIEncryptedContentRetry{groupID: getOpenAIGroupIDFromContext(c)}
	}
	c.Set(openAIEncryptedContentRetryContextKey, state)
	if state == nil {
		return nil, body
	}
	identity, session := codexAccountIdentityNamespace(codexAccountIdentitySource(c, account)), codexClientSessionID(c)
	if identity == "" || session == "" {
		return state, body
	}
	state.session = "codex-account:" + identity + ":" + session
	if known := s.sessionInvalidEncryptedContentDigests(state.groupID, state.session); len(known) > 0 {
		var removed []string
		if body, removed = stripOpenAIUnreadableContent(body, known); len(removed) > 0 {
			// 客户端会一直带着这些密文，用到就顺延有效期。
			s.markOpenAIWSInvalidEncryptedContentLineage(state.groupID, state.session, removed)
		}
	}
	return state, body
}

func openAIEncryptedContentRetryFromContext(c *gin.Context) *openAIEncryptedContentRetry {
	if c == nil {
		return nil
	}
	value, _ := c.Get(openAIEncryptedContentRetryContextKey)
	state, _ := value.(*openAIEncryptedContentRetry)
	return state
}

// recoverEncryptedContentRejection 决定上游拒收密文后怎么办，只在还没有向客户端输出内容时调用。payload 可以是
// HTTP 错误体，也可以是流内的失败事件。返回：
//   - *openAIEncryptedContentRetrySignal：去掉读不到的密文，用同一个账号重发一次；
//   - *UpstreamFailoverError：读不了的是压缩内容，换下一个账号；
//   - nil：不是这种拒收，或没有办法恢复，错误照常处理。
func (s *OpenAIGatewayService) recoverEncryptedContentRejection(c *gin.Context, account *Account, resp *http.Response, payload []byte, message string) error {
	state := openAIEncryptedContentRetryFromContext(c)
	if state == nil {
		return nil
	}
	if nested := gjson.GetBytes(payload, "response.error"); nested.IsObject() {
		payload = []byte(`{"error":` + nested.Raw + `}`)
	}
	if !isOpenAIInvalidEncryptedContentError(http.StatusBadRequest, message, payload) {
		return nil
	}
	compacted, named := openAICompactionInRequest(state.sent, message)
	if !named && len(state.removed) == 0 {
		if body, removed := stripOpenAIUnreadableContent(state.sent, nil); len(removed) > 0 {
			state.removed = removed
			s.appendOpenAIRecoveredUpstreamErrorOps(c, account, resp, payload, message, true, "retry", OpenAIEncryptedContentErrorCode)
			logger.LegacyPrintf("service.openai_gateway",
				"[OpenAI passthrough] Retrying once without unreadable encrypted content (account: %s, removed: %d)", account.Name, len(removed))
			return &openAIEncryptedContentRetrySignal{body: body}
		}
	}
	if !compacted {
		return nil
	}
	s.appendOpenAIRecoveredUpstreamErrorOps(c, account, resp, payload, message, true, "failover", OpenAIEncryptedContentErrorCode)
	logger.LegacyPrintf("service.openai_gateway",
		"[OpenAI passthrough] Compacted conversation is unreadable for this account, trying the next one (account: %s)", account.Name)
	return newOpenAIEncryptedContentUnreadableError(account, message)
}

// newOpenAIEncryptedContentUnreadableError 换下一个账号，但不算这个账号的故障。都读不了时由 handler 把 message 交给客户端。
func newOpenAIEncryptedContentUnreadableError(account *Account, message string) error {
	message = sanitizeOpenAIPassthroughClientErrorText(account, message)
	body, err := marshalOpenAIUpstreamJSON(gin.H{"error": gin.H{
		"type": "invalid_request_error", "code": OpenAIEncryptedContentErrorCode, "message": message,
	}})
	if err != nil {
		return err
	}
	return &UpstreamFailoverError{
		StatusCode:        http.StatusBadRequest,
		ResponseBody:      body,
		Stage:             GatewayFailureStageRequestCompatibility,
		Scope:             GatewayFailureScopeRequest,
		Reason:            OpenAIEncryptedContentUnreadableReason,
		NextAccountAction: NextAccountRetry,
		ClientStatusCode:  http.StatusBadRequest,
		ClientMessage:     message,
	}
}

func isOpenAIEncryptedContentUnreadableError(err error) bool {
	var failoverErr *UpstreamFailoverError
	return errors.As(err, &failoverErr) && failoverErr.Reason == OpenAIEncryptedContentUnreadableReason
}

// confirmOpenAIEncryptedContentRetry 在重试被上游接受后，记下这个账号在本会话里读不到的密文。
func (s *OpenAIGatewayService) confirmOpenAIEncryptedContentRetry(state *openAIEncryptedContentRetry) {
	if state != nil {
		s.markOpenAIWSInvalidEncryptedContentLineage(state.groupID, state.session, state.removed)
	}
}

func isOpenAICompactionItem(item gjson.Result) bool {
	switch item.Get("type").String() {
	case "compaction", "compaction_summary", "context_compaction":
		return true
	}
	return false
}

// openAICompactionInRequest 返回正文里有没有压缩条目，以及报错文案有没有点名其中一条。
func openAICompactionInRequest(body []byte, message string) (present, named bool) {
	gjson.Get(openAIWSPayloadStringView(body), "input").ForEach(func(_, item gjson.Result) bool {
		if isOpenAICompactionItem(item) {
			id := item.Get("id").String()
			present, named = true, id != "" && strings.Contains(message, id)
		}
		return !named
	})
	return present, named
}

// stripOpenAIUnreadableContent 去掉 input 里的密文，返回新正文和所去掉密文的摘要；known 不为 nil 时只去掉其中的。
// 密文可能出现的位置见 codex-rs protocol/src/models.rs 的 ResponseItem。
//
// 压缩条目始终保留，原因见文件开头。
func stripOpenAIUnreadableContent(body []byte, known map[string]struct{}) ([]byte, []string) {
	input := gjson.Get(openAIWSPayloadStringView(body), "input")
	if !input.IsArray() {
		return body, nil
	}
	var removed []string
	unreadable := func(value gjson.Result) bool {
		if value.Type != gjson.String || value.Str == "" {
			return false
		}
		digest := openAIEncryptedContentDigest(value.Str)
		if _, hit := known[digest]; known != nil && !hit {
			return false
		}
		removed = append(removed, digest)
		return true
	}
	var items []string
	input.ForEach(func(_, item gjson.Result) bool {
		if raw, keep := stripOpenAIUnreadableItem(item, unreadable); keep {
			items = append(items, raw)
		}
		return true
	})
	if len(removed) == 0 {
		return body, nil
	}
	return replaceOpenAIRawInput(body, input, items), removed
}

func stripOpenAIUnreadableItem(item gjson.Result, unreadable func(gjson.Result) bool) (raw string, keep bool) {
	raw = item.Raw
	if isOpenAICompactionItem(item) {
		return raw, true
	}
	if unreadable(item.Get("encrypted_content")) {
		// 推理条目带着编号却没有密文，上游会当成引用去查而返回 404，只能整条去掉；官方客户端改写历史后也是
		// 去掉推理、保留工具调用（codex-rs core/src/compact_audio.rs apply_edits）。
		if item.Get("type").String() == "reasoning" {
			return "", false
		}
		raw, _ = sjson.Delete(raw, "encrypted_content")
	}
	for _, field := range [...]string{"content", "output"} {
		for i, part := range item.Get(field).Array() {
			if part.Get("type").String() == "encrypted_content" && unreadable(part.Get("encrypted_content")) {
				raw, _ = sjson.SetRaw(raw, field+"."+strconv.Itoa(i), openAIUnreadableContentPart)
			}
		}
	}
	return stripOpenAIUnreadableArguments(item, raw, unreadable), true
}

// stripOpenAIUnreadableArguments 处理工具调用里的密文参数。encrypted_function_args 列出哪些参数是密文，空数组明确
// 表示全是明文；子代理工具没写这个字段时按密文处理（codex-rs core/src/tools/router.rs ToolCall::direct_source）。
// 所以换成明文后要写成剩余的名单，不能删掉这个字段，否则上游仍会去解密。
func stripOpenAIUnreadableArguments(item gjson.Result, raw string, unreadable func(gjson.Result) bool) string {
	if item.Get("type").String() != "function_call" {
		return raw
	}
	var names []string
	if marker := item.Get("encrypted_function_args"); marker.IsArray() {
		for _, name := range marker.Array() {
			names = append(names, name.String())
		}
	} else if item.Get("namespace").String() == "collaboration" &&
		slices.Contains([]string{"spawn_agent", "send_message", "followup_task"}, item.Get("name").String()) {
		names = []string{"message"}
	}
	arguments := item.Get("arguments").String()
	sealed := slices.DeleteFunc(names, func(name string) bool {
		path := gjson.Escape(name)
		if !unreadable(gjson.Get(arguments, path)) {
			return false
		}
		arguments, _ = sjson.Set(arguments, path, openAIUnreadableContentNotice)
		return true
	})
	if len(sealed) == len(names) {
		return raw
	}
	raw, _ = sjson.Set(raw, "arguments", arguments)
	raw, _ = sjson.Set(raw, "encrypted_function_args", sealed)
	return raw
}
