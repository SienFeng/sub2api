package service

import (
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// maxPromptTextBytes 是单条提示词文本的保存上限，超出部分截断并标记 Truncated。
const maxPromptTextBytes = 1 << 20

// maxPromptInstructionBytes 限制系统指令占用的额度，避免挤掉真正的对话内容。
const maxPromptInstructionBytes = 256 << 10

// PromptText 是从请求体提取的可读文本。与内容审计的输入提取不同，它保留换行与
// <system-reminder>，不做归一化，也不受审计的 12000 字上限约束。
type PromptText struct {
	Text      string
	Truncated bool
}

// ExtractLatestUserPromptText 提取请求中最新一轮的用户输入：从末尾回溯到最近一条带
// 文本的用户消息，并合并与它相邻的用户消息。工具往返请求会回溯到同一条用户输入，
// 由存储层按内容去重。
func ExtractLatestUserPromptText(body []byte) PromptText {
	conversations := promptConversations(body)
	if len(conversations) == 0 {
		return truncatePromptHead(standalonePromptText(body), maxPromptTextBytes)
	}
	var texts []string
	for _, items := range conversations {
		if text := latestUserText(items); text != "" {
			texts = append(texts, text)
		}
	}
	return truncatePromptHead(strings.Join(texts, "\n\n"), maxPromptTextBytes)
}

func latestUserText(items []gjson.Result) string {
	var blocks []string
	for i := len(items) - 1; i >= 0; i-- {
		role := promptItemRole(items[i])
		if role == "user" {
			if text := promptItemText(items[i], false); text != "" {
				blocks = append(blocks, text)
				continue
			}
		}
		if len(blocks) > 0 && role != "system" && role != "developer" {
			break
		}
	}
	reverseStrings(blocks)
	return strings.Join(blocks, "\n\n")
}

// ExtractFullPromptText 提取请求携带的完整对话（系统指令、历史消息、工具调用与结果），
// 每段以 [角色] 开头。超过上限时优先保留靠后的内容，因为它离触发点最近。
func ExtractFullPromptText(body []byte) PromptText {
	if len(body) == 0 {
		return PromptText{}
	}
	var items []gjson.Result
	for _, conversation := range promptConversations(body) {
		items = append(items, conversation...)
	}
	if len(items) == 0 {
		return truncatePromptHead(standalonePromptText(body), maxPromptTextBytes)
	}
	head := truncatePromptHead(promptInstructionText(body), maxPromptInstructionBytes)
	truncated := head.Truncated
	budget := maxPromptTextBytes - len(head.Text)
	var blocks []string
	for i := len(items) - 1; i >= 0; i-- {
		text := promptItemText(items[i], true)
		if text == "" {
			continue
		}
		block := "[" + promptItemRole(items[i]) + "]\n" + text
		if len(block) > budget {
			truncated = true
			if tail := truncatePromptTail(block, budget); tail != "" {
				blocks = append(blocks, tail)
			}
			break
		}
		budget -= len(block) + 2
		blocks = append(blocks, block)
	}
	if head.Text != "" {
		blocks = append(blocks, head.Text)
	}
	reverseStrings(blocks)
	return PromptText{Text: strings.Join(blocks, "\n\n"), Truncated: truncated}
}

// promptConversations 返回请求中每个对话字段的条目。同时出现多个字段时全部保留，
// 否则可以用一个无害字段掩盖真正发往上游的内容。OpenAI WebSocket 帧可能把 input 放在
// response 下。
func promptConversations(body []byte) [][]gjson.Result {
	var conversations [][]gjson.Result
	for _, path := range []string{"messages", "input", "response.input", "contents"} {
		value := gjson.GetBytes(body, path)
		switch {
		case value.IsArray():
			if items := value.Array(); len(items) > 0 {
				conversations = append(conversations, items)
			}
		case value.IsObject(), value.Type == gjson.String:
			conversations = append(conversations, []gjson.Result{value})
		}
	}
	return conversations
}

func promptItemRole(item gjson.Result) string {
	if role := strings.ToLower(strings.TrimSpace(item.Get("role").String())); role != "" {
		return role
	}
	switch typ := item.Get("type").String(); typ {
	case "", "message", "text", "input_text", "input_image", "input_file":
		return "user"
	default:
		return typ
	}
}

func promptInstructionText(body []byte) string {
	var blocks []string
	for _, path := range []string{"system", "instructions", "response.instructions", "systemInstruction", "system_instruction"} {
		if text := promptItemText(gjson.GetBytes(body, path), true); text != "" {
			blocks = append(blocks, "[system]\n"+text)
		}
	}
	return strings.Join(blocks, "\n\n")
}

func promptItemText(item gjson.Result, includeTools bool) string {
	var parts []string
	appendPromptParts(item, includeTools, &parts)
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// appendPromptParts 展开各协议的内容块。图片与文件只留占位，不保存二进制内容。
func appendPromptParts(value gjson.Result, includeTools bool, parts *[]string) {
	add := func(text string) {
		if strings.TrimSpace(text) != "" {
			*parts = append(*parts, text)
		}
	}
	switch {
	case value.Type == gjson.String:
		add(value.String())
		return
	case value.IsArray():
		value.ForEach(func(_, child gjson.Result) bool {
			appendPromptParts(child, includeTools, parts)
			return true
		})
		return
	case !value.IsObject():
		return
	}

	switch typ := strings.ToLower(value.Get("type").String()); {
	case strings.Contains(typ, "image"):
		add("[image]")
		return
	case typ == "input_file" || typ == "document" || typ == "file":
		add(strings.TrimSpace("[file] " + value.Get("filename").String() + value.Get("title").String()))
		return
	}
	if value.Get("inlineData").Exists() || value.Get("inline_data").Exists() ||
		value.Get("fileData").Exists() || value.Get("file_data").Exists() {
		add("[file]")
	}

	isTool := false
	for _, key := range []string{"input", "arguments", "output", "tool_calls", "functionCall", "functionResponse", "action"} {
		field := value.Get(key)
		if !field.Exists() {
			continue
		}
		isTool = true
		if includeTools {
			if name := value.Get("name").String(); name != "" {
				add(name)
			}
			switch {
			case field.Type == gjson.String, key == "output" && field.IsArray():
				appendPromptParts(field, true, parts)
			default:
				add(field.Raw)
			}
		}
	}
	if (isTool || value.Get("type").String() == "tool_result") && !includeTools {
		return
	}
	for _, key := range []string{"text", "thinking", "content", "parts", "summary"} {
		if field := value.Get(key); field.Exists() {
			appendPromptParts(field, includeTools, parts)
		}
	}
}

// standalonePromptText 处理没有对话结构的请求（生图、视频、搜索等）：优先取 prompt，
// 否则保留全部客户端可控字符串，避免新协议静默漏记。
func standalonePromptText(body []byte) string {
	if prompt := gjson.GetBytes(body, "prompt"); prompt.Type == gjson.String && strings.TrimSpace(prompt.String()) != "" {
		return strings.TrimSpace(prompt.String())
	}
	var parts []string
	size := 0
	var walk func(key string, value gjson.Result) bool
	walk = func(key string, value gjson.Result) bool {
		switch {
		case value.IsObject() || value.IsArray():
			value.ForEach(func(childKey, child gjson.Result) bool { return walk(childKey.String(), child) })
		case value.Type == gjson.String && key != "model" && key != "type" && key != "data" && key != "b64_json":
			text := strings.TrimSpace(value.String())
			if text != "" && !strings.HasPrefix(text, "data:") {
				parts = append(parts, text)
				size += len(text)
			}
		}
		return size <= maxPromptTextBytes
	}
	walk("", gjson.ParseBytes(body))
	return strings.Join(parts, "\n")
}

func truncatePromptHead(text string, limit int) PromptText {
	if len(text) <= limit {
		return PromptText{Text: text}
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return PromptText{Text: text[:cut], Truncated: true}
}

func truncatePromptTail(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	cut := len(text) - limit
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	return text[cut:]
}

func reverseStrings(values []string) {
	for i, j := 0, len(values)-1; i < j; i, j = i+1, j-1 {
		values[i], values[j] = values[j], values[i]
	}
}
