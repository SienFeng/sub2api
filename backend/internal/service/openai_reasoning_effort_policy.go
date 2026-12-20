package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	maxReasoningEffortMappings = 64
	maxReasoningEffortValueLen = 64
	maxReasoningEffortModelLen = 200

	// ReasoningEffortOverLimitDowngrade rewrites values above the ceiling.
	ReasoningEffortOverLimitDowngrade = "downgrade"
	// ReasoningEffortOverLimitDeny rejects the request when the ceiling is exceeded.
	ReasoningEffortOverLimitDeny = "deny"
	// ReasoningEffortMappingDeny is a mapping target that rejects the request
	// when the matching source reasoning effort is present.
	ReasoningEffortMappingDeny = "deny"
)

var openAIReasoningEffortValues = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
var anthropicReasoningEffortValues = []string{"low", "medium", "high", "xhigh", "max"}

func normalizeReasoningEffortMappingSource(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "none") {
		return "none"
	}
	return NormalizeMaxReasoningEffort(raw)
}

func normalizeReasoningEffortMappingTarget(raw string) string {
	if isReasoningEffortMappingDeny(raw) {
		return ReasoningEffortMappingDeny
	}
	return NormalizeMaxReasoningEffort(raw)
}

func isReasoningEffortMappingDeny(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), ReasoningEffortMappingDeny)
}

type openAIReasoningEffortPolicyContextKey struct{}
type requestedReasoningEffortContextKey struct{}

type openAIReasoningEffortPolicy struct {
	maxEffort string
	overLimit string
	mappings  []ReasoningEffortMapping
}

// ReasoningEffortOverLimitError is returned when a group policy is set to deny
// requests whose explicit reasoning effort exceeds the ceiling.
type ReasoningEffortOverLimitError struct {
	Requested string
	Max       string
}

func (e *ReasoningEffortOverLimitError) Error() string {
	if e == nil {
		return "reasoning effort exceeds this group's limit"
	}
	requested := strings.TrimSpace(e.Requested)
	max := strings.TrimSpace(e.Max)
	if requested == "" && max == "" {
		return "reasoning effort exceeds this group's limit"
	}
	if requested == "" {
		return fmt.Sprintf("reasoning effort exceeds this group's limit of %q", max)
	}
	if max == "" {
		return fmt.Sprintf("reasoning effort %q exceeds this group's limit", requested)
	}
	return fmt.Sprintf("reasoning effort %q exceeds this group's limit of %q", requested, max)
}

// ReasoningEffortMappingDeniedError is returned when a group mapping target is
// set to deny the explicit reasoning effort on the request.
type ReasoningEffortMappingDeniedError struct {
	Requested string
}

func (e *ReasoningEffortMappingDeniedError) Error() string {
	if e == nil {
		return "reasoning effort is denied by this group's mapping policy"
	}
	requested := strings.TrimSpace(e.Requested)
	if requested == "" {
		return "reasoning effort is denied by this group's mapping policy"
	}
	return fmt.Sprintf("reasoning effort %q is denied by this group's mapping policy", requested)
}

// IsReasoningEffortPolicyDenied reports whether err is a local reasoning-effort
// policy rejection (ceiling deny or mapping deny).
func IsReasoningEffortPolicyDenied(err error) bool {
	if err == nil {
		return false
	}
	var overLimit *ReasoningEffortOverLimitError
	if errors.As(err, &overLimit) {
		return true
	}
	var mappingDenied *ReasoningEffortMappingDeniedError
	return errors.As(err, &mappingDenied)
}

var reasoningEffortSeparatorRemover = strings.NewReplacer("-", "", "_", "", " ", "")

// NormalizeMaxReasoningEffort validates and canonicalizes a group policy value.
// Empty means that the group does not impose a ceiling.
func NormalizeMaxReasoningEffort(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = reasoningEffortSeparatorRemover.Replace(value)
	switch value {
	case "":
		return ""
	case "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "extrahigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

func reasoningEffortValuesForPlatform(platform string) []string {
	switch platform {
	case PlatformOpenAI, PlatformComposite:
		return openAIReasoningEffortValues
	case PlatformAnthropic:
		return anthropicReasoningEffortValues
	default:
		return nil
	}
}

func normalizeMaxReasoningEffortForPlatform(platform, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}

	allowedValues := reasoningEffortValuesForPlatform(platform)
	if len(allowedValues) == 0 {
		return "", fmt.Errorf(
			"reasoning effort policy is only supported for platforms %q, %q, and %q",
			PlatformAnthropic,
			PlatformOpenAI,
			PlatformComposite,
		)
	}

	value := NormalizeMaxReasoningEffort(raw)
	for _, allowed := range allowedValues {
		if value == allowed {
			return value, nil
		}
	}
	return "", fmt.Errorf(
		"reasoning effort %q is not supported for platform %q; allowed values: %s",
		raw,
		platform,
		strings.Join(allowedValues, ", "),
	)
}

// NormalizeMaxReasoningEffortOverLimit canonicalizes the over-limit action.
// Empty means the historical default: automatically downgrade to the ceiling.
func NormalizeMaxReasoningEffortOverLimit(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ReasoningEffortOverLimitDowngrade:
		return ReasoningEffortOverLimitDowngrade
	case ReasoningEffortOverLimitDeny:
		return ReasoningEffortOverLimitDeny
	default:
		return ""
	}
}

func normalizeMaxReasoningEffortOverLimitForPlatform(platform, raw string) (string, error) {
	value := NormalizeMaxReasoningEffortOverLimit(raw)
	if value == "" {
		return "", fmt.Errorf(
			"reasoning effort over-limit action %q is not supported; allowed values: %s, %s",
			raw,
			ReasoningEffortOverLimitDowngrade,
			ReasoningEffortOverLimitDeny,
		)
	}
	if value == ReasoningEffortOverLimitDowngrade {
		return value, nil
	}
	if len(reasoningEffortValuesForPlatform(platform)) == 0 {
		return "", fmt.Errorf(
			"reasoning effort policy is only supported for platforms %q, %q, and %q",
			PlatformAnthropic,
			PlatformOpenAI,
			PlatformComposite,
		)
	}
	return value, nil
}

