package service

import (
	"slices"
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

// LatestUserPrompt 是请求中最新一轮的用户输入。Text 是用户说的话，Context 是客户端自动附带的内容。
type LatestUserPrompt struct {
	Text    PromptText
	Context PromptText
	// TurnID 是这条消息自带的回合编号（Codex）；同一条消息被后续请求重放时不变。
	TurnID string
}

// ExtractLatestUserPrompt 提取请求中最新一轮的用户输入：从末尾回溯到最近一条带文本的用户消息，
// 并合并与它相邻、属于同一轮的用户消息。工具往返请求会回溯到同一条用户输入，由存储层去重。
func ExtractLatestUserPrompt(body []byte) LatestUserPrompt {
	conversations := promptConversations(body)
	if len(conversations) == 0 {
		if hasEmptyConversation(body) {
			// 例如 Codex 预热连接的 input 是空数组：用户没有说话，其余字符串是系统指令和工具说明。
			return LatestUserPrompt{Text: truncatePromptHead(promptFieldText(body), maxPromptTextBytes)}
		}
		return LatestUserPrompt{Text: truncatePromptHead(standalonePromptText(body), maxPromptTextBytes)}
	}
	var texts, contexts []string
	var turnID string
	for _, items := range conversations {
		text, context, turn := latestUserPrompt(items)
		if text != "" {
			texts = append(texts, text)
		}
		if context != "" {
			contexts = append(contexts, context)
		}
		if turnID == "" {
			turnID = turn
		}
	}
	return LatestUserPrompt{
		Text:    truncatePromptHead(strings.Join(texts, "\n\n"), maxPromptTextBytes),
		Context: truncatePromptHead(strings.Join(contexts, "\n\n"), maxPromptTextBytes),
		TurnID:  turnID,
	}
}

func latestUserPrompt(items []gjson.Result) (text, context, turnID string) {
	var texts, contexts []string
	found, compacted := false, false
	for i := len(items) - 1; i >= 0; i-- {
		role := promptItemRole(items[i])
		if isCodexCompactionItem(items[i]) || (role == "user" && isPromptCompactionSummary(items[i])) {
			// 摘要之前是压缩时保留的旧消息，不能和摘要之后的新输入并成一条。
			if found {
				break
			}
			compacted = true
			continue
		}
		if role == "user" {
			messageText, messageContext := splitUserMessage(items[i])
			if messageText != "" || messageContext != "" {
				messageTurn := strings.TrimSpace(items[i].Get(codexMessageMetadataField + ".turn_id").String())
				if found && turnID != "" && messageTurn != "" && messageTurn != turnID {
					break
				}
				if turnID == "" {
					turnID = messageTurn
				}
				found = true
				if messageText != "" {
					texts = append(texts, messageText)
				}
				if messageContext != "" {
					contexts = append(contexts, messageContext)
				}
				if compacted && messageTurn == "" {
					// 没有回合编号就分不清保留下来的旧消息各属哪一轮，只认最后一条。
					break
				}
				continue
			}
		}
		if found && role != "system" && role != "developer" {
			break
		}
	}
	reverseStrings(texts)
	reverseStrings(contexts)
	return strings.Join(texts, "\n\n"), strings.Join(contexts, "\n\n"), turnID
}

func isPromptCompactionSummary(item gjson.Result) bool {
	return strings.HasPrefix(promptItemText(item, false), codexCompactionSummaryPrefix)
}

// splitUserMessage 逐个内容块区分用户说的话与客户端附带的内容。
func splitUserMessage(item gjson.Result) (text, context string) {
	var texts, contexts []string
	add := func(value, kind string) {
		switch {
		case value == "":
		case isClientContextPart(value, kind):
			contexts = append(contexts, value)
		default:
			texts = append(texts, value)
		}
	}
	itemType := item.Get("type").String()
	parts := item.Get("content")
	if !parts.IsArray() {
		parts = item.Get("parts")
	}
	if !item.IsObject() || (itemType != "" && itemType != "message") || !parts.IsArray() {
		add(promptItemText(item, false), "")
	} else {
		blocks := parts.Array()
		kinds := item.Get(codexMessageMetadataField + ".content_item_kinds").Array()
		for i, block := range blocks {
			kind := ""
			if len(kinds) == len(blocks) {
				kind = kinds[i].String()
			}
			add(promptItemText(block, false), kind)
		}
	}
	return strings.Join(texts, "\n"), strings.Join(contexts, "\n")
}

// isClientContextPart 判断内容块是不是客户端自动附带的。Codex 标为 user. 开头的是用户的内容；其余 kind 会随版本增加，
// 不能据此藏掉，和没有标注时一样只认固定标签。认不出的一律算用户的话。
func isClientContextPart(text, kind string) bool {
	if kind == "user.heartbeat" {
		return true
	}
	if strings.HasPrefix(kind, "user.") {
		return false
	}
	if classifyCodexUserText(text) == codexMessageUserGoal {
		return false
	}
	if strings.HasPrefix(text, "# AGENTS.md instructions") && strings.HasSuffix(text, "</INSTRUCTIONS>") {
		return true
	}
	return isWrappedClientContext(text)
}

// isWrappedClientContext 要求整块都由已知标签包住；标签之外还有文字，说明用户的话也在里面。
func isWrappedClientContext(text string) bool {
	rest := strings.TrimSpace(text)
	if rest == "" {
		return false
	}
	for rest != "" {
		if !strings.HasPrefix(rest, "<") {
			return false
		}
		end := strings.IndexAny(rest, " >\n\t")
		if end < 0 {
			return false
		}
		name := rest[1:end]
		if !isClientContextTag(name) {
			return false
		}
		closing := "</" + name + ">"
		at := strings.Index(rest, closing)
		if at < 0 {
			return false
		}
		rest = strings.TrimSpace(rest[at+len(closing):])
	}
	return true
}

func isClientContextTag(name string) bool {
	switch name {
	case "system-reminder", "codex_internal_context", "goal_context", "heartbeat":
		return true
	}
	return strings.HasPrefix(name, "external_") || slices.Contains(codexInternalUserMessagePrefixes, "<"+name+">")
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

var promptConversationPaths = [...]string{"messages", "input", "response.input", "contents"}

// hasEmptyConversation 判断请求是不是带了对话字段但里面没有任何条目。
func hasEmptyConversation(body []byte) bool {
	for _, path := range promptConversationPaths {
		if value := gjson.GetBytes(body, path); value.IsArray() && len(value.Array()) == 0 {
			return true
		}
	}
	return false
}

// promptConversations 返回请求中每个对话字段的条目。同时出现多个字段时全部保留，
// 否则可以用一个无害字段掩盖真正发往上游的内容。OpenAI WebSocket 帧可能把 input 放在
// response 下。
func promptConversations(body []byte) [][]gjson.Result {
	var conversations [][]gjson.Result
	for _, path := range promptConversationPaths {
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

func promptFieldText(body []byte) string {
	if prompt := gjson.GetBytes(body, "prompt"); prompt.Type == gjson.String {
		return strings.TrimSpace(prompt.String())
	}
	return ""
}

// standalonePromptText 处理没有对话结构的请求（生图、视频、搜索等）：优先取 prompt，
// 否则保留全部客户端可控字符串，避免新协议静默漏记。
func standalonePromptText(body []byte) string {
	if prompt := promptFieldText(body); prompt != "" {
		return prompt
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
