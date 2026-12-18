package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexAccountIdentityNamespaceVersion = "v1"

const codexAccountIdentitySourceContextKey = "openai_codex_account_identity_source"

// prepareCodexAccountIdentitySource resolves credential shadows once per selected
// attempt. The handler reuses gin.Context across failover attempts, so every entry
// point overwrites the staged source before projecting outbound identity.
func (s *OpenAIGatewayService) prepareCodexAccountIdentitySource(ctx context.Context, c *gin.Context, account *Account) (*Account, error) {
	source := account
	if account != nil && account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return nil, err
		}
		source = resolved
	}
	if c != nil {
		c.Set(codexAccountIdentitySourceContextKey, source)
	}
	return source, nil
}

func codexAccountIdentitySource(c *gin.Context, fallback *Account) *Account {
	if c != nil {
		if staged, ok := c.Get(codexAccountIdentitySourceContextKey); ok {
			if source, ok := staged.(*Account); ok && source != nil {
				return source
			}
		}
	}
	return fallback
}

// codexClientSessionID returns the client's own session header, before any
// outbound rewrite.
func codexClientSessionID(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return extractClientSessionID(c.Request.Header)
}

// codexAccountIdentityNamespace returns a stable, credential-scoped namespace.
// Multiple local rows that use the same ChatGPT account intentionally share the
// same namespace. Setup tokens use an irreversible bearer fingerprint because
// they have no refresh lifecycle or imported account metadata. Refreshable OAuth
// otherwise falls back only to a persistent fingerprint seed: local row IDs are
// deployment-relative and must never become upstream identity.
func codexAccountIdentityNamespace(account *Account) string {
	if account == nil || !account.IsOpenAIOAuthLike() {
		return ""
	}
	if upstreamAccountID := strings.TrimSpace(account.GetChatGPTAccountID()); upstreamAccountID != "" {
		if upstreamUserID := strings.TrimSpace(account.GetCredential("chatgpt_user_id")); upstreamUserID != "" {
			return "chatgpt:" + upstreamAccountID + ":user:" + upstreamUserID
		}
		return "chatgpt:" + upstreamAccountID
	}
	if seed, ok := codexFingerprintSeed(account.Extra); ok {
		return "seed:" + seed
	}
	if account.Type == AccountTypeSetupToken {
		if token := strings.TrimSpace(account.GetOpenAIAccessToken()); token != "" {
			sum := sha256.Sum256([]byte("openai-setup-token:" + token))
			return fmt.Sprintf("setup-token:%x", sum[:16])
		}
	}
	return ""
}

// isolateOpenAIUpstreamSessionID preserves the existing API-key isolation while
// adding the selected OAuth credential namespace. A scheduler failover therefore
// cannot send the same session/conversation identity through two upstream accounts.
func isolateOpenAIUpstreamSessionID(apiKeyID int64, account *Account, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	namespace := codexAccountIdentityNamespace(account)
	if namespace == "" {
		return isolateOpenAISessionID(apiKeyID, raw)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("u%d:a%s:%s", apiKeyID, namespace, raw)))
	return fmt.Sprintf("%x", sum[:8])
}

func scopeCodexAccountIdentityValue(account *Account, apiKeyID int64, kind, raw string) string {
	raw = strings.TrimSpace(raw)
	namespace := codexAccountIdentityNamespace(account)
	if raw == "" || namespace == "" {
		return raw
	}
	if activeCodexFingerprintMode(account) == codexFingerprintDevice {
		return scopeCodexLinkedIdentityValue(apiKeyID, namespace, raw)
	}
	return deriveStableUUIDv4(fmt.Sprintf(
		"sub2api:codex-account-identity:%s:user:%d:account:%s:kind:%s:value:%s",
		codexAccountIdentityNamespaceVersion,
		apiKeyID,
		namespace,
		kind,
		raw,
	))
}

// codexLinkedIdentityPattern 是官方编号的全部写法：单独的 UUID、「UUID:序号」（window_id）、
// 「来源:UUID」（内部会话的 cache key，codex-rs core/src/client.rs session_derived_cache_key）。
var codexLinkedIdentityPattern = regexp.MustCompile(`^([a-z_]+:)?([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(:[0-9]+)?$`)

