package service

import (
	"bytes"
	"encoding/json"
	"net/http"
	"unicode/utf16"

	"github.com/tidwall/gjson"
)

// Turn metadata is also used as an HTTP header, including when carried in WS JSON.
func marshalCodexTurnMetadata(metadata map[string]any) ([]byte, error) {
	raw, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	return escapeCodexTurnMetadata(raw), nil
}

// codexTurnMetadataWorkspacesKey 是 turn metadata 里各电脑仓库信息（本机路径、git 远程地址、最新提交号）的字段。
const codexTurnMetadataWorkspacesKey = "workspaces"

// rewriteCodexTurnMetadataStrings 改写 turn metadata 顶层的字符串字段，字段顺序和其余内容原样保留：
// 官方按固定顺序序列化这段 JSON，经 map 重新编码会变成字母序。raw 不是 JSON 对象时返回 false。
func rewriteCodexTurnMetadataStrings(raw string, rewrite func(name, value string) string) (string, bool) {
	return rewriteCodexTurnMetadataTopLevel(raw, nil, rewrite)
}

// rewriteCodexTurnMetadataTopLevel 与 rewriteCodexTurnMetadataStrings 相同，另外删掉 drop 返回 true 的顶层字段；
// 剩下字段的顺序和写法不变。drop 为 nil 时不删。
func rewriteCodexTurnMetadataTopLevel(raw string, drop func(name string) bool, rewrite func(name, value string) string) (string, bool) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return raw, false
	}
	root := gjson.ParseBytes(compact.Bytes())
	if !root.IsObject() {
		return raw, false
	}
	out := make([]byte, 0, compact.Len())
	out = append(out, '{')
	root.ForEach(func(key, value gjson.Result) bool {
		if drop != nil && drop(key.String()) {
			return true
		}
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(append(out, key.Raw...), ':')
		if value.Type == gjson.String {
			if next := rewrite(key.String(), value.String()); next != value.String() {
				out = gjson.AppendJSONString(out, next)
				return true
			}
		}
		out = append(out, value.Raw...)
		return true
	})
	out = append(out, '}')
	return string(escapeCodexTurnMetadata(out)), true
}

// alignCodexTurnMetadataVersion 让请求头 turn metadata 里的 codex_version 与出站版本一致。官方客户端只在工具请求
// （网页搜索、生图）里写这个字段，值与 version 头相同（codex-rs core/src/turn_metadata.rs）；没有时不补。
func alignCodexTurnMetadataVersion(h http.Header, version string) {
	raw := h.Get(codexTurnMetadataHeader)
	if !gjson.Get(raw, "codex_version").Exists() {
		return
	}
	if aligned, ok := rewriteCodexTurnMetadataStrings(raw, func(name, value string) string {
		if name == "codex_version" {
			return version
		}
		return value
	}); ok {
		h.Set(codexTurnMetadataHeader, aligned)
	}
}

func escapeCodexTurnMetadata(raw []byte) []byte {
	for i, b := range raw {
		if b < 0x7f {
			continue
		}
		out := make([]byte, 0, len(raw)+16)
		out = append(out, raw[:i]...)
		appendEscape := func(r rune) {
			const hex = "0123456789abcdef"
			out = append(out, '\\', 'u', hex[r>>12&15], hex[r>>8&15], hex[r>>4&15], hex[r&15])
		}
		for _, r := range string(raw[i:]) {
			switch {
			case r < 0x7f:
				out = append(out, byte(r))
			case r <= 0xffff:
				appendEscape(r)
			default:
				high, low := utf16.EncodeRune(r)
				appendEscape(high)
				appendEscape(low)
			}
		}
		return out
	}
	return raw
}
