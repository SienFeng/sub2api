package service

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

// 禁用电脑和浏览器控制（分组开关）：转发前把这类工具从请求里去掉，模型看不到就不会用；其它内容一个字节都不动。
//
// 依据 codex-rs 0.180：
//   - 电脑和浏览器控制都由 node_repl / cua_repl 两个 MCP 服务承载（protocol/src/mcp.rs is_node_repl_backed_server），
//     桌面版的插件只带 cua_repl；旧版插件用 computer-use。请求里的命名空间是 mcp__<服务名>，不允许的字符换成下划线。
//     OpenAI 的 Browser 连接器也属于这一类，挂在 codex_apps 下，命名空间是 mcp__codex_apps__browser。
//   - 工具写在顶层 tools、input 的 additional_tools 或 tool_search_output 里；延迟加载的工具只在 developer 消息的
//     <tools> 段占一行；旧的代码模式把内嵌工具写进 exec 的说明，每个工具一个小节。
//
// 历史里已有的调用和结果留着不动。拦不住的情况：模型用命令行脚本操作电脑、第三方同类工具，以及延迟加载的工具：
// 它们仍在客户端自己生成的 ALL_TOOLS 里，网关改不到，模型在 exec 里按名字筛选就能找到并调用。

var codexComputerUseServers = []string{"cua_repl", "node_repl", "computer-use", "computer_use"}

// codexComputerUseToolTypes 是 Responses API 自带的电脑控制工具。
var codexComputerUseToolTypes = []string{"computer", "computer_use", "computer_use_preview"}

const codexComputerUseNamePattern = `mcp__(?:cua_repl|node_repl|computer[-_]use|codex_apps__browser)`

var (
	codexDeferredComputerUseLine = regexp.MustCompile(`(?m)^- ` + codexComputerUseNamePattern + `(?:__)?(?::[^\n]*)?\n`)
	codexExecSectionHeading      = regexp.MustCompile("(?m)^(?:### `|## mcp__)")
	codexExecComputerUseSection  = regexp.MustCompile("^(?:### `" + codexComputerUseNamePattern + "__|## " + codexComputerUseNamePattern + `(?:__)?\n)`)
)

// isCodexComputerUseName 报告命名空间或平铺的工具名（mcp__服务__工具）是否属于电脑和浏览器控制。
func isCodexComputerUseName(name string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(name)), "mcp__")
	if !ok {
		return false
	}
	server, tool, _ := strings.Cut(rest, "__")
	if server == "codex_apps" {
		connector, _, _ := strings.Cut(tool, "__")
		return connector == "browser"
	}
	return slices.Contains(codexComputerUseServers, server)
}

func isCodexComputerUseTool(tool gjson.Result) bool {
	return slices.Contains(codexComputerUseToolTypes, tool.Get("type").Str) ||
		isCodexComputerUseName(tool.Get("name").Str) || isCodexComputerUseName(tool.Get("namespace").Str) ||
		isCodexComputerUseName(tool.Get("function.name").Str)
}

