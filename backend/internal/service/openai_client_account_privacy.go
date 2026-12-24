package service

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 上游响应里带有共享账号自身的信息：用户标识、安全标识、套餐、用量、报错里的邮箱和组织编号。
// 本文件的函数只处理即将写给客户端的副本。计费、限额入库、换号判定、运维记录和跨轮重放
// 都读取原始数据，不能改用这里的结果。
//
// Grok、国产平台等账号共用同一批写出函数，它们的响应保持原样：选号时（含换号）handler 会把
// 当前账号的平台写入请求 context。拿不到平台时按 OpenAI 处理，宁可多清理也不泄露。

const codexRateLimitsEventType = "codex.rate_limits"

// openAIAccountInfoResponseFields 是 Response 对象里属于上游账号的字段。
// access_programs 是账号获准使用的安全项目等级，Codex 只在请求里用它，不读响应。
// reasoning.effort 是网关实际发出的档位，按产品要求同样不下发。
var openAIAccountInfoResponseFields = []string{"user", "safety_identifier", "access_programs", "reasoning.effort"}

func isNonOpenAIAccountResponse(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	platform, _ := c.Request.Context().Value(ctxkey.Platform).(string)
	return platform != "" && platform != PlatformOpenAI && platform != PlatformComposite
}

// stripOpenAIAccountInfoFromClientEvent 清理一条即将写给客户端的 Responses 事件。
// eventType 可为空，此时读取事件自身的 type。返回 false 表示整条事件都不应下发。
// 没有账号信息的事件原样返回，不重新编码。
func stripOpenAIAccountInfoFromClientEvent(c *gin.Context, payload []byte, eventType string) ([]byte, bool) {
	if !openAIPayloadMayCarryAccountInfo(payload) || isNonOpenAIAccountResponse(c) {
		return payload, true
	}
	if payloadType := gjson.GetBytes(payload, "type").String(); payloadType != "" {
		eventType = payloadType
	}
	eventType = strings.TrimSpace(eventType)
	if eventType == codexRateLimitsEventType {
		return payload, false
	}
	if gjson.GetBytes(payload, "response").IsObject() {
		payload = stripOpenAIAccountInfoFields(payload, "response.")
	}
	payload = stripOpenAIAccountInfoHeaders(payload, "headers")
	if eventType == "error" || eventType == "response.failed" {
		payload = stripOpenAIAccountInfoFromErrorFields(payload)
	}
	return payload, true
}

// stripOpenAIAccountInfoFromClientBody 清理非流式 JSON 正文：完整的 Response 对象，或错误信封。
func stripOpenAIAccountInfoFromClientBody(c *gin.Context, body []byte) []byte {
	if !openAIPayloadMayCarryAccountInfo(body) || !gjson.ValidBytes(body) || isNonOpenAIAccountResponse(c) {
		return body
	}
	if strings.HasPrefix(gjson.GetBytes(body, "object").String(), "response") || gjson.GetBytes(body, "output").IsArray() {
		body = stripOpenAIAccountInfoFields(body, "")
	}
	return stripOpenAIAccountInfoFromErrorFields(body)
}

// stripOpenAIAccountInfoFromClientErrorBody 清理非 2xx 正文。ChatGPT 内部接口的错误是
// {"detail":"..."} 而不是标准信封，也可能是纯文本，所以不走按键名的快速判断。
func stripOpenAIAccountInfoFromClientErrorBody(body []byte) []byte {
	if !gjson.ValidBytes(body) {
		return []byte(maskOpenAIAccountIdentifiers(string(body)))
	}
	return stripOpenAIAccountInfoFromErrorFields(body)
}

// stripOpenAIAccountInfoFromImageStreamData 清理图片流里的错误帧。图片帧可达数 MB，
// 没有 error 键的直接放行。
func stripOpenAIAccountInfoFromImageStreamData(data []byte) []byte {
	if !bytes.Contains(data, []byte(`"error"`)) || !gjson.ValidBytes(data) {
		return data
	}
	data, _ = stripOpenAIAccountInfoFromClientEvent(nil, data, "error")
	return data
}

// stripOpenAIAccountInfoFromClientSSEBody 逐条清理一段完整的 SSE 文本，被丢弃的事件连同 event 行一起去掉。
func stripOpenAIAccountInfoFromClientSSEBody(c *gin.Context, body string) string {
	if !openAIPayloadMayCarryAccountInfo([]byte(body)) || isNonOpenAIAccountResponse(c) {
		return body
	}
	out := make([]string, 0, strings.Count(body, "\n")+1)
	eventStart, eventType, drop := 0, "", false
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" {
			if drop {
				out = out[:eventStart]
			} else {
				out = append(out, line)
			}
			eventStart, eventType, drop = len(out), "", false
			continue
		}
		if name, ok := extractOpenAISSEEventLine(line); ok {
			eventType = name
		} else if data, ok := extractOpenAISSEDataLine(line); ok {
			stripped, keep := stripOpenAIAccountInfoFromClientEvent(c, []byte(data), eventType)
			drop = drop || !keep
			if string(stripped) != data {
				line = "data: " + string(stripped)
			}
		}
		out = append(out, line)
	}
	if drop {
		out = out[:eventStart]
	}
	return strings.Join(out, "\n")
}

// openAIPayloadMayCarryAccountInfo 是逐帧热路径上的快速判断，绝大多数 delta 在这里直接放行。
// JSON 字符串内部的引号带转义，所以模型输出里的同名文字不会命中带引号的键。
func openAIPayloadMayCarryAccountInfo(payload []byte) bool {
	for _, key := range []string{`"user"`, `"safety_identifier"`, `"access_programs"`, `"effort"`, `"error"`, `"headers"`, codexRateLimitsEventType} {
		if bytes.Contains(payload, []byte(key)) {
			return true
		}
	}
	return false
}