// scopeCodexLinkedIdentityValue 是「仅设备」档的账号换算。官方编号互相引用：根线程的 session_id 就是
// thread_id，window_id 以 thread_id 开头。因此这里不区分编号类型，官方写法里只换 UUID、保留前后缀，
// 原本成立的关系换算后仍然成立；UUID 的版本和 UUIDv7 的创建时间也保持不变。其它写法可能夹带客户端自己的
// 信息，整体换算。种子含 API Key 与账号 namespace，换号后得到的是另一组编号。
func scopeCodexLinkedIdentityValue(apiKeyID int64, namespace, raw string) string {
	prefix, value, suffix := "", raw, ""
	if parts := codexLinkedIdentityPattern.FindStringSubmatch(raw); parts != nil {
		prefix, value, suffix = parts[1], parts[2], parts[3]
	}
	scoped := uuid.MustParse(deriveStableUUIDv4(fmt.Sprintf(
		"sub2api:codex-account-identity:%s:user:%d:account:%s:linked:%s",
		codexAccountIdentityNamespaceVersion,
		apiKeyID,
		namespace,
		value,
	)))
	if original, err := uuid.Parse(value); err == nil {
		scoped[6] = original[6]&0xf0 | scoped[6]&0x0f
		scoped[8] = original[8]&0xc0 | scoped[8]&0x3f
		if original.Version() == 7 {
			copy(scoped[:6], original[:6])
		}
	}
	return prefix + scoped.String() + suffix
}

type codexAccountIdentityField struct {
	name string
	kind string
}

var codexAccountIdentityFields = []codexAccountIdentityField{
	{name: "installation_id", kind: "installation"},
	{name: "x-codex-installation-id", kind: "installation"},
	{name: "session_id", kind: "session"},
	{name: "session-id", kind: "session"},
	{name: "thread_id", kind: "thread"},
	{name: "thread-id", kind: "thread"},
	{name: "turn_id", kind: "turn"},
	{name: "turn-id", kind: "turn"},
	{name: "window_id", kind: "window"},
	{name: "x-codex-window-id", kind: "window"},
	{name: "x-client-request-id", kind: "request"},
}

// codexLinkedIdentityFields 另外包含指向其它线程、回合的引用。只有「仅设备」档能保持引用关系，
// 其它档位按类型分别换算，换算引用也对不上，因此维持既有行为。
var codexLinkedIdentityFields = append(append([]codexAccountIdentityField(nil), codexAccountIdentityFields...),
	codexAccountIdentityField{name: "parent_thread_id", kind: "thread"},
	codexAccountIdentityField{name: codexParentThreadIDHeader, kind: "thread"},
	codexAccountIdentityField{name: "forked_from_thread_id", kind: "thread"},
	codexAccountIdentityField{name: "parent_turn_id", kind: "turn"},
	codexAccountIdentityField{name: "root_turn_id", kind: "turn"},
	codexAccountIdentityField{name: "context_window_id", kind: "context-window"},
)

func codexAccountIdentityFieldsFor(account *Account) []codexAccountIdentityField {
	if activeCodexFingerprintMode(account) == codexFingerprintDevice {
		return codexLinkedIdentityFields
	}
	return codexAccountIdentityFields
}

func applyCodexAccountIdentityFields(values map[string]any, account *Account, apiKeyID int64) bool {
	if values == nil || codexAccountIdentityNamespace(account) == "" {
		return false
	}
	changed := false
	for _, field := range codexAccountIdentityFieldsFor(account) {
		raw, ok := values[field.name].(string)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		next := scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, raw)
		if next != raw {
			values[field.name] = next
			changed = true
		}
	}
	return changed
}

// scopeCodexAccountTurnMetadata 换算一段 turn metadata 里的编号；没有改动时返回 false。
func scopeCodexAccountTurnMetadata(raw string, account *Account, apiKeyID int64) (string, bool) {
	if activeCodexFingerprintMode(account) == codexFingerprintDevice {
		next, ok := rewriteCodexTurnMetadataStrings(raw, func(name, value string) string {
			for _, field := range codexLinkedIdentityFields {
				if field.name == name {
					return scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, value)
				}
			}
			return value
		})
		return next, ok && next != raw
	}
	metadata := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil || metadata == nil {
		return raw, false
	}
	if !applyCodexAccountIdentityFields(metadata, account, apiKeyID) {
		return raw, false
	}
	rebuilt, err := marshalCodexTurnMetadata(metadata)
	if err != nil {
		return raw, false
	}
	return string(rebuilt), true
}

func applyCodexAccountIdentityEmbeddedMetadata(values map[string]any, account *Account, apiKeyID int64) bool {
	raw, ok := values[openAIWSTurnMetadataHeader].(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return false
	}
	scoped, changed := scopeCodexAccountTurnMetadata(raw, account, apiKeyID)
	if changed {
		values[openAIWSTurnMetadataHeader] = scoped
	}
	return changed
}