func reasoningEffortRank(raw string) (int, bool) {
	switch NormalizeMaxReasoningEffort(raw) {
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "xhigh":
		return 5, true
	case "max":
		return 6, true
	default:
		return 0, false
	}
}

func normalizeReasoningEffortMatchType(matchType, model string) (string, error) {
	model = strings.TrimSpace(model)
	matchType = strings.ToLower(strings.TrimSpace(matchType))
	if model == "" {
		return "", nil
	}
	switch matchType {
	case "", domain.ReasoningEffortMatchExact:
		return domain.ReasoningEffortMatchExact, nil
	case domain.ReasoningEffortMatchPrefix:
		return domain.ReasoningEffortMatchPrefix, nil
	case domain.ReasoningEffortMatchSuffix:
		return domain.ReasoningEffortMatchSuffix, nil
	default:
		return "", fmt.Errorf("invalid match_type %q", matchType)
	}
}

func reasoningEffortMappingDuplicateKey(from, matchType, model string) string {
	return from + "\x00" + matchType + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func requestModelMatchesReasoningEffortMapping(requestModel, matchType, mappingModel string) bool {
	scope := strings.ToLower(strings.TrimSpace(mappingModel))
	req := strings.ToLower(strings.TrimSpace(requestModel))
	switch matchType {
	case "":
		return true
	case domain.ReasoningEffortMatchExact:
		return scope != "" && scope == req
	case domain.ReasoningEffortMatchPrefix:
		return scope != "" && req != "" && strings.HasPrefix(req, scope)
	case domain.ReasoningEffortMatchSuffix:
		return scope != "" && req != "" && strings.HasSuffix(req, scope)
	default:
		return false
	}
}

func selectReasoningEffortMapping(mappings []ReasoningEffortMapping, from, requestModel string) (ReasoningEffortMapping, bool) {
	type candidate struct {
		mapping       ReasoningEffortMapping
		matchStrength int
		patternLen    int
		index         int
	}
	candidates := make([]candidate, 0, len(mappings))
	for i, mapping := range mappings {
		if normalizeReasoningEffortMappingSource(mapping.From) != from {
			continue
		}
		model := strings.TrimSpace(mapping.Model)
		matchType, err := normalizeReasoningEffortMatchType(mapping.MatchType, model)
		if err != nil {
			continue
		}
		if !requestModelMatchesReasoningEffortMapping(requestModel, matchType, model) {
			continue
		}
		strength := 1
		patternLen := 0
		switch matchType {
		case domain.ReasoningEffortMatchExact:
			strength = 3
		case domain.ReasoningEffortMatchPrefix, domain.ReasoningEffortMatchSuffix:
			strength = 2
			patternLen = len(strings.ToLower(model))
		}
		candidates = append(candidates, candidate{
			mapping:       mapping,
			matchStrength: strength,
			patternLen:    patternLen,
			index:         i,
		})
	}
	if len(candidates) == 0 {
		return ReasoningEffortMapping{}, false
	}
	best := candidates[0]
	for _, item := range candidates[1:] {
		if item.matchStrength != best.matchStrength {
			if item.matchStrength > best.matchStrength {
				best = item
			}
			continue
		}
		if item.patternLen != best.patternLen {
			if item.patternLen > best.patternLen {
				best = item
			}
			continue
		}
		if item.index < best.index {
			best = item
		}
	}
	return best.mapping, true
}

// NormalizeReasoningEffortMappings validates group mapping rules against the
// fixed effort values supported by the selected platform. Optional model scopes are
// canonicalized to exact/prefix/suffix match; empty type and model keep the
// global all-models rule.
func NormalizeReasoningEffortMappings(platform string, raw []ReasoningEffortMapping) ([]ReasoningEffortMapping, error) {
	if len(raw) > maxReasoningEffortMappings {
		return nil, fmt.Errorf("reasoning effort mappings cannot exceed %d entries", maxReasoningEffortMappings)
	}

	normalized := make([]ReasoningEffortMapping, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, mapping := range raw {
		from := normalizeReasoningEffortMappingSource(mapping.From)
		to := normalizeReasoningEffortMappingTarget(mapping.To)
		if from == "" || to == "" {
			return nil, fmt.Errorf("reasoning effort mapping %d contains an empty or unknown value", i+1)
		}
		if len(from) > maxReasoningEffortValueLen || len(to) > maxReasoningEffortValueLen {
			return nil, fmt.Errorf("reasoning effort mapping %d values cannot exceed %d characters", i+1, maxReasoningEffortValueLen)
		}
		if from != "none" {
			if _, err := normalizeMaxReasoningEffortForPlatform(platform, from); err != nil {
				return nil, fmt.Errorf("reasoning effort mapping %d source: %w", i+1, err)
			}
		} else if len(reasoningEffortValuesForPlatform(platform)) == 0 {
			return nil, fmt.Errorf(
				"reasoning effort mapping %d source: reasoning effort policy is only supported for platforms %q and %q",
				i+1, PlatformOpenAI, PlatformComposite,
			)
		}
		if to != ReasoningEffortMappingDeny {
			if _, err := normalizeMaxReasoningEffortForPlatform(platform, to); err != nil {
				return nil, fmt.Errorf("reasoning effort mapping %d target: %w", i+1, err)
			}
		} else if len(reasoningEffortValuesForPlatform(platform)) == 0 {
			return nil, fmt.Errorf(
				"reasoning effort mapping %d target: reasoning effort policy is only supported for platforms %q, %q, and %q",
				i+1,
				PlatformAnthropic,
				PlatformOpenAI,
				PlatformComposite,
			)
		}
		model := strings.TrimSpace(mapping.Model)
		if len(model) > maxReasoningEffortModelLen {
			return nil, fmt.Errorf("reasoning effort mapping %d model cannot exceed %d characters", i+1, maxReasoningEffortModelLen)
		}
		matchType, err := normalizeReasoningEffortMatchType(mapping.MatchType, model)
		if err != nil {
			return nil, fmt.Errorf("reasoning effort mapping %d: %w", i+1, err)
		}
		key := reasoningEffortMappingDuplicateKey(from, matchType, model)
		if _, exists := seen[key]; exists {
			if model == "" {
				return nil, fmt.Errorf("duplicate reasoning effort mapping source %q", from)
			}
			return nil, fmt.Errorf("duplicate reasoning effort mapping source %q for %s model %q", from, matchType, strings.ToLower(model))
		}
		seen[key] = struct{}{}
		normalized = append(normalized, ReasoningEffortMapping{
			From:      from,
			To:        to,
			MatchType: matchType,
			Model:     model,
		})
	}
	return normalized, nil
}

// WithRequestedReasoningEffort stores the client-requested effort captured from
// the inbound body before group policy or model-family remapping.
func WithRequestedReasoningEffort(ctx context.Context, effort string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return ctx
	}
	return context.WithValue(ctx, requestedReasoningEffortContextKey{}, effort)
}

// RequestedReasoningEffortFromContext returns the inbound requested effort bound
// to ctx, or nil when none was captured.
func RequestedReasoningEffortFromContext(ctx context.Context) *string {
	if ctx == nil {
		return nil
	}
	value, ok := ctx.Value(requestedReasoningEffortContextKey{}).(string)
	if !ok {
		return nil
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

// WithOpenAIReasoningEffortPolicy binds a group policy to a request after its
// concrete target platform has been resolved to OpenAI. The policy is copied so
// retries and asynchronous forwarding cannot observe later slice mutations.
func WithOpenAIReasoningEffortPolicy(ctx context.Context, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := openAIReasoningEffortPolicy{
		maxEffort: maxEffort,
		overLimit: overLimit,
		mappings:  append([]ReasoningEffortMapping(nil), mappings...),
	}
	return context.WithValue(ctx, openAIReasoningEffortPolicyContextKey{}, policy)
}

// WithOpenAIReasoningEffortPolicyForMessages preserves ordinary bridge defaults,
// but retains ceilings and none mappings for explicitly disabled thinking.
func WithOpenAIReasoningEffortPolicyForMessages(ctx context.Context, body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) context.Context {
	effort := gjson.GetBytes(body, "output_config.effort")
	if effort.Type != gjson.String || strings.TrimSpace(effort.String()) == "" {
		if gjson.GetBytes(body, "thinking.type").String() != "disabled" {
			maxEffort = ""
		}
		noneMappings := make([]ReasoningEffortMapping, 0, len(mappings))
		for _, mapping := range mappings {
			if normalizeReasoningEffortMappingSource(mapping.From) == "none" {
				noneMappings = append(noneMappings, mapping)
			}
		}
		mappings = noneMappings
	}
	return WithOpenAIReasoningEffortPolicy(ctx, maxEffort, mappings, overLimit)
}

// ApplyOpenAIReasoningEffortPolicyFromContext applies a policy previously bound
// to the request. An unbound request is returned byte-for-byte unchanged.
func ApplyOpenAIReasoningEffortPolicyFromContext(ctx context.Context, body []byte) ([]byte, bool, error) {
	if ctx == nil {
		return body, false, nil
	}
	policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy)
	if !ok {
		return body, false, nil
	}
	return ApplyOpenAIReasoningEffortPolicy(body, policy.maxEffort, policy.mappings, policy.overLimit)
}

func mapReasoningEffort(raw string, mappings []ReasoningEffortMapping, requestModel string) (string, bool) {
	value := strings.TrimSpace(raw)
	canonical := normalizeReasoningEffortMappingSource(value)
	if canonical == "" {
		return value, false
	}
	mapping, ok := selectReasoningEffortMapping(mappings, canonical, requestModel)
	if !ok {
		return value, false
	}
	return strings.TrimSpace(mapping.To), true
}

func sanitizeGroupReasoningEffortPolicy(group *Group) {
	if group == nil {
		return
	}
	maxEffort, maxErr := normalizeMaxReasoningEffortForPlatform(group.Platform, group.MaxReasoningEffort)
	mappings, mappingsErr := NormalizeReasoningEffortMappings(group.Platform, group.ReasoningEffortMappings)
	overLimit := NormalizeMaxReasoningEffortOverLimit(group.MaxReasoningEffortOverLimit)
	if maxErr != nil {
		maxEffort = ""
	}
	if mappingsErr != nil {
		mappings = []ReasoningEffortMapping{}
	}
	if overLimit == "" || (group.Platform != PlatformAnthropic && group.Platform != PlatformOpenAI && group.Platform != PlatformComposite) {
		overLimit = ReasoningEffortOverLimitDowngrade
	}
	group.MaxReasoningEffort = maxEffort
	group.MaxReasoningEffortOverLimit = overLimit
	group.ReasoningEffortMappings = mappings
}

// ApplyReasoningEffortPolicy applies one mapping (optionally scoped to
// the request model by exact name, prefix, or suffix) and then either caps
// known effort levels or rejects the request when the group is configured to
// deny values above the ceiling. A mapping whose target is deny rejects the
// request when that source value is present. Omitted values remain untouched
// so upstream defaults stay in control. It understands both OpenAI and
// Anthropic request field shapes, including Responses input[] configuration_update
// items used by Codex CLI for mid-session reasoning effort updates.
func ApplyReasoningEffortPolicy(body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) ([]byte, bool, error) {
	return applyReasoningEffortPolicy(body, "", maxEffort, mappings, overLimit, false, codexEffortChain{})
}

func applyReasoningEffortPolicy(body []byte, modelOverride, maxEffort string, mappings []ReasoningEffortMapping, overLimit string, gpt63PersistentOnly bool, chain codexEffortChain) ([]byte, bool, error) {
	result, changed, _, err := applyReasoningEffortPolicyForTurn(body, modelOverride, maxEffort, mappings, overLimit, gpt63PersistentOnly, chain)
	return result, changed, err
}

// reasoningEffortEvaluator 按分组的推理强度映射和上限换算一个档位；正文各处的档位和 Codex 回合信息共用这一套规则。
type reasoningEffortEvaluator struct {
	requestModel        string
	mappings            []ReasoningEffortMapping
	maxRank             int
	hasMax, deny        bool
	canonicalMax        string
	gpt63PersistentOnly bool
}

func newReasoningEffortEvaluator(requestModel, maxEffort string, mappings []ReasoningEffortMapping, overLimit string, gpt63PersistentOnly bool) reasoningEffortEvaluator {
	maxRank, hasMax := reasoningEffortRank(maxEffort)
	return reasoningEffortEvaluator{
		requestModel:        requestModel,
		mappings:            mappings,
		maxRank:             maxRank,
		hasMax:              hasMax,
		deny:                hasMax && NormalizeMaxReasoningEffortOverLimit(overLimit) == ReasoningEffortOverLimitDeny,
		canonicalMax:        NormalizeMaxReasoningEffort(maxEffort),
		gpt63PersistentOnly: gpt63PersistentOnly,
	}
}

func (e reasoningEffortEvaluator) evaluate(original string) (string, bool, error) {
	effective := original
	if !e.gpt63PersistentOnly {
		mappedVal, mapped := mapReasoningEffort(original, e.mappings, e.requestModel)
		effective = mappedVal
		if mapped && isReasoningEffortMappingDeny(effective) {
			requested := normalizeReasoningEffortMappingSource(original)
			if requested == "" {
				requested = original
			}
			return "", false, &ReasoningEffortMappingDeniedError{Requested: requested}
		}
	}
	if isGPT63PersistentEffort(e.requestModel, effective) {
		if e.hasMax {
			if e.deny {
				return "", false, &ReasoningEffortOverLimitError{Requested: "disabled", Max: e.canonicalMax}
			}
			effective = e.canonicalMax
		}
	} else if !e.gpt63PersistentOnly {
		if currentRank, recognized := reasoningEffortRank(effective); recognized {
			effective = NormalizeMaxReasoningEffort(effective)
			if e.hasMax && currentRank > e.maxRank {
				if e.deny {
					return "", false, &ReasoningEffortOverLimitError{Requested: effective, Max: e.canonicalMax}
				}
				effective = e.canonicalMax
			}
		}
	}
	return effective, effective != original, nil
}

// changedEffort 返回 original 按映射和上限换算后的档位；没变或被拒绝时返回空。
func (e reasoningEffortEvaluator) changedEffort(original string) string {
	effective, _, err := e.evaluate(original)
	if err != nil || strings.EqualFold(effective, original) {
		return ""
	}
	return effective
}

// codexTurnMetadataEffort 返回 Codex 回合信息里的界面档位 selected 应改成的档位，不用改时返回空。回合信息写的是
// 用户此刻选的档位，按它自己换算，不能拿正文顶层档位的换算结果顶替：用换档记录的模型上，WebSocket 增量帧只带本轮
// 新增的 input，换档记录留在之前的帧里，顶层停在会话开始的那一档。
//   - 普通档位与正文一样套映射和上限。
//   - Persistent 实发 disabled，按 disabled 换算：只有 GPT-6.3 的上限会换掉它，映射不认这个值。
//   - Ultra 按模型实发 xhigh 或 max（codexUltraWireEfforts）。ultraWire 是看得到的本轮实发档位（同一请求里的换档记录
//     或顶层，见 codexTurnEffortFromTop；握手头取第一帧的，见 codexHandshakeUltraWire），按它换算；看不到时（用换档
//     记录的模型上没带换档记录的增量帧、搜索请求头）两种都换成同一档才改，否则看不出实际档位，不改。
//
// 映射或上限拒绝这一档时不改：请求本身由正文的档位决定放不放行。
func (e reasoningEffortEvaluator) codexTurnMetadataEffort(selected, ultraWire string) string {
	selected = strings.TrimSpace(selected)
	switch {
	case selected == "":
		return ""
	case normalizeReasoningEffortMappingSource(selected) != "":
		return e.changedEffort(selected)
	case strings.EqualFold(selected, codexReasoningEffortPersistent):
		return e.changedEffort("disabled")
	case strings.EqualFold(selected, codexReasoningEffortUltra):
		if ultraWire != "" {
			return e.changedEffort(ultraWire)
		}
		agreed := ""
		for _, wire := range codexUltraWireEfforts {
			effective := e.changedEffort(wire)
			if effective == "" || (agreed != "" && !strings.EqualFold(agreed, effective)) {
				return ""
			}
			agreed = effective
		}
		return agreed
	}
	return ""
}

// codexTurnEffortFromTop 报告没带换档记录的请求里，顶层档位是不是本轮档位：完整请求（不接在上一轮响应后面）是。
// WebSocket 增量帧只带本轮新增的 input：用换档记录换档的客户端上顶层停在会话开始的那一档，不是；不用的客户端换档时
// 发完整请求，之后增量帧的顶层就是本轮档位。客户端用不用换档记录取决于它拿到的模型目录（sub2api 下发的目录把 GPT-6.3
// 等模型的官方描述也给了带日期的写法和映射过去的别名），只看模型名会漏，所以先看这条连接上当前这条响应链里有没有
// 换档记录（chainHasEffortUpdates，见 codexEffortChain：用换档记录的客户端一换档就追加，
// 完整请求带着全部历史）；没有时，codexEffortUpdateModels 里的模型仍按停住处理（链从别的连接接过来时看不到之前的帧），
// 正文没写模型时看不出，也不算。
func codexTurnEffortFromTop(previousResponseID, model string, chainHasEffortUpdates bool) bool {
	model = strings.TrimSpace(model)
	return strings.TrimSpace(previousResponseID) == "" ||
		(!chainHasEffortUpdates && model != "" && !codexModelUsesEffortUpdates(model))
}

// codexEffortChain 记住一条 WebSocket 连接上当前这条响应链里客户端发过的换档记录（configuration_update）。用换档记录
// 换档的客户端一换档就在增量帧里追加一条，之后没带换档记录的增量帧，顶层停在会话开始那一档；完整请求带着客户端要的
// 全部历史（0.179 换到不支持换档的模型时改发完整请求，并删掉历史里的换档记录），按它重新算。
type codexEffortChain struct {
	// hasUpdates：链上有换档记录，没带换档记录的增量帧不把顶层当作本轮档位（见 codexTurnEffortFromTop）。
	hasUpdates bool
	// lastUpdate：链上最后一条写了档位的换档记录的档位（过滤和套策略之前），就是没带换档记录的增量帧的实发档位，
	// 用来给回合信息里的 Ultra 换算；没有时为空。
	lastUpdate string
}

// observe 按客户端发来的一帧（过滤之前：过滤会在改档的位置补换档记录，那些不是客户端发的）更新链状态。网关重放的
// 当前回合也是完整请求，历史里只会有客户端发过或过滤补过的换档记录。
func (c *codexEffortChain) observe(payload []byte) {
	fullRequest := func() bool { return strings.TrimSpace(gjson.GetBytes(payload, "previous_response_id").String()) == "" }
	if codexRequestHasConfigurationUpdate(payload) {
		if last := latestResponsesInputEffort(payload); last != "" || fullRequest() {
			c.lastUpdate = last
		}
		c.hasUpdates = true
		return
	}
	if c.hasUpdates && fullRequest() {
		*c = codexEffortChain{}
	}
}

// codexRequestHasConfigurationUpdate 报告请求 input 里有没有换档记录（不管档位是什么）。
func codexRequestHasConfigurationUpdate(payload []byte) bool {
	if !bytes.Contains(payload, []byte(responsesConfigurationUpdate)) && !JSONMayEscapePlainASCII(payload) {
		return false
	}
	return codexInputHasConfigurationUpdate(parseRawJSONView(payload).Get("input"))
}

// codexFrameTurnWireEffort 返回请求 frame 里看得到的本轮实发档位（套推理强度策略之前），规则与
// applyReasoningEffortPolicyForTurn 相同：最后一条可识别的换档记录；没有时，顶层档位是本轮档位（codexTurnEffortFromTop）
// 就取顶层；看不出时为空。
func codexFrameTurnWireEffort(frame []byte) string {
	root := gjson.ParseBytes(frame)
	if !root.IsObject() {
		return ""
	}
	model := strings.TrimSpace(root.Get("model").String())
	latest := ""
	root.Get("input").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").Str != responsesConfigurationUpdate {
			return true
		}
		if field := item.Get("reasoning.effort"); field.Type == gjson.String {
			if effort := strings.TrimSpace(field.Str); normalizeReasoningEffortMappingSource(effort) != "" || isGPT63PersistentEffort(model, effort) {
				latest = effort
			}
		}
		return true
	})
	// 只用于连接的第一帧（握手头），这条连接上之前没有帧。
	if latest != "" || !codexTurnEffortFromTop(root.Get("previous_response_id").String(), model, false) {
		return latest
	}
	for _, path := range []string{"reasoning.effort", "reasoning_effort"} {
		if field := root.Get(path); field.Type == gjson.String && strings.TrimSpace(field.Str) != "" {
			return strings.TrimSpace(field.Str)
		}
	}
	return ""
}

