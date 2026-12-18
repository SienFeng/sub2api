package service

import (
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 「仅设备」档里电脑用 HTTP、sub2api 用 WebSocket 连上游时，同一条连接上的后续请求按官方 WebSocket 客户端的
// 规则改发续写帧（codex-rs core/src/client.rs prepare_websocket_request / get_incremental_items）：上一回复完整
// 走完、请求属性没变、input 是上一请求加上一回复的输出项再追加新项时，只发 previous_response_id 和新增项。
// 有任何一处对不上就发完整帧——完整帧本身也是官方会发的帧（重连后、历史被改写后），续写判断错了却会让上游
// 拿错上下文。
const (
	// codexDirectWSIncrementalSentKey：本次尝试发出的是续写帧；失败时由 Forward 改发完整帧重试一次。
	codexDirectWSIncrementalSentKey = "codex_direct_ws_incremental_sent"
	// codexDirectWSFullFrameKey：续写帧被拒后，这个请求余下的尝试一律发完整帧。
	codexDirectWSFullFrameKey = "codex_direct_ws_full_frame"
)

// codexDirectWSRequestProperties 是官方判断能否续写时比较的请求属性（responses_request_properties_mismatch）；
// client_metadata、stream_options 等不参与比较。
var codexDirectWSRequestProperties = []string{
	"model", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream", "include",
	"service_tier", "prompt_cache_key", "prompt_cache_options", "text",
}

// codexDirectWSContinuation 是一条连接上最近一次完整走完的请求（完整帧视角）与回复，对应官方
// WebsocketSession.last_request 和 LastResponse。
type codexDirectWSContinuation struct {
	scope      string            // 执行作用域（会话加线程）：只给同一线程的下一个请求续写
	properties map[string]string // 参与比较的请求属性原文
	input      []string          // 完整的 input 各项原文
	output     []string          // 上一回复的输出项原文（response.output_item.done），只在回复完整走完后填上
	responseID string
}

// newCodexDirectWSContinuationRequest 从即将发出的完整帧取出续写判断要用的部分；input 不是数组时不续写。
func newCodexDirectWSContinuationRequest(fullFrame []byte, scope string) *codexDirectWSContinuation {
	root := gjson.ParseBytes(fullFrame)
	input := root.Get("input")
	if scope == "" || !input.IsArray() {
		return nil
	}
	request := &codexDirectWSContinuation{scope: scope, properties: make(map[string]string, len(codexDirectWSRequestProperties))}
	for _, name := range codexDirectWSRequestProperties {
		if value := root.Get(name); value.Exists() {
			request.properties[name] = value.Raw
		}
	}
	for _, item := range input.Array() {
		request.input = append(request.input, item.Raw)
	}
	return request
}

// incrementalStart 判断 current 能否接着这条连接上的上一回复续写；能就返回新增项在 input 里的起点。
func (last *codexDirectWSContinuation) incrementalStart(current *codexDirectWSContinuation) (int, bool) {
	if last == nil || current == nil || last.responseID == "" || last.scope != current.scope ||
		len(last.properties) != len(current.properties) {
		return 0, false
	}
	for name, raw := range last.properties {
		if value, ok := current.properties[name]; !ok || value != raw {
			return 0, false
		}
	}
	start := len(last.input) + len(last.output)
	if len(current.input) < start {
		return 0, false
	}
	for i, previous := range last.input {
		if !codexInputItemsEqualIgnoringMessageMetadata(previous, current.input[i]) {
			return 0, false
		}
	}
	for j, produced := range last.output {
		if !codexReplayedOutputItemMatches(produced, current.input[len(last.input)+j]) {
			return 0, false
		}
	}
	return start, true
}

// codexInputItemsEqualIgnoringMessageMetadata 对应官方 response_items_equal_ignoring_internal_metadata：不看消息元数据，
// 但其中已执行工具调用的结果元数据必须相同（晚到的结果会更新已发出的输出，续写帧带不上这种更新）。
func codexInputItemsEqualIgnoringMessageMetadata(previous, current string) bool {
	if previous == current {
		return true
	}
	executedToolCalls := codexMessageMetadataField + ".executed_tool_calls"
	if !codexRawJSONEqual(gjson.Get(previous, executedToolCalls), gjson.Get(current, executedToolCalls)) {
		return false
	}
	return codexRawJSONEqual(gjson.Parse(withoutCodexMessageMetadata(previous)), gjson.Parse(withoutCodexMessageMetadata(current)))
}

func withoutCodexMessageMetadata(item string) string {
	if !gjson.Get(item, codexMessageMetadataField).Exists() {
		return item
	}
	if stripped, err := sjson.Delete(item, codexMessageMetadataField); err == nil {
		return stripped
	}
	return item
}

// codexReplayedOutputItemMatches 判断电脑回放的这一项是不是上游给出的那一项。两边编码不同（电脑按官方 ResponseItem
// 重新编码，会加消息元数据、reasoning 的 "content":null，丢掉 logprobs 等），所以按各类型的身份字段认定；
// 认不出的类型一律视为对不上。
func codexReplayedOutputItemMatches(produced, replayed string) bool {
	p, r := gjson.Parse(produced), gjson.Parse(replayed)
	itemType := p.Get("type").String()
	if itemType == "" || itemType != r.Get("type").String() {
		return false
	}
	same := func(path string) bool { return p.Get(path).Raw == r.Get(path).Raw }
	sameID := func(path string) bool {
		id := p.Get(path)
		return id.Type == gjson.String && id.Str != "" && id.Str == r.Get(path).Str
	}
	switch itemType {
	case "reasoning":
		return sameID("id") && same("encrypted_content")
	case "function_call":
		return sameID("call_id") && same("name") && same("namespace") && same("arguments")
	case "custom_tool_call":
		return sameID("call_id") && same("name") && same("input")
	case "message":
		if !same("role") || (p.Get("id").Exists() && r.Get("id").Exists() && !same("id")) {
			return false
		}
		producedParts, replayedParts := p.Get("content").Array(), r.Get("content").Array()
		if len(producedParts) != len(replayedParts) {
			return false
		}
		for i := range producedParts {
			for _, field := range []string{"type", "text", "refusal"} {
				if producedParts[i].Get(field).Raw != replayedParts[i].Get(field).Raw {
					return false
				}
			}
		}
		return true
	default:
		return sameID("id")
	}
}

// codexRawJSONEqual 判断两段 JSON 原文是否表示同一个值：对象不计键序，数字按原文比较。
func codexRawJSONEqual(a, b gjson.Result) bool {
	if a.Type != b.Type {
		return false
	}
	switch {
	case a.IsObject():
		if !b.IsObject() {
			return false
		}
		count, equal := 0, true
		a.ForEach(func(key, value gjson.Result) bool {
			count++
			equal = codexRawJSONEqual(value, b.Get(escapeCodexMetadataPathKey(key.String())))
			return equal
		})
		if !equal {
			return false
		}
		other := 0
		b.ForEach(func(_, _ gjson.Result) bool {
			other++
			return true
		})
		return count == other
	case a.IsArray():
		if !b.IsArray() {
			return false
		}
		left, right := a.Array(), b.Array()
		if len(left) != len(right) {
			return false
		}
		for i := range left {
			if !codexRawJSONEqual(left[i], right[i]) {
				return false
			}
		}
		return true
	case a.Type == gjson.String:
		return a.Str == b.Str
	default:
		return a.Raw == b.Raw
	}
}

// codexDirectWSWantsFullFrame 报告这个请求是否已因续写帧被拒而改发完整帧。
func codexDirectWSWantsFullFrame(c *gin.Context) bool {
	if c == nil {
		return false
	}
	full, _ := c.Get(codexDirectWSFullFrameKey)
	value, _ := full.(bool)
	return value
}

// setCodexDirectWSIncrementalSent 记下本次尝试发出的是不是续写帧。
func setCodexDirectWSIncrementalSent(c *gin.Context, sent bool) {
	if c != nil {
		c.Set(codexDirectWSIncrementalSentKey, sent)
	}
}

// retryCodexDirectWSWithFullFrame 在续写帧被拒时让这个请求改发完整帧，只允许一次。
func retryCodexDirectWSWithFullFrame(c *gin.Context) bool {
	if c == nil || codexDirectWSWantsFullFrame(c) {
		return false
	}
	sent, _ := c.Get(codexDirectWSIncrementalSentKey)
	if value, _ := sent.(bool); !value {
		return false
	}
	c.Set(codexDirectWSFullFrameKey, true)
	return true
}