// StripCodexComputerUseTools 去掉请求里的电脑和浏览器控制工具；没有时返回原切片和 false。
func StripCodexComputerUseTools(body []byte) ([]byte, bool) {
	if !bytes.Contains(body, []byte("mcp__")) && !bytes.Contains(body, []byte(`"computer`)) {
		return body, false
	}
	root := gjson.ParseBytes(body)
	var edits []codexRawEdit
	replace := func(value gjson.Result, text string) {
		if codexRawValueAt(body, value) {
			edits = append(edits, codexRawEdit{at: value.Index, size: len(value.Raw), text: text})
		}
	}
	// 清单去空时先试 dropIfEmpty（整条去掉），不行再留下空清单。
	stripTools := func(tools gjson.Result, dropIfEmpty func() bool) {
		if !tools.IsArray() {
			return
		}
		kept, removed := []string{}, false
		tools.ForEach(func(_, tool gjson.Result) bool {
			if isCodexComputerUseTool(tool) {
				removed = true
			} else {
				kept = append(kept, stripCodexExecComputerUse(tool))
				removed = removed || kept[len(kept)-1] != tool.Raw
			}
			return true
		})
		if removed && (len(kept) > 0 || dropIfEmpty == nil || !dropIfEmpty()) {
			replace(tools, "["+strings.Join(kept, ",")+"]")
		}
	}

	stripTools(root.Get("tools"), nil)
	input := root.Get("input")
	if input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			switch item.Get("type").Str {
			case "additional_tools":
				// 官方客户端正常对话里不发空的工具条目，去空后连同后面的逗号整条去掉。后面没有别的条目时留着空清单。
				stripTools(item.Get("tools"), func() bool {
					end := item.Index + len(item.Raw)
					rest := bytes.TrimLeft(body[end:], " \t\r\n")
					if !codexRawValueAt(body, item) || len(rest) == 0 || rest[0] != ',' {
						return false
					}
					edits = append(edits, codexRawEdit{at: item.Index, size: len(body) - len(rest) + 1 - item.Index})
					return true
				})
			case "tool_search_output":
				stripTools(item.Get("tools"), nil)
			case "", "message":
				if item.Get("role").Str != "developer" {
					return true
				}
				item.Get("content").ForEach(func(_, part gjson.Result) bool {
					if text := part.Get("text"); strings.HasPrefix(text.Str, "<tools>") {
						if next := codexDeferredComputerUseLine.ReplaceAllString(text.Str, ""); next != text.Str {
							replace(text, string(appendCodexJSONString(nil, next)))
						}
					}
					return true
				})
			}
			return true
		})
	}
	if choice := root.Get("tool_choice"); choice.IsObject() && isCodexComputerUseTool(choice) {
		replace(choice, `"auto"`)
	}
	return applyCodexRawEdits(body, edits)
}

// stripCodexExecComputerUse 去掉代码模式 exec 说明里的相关小节（exec 可能在 functions 命名空间里），返回工具的原文。
func stripCodexExecComputerUse(tool gjson.Result) string {
	raw := tool.Raw
	if !strings.Contains(raw, "mcp__") {
		return raw
	}
	var edits []codexRawEdit
	visit := func(exec gjson.Result) {
		desc := exec.Get("description")
		if exec.Get("name").Str != "exec" || desc.Type != gjson.String {
			return
		}
		if next := cutCodexExecComputerUseSections(desc.Str); next != desc.Str {
			edits = append(edits, codexRawEdit{at: desc.Index - tool.Index, size: len(desc.Raw), text: string(appendCodexJSONString(nil, next))})
		}
	}
	visit(tool)
	for _, inner := range tool.Get("tools").Array() {
		visit(inner)
	}
	out, _ := applyCodexRawEdits([]byte(raw), edits)
	return string(out)
}

func cutCodexExecComputerUseSections(desc string) string {
	starts := codexExecSectionHeading.FindAllStringIndex(desc, -1)
	if len(starts) == 0 {
		return desc
	}
	var out strings.Builder
	_, _ = out.WriteString(desc[:starts[0][0]])
	for i, start := range starts {
		end := len(desc)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		if section := desc[start[0]:end]; !codexExecComputerUseSection.MatchString(section) {
			_, _ = out.WriteString(section)
		}
	}
	return strings.TrimRight(out.String(), "\n")
}

// applyCodexRawEdits 按位置替换 body 里的若干片段，其余字节原样保留；没有改动时返回原切片和 false。
func applyCodexRawEdits(body []byte, edits []codexRawEdit) ([]byte, bool) {
	if len(edits) == 0 {
		return body, false
	}
	slices.SortFunc(edits, func(a, b codexRawEdit) int { return cmp.Compare(a.at, b.at) })
	out := make([]byte, 0, len(body))
	done := 0
	for _, edit := range edits {
		out = append(append(out, body[done:edit.at]...), edit.text...)
		done = edit.at + edit.size
	}
	return append(out, body[done:]...), true
}