// applyReasoningEffortPolicyForTurn 与 applyReasoningEffortPolicy 相同，另外按同一套规则改 client_metadata 里 Codex
// 回合信息的 reasoning_effort（见 codexTurnMetadataEffort）：官方客户端发出的请求里回合信息与正文的档位一致，只改
// 正文会变成官方没有的组合。只改了回合信息时 changed 也为 true。返回请求头里那份回合信息应写成的档位（不用改时为空）：
// 正文带回合信息时与正文那份相同，正文那份没改成时请求头也不改；不带时（只在请求头里带的客户端）是正文本轮档位
// 改成的值，看不出本轮档位时不改。请求头不按它自己现在的值算：组合账号池每次选号都用原始正文再调用一次，请求头是
// 同一份，按现值算时映射连成链会接着往下映射。chain 是 WebSocket 连接上当前这条响应链里客户端发过的换档记录（见
// codexEffortChain），HTTP 请求没有连接状态，传零值。
func applyReasoningEffortPolicyForTurn(body []byte, modelOverride, maxEffort string, mappings []ReasoningEffortMapping, overLimit string, gpt63PersistentOnly bool, chain codexEffortChain) ([]byte, bool, string, error) {
	_, hasMax := reasoningEffortRank(maxEffort)
	if len(body) == 0 || (!hasMax && (gpt63PersistentOnly || len(mappings) == 0)) {
		return body, false, "", nil
	}
	requestModel := strings.TrimSpace(modelOverride)
	if requestModel == "" {
		requestModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	if gpt63PersistentOnly && openai.GPT63ModelID(requestModel) == "" {
		return body, false, "", nil
	}
	evaluator := newReasoningEffortEvaluator(requestModel, maxEffort, mappings, overLimit, gpt63PersistentOnly)
	deny, canonicalMax, evaluateEffort := evaluator.deny, evaluator.canonicalMax, evaluator.evaluate

	result := body
	changed := false
	// 本轮档位改前改后的值，见 applyReasoningEffortPolicyForTurn 的说明。
	topPath, topBefore, topAfter := "", "", ""
	for _, path := range []string{"reasoning.effort", "reasoning_effort", "output_config.effort"} {
		field := gjson.GetBytes(result, path)
		if !field.Exists() || field.Type != gjson.String {
			continue
		}
		original := strings.TrimSpace(field.String())
		if original == "" {
			continue
		}

		effective, mutated, err := evaluateEffort(original)
		if err != nil {
			return body, false, "", err
		}
		if topPath == "" && path != "output_config.effort" {
			topPath, topBefore, topAfter = path, original, original
		}
		if !mutated {
			continue
		}

		updated, err := sjson.SetBytes(result, path, effective)
		if err != nil {
			continue
		}
		result = updated
		changed = true
		if path == topPath {
			topAfter = effective
		}
	}

	// 公开 Responses API 用独立的持久推理配置，降档时不能同时保留该配置和固定档位。
	const persistentPath = "reasoning.experimental.persistent"
	if hasMax && openai.GPT63ModelID(requestModel) != "" && gjson.GetBytes(result, persistentPath).IsObject() {
		if deny {
			return body, false, "", &ReasoningEffortOverLimitError{Requested: "persistent", Max: canonicalMax}
		}
		updated, err := sjson.DeleteBytes(result, persistentPath)
		if err != nil {
			return body, false, "", err
		}
		if len(gjson.GetBytes(updated, "reasoning.experimental").Map()) == 0 {
			updated, err = sjson.DeleteBytes(updated, "reasoning.experimental")
			if err != nil {
				return body, false, "", err
			}
		}
		result, err = sjson.SetBytes(updated, "reasoning.effort", canonicalMax)
		if err != nil {
			return body, false, "", err
		}
		changed = true
		// 持续模式换成了固定档位：本轮从 persistent 变成上限档。
		topBefore, topAfter = "persistent", canonicalMax
	}

	lastIdx := -1
	updateBefore, updateAfter := "", ""
	if bytes.Contains(result, []byte(responsesConfigurationUpdate)) || JSONMayEscapePlainASCII(result) {
		input := parseRawJSONView(result).Get("input")
		if input.IsArray() {
			// Codex CLI durably appends configuration_update items to input[] across
			// turns without removing prior updates until compaction. Evaluate only the
			// latest recognized update so superseded historical entries neither lock
			// out a compliant turn under deny nor mutate prompt-cache prefixes under
			// downgrade, while trailing empty/unrecognized strings cannot shadow an
			// active disallowed effort.
			lastEffort := ""
			idx := 0
			input.ForEach(func(_, item gjson.Result) bool {
				curIdx := idx
				idx++
				if item.Get("type").Str != responsesConfigurationUpdate {
					return true
				}
				field := item.Get("reasoning.effort")
				if !field.Exists() || field.Type != gjson.String {
					return true
				}
				original := strings.TrimSpace(field.String())
				if original == "" {
					return true
				}
				if normalizeReasoningEffortMappingSource(original) != "" || isGPT63PersistentEffort(requestModel, original) {
					lastIdx = curIdx
					lastEffort = original
				}
				return true
			})
			if lastIdx >= 0 {
				effective, mutated, err := evaluateEffort(lastEffort)
				if err != nil {
					return body, false, "", err
				}
				updateBefore, updateAfter = lastEffort, lastEffort
				if mutated {
					updated, err := sjson.SetBytes(result, fmt.Sprintf("input.%d.reasoning.effort", lastIdx), effective)
					if err == nil {
						result = updated
						changed = true
						updateAfter = effective
					}
				}
			}
		}
	}

	// 本轮档位：最后一条可识别的换档记录（客户端只在生效档位变了时追加，最后一条就是现在的档位）；没有时看顶层
	// 档位是不是本轮档位（codexTurnEffortFromTop），不是时看不出本轮档位。
	turnBefore, turnAfter := "", ""
	switch {
	case lastIdx >= 0:
		turnBefore, turnAfter = updateBefore, updateAfter
	case codexTurnEffortFromTop(gjson.GetBytes(result, "previous_response_id").String(), requestModel, chain.hasUpdates):
		turnBefore, turnAfter = topBefore, topAfter
	}
	turnEffort := ""
	if changed && turnAfter != "" && !strings.EqualFold(turnBefore, turnAfter) {
		turnEffort = turnAfter
	}
	// 选了 Ultra 时本轮实发的是 xhigh 还是 max（看得到时），回合信息按它换算。本帧看不出时（没带换档记录、顶层不是
	// 本轮档位），链上最后一条换档记录就是现在的实发档位。
	wireBefore := turnBefore
	if wireBefore == "" {
		wireBefore = chain.lastUpdate
	}
	ultraWire := ""
	if slices.ContainsFunc(codexUltraWireEfforts, func(wire string) bool { return strings.EqualFold(wire, wireBefore) }) {
		ultraWire = wireBefore
	}
	headerEffort := turnEffort
	if bytes.Contains(result, []byte(codexTurnMetadataHeader)) || JSONMayEscapePlainASCII(result) {
		if turnMetadata := parseRawJSONView(result).Get("client_metadata." + codexTurnMetadataHeader); turnMetadata.Type == gjson.String {
			headerEffort = evaluator.codexTurnMetadataEffort(gjson.Get(turnMetadata.Str, "reasoning_effort").String(), ultraWire)
			if synced, ok := replaceCodexTurnMetadataEffortAt(result, turnMetadata, headerEffort); ok {
				result, changed = synced, true
			} else {
				// 正文那份没改成（或不用改）：请求头那份也不改，两份保持一致。
				headerEffort = ""
			}
		}
	}
	return result, changed, headerEffort, nil
}

func applyOpenAIWSReasoningEffortPolicy(payload []byte, hooks *OpenAIWSIngressHooks) ([]byte, error) {
	// 网关在 HTTP 路径上回过的调用（Codex 无人值守管控）会留在客户端历史里；之后改走 WebSocket 时同样不能发给上游。
	payload, _ = StripCodexGuardItems(payload)
	if hooks == nil {
		return payload, nil
	}
	// 在过滤之前记下客户端在这条响应链里发过的换档记录（见 codexEffortChain.observe）；只有套策略时用得到，分组策略
	// 在钩子创建后不变。
	if hooks.MaxReasoningEffort != "" || len(hooks.ReasoningEffortMappings) > 0 {
		hooks.codexEffortChain.observe(payload)
	}
	// 先过滤 Codex 的 Ultra / Persistent，再按普通档位套映射和上限；调用方在此之前已记下用户所选。
	payload, _ = applyCodexModeFilter(payload, hooks.CodexModeFilter, hooks.codexModeFilterChainState())
	if hooks.MaxReasoningEffort == "" && len(hooks.ReasoningEffortMappings) == 0 {
		return payload, nil
	}
	capped, changed, err := applyReasoningEffortPolicy(payload, "", hooks.MaxReasoningEffort, hooks.ReasoningEffortMappings,
		hooks.MaxReasoningEffortOverLimit, false, hooks.codexEffortChain)
	if err != nil {
		return payload, err
	}
	if changed {
		return capped, nil
	}
	return payload, nil
}

// enforceOpenAIWSGPT63PersistentCeiling enforces max_reasoning_effort on GPT-6.3
// Persistent mode ("disabled") once the frame's effective model is resolved
// (after session-model inheritance or channel/account model_mapping).
func enforceOpenAIWSGPT63PersistentCeiling(payload []byte, model string, hooks *OpenAIWSIngressHooks) ([]byte, error) {
	normalized, err := normalizeGPT63ResponsesRequest(payload, model)
	if err != nil {
		return payload, err
	}
	payload = normalized
	if hooks == nil || strings.TrimSpace(hooks.MaxReasoningEffort) == "" || openai.GPT63ModelID(model) == "" {
		return payload, nil
	}
	capped, changed, err := applyReasoningEffortPolicy(payload, model, hooks.MaxReasoningEffort, nil, hooks.MaxReasoningEffortOverLimit, true, hooks.codexEffortChain)
	if err != nil {
		return payload, err
	}
	if changed {
		return capped, nil
	}
	return payload, nil
}

// enforceOpenAIGPT63PersistentCeilingFromContext enforces the group's
// max_reasoning_effort ceiling on GPT-6.3 Persistent mode ("disabled") once
// upstreamModel is resolved (after channel/account model_mapping), without
// re-applying ReasoningEffortMappings.
func enforceOpenAIGPT63PersistentCeilingFromContext(ctx context.Context, account *Account, upstreamModel string, body []byte) ([]byte, bool, error) {
	result, changed, _, err := enforceOpenAIGPT63PersistentCeilingForTurn(ctx, account, upstreamModel, body)
	return result, changed, err
}

// enforceOpenAIGPT63PersistentCeilingForTurn 与 enforceOpenAIGPT63PersistentCeilingFromContext 相同，另外返回本轮档位
// 被改成了什么（没改时为空）：调用方要用它同步出站请求头里的回合信息。
func enforceOpenAIGPT63PersistentCeilingForTurn(ctx context.Context, account *Account, upstreamModel string, body []byte) ([]byte, bool, string, error) {
	if account == nil || account.Platform != PlatformOpenAI || openai.GPT63ModelID(upstreamModel) == "" {
		return body, false, "", nil
	}
	maxEffort, overLimit := "", ""
	if ctx != nil {
		if policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy); ok {
			maxEffort, overLimit = policy.maxEffort, policy.overLimit
		} else if group, _ := ctx.Value(ctxkey.Group).(*Group); IsGroupContextValid(group) &&
			(group.Platform == PlatformOpenAI || group.Platform == PlatformComposite || group.Platform == PlatformAnthropic) {
			maxEffort, overLimit = group.MaxReasoningEffort, group.MaxReasoningEffortOverLimit
		}
	}
	if strings.TrimSpace(maxEffort) == "" {
		return body, false, "", nil
	}
	return applyReasoningEffortPolicyForTurn(body, upstreamModel, maxEffort, nil, overLimit, true, codexEffortChain{})
}

