package service

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 电脑经 sub2api 连接时用的是 API Key，Codex 按「不是 ChatGPT 登录」组装正文，和它用 ChatGPT 登录直连 Codex
// 后端时有几处不同。「仅设备」档把官方客户端的正文补成直连时的写法（codex-rs core/src/client.rs）。
const (
	// codexGuardianCreditsMetadataKey：ChatGPT 登录、连 Codex 后端时，除自动审核子会话外，每个请求都带 "true"
	// （set_guardian_metadata）。
	codexGuardianCreditsMetadataKey = "guardian_credits_requested"
	// codexGuardianSubagent 是自动审核子会话的 x-openai-subagent 取值（GUARDIAN_REVIEWER_NAME）。
	codexGuardianSubagent = "guardian"
	// codexMessageMetadataField 是每条消息上的内部元数据。官方连 OpenAI 时保留它，只有 Responses Lite 接受其中
	// 逐段归属的 content_item_metadata（build_responses_request）。
	codexMessageMetadataField = "internal_chat_message_metadata_passthrough"
	// 只出现在 WebSocket 帧里的 client_metadata：Lite 标记（build_ws_client_metadata）和发出时刻
	// （stamp_ws_stream_request_start_ms）。HTTP 请求用 x-openai-internal-codex-responses-lite 请求头表达 Lite。
	codexWSStreamRequestStartMetadataKey = "x-codex-ws-stream-request-start-ms"
	codexWSRequestHeaderMetadataPrefix   = "ws_request_header_"
)

// usesCodexDirectBody 判断正文是否按官方客户端直连时的写法处理：与请求头同一门控（「仅设备」档的官方客户端），
// 旧版 compact 端点和 Messages 兼容桥接不是官方 /responses 请求，保持原样。
func usesCodexDirectBody(c *gin.Context, account *Account) bool {
	return usesCodexDirectHeaders(c, account) && !isOpenAIResponsesCompactPath(c) && !isOpenAICompatMessagesBridgeContext(c)
}

// normalizeOpenAIWSFrameCompatibility 是 WebSocket 帧的兼容性归一化；「仅设备」档的官方客户端保留消息元数据
// （交给 alignCodexDirectBody 按官方规则整理）和 additional_tools 编号。
func (s *OpenAIGatewayService) normalizeOpenAIWSFrameCompatibility(c *gin.Context, account *Account, payload []byte, responsesLite bool) ([]byte, bool, error) {
	return normalizeOpenAIResponsesCompatibilityBodyWithOptions(payload, account, openAIResponsesCompatibilityOptions{
		Config:        s.cfg,
		ResponsesLite: responsesLite,
		CodexDirect:   usesCodexDirectBody(c, account),
	})
}

// prepareCodexDirectHTTPBody 是「仅设备」档官方客户端走普通 HTTP 线路时的正文处理，步骤与透传线路相同，
// 全程原地改写：applyCodexOAuthTransform 会删掉 reasoning 等历史项的 id、把 call_id 改写成 fc_ 开头、把整个
// 正文按字母序重新编码，而官方客户端的正文本来就是上游要的形状。clientPromptCacheKey 是换算前电脑发来的
// prompt_cache_key，交给请求头构造器按同一命名空间换算。
func (s *OpenAIGatewayService) prepareCodexDirectHTTPBody(c *gin.Context, account *Account, body []byte, responsesLite bool) (next []byte, clientPromptCacheKey string, err error) {
	if key := gjson.GetBytes(body, "prompt_cache_key"); key.Type == gjson.String {
		clientPromptCacheKey = key.Str
	}
	next = body
	if normalized, changed, normalizeErr := normalizeOpenAIPassthroughOAuthBodyWithOptions(next, false, true); normalizeErr != nil {
		return body, "", normalizeErr
	} else if changed {
		next = normalized
	}
	if scoped, changed, scopeErr := applyCodexAccountIdentityClientMetadataRaw(next, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c), codexClientSessionID(c)); scopeErr != nil {
		return body, "", scopeErr
	} else if changed {
		next = scoped
	}
	stageCodexFingerprintIDs(c, nil)
	fpIDs := resolveCodexAttemptFingerprintIDs(c, account)
	if fpIDs != nil {
		if converged, changed, fpErr := applyCodexFingerprintClientMetadataRaw(next, fpIDs); fpErr != nil {
			return body, "", fpErr
		} else if changed {
			next = converged
		}
	}
	stageCodexFingerprintIDs(c, fpIDs)
	if normalized, changed, normalizeErr := normalizeOpenAIResponsesCompatibilityBodyWithOptions(next, account, openAIResponsesCompatibilityOptions{
		Config:        s.cfg,
		ResponsesLite: responsesLite,
		CodexDirect:   true,
	}); normalizeErr != nil {
		return body, "", fmt.Errorf("normalize Responses compatibility: %w", normalizeErr)
	} else if changed {
		next = normalized
	}
	aliased, reverse, changed, aliasErr := aliasOpenAIOAuthReservedToolNamesBody(next)
	if aliasErr != nil {
		return body, "", aliasErr
	}
	setCodexToolNameReverse(c, reverse)
	if changed {
		next = aliased
	}
	return next, clientPromptCacheKey, nil
}