// codexPromptCacheKeyKind scopes a prompt_cache_key that names the client's
// session in the session namespace, so it stays equal to the scoped session.
// Codex derives the key from its session-id header, which matches
// client_metadata.session_id except on an ephemeral fork such as thread/sample:
// the fork names itself in the metadata but keeps its parent's header and key.
func codexPromptCacheKeyKind(promptCacheKey, bodySessionID, clientSessionID string) string {
	for _, sessionID := range []string{bodySessionID, clientSessionID} {
		if strings.TrimSpace(sessionID) != "" && promptCacheKey == sessionID {
			return "session"
		}
	}
	return "prompt-cache"
}

// codexGuardianSessionLinePattern 匹配自动审核提示词里写明被审会话的那一行。官方把它单独作为一段文字
// （codex-rs guardian-context/src/composition.rs），因此只认整段恰好是这一行的内容。
var codexGuardianSessionLinePattern = regexp.MustCompile(`^(Reviewed Codex session id: )([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})(\n?)$`)

func isCodexGuardianClientMetadata(clientMetadata map[string]any) bool {
	subagent, _ := clientMetadata[openAISubagentHeader].(string)
	return subagent == "guardian"
}

// scopeCodexGuardianSessionLine 换算那一行里的会话编号，使其与同一请求的 session_id 一致；其它文字返回 false。
func scopeCodexGuardianSessionLine(text string, account *Account, apiKeyID int64) (string, bool) {
	parts := codexGuardianSessionLinePattern.FindStringSubmatch(text)
	if parts == nil {
		return text, false
	}
	return parts[1] + scopeCodexAccountIdentityValue(account, apiKeyID, "session", parts[2]) + parts[3], true
}

func scopeCodexGuardianInputMap(input []any, account *Account, apiKeyID int64) bool {
	changed := false
	for _, rawItem := range input {
		item, _ := rawItem.(map[string]any)
		content, _ := item["content"].([]any)
		for _, rawPart := range content {
			part, _ := rawPart.(map[string]any)
			text, _ := part["text"].(string)
			if scoped, ok := scopeCodexGuardianSessionLine(text, account, apiKeyID); ok {
				part["text"] = scoped
				changed = true
			}
		}
	}
	return changed
}

// scopeCodexGuardianInputRaw 只重写含有那一行的消息，其余消息逐字拼回，整个正文只拼接一次。
func scopeCodexGuardianInputRaw(input gjson.Result, account *Account, apiKeyID int64) (string, bool, error) {
	if !input.IsArray() {
		return input.Raw, false, nil
	}
	items := input.Array()
	rebuilt := make([]string, 0, len(items))
	changed := false
	for _, item := range items {
		raw := item.Raw
		if content := item.Get("content"); content.IsArray() {
			for i, part := range content.Array() {
				scoped, ok := scopeCodexGuardianSessionLine(part.Get("text").String(), account, apiKeyID)
				if !ok {
					continue
				}
				next, err := sjson.Set(raw, fmt.Sprintf("content.%d.text", i), scoped)
				if err != nil {
					return input.Raw, false, err
				}
				raw, changed = next, true
			}
		}
		rebuilt = append(rebuilt, raw)
	}
	return "[" + strings.Join(rebuilt, ",") + "]", changed, nil
}

func applyCodexAccountIdentityClientMetadataMap(requestBody map[string]any, account *Account, apiKeyID int64, clientSessionID string) bool {
	if requestBody == nil || codexAccountIdentityNamespace(account) == "" {
		return false
	}
	changed := false
	clientMetadata, _ := requestBody["client_metadata"].(map[string]any)
	originalBodySessionID := ""
	if clientMetadata != nil {
		originalBodySessionID, _ = clientMetadata["session_id"].(string)
		if applyCodexAccountIdentityFields(clientMetadata, account, apiKeyID) {
			changed = true
		}
		if applyCodexAccountIdentityEmbeddedMetadata(clientMetadata, account, apiKeyID) {
			changed = true
		}
		if isCodexGuardianClientMetadata(clientMetadata) {
			input, _ := requestBody["input"].([]any)
			if scopeCodexGuardianInputMap(input, account, apiKeyID) {
				changed = true
			}
		}
	}
	if raw, ok := requestBody["prompt_cache_key"].(string); ok && strings.TrimSpace(raw) != "" {
		kind := codexPromptCacheKeyKind(raw, originalBodySessionID, clientSessionID)
		next := scopeCodexAccountIdentityValue(account, apiKeyID, kind, raw)
		if next != raw {
			requestBody["prompt_cache_key"] = next
			changed = true
		}
	}
	return changed
}