// ApplyOpenAIReasoningEffortPolicy is retained for OpenAI forwarding callers.
func ApplyOpenAIReasoningEffortPolicy(body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) ([]byte, bool, error) {
	return ApplyReasoningEffortPolicy(body, maxEffort, mappings, overLimit)
}

// isGPT63PersistentEffort reports Codex CLI's wire value ("disabled") for
// GPT-6.3 Persistent mode, which runs beyond fixed reasoning ceilings.
func isGPT63PersistentEffort(model, effort string) bool {
	return openai.GPT63ModelID(model) != "" && strings.EqualFold(strings.TrimSpace(effort), "disabled")
}

// ApplyOpenAIReasoningEffortPolicyToRequest 与 ApplyOpenAIReasoningEffortPolicy 相同，另外把 h 里 Codex 回合信息的档位
// 改成与正文一致（见 applyReasoningEffortPolicyForTurn）。转发白名单原样带出这个请求头，所以要在请求入口改。写入的档位
// 只由正文算出，不看请求头原来的值：换号重试时用同一份原始正文再调用，结果不变。
func ApplyOpenAIReasoningEffortPolicyToRequest(h http.Header, body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) ([]byte, bool, error) {
	result, changed, turnEffort, err := applyReasoningEffortPolicyForTurn(body, "", maxEffort, mappings, overLimit, false, codexEffortChain{})
	if err != nil {
		return result, changed, err
	}
	syncCodexTurnMetadataHeaderEffort(h, turnEffort)
	return result, changed, nil
}