// alignCodexDirectWSFrame 对「仅设备」档官方客户端的 response.create 帧调用 alignCodexDirectBody；其它帧原样返回。
func alignCodexDirectWSFrame(c *gin.Context, account *Account, payload []byte) ([]byte, error) {
	if !usesCodexDirectBody(c, account) || gjson.GetBytes(payload, "type").String() != "response.create" {
		return payload, nil
	}
	aligned, _, err := alignCodexDirectBody(payload, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c),
		isOpenAIResponsesLiteWebSocketPayload(payload), c.GetHeader(openAISubagentHeader))
	return aligned, err
}

// dropCodexWSOnlyClientMetadata 去掉只属于 WebSocket 帧的 client_metadata 项：WebSocket 桥接成 HTTP 时，
// 官方 HTTP 请求没有这些项，Lite 和回合令牌改由请求头表达（桥接请求构造器、桥接循环负责）。
func dropCodexWSOnlyClientMetadata(body []byte) ([]byte, error) {
	metadata := gjson.GetBytes(body, "client_metadata")
	if !metadata.IsObject() {
		return body, nil
	}
	var names []string
	metadata.ForEach(func(key, _ gjson.Result) bool {
		if name := key.String(); name == codexWSStreamRequestStartMetadataKey || name == openAIWSTurnStateHeader ||
			strings.HasPrefix(name, codexWSRequestHeaderMetadataPrefix) {
			names = append(names, name)
		}
		return true
	})
	next := body
	for _, name := range names {
		var err error
		if next, err = sjson.DeleteBytes(next, "client_metadata."+escapeCodexMetadataPathKey(name)); err != nil {
			return body, fmt.Errorf("drop websocket-only client_metadata %s: %w", name, err)
		}
	}
	return next, nil
}

// stampCodexDirectWSClientMetadata 把 HTTP 请求的 client_metadata 换成官方 WebSocket 帧的写法：Lite 请求带
// Lite 标记，同一回合的回合令牌写在这里，并在发出前写上发出时刻（毫秒）。client_metadata 先复制一份：
// 它与请求正文的 map 共用，重试时不能带着上一次写的值。
func stampCodexDirectWSClientMetadata(payload map[string]any, responsesLite bool, turnState string, now time.Time) {
	existing, _ := payload["client_metadata"].(map[string]any)
	metadata := make(map[string]any, len(existing)+3)
	for key, value := range existing {
		metadata[key] = value
	}
	payload["client_metadata"] = metadata
	if responsesLite {
		metadata[responsesLiteWSMetadataKey] = "true"
	}
	if turnState = strings.TrimSpace(turnState); turnState != "" {
		metadata[openAIWSTurnStateHeader] = turnState
	}
	metadata[codexWSStreamRequestStartMetadataKey] = strconv.FormatInt(now.UnixMilli(), 10)
}

// codexDirectTurnStateKey 是「仅设备」档 HTTP→WebSocket 请求记录回合令牌用的会话键：令牌只在同一回合内有效。
func codexDirectTurnStateKey(sessionHash, turnID string) string {
	return sessionHash + "\x00turn:" + turnID
}