// applyCodexAccountIdentityClientMetadataRaw scopes only the small identity
// subobjects (plus the session line of guardian prompts) with gjson/sjson. The
// passthrough hot path never unmarshals the potentially multi-megabyte request body.
func applyCodexAccountIdentityClientMetadataRaw(body []byte, account *Account, apiKeyID int64, clientSessionID string) ([]byte, bool, error) {
	if len(body) == 0 || codexAccountIdentityNamespace(account) == "" {
		return body, false, nil
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body, false, nil
	}

	next := body
	changed := false
	originalBodySessionID := ""
	if cm := root.Get("client_metadata"); cm.IsObject() {
		if sessionID := cm.Get("session_id"); sessionID.Type == gjson.String {
			originalBodySessionID = sessionID.Str
		}
		// 逐项原地替换值：客户端的 client_metadata 键序（官方是 HashMap，每个请求都不同）和其余字节保持原样，
		// 整个对象重新编码会把键排成字母序。
		scoped := make(map[string]string)
		for _, field := range codexAccountIdentityFieldsFor(account) {
			value := cm.Get(escapeCodexMetadataPathKey(field.name))
			if value.Type != gjson.String || strings.TrimSpace(value.Str) == "" {
				continue
			}
			if next := scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, value.Str); next != value.Str {
				scoped[field.name] = next
			}
		}
		if turnMetadata := cm.Get(escapeCodexMetadataPathKey(openAIWSTurnMetadataHeader)); turnMetadata.Type == gjson.String && strings.TrimSpace(turnMetadata.Str) != "" {
			if next, ok := scopeCodexAccountTurnMetadata(turnMetadata.Str, account, apiKeyID); ok {
				scoped[openAIWSTurnMetadataHeader] = next
			}
		}
		for name, value := range scoped {
			literal, err := marshalOpenAIUpstreamJSON(value)
			if err != nil {
				return body, false, fmt.Errorf("encode account-scoped client_metadata.%s: %w", name, err)
			}
			if next, err = sjson.SetRawBytes(next, "client_metadata."+escapeCodexMetadataPathKey(name), literal); err != nil {
				return body, false, fmt.Errorf("splice account-scoped client_metadata.%s: %w", name, err)
			}
			changed = true
		}
		if subagent := cm.Get(escapeCodexMetadataPathKey(openAISubagentHeader)); subagent.Type == gjson.String && subagent.Str == codexGuardianSubagent {
			input, inputChanged, err := scopeCodexGuardianInputRaw(root.Get("input"), account, apiKeyID)
			if err != nil {
				return body, false, fmt.Errorf("scope guardian session line: %w", err)
			}
			if inputChanged {
				if next, err = sjson.SetRawBytes(next, "input", []byte(input)); err != nil {
					return body, false, fmt.Errorf("splice guardian input: %w", err)
				}
				changed = true
			}
		}
	}
	if promptCacheKey := gjson.GetBytes(body, "prompt_cache_key"); promptCacheKey.Type == gjson.String && strings.TrimSpace(promptCacheKey.String()) != "" {
		raw := promptCacheKey.String()
		kind := codexPromptCacheKeyKind(raw, originalBodySessionID, clientSessionID)
		scoped := scopeCodexAccountIdentityValue(account, apiKeyID, kind, raw)
		if scoped != raw {
			rewritten, err := sjson.SetBytes(next, "prompt_cache_key", scoped)
			if err != nil {
				return body, false, fmt.Errorf("splice account-scoped prompt_cache_key: %w", err)
			}
			next = rewritten
			changed = true
		}
	}
	return next, changed, nil
}

func applyCodexAccountIdentityHeaders(headers http.Header, account *Account, apiKeyID int64) {
	if headers == nil || codexAccountIdentityNamespace(account) == "" {
		return
	}
	for _, field := range codexAccountIdentityFieldsFor(account) {
		// Underscore session/conversation headers are rebuilt separately from the
		// prompt cache key by each request builder.
		if field.name == "session_id" {
			continue
		}
		raw := strings.TrimSpace(headers.Get(field.name))
		if raw != "" {
			headers.Set(field.name, scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, raw))
		}
	}
	if raw := strings.TrimSpace(headers.Get(openAIWSTurnMetadataHeader)); raw != "" {
		if scoped, changed := scopeCodexAccountTurnMetadata(raw, account, apiKeyID); changed {
			headers.Set(openAIWSTurnMetadataHeader, scoped)
		}
	}
}