// ApplyCodexWebSocketHandshakeTurnMetadataPolicy 把 WebSocket 握手请求头 h 里的回合信息从客户端原值 inbound 改起：先过
// Codex Ultra / Persistent 过滤，再按推理强度策略换算档位，与每帧的处理顺序相同。网关会把这份回合信息写进上游握手、
// 补进没带回合信息的帧、带进转 HTTP 的请求头。每次选号调用一次：过滤和策略按账号算，换号后从原值重新改，映射才不会
// 套两遍。inbound 为空（客户端没带回合信息）时不改。firstFrame 是客户端发来的第一帧（未经网关改动），选了 Ultra 时
// 按它看得到的 Ultra 实发档位换算（codexHandshakeUltraWire）。别名经映射成 GPT-6.3 时的 Persistent 上限要等第一帧定下
// 上游模型才知道，由 syncCodexWebSocketHandshakeGPT63PersistentCeiling 补上。
func ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h http.Header, inbound string, firstFrame []byte, filter CodexModeFilter, model, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) {
	if h == nil || strings.TrimSpace(inbound) == "" {
		return
	}
	if h.Get(codexTurnMetadataHeader) != inbound {
		h.Set(codexTurnMetadataHeader, inbound)
	}
	ApplyCodexModeFilterToHeader(h, filter)
	// 只有要套策略、且握手头（过滤之后）选的是 Ultra 时才用得到第一帧的实发档位，免得每次选号都扫一遍第一帧。
	ultraWire := ""
	if _, hasMax := reasoningEffortRank(maxEffort); (hasMax || len(mappings) > 0) &&
		strings.EqualFold(strings.TrimSpace(gjson.Get(h.Get(codexTurnMetadataHeader), "reasoning_effort").Str), codexReasoningEffortUltra) {
		ultraWire = codexHandshakeUltraWire(firstFrame)
	}
	applyReasoningEffortPolicyToCodexTurnMetadataHeader(h, model, ultraWire, maxEffort, mappings, overLimit)
}