// codexResponseMetadataTurnState 取 response.metadata 事件里的回合令牌（headers 里的 x-codex-turn-state，名称
// 不分大小写，值为字符串或字符串数组的第一项），与官方 header_turn_state_value_from_json 相同。
func codexResponseMetadataTurnState(message []byte) string {
	token := ""
	gjson.GetBytes(message, "headers").ForEach(func(name, value gjson.Result) bool {
		if !strings.EqualFold(name.String(), openAIWSTurnStateHeader) {
			return true
		}
		if value.IsArray() {
			value = value.Get("0")
		}
		if value.Type == gjson.String {
			token = value.String()
		}
		return false
	})
	return strings.TrimSpace(token)
}

// escapeCodexMetadataPathKey 转义 gjson/sjson 路径里有特殊含义的字符，使键名按字面匹配。
func escapeCodexMetadataPathKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		if strings.ContainsRune(`.*?|#@\`, r) {
			_ = b.WriteByte('\\')
		}
		_, _ = b.WriteRune(r)
	}
	return b.String()
}

// alignCodexDirectBody 补上直连时才有的 guardian_credits_requested，并整理消息元数据：回合编号按账号换算
// （与 turn metadata 同一套），上游不是 Lite 时去掉 content_item_metadata。subagentHeader 是客户端的
// x-openai-subagent 请求头；正文 client_metadata 里也可能写着同一个值，任一处是 guardian 就按自动审核子会话处理。
func alignCodexDirectBody(body []byte, account *Account, apiKeyID int64, responsesLite bool, subagentHeader string) ([]byte, bool, error) {
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body, false, nil
	}
	next, changed := body, false
	guardian := strings.TrimSpace(subagentHeader) == codexGuardianSubagent ||
		strings.TrimSpace(root.Get("client_metadata."+openAISubagentHeader).String()) == codexGuardianSubagent
	creditsPath := "client_metadata." + codexGuardianCreditsMetadataKey
	credits := root.Get(creditsPath)
	var err error
	switch {
	case guardian && credits.Exists():
		next, err = sjson.DeleteBytes(next, creditsPath)
		changed = true
	case !guardian && (credits.Type != gjson.String || credits.String() != "true"):
		next, err = sjson.SetBytes(next, creditsPath, "true")
		changed = true
	}
	if err != nil {
		return body, false, fmt.Errorf("set %s: %w", codexGuardianCreditsMetadataKey, err)
	}

	input := gjson.GetBytes(next, "input")
	if !input.IsArray() {
		return next, changed, nil
	}
	items := make([]string, 0, len(input.Array()))
	itemsChanged := false
	var itemErr error
	input.ForEach(func(_, item gjson.Result) bool {
		raw := item.Raw
		if item.IsObject() && item.Get(codexMessageMetadataField).IsObject() {
			var edited bool
			raw, edited, itemErr = alignCodexDirectMessageMetadata(raw, account, apiKeyID, responsesLite)
			if itemErr != nil {
				return false
			}
			itemsChanged = itemsChanged || edited
		}
		items = append(items, raw)
		return true
	})
	if itemErr != nil {
		return body, false, fmt.Errorf("align %s: %w", codexMessageMetadataField, itemErr)
	}
	if !itemsChanged {
		return next, changed, nil
	}
	return replaceOpenAIRawInput(next, input, items), true, nil
}

func alignCodexDirectMessageMetadata(item string, account *Account, apiKeyID int64, responsesLite bool) (string, bool, error) {
	next, changed := item, false
	turnPath := codexMessageMetadataField + ".turn_id"
	if turn := gjson.Get(next, turnPath); turn.Type == gjson.String && strings.TrimSpace(turn.String()) != "" {
		if scoped := scopeCodexAccountIdentityValue(account, apiKeyID, "turn", turn.String()); scoped != turn.String() {
			var err error
			if next, err = sjson.Set(next, turnPath, scoped); err != nil {
				return item, false, err
			}
			changed = true
		}
	}
	if !responsesLite {
		cleared, clearedChanged, err := clearCodexItemContentMetadata(next)
		if err != nil {
			return item, false, err
		}
		next, changed = cleared, changed || clearedChanged
	}
	return next, changed, nil
}

// clearCodexContentItemMetadata 去掉每条输入上只有 Responses Lite 接受的 content_item_metadata，用于请求不再是
// Lite 时（例如映射到 gpt-5.5）。其余字节不变。
func clearCodexContentItemMetadata(body []byte) ([]byte, bool, error) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, false, nil
	}
	items := make([]string, 0, len(input.Array()))
	changed := false
	var itemErr error
	input.ForEach(func(_, item gjson.Result) bool {
		raw := item.Raw
		if item.IsObject() {
			var edited bool
			if raw, edited, itemErr = clearCodexItemContentMetadata(raw); itemErr != nil {
				return false
			}
			changed = changed || edited
		}
		items = append(items, raw)
		return true
	})
	if itemErr != nil {
		return body, false, fmt.Errorf("clear %s content_item_metadata: %w", codexMessageMetadataField, itemErr)
	}
	if !changed {
		return body, false, nil
	}
	return replaceOpenAIRawInput(body, input, items), true, nil
}

// clearCodexItemContentMetadata 与官方 clear_content_item_metadata 相同：去掉 content_item_metadata，元数据若已
// 没有别的内容就整段不写。
func clearCodexItemContentMetadata(item string) (string, bool, error) {
	attributionPath := codexMessageMetadataField + ".content_item_metadata"
	if !gjson.Get(item, attributionPath).Exists() {
		return item, false, nil
	}
	next, err := sjson.Delete(item, attributionPath)
	if err != nil {
		return item, false, err
	}
	if len(gjson.Get(next, codexMessageMetadataField).Map()) == 0 {
		if next, err = sjson.Delete(next, codexMessageMetadataField); err != nil {
			return item, false, err
		}
	}
	return next, true, nil
}

// encodeCodexDirectWSFrame 把 HTTP 转 WebSocket 的 response.create 载荷编码成官方客户端直接走 WebSocket 时的帧：
// type 在最前，其余字段与电脑发来的 HTTP 正文（clientBody）同序——官方两种请求的字段顺序相同
// （codex-rs codex-api/src/common.rs）——没改过的值逐字节沿用电脑的原文。只有改过的值重新编码，且与官方一样
// 不转义 < > &、末尾不加换行；json.Encoder 会把整帧排成字母序并转义。
func encodeCodexDirectWSFrame(payload map[string]any, clientBody []byte) ([]byte, error) {
	out := make([]byte, 0, len(clientBody)+256)
	return appendCodexTemplateObject(out, payload, gjson.ParseBytes(clientBody), "type", codexWSFrameSlots)
}

// codexWSFrameSlots：HTTP 正文里没有、只在 WebSocket 帧里出现的字段，按 ResponseCreateWsRequest 的字段顺序排在
// 对应字段之前（previous_response_id 在 input 前，generate 在 client_metadata 前）。
var codexWSFrameSlots = map[string]string{"input": "previous_response_id", "client_metadata": "generate"}

// appendCodexTemplateValue 写出 value：与 template（电脑原文里的同一位置）表示同一个值时原样沿用其字节，
// 否则对象按 template 的键序、数组与 template 逐项对齐，只有真正改过的部分重新编码。
func appendCodexTemplateValue(dst []byte, value any, template gjson.Result) ([]byte, error) {
	if template.Exists() && codexJSONValueEqualsRaw(value, template) {
		return append(dst, template.Raw...), nil
	}
	switch v := value.(type) {
	case map[string]any:
		return appendCodexTemplateObject(dst, v, template, "", nil)
	case []any:
		return appendCodexTemplateArray(dst, v, template)
	default:
		encoded, err := marshalOpenAIUpstreamJSON(v)
		if err != nil {
			return nil, err
		}
		return append(dst, encoded...), nil
	}
}

// appendCodexTemplateObject 按 template 的键序写出 obj：leading 非空时先写这个键，slots 指定的键排在对应的 template
// 键之前，其余 template 里没有的键排在最后。
func appendCodexTemplateObject(dst []byte, obj map[string]any, template gjson.Result, leading string, slots map[string]string) ([]byte, error) {
	written := make(map[string]bool, len(obj))
	var err error
	writeMember := func(key string, rawKey string, member gjson.Result) bool {
		value, ok := obj[key]
		if !ok || written[key] {
			return true
		}
		written[key] = true
		if len(written) > 1 {
			dst = append(dst, ',')
		}
		if rawKey == "" {
			var encodedKey []byte
			if encodedKey, err = marshalOpenAIUpstreamJSON(key); err != nil {
				return false
			}
			rawKey = string(encodedKey)
		}
		dst = append(dst, rawKey...)
		dst = append(dst, ':')
		dst, err = appendCodexTemplateValue(dst, value, member)
		return err == nil
	}
	dst = append(dst, '{')
	if leading != "" {
		writeMember(leading, "", template.Get(escapeCodexMetadataPathKey(leading)))
	}
	if err == nil && template.IsObject() {
		template.ForEach(func(key, member gjson.Result) bool {
			name := key.String()
			if slot, ok := slots[name]; ok && !template.Get(escapeCodexMetadataPathKey(slot)).Exists() && !writeMember(slot, "", gjson.Result{}) {
				return false
			}
			return writeMember(name, key.Raw, member)
		})
	}
	if err != nil {
		return nil, err
	}
	extra := make([]string, 0, len(obj)-len(written))
	for key := range obj {
		if !written[key] {
			extra = append(extra, key)
		}
	}
	sort.Strings(extra)
	for _, key := range extra {
		if !writeMember(key, "", gjson.Result{}) {
			return nil, err
		}
	}
	return append(dst, '}'), nil
}

// appendCodexTemplateArray 逐项写出 arr。数组可能删掉过若干项（例如重试前剥离失效的 reasoning 项），所以向后找
// 第一个相同的原项沿用；找不到就按当前位置的原项排版后重新编码。
func appendCodexTemplateArray(dst []byte, arr []any, template gjson.Result) ([]byte, error) {
	var items []gjson.Result
	if template.IsArray() {
		items = template.Array()
	}
	next := 0
	dst = append(dst, '[')
	for i, value := range arr {
		if i > 0 {
			dst = append(dst, ',')
		}
		matched := -1
		for j := next; j < len(items); j++ {
			if codexJSONValueEqualsRaw(value, items[j]) {
				matched = j
				break
			}
		}
		if matched >= 0 {
			dst = append(dst, items[matched].Raw...)
			next = matched + 1
			continue
		}
		var member gjson.Result
		if next < len(items) {
			member = items[next]
			next++
		}
		var err error
		if dst, err = appendCodexTemplateValue(dst, value, member); err != nil {
			return nil, err
		}
	}
	return append(dst, ']'), nil
}

// codexJSONValueEqualsRaw 判断解码后的 value（decodeOpenAIJSONUseNumber 的结果，或代码写入的基本类型）与原文 raw
// 是否表示同一个值。数字按原文比较；无法比较的类型一律视为不同，交给重新编码。
func codexJSONValueEqualsRaw(value any, raw gjson.Result) bool {
	switch v := value.(type) {
	case nil:
		return raw.Type == gjson.Null
	case bool:
		return (v && raw.Type == gjson.True) || (!v && raw.Type == gjson.False)
	case string:
		return raw.Type == gjson.String && raw.Str == v
	case json.Number:
		return raw.Type == gjson.Number && raw.Raw == string(v)
	case map[string]any:
		if !raw.IsObject() {
			return false
		}
		count, equal := 0, true
		raw.ForEach(func(key, member gjson.Result) bool {
			count++
			child, ok := v[key.String()]
			equal = ok && codexJSONValueEqualsRaw(child, member)
			return equal
		})
		return equal && count == len(v)
	case []any:
		if !raw.IsArray() {
			return false
		}
		index, equal := 0, true
		raw.ForEach(func(_, member gjson.Result) bool {
			equal = index < len(v) && codexJSONValueEqualsRaw(v[index], member)
			index++
			return equal
		})
		return equal && index == len(v)
	default:
		return false
	}
}