func stripOpenAIAccountInfoFields(payload []byte, prefix string) []byte {
	for _, field := range openAIAccountInfoResponseFields {
		if gjson.GetBytes(payload, prefix+field).Type == gjson.Null {
			continue
		}
		payload = deleteOpenAIClientField(payload, prefix+field)
	}
	return stripOpenAIAccountInfoHeaders(payload, prefix+"headers")
}

func stripOpenAIAccountInfoFromErrorFields(payload []byte) []byte {
	for _, path := range []string{"error", "response.error"} {
		if !gjson.GetBytes(payload, path).IsObject() {
			continue
		}
		if gjson.GetBytes(payload, path+".plan_type").Exists() {
			payload = deleteOpenAIClientField(payload, path+".plan_type")
		}
		payload = stripOpenAIAccountInfoHeaders(payload, path+".headers")
	}
	for _, path := range []string{"error.message", "response.error.message", "error", "message", "detail", "detail.message"} {
		value := gjson.GetBytes(payload, path)
		if value.Type != gjson.String {
			continue
		}
		masked := maskOpenAIAccountIdentifiers(value.String())
		if masked == value.String() {
			continue
		}
		if next, err := sjson.SetBytes(payload, path, masked); err == nil {
			payload = next
		}
	}
	return payload
}

// stripOpenAIAccountInfoHeaders 清理事件里以 JSON 形式携带的上游响应头。
// 模型名、回合状态、重试时间等客户端要用的头保留。
func stripOpenAIAccountInfoHeaders(payload []byte, path string) []byte {
	headers := gjson.GetBytes(payload, path)
	if !headers.IsObject() {
		return payload
	}
	headers.ForEach(func(name, _ gjson.Result) bool {
		if isOpenAIAccountInfoHeader(name.String()) {
			payload = deleteOpenAIClientField(payload, path+"."+escapeCodexMetadataPathKey(name.String()))
		}
		return true
	})
	return payload
}

func isOpenAIAccountInfoHeader(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, part := range []string{
		"-primary-", "-secondary-", "-credits-", "plan-type", "limit-name", "active-limit", "rate-limit", "ratelimit",
		"organization", "account-id", "openai-project", "cookie",
	} {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}

func deleteOpenAIClientField(payload []byte, path string) []byte {
	next, err := sjson.DeleteBytes(payload, path)
	if err != nil {
		return payload
	}
	return next
}

var (
	openAIClientEmailPattern       = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@(?:[A-Za-z0-9\-]+\.)+[A-Za-z]{2,}`)
	openAIClientAccountIDPattern   = regexp.MustCompile(`\b(org|proj|user|acct|account|workspace)([-_])([A-Za-z0-9]{3,})(?:__[0-9A-Fa-f-]{36})?\b`)
	openAIClientAccountUUIDPattern = regexp.MustCompile(`(?i)((?:\b|_)(?:account|workspace|organization|org|user)(?:[ _-]?id)?[\s:="'(]*)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\b`)
)

// maskOpenAIAccountIdentifiers 把上游报错里的邮箱和账号、组织编号换成 ***。
// 只替换编号本身：Codex 会从同一句话里解析重试时间。只用于上游返回的文案，
// 管理员自定义文案可能写着客服邮箱，不要经过这里。
func maskOpenAIAccountIdentifiers(message string) string {
	if message == "" {
		return message
	}
	message = openAIClientEmailPattern.ReplaceAllLiteralString(message, "***")
	message = openAIClientAccountUUIDPattern.ReplaceAllString(message, "${1}***")
	return openAIClientAccountIDPattern.ReplaceAllStringFunc(message, func(match string) string {
		parts := openAIClientAccountIDPattern.FindStringSubmatch(match)
		// 参数名和工具名（user_location、user_getProfile、org-level）不是编号：下划线形式
		// 必须含数字，连字符形式含数字或大写字母。org- 的历史编号很短，其他前缀要求更长。
		marks := "0123456789"
		if parts[2] == "-" {
			marks += "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
		}
		if !strings.ContainsAny(parts[3], marks) || (parts[1] != "org" && len(parts[3]) < 8) {
			return match
		}
		return parts[1] + parts[2] + "***"
	})
}

// MaskOpenAIAccountIdentifiersForClient 只对 OpenAI 账号返回的文案打码。
func MaskOpenAIAccountIdentifiersForClient(c *gin.Context, message string) string {
	if isNonOpenAIAccountResponse(c) {
		return message
	}
	return maskOpenAIAccountIdentifiers(message)
}

// writeOpenAIWSClientMessage 是 ingress 与 http_bridge 会话向客户端写 Responses 事件的统一出口。
// 被丢弃的事件按已处理返回，调用方的写出状态与改动前一致。
func writeOpenAIWSClientMessage(ctx context.Context, c *gin.Context, conn *coderws.Conn, hooks *OpenAIWSIngressHooks, timeout time.Duration, message []byte) error {
	message, keep := stripOpenAIAccountInfoFromClientEvent(c, message, "")
	if !keep {
		return nil
	}
	writeCtx, cancel := newOpenAIWSDownstreamWriteContext(ctx, hooks, timeout)
	defer cancel()
	message = restoreCodexToolNamesFromContext(c, message)
	message = rewriteCodexResponseMetadataModelsETag(getOpenAIGroupIDFromContext(c), c.GetHeader("User-Agent"), message)
	return conn.Write(writeCtx, coderws.MessageText, message)
}