// codexHandshakeUltraWire 返回握手头选了 Ultra 时它的实发档位（xhigh 或 max）：取客户端第一帧里看得到的本轮实发档位
// （codexFrameTurnWireEffort）。第一帧自己的回合信息选的也是 Ultra，或没带回合信息（网关会把握手头这份补进去）时才用；
// 看不出时为空。
func codexHandshakeUltraWire(firstFrame []byte) string {
	if len(firstFrame) == 0 {
		return ""
	}
	if turnMetadata := gjson.GetBytes(firstFrame, "client_metadata."+codexTurnMetadataHeader); turnMetadata.Exists() {
		if turnMetadata.Type != gjson.String || !strings.EqualFold(strings.TrimSpace(gjson.Get(turnMetadata.Str, "reasoning_effort").Str), codexReasoningEffortUltra) {
			return ""
		}
	}
	wire := codexFrameTurnWireEffort(firstFrame)
	if slices.ContainsFunc(codexUltraWireEfforts, func(candidate string) bool { return strings.EqualFold(candidate, wire) }) {
		return wire
	}
	return ""
}

// syncCodexWebSocketHandshakeGPT63PersistentCeiling 按第一帧定下的上游模型，给 WebSocket 握手请求头 h 里的回合信息套
// GPT-6.3 Persistent 的上限（与帧里的 enforceOpenAIWSGPT63PersistentCeiling 相同）。选号时只知道客户端模型，别名经渠道
// 或账号映射成 GPT-6.3 时帧里的 persistent 换成了上限档，握手头也要换；上游握手和转 HTTP 的请求头都从这份请求头读。
// 只在每条上游连接的第一帧调用：选号时 handler 从客户端原值重新改起，这里接着改一次。
func syncCodexWebSocketHandshakeGPT63PersistentCeiling(h http.Header, upstreamModel string, hooks *OpenAIWSIngressHooks) {
	if h == nil || hooks == nil || strings.TrimSpace(hooks.MaxReasoningEffort) == "" || openai.GPT63ModelID(upstreamModel) == "" {
		return
	}
	raw := strings.TrimSpace(h.Get(codexTurnMetadataHeader))
	if raw == "" {
		return
	}
	evaluator := newReasoningEffortEvaluator(upstreamModel, hooks.MaxReasoningEffort, nil, hooks.MaxReasoningEffortOverLimit, true)
	syncCodexTurnMetadataHeaderEffort(h, evaluator.codexTurnMetadataEffort(gjson.Get(raw, "reasoning_effort").String(), ""))
}

// ApplyReasoningEffortPolicyToCodexTurnMetadataHeader 按推理强度策略改请求头 h 里 Codex 回合信息的档位，用于没有正文可
// 对照的请求头：搜索请求带着的对话回合信息（WebSocket 握手头见 ApplyCodexWebSocketHandshakeTurnMetadataPolicy，写的是
// 建连时所选的档位，选了 Ultra 时还能对照第一帧）。按回合信息自己写的档位换算，
// 与帧里那份的规则相同（见 codexTurnMetadataEffort）。按模型限定的映射和 GPT-6.3 的 Persistent 按回合信息里记的对话模型
// 算（搜索请求正文里的 model 不一定是对话模型），没记时用 model。每个请求只调一次，或每次从客户端原值改起：改过的值
// 再套一遍映射，连成链时会接着往下映射。
func ApplyReasoningEffortPolicyToCodexTurnMetadataHeader(h http.Header, model, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) {
	applyReasoningEffortPolicyToCodexTurnMetadataHeader(h, model, "", maxEffort, mappings, overLimit)
}

// applyReasoningEffortPolicyToCodexTurnMetadataHeader 与 ApplyReasoningEffortPolicyToCodexTurnMetadataHeader 相同，选了 Ultra
// 时按 ultraWire（看得到的 Ultra 实发档位，看不到时为空）换算。
func applyReasoningEffortPolicyToCodexTurnMetadataHeader(h http.Header, model, ultraWire, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) {
	if h == nil {
		return
	}
	if _, hasMax := reasoningEffortRank(maxEffort); !hasMax && len(mappings) == 0 {
		return
	}
	raw := strings.TrimSpace(h.Get(codexTurnMetadataHeader))
	if raw == "" {
		return
	}
	if turnModel := strings.TrimSpace(gjson.Get(raw, "model").String()); turnModel != "" {
		model = turnModel
	}
	evaluator := newReasoningEffortEvaluator(strings.TrimSpace(model), maxEffort, mappings, overLimit, false)
	syncCodexTurnMetadataHeaderEffort(h, evaluator.codexTurnMetadataEffort(gjson.Get(raw, "reasoning_effort").String(), ultraWire))
}

// setCodexTurnMetadataEffort 把回合信息顶层已有的 reasoning_effort 字符串改成 effort，其余字段和顺序不动。
// 没有这个字段、不是字符串、已经是这一档，或回合信息不是 JSON 对象时不改，也不补字段。
func setCodexTurnMetadataEffort(raw, effort string) (string, bool) {
	if effort == "" {
		return raw, false
	}
	if field := gjson.Get(raw, "reasoning_effort"); field.Type != gjson.String || strings.EqualFold(field.Str, effort) {
		return raw, false
	}
	next, ok := rewriteCodexTurnMetadataTopLevel(raw, nil, func(name, value string) string {
		if name == "reasoning_effort" {
			return effort
		}
		return value
	})
	return next, ok && next != raw
}

// replaceCodexTurnMetadataEffortAt 改正文里 value 处那份回合信息的 reasoning_effort。按原始字节替换这一个字符串值，
// 用客户端的写法重新编码（sjson 遇到引号会改用 Go 的转义，把 & < > 写成 \u0026 等），正文其余字节不变。
func replaceCodexTurnMetadataEffortAt(body []byte, value gjson.Result, effort string) ([]byte, bool) {
	if effort == "" || value.Type != gjson.String || !codexRawValueAt(body, value) {
		return body, false
	}
	next, ok := setCodexTurnMetadataEffort(value.Str, effort)
	if !ok {
		return body, false
	}
	encoded := appendCodexJSONString(nil, next)
	out := make([]byte, 0, len(body)-len(value.Raw)+len(encoded))
	out = append(out, body[:value.Index]...)
	out = append(out, encoded...)
	return append(out, body[value.Index+len(value.Raw):]...), true
}

// syncCodexTurnMetadataHeaderEffort 改请求头里回合信息的 reasoning_effort；没有这个请求头或字段时不补。
func syncCodexTurnMetadataHeaderEffort(h http.Header, effort string) bool {
	if h == nil || effort == "" {
		return false
	}
	raw := strings.TrimSpace(h.Get(codexTurnMetadataHeader))
	if raw == "" {
		return false
	}
	next, ok := setCodexTurnMetadataEffort(raw, effort)
	if !ok {
		return false
	}
	h.Set(codexTurnMetadataHeader, next)
	return true
}
