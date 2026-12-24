package service

import (
	"bytes"
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// Codex 的 Ultra / Persistent / Goal 过滤（分组开关，默认关闭）。
//
// 这两档在官方客户端（codex-rs 0.178）里都不是独立的推理档位：
//   - Ultra：reasoning.effort 按模型的 multi_agent_reasoning_effort 发送（gpt-6.3-astra 等为 xhigh；
//     没有设置的模型如 gpt-6-sol 取 max，见 protocol/src/openai_models/reasoning_effort.rs），另在 developer
//     消息里写一段 <multi_agent_mode>，要求模型主动派子代理（kind multi_agent.mode_instructions）；
//     回合信息里 reasoning_effort=ultra。
//   - Persistent：reasoning.effort 写成 "disabled"，加上 <persistent_mode> 说明（persistent_mode.instructions）
//     和 24 小时预算、截止时间（persistent_mode.turn_budget），并自动打开当前时间提醒（current_time.reminder，
//     这项功能平时默认关闭）；回合信息里 reasoning_effort=persistent。切走时再追加两段「不再适用」的撤销说明，kind 不变。
//
// 打开过滤后网关不拒绝这些请求，而是改成普通档位的请求再转发：Ultra 换成官方其它档位发送的
// 「只在用户要求时派子代理」说明；Persistent 去掉上面三类内容。转发档位由分组选择，没选时 Ultra 按 xhigh、
// Persistent 按 medium。分组推理上限低于转发档位时改用上限，免得网关自己定的档位被「超过上限时拒绝」挡掉。
// 使用记录里的「所选档位」在过滤之前绑定，仍显示用户选的 Ultra / Persistent。
//
// Goal（codex-rs 0.179 ext/goal）：目标进行中时客户端每轮结束后自动开新一轮（回合信息 turn_trigger=goal），
// 输入里追加一条 <codex_internal_context source="goal"> 包着的续跑说明（templates/goals/continuation.md），
// 要求模型跨轮持续推进、完成前不要收尾。过滤后这段说明换成「把目标当作这一轮的普通请求处理，照常收尾」，
// 外层标签和目标内容（goal_objective）不动；从续跑说明到下一次用户操作（用户消息、/goal 设定或修改）之间
// 按 Goal 的转发档位发送：不高于用户所选，默认 medium，分组推理上限更低时取上限。目标停不停由无人值守管控
// 负责（DecideCodexAutomationGuard）：只改写请求拦不住客户端开下一轮。
//
// 每个条目的改法只取决于它自己和排在它前面的条目，与本轮选的是哪一档无关：历史里留下的旧说明
// 每次都按同样方式改写，前后两次请求的公共前缀不变，不会因此打断上游的提示缓存。
// 客户端每次换档都按「多代理模式说明 → 用户消息 → configuration_update」的顺序追加，
// 所以排在主动派子代理说明之后、下一段多代理说明之前的换档记录都属于 Ultra，不论模型让它发 xhigh 还是 max；
// 用户自己选的档位前面是「只在用户要求时派子代理」的说明，不会被误改。
//
// 支持换档记录的模型（codex-rs reasoning_effort.rs）上，顶层档位停在客户端启动后第一次请求（WebSocket 为预热帧）
// 定下的那一档，之后只在生效档位变了时在一段输入末尾追加 configuration_update。Ultra 解析出的档位和当前档位
// 相同时客户端不追加，过滤后这一轮会沿用上一档；切回普通档位时客户端同样不追加，上游会停在转发档位。
// 所以网关按「用户手动选了转发档位时客户端会怎么发」补齐：每段输入结束（下一条模型输出之前）时，上游生效的
// 档位和这一段该用的档位不同，就在末尾补一条换档记录。补不补也看顶层档位：同一个客户端进程里顶层不变，前后
// 请求一致；客户端重启后接着旧对话时顶层可能换了，历史里补的记录可能和之前不同，只影响那一次的提示缓存。
// WebSocket 增量帧只带新增条目，按连接记住上一帧结束时的状态接着算（codexModeFilterChain）。

const (
	// codexDefaultUltraEffort / codexDefaultPersistentEffort 是分组没选转发档位时的默认值。
	// xhigh 是 gpt-6.3-astra 的 multi_agent_reasoning_effort，Ultra 在这些模型上本来就按它发送。
	codexDefaultUltraEffort      = "xhigh"
	codexDefaultPersistentEffort = "medium"
	codexDefaultGoalEffort       = "medium"

	codexContentKindMultiAgentMode   = "multi_agent.mode_instructions"
	codexContentKindPersistentPrefix = "persistent_mode."
	codexContentKindCurrentTime      = "current_time.reminder"

	// 以下文字取自 codex-rs prompts/src/model_messages/multi_agent.rs。
	codexExplicitMultiAgentModeText    = "Any earlier instruction enabling proactive multi-agent delegation no longer applies. Do not spawn sub-agents unless the user or applicable AGENTS.md/skill instructions explicitly ask for sub-agents, delegation, or parallel agent work."
	codexProactiveMultiAgentModeText   = "Proactive multi-agent delegation is active. Any earlier developer instruction requiring an explicit user request before spawning sub-agents no longer applies. This mode remains active until a later multi-agent mode developer message changes it. User requests override this hint.\n\nIf at any point you can parallelize work by delegating tasks to another agent (no matter if you are root or subagent), you should do so using collaboration tools if it could save time or improve quality."
	codexProactiveMultiAgentModeMarker = "Proactive multi-agent delegation is active."
	codexMultiAgentModeTag             = "<multi_agent_mode>"

	// 没有 kind 标记时识别持续模式内容用的固定文字（codex-rs core/src/context/world_state/persistent_mode.rs）。
	codexPersistentModeTag            = "<persistent_mode>"
	codexCurrentTimeReminderTag       = "<current_time_reminder>"
	codexPersistentBudgetRetiredText  = "The previous reasoning budget and deadline no longer apply."
	codexPersistentBudgetDeadlineText = "\n\nThe task deadline is "

	// codexGoalConvertedText 是过滤后续跑说明的开头，无人值守管控据此认出目标续跑。第二段沿用官方说明的原句。
	codexGoalConvertedText         = "Work on the active thread goal as an ordinary request in this turn."
	codexGoalConvertedBody         = codexGoalConvertedText + "\n\nUse the current goal_objective context as the task to pursue. If the objective is missing or truncated, retrieve the full objective with get_goal.\n\nHandle it as you would the same task sent as a normal message in this conversation: do the work in this turn, verify it as you normally would, and finish with your usual final response, including anything that remains."
	codexInternalContextClosingTag = "</codex_internal_context>"
)

// 隐藏原生多代理工具（disable_native_tools）时，客户端把说明里的 collaboration tools 换成 multi-agent tools，
// 并在后面追加托管技能提示（codex-rs core/src/session/multi_agents.rs）。只替换说明句本身，前后缀原样保留。
var codexProactiveMultiAgentModeTexts = []string{
	codexProactiveMultiAgentModeText,
	strings.Replace(codexProactiveMultiAgentModeText, "collaboration tools", "multi-agent tools", 1),
}

// codexModeFilterEffortValues 是分组可选的转发档位：codex-rs 0.178 模型清单里能选 Ultra / Persistent 的模型
// 都支持这五档，没有 minimal（上游会拒收），所以不提供。
var codexModeFilterEffortValues = []string{"low", "medium", "high", "xhigh", "max"}

// codexUltraWireEfforts 是看不到 Ultra 换档记录时（WebSocket 增量帧），顶层档位可能取到的 Ultra 实发值。
var codexUltraWireEfforts = []string{"xhigh", "max"}

// codexEffortUpdateModels 是 codex-rs 0.178 模型清单里 supports_reasoning_effort_updates 为 true 的模型：客户端在这些
// 模型上用 configuration_update 换档，顶层档位停在启动后第一次请求定下的那一档。其它模型不发换档记录，网关也不补，
// 顶层档位就是本轮的档位。请求里出现过换档记录时，不论模型都按支持处理。
var codexEffortUpdateModels = []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra"}

// codexTopEffortPaths 是请求顶层档位可能所在的字段。
var codexTopEffortPaths = []string{"reasoning.effort", "reasoning_effort"}

// NormalizeCodexModeFilterEffort 校验分组选的转发档位；空串表示用默认档位。
func NormalizeCodexModeFilterEffort(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	value := NormalizeMaxReasoningEffort(raw)
	if slices.Contains(codexModeFilterEffortValues, value) {
		return value, nil
	}
	return "", fmt.Errorf("codex mode filter reasoning effort %q is not supported; allowed values: %s",
		raw, strings.Join(codexModeFilterEffortValues, ", "))
}

// CodexModeFilter 是分组上的 Codex Ultra / Persistent / Goal 过滤开关。
type CodexModeFilter struct {
	Ultra      bool
	Persistent bool
	// UltraEffort 是 Ultra 改发的档位：分组选的转发档位（默认 xhigh）；分组推理上限更低时取上限。
	UltraEffort string
	// PersistentEffort 是 Persistent 改发的档位：分组选的转发档位（默认 medium）；分组推理上限更低时取上限。
	PersistentEffort string
	// Goal 过滤目标续跑；GoalEffort 是续跑时最高的转发档位（默认 medium），分组推理上限更低时取上限。
	Goal       bool
	GoalEffort string
	// ceiling 是分组的推理上限（规范化后），没有上限时为空。
	ceiling string
}

// CodexModeFilterForGroup 读取分组的过滤开关；只有 OpenAI 与组合分组会接 Codex 请求。
func CodexModeFilterForGroup(group *Group) CodexModeFilter {
	if group == nil || !groupSupportsOpenAIFast(group.Platform) {
		return CodexModeFilter{}
	}
	filter := CodexModeFilter{Ultra: group.CodexFilterUltra, Persistent: group.CodexFilterPersistent, Goal: group.CodexFilterGoal}
	if _, ok := reasoningEffortRank(group.MaxReasoningEffort); ok {
		filter.ceiling = NormalizeMaxReasoningEffort(group.MaxReasoningEffort)
	}
	if filter.Ultra {
		filter.UltraEffort = codexEffortWithinCeiling(codexModeFilterTarget(group.CodexFilterUltraEffort, codexDefaultUltraEffort), group.MaxReasoningEffort)
	}
	if filter.Persistent {
		filter.PersistentEffort = codexEffortWithinCeiling(codexModeFilterTarget(group.CodexFilterPersistentEffort, codexDefaultPersistentEffort), group.MaxReasoningEffort)
	}
	if filter.Goal {
		filter.GoalEffort = codexEffortWithinCeiling(codexModeFilterTarget(group.CodexFilterGoalEffort, codexDefaultGoalEffort), group.MaxReasoningEffort)
	}
	return filter
}

// codexModeFilterTarget 返回分组选的转发档位；没选或存了不认识的值时用默认档位（保存时已校验）。
func codexModeFilterTarget(configured, fallback string) string {
	if value, err := NormalizeCodexModeFilterEffort(configured); err == nil && value != "" {
		return value
	}
	return fallback
}

// codexEffortWithinCeiling 返回 target 与分组推理上限中较低的一档；没有上限时返回 target。
func codexEffortWithinCeiling(target, ceiling string) string {
	maxRank, hasMax := reasoningEffortRank(ceiling)
	targetRank, _ := reasoningEffortRank(target)
	if hasMax && maxRank < targetRank {
		return NormalizeMaxReasoningEffort(ceiling)
	}
	return target
}

// Enabled 报告是否打开了任一过滤。
func (f CodexModeFilter) Enabled() bool { return f.Ultra || f.Persistent || f.Goal }

func (f CodexModeFilter) ultraEffort() string {
	if f.UltraEffort != "" {
		return f.UltraEffort
	}
	return codexDefaultUltraEffort
}

func (f CodexModeFilter) persistentEffort() string {
	if f.PersistentEffort != "" {
		return f.PersistentEffort
	}
	return codexDefaultPersistentEffort
}

func (f CodexModeFilter) goalEffort() string {
	if f.GoalEffort != "" {
		return f.GoalEffort
	}
	return codexDefaultGoalEffort
}

// goalCapped 返回目标续跑时实际转发的档位：effort 与 Goal 转发档位中较低的一档，不会调高；
// effort 不是常规档位（如 Persistent 的 disabled）时用 Goal 的转发档位。
func (f CodexModeFilter) goalCapped(effort string) string {
	goal := f.goalEffort()
	goalRank, _ := reasoningEffortRank(goal)
	if rank, ok := reasoningEffortRank(effort); ok && rank <= goalRank {
		return effort
	}
	return goal
}

// exceedsCeiling 报告 effort 是否高于分组推理上限。
func (f CodexModeFilter) exceedsCeiling(effort string) bool {
	maxRank, hasMax := reasoningEffortRank(f.ceiling)
	rank, ok := reasoningEffortRank(effort)
	return hasMax && ok && rank > maxRank
}

// filteredTurnEffort 返回回合信息里 reasoning_effort 应改成的值；不需要改时返回空串。
func (f CodexModeFilter) filteredTurnEffort(selected string) string {
	switch strings.ToLower(strings.TrimSpace(selected)) {
	case codexReasoningEffortUltra:
		if f.Ultra {
			return f.ultraEffort()
		}
	case codexReasoningEffortPersistent:
		if f.Persistent {
			return f.persistentEffort()
		}
	}
	return ""
}

// filterTurnMetadata 改写回合信息（一段 JSON）里的 reasoning_effort，其余字段和顺序不动。
func (f CodexModeFilter) filterTurnMetadata(raw string) (string, bool) {
	selected := strings.ToLower(strings.TrimSpace(gjson.Get(raw, "reasoning_effort").String()))
	target := f.filteredTurnEffort(selected)
	// 目标续跑的回合按 Goal 的转发档位记，和实际发送的一致。
	if f.Goal && strings.EqualFold(strings.TrimSpace(gjson.Get(raw, "turn_trigger").String()), "goal") {
		if base := cmp.Or(target, selected); base != "" {
			if capped := f.goalCapped(base); capped != selected {
				target = capped
			}
		}
	}
	if target == "" {
		return raw, false
	}
	return rewriteCodexTurnMetadataTopLevel(raw, nil, func(name, value string) string {
		if name == "reasoning_effort" {
			return target
		}
		return value
	})
}

// ApplyCodexModeFilterToHeader 改写入站请求头里的回合信息。转发白名单、WebSocket 握手和网页搜索
// 都直接读这个请求头，所以要在请求入口改一次。
func ApplyCodexModeFilterToHeader(h http.Header, filter CodexModeFilter) bool {
	if h == nil || !filter.Enabled() {
		return false
	}
	raw := strings.TrimSpace(h.Get(codexTurnMetadataHeader))
	if raw == "" {
		return false
	}
	next, ok := filter.filterTurnMetadata(raw)
	if !ok {
		return false
	}
	h.Set(codexTurnMetadataHeader, next)
	return true
}

// ApplyCodexModeFilter 按分组开关改写一份 Responses 请求体（带完整历史的 HTTP 请求）。
// 只改需要改的那几段，其余字节原样保留；没有可改的内容时返回原切片和 false。重复执行结果不变。
func ApplyCodexModeFilter(body []byte, filter CodexModeFilter) ([]byte, bool) {
	return applyCodexModeFilter(body, filter, nil)
}

// applyCodexModeFilter 是 ApplyCodexModeFilter 的实现。chain 不为空时（WebSocket 的 response.create 帧）
// 从同一连接上一帧结束时的状态接着算，并记住这一帧结束时的状态。
func applyCodexModeFilter(body []byte, filter CodexModeFilter, chain *codexModeFilterChain) ([]byte, bool) {
	if !filter.Enabled() || len(body) == 0 {
		return body, false
	}
	// HTTP 请求带完整历史，没有相关内容时可以直接跳过；WebSocket 帧每帧都要扫描，才能记住客户端的换档。
	if chain == nil && !codexModeFilterMayApply(body, filter) {
		return body, false
	}
	root := parseRawJSONView(body)
	if !root.IsObject() {
		return body, false
	}

	var edits []codexRawEdit
	replace := func(value gjson.Result, text string) {
		if codexRawValueAt(body, value) {
			edits = append(edits, codexRawEdit{at: value.Index, size: len(value.Raw), text: text})
		}
	}

	selected, trigger := "", ""
	if turnMetadata := root.Get("client_metadata." + codexTurnMetadataHeader); turnMetadata.Type == gjson.String {
		selected = strings.ToLower(strings.TrimSpace(gjson.Get(turnMetadata.Str, "reasoning_effort").Str))
		trigger = strings.ToLower(strings.TrimSpace(gjson.Get(turnMetadata.Str, "turn_trigger").Str))
		if next, ok := filter.filterTurnMetadata(turnMetadata.Str); ok && next != turnMetadata.Str {
			replace(turnMetadata, string(appendCodexJSONString(nil, next)))
		}
	}

	input := root.Get("input")
	prevID := strings.TrimSpace(root.Get("previous_response_id").Str)
	top := codexTopEffort(root)
	start := chain.start(prevID)
	pass := codexModeFilterPass{
		filter:        filter,
		selectedUltra: selected == codexReasoningEffortUltra,
		goalTurn:      filter.Goal && trigger == "goal",
		state:         start.clone(),
	}
	goalMarkers := codexGoalMarkers{last: -1}
	if pass.goalTurn {
		goalMarkers = scanCodexGoalMarkers(input)
		// 看不到这一轮开头（接着上一帧的 WebSocket 增量帧等）时，按回合信息算作目标续跑。
		if goalMarkers.last < 0 {
			pass.state.goal = true
		}
	}
	// topEdits 是顶层档位最终要改成的值，按字段记，最后统一替换，免得同一处改两次。
	topEdits := make(map[string]string, len(codexTopEffortPaths))
	if filter.Persistent {
		for _, path := range codexTopEffortPaths {
			if effort := root.Get(path); isCodexPersistentWireEffort(effort) {
				pass.persistentContext = true
				topEdits[path] = filter.persistentEffort()
			}
		}
		pass.persistentContext = pass.persistentContext ||
			selected == codexReasoningEffortPersistent ||
			root.Get("reasoning.experimental.persistent").Exists() ||
			codexInputHasPersistentMode(input)
	}
	pass.state.updates = pass.state.updates || codexModelUsesEffortUpdates(root.Get("model").Str) || codexInputHasConfigurationUpdate(input)
	// generate=false 是客户端的预热帧，不触发采样，不补换档记录。
	prewarm := root.Get("generate").Type == gjson.False
	pass.injectAllowed = pass.state.updates && !prewarm
	pass.refreshFromTop(top)
	if prewarm {
		// 客户端启动时的预热帧按当时所选定下顶层档位（codex-rs session/startup_prewarm.rs），之后的请求沿用；
		// 带历史的预热帧也一样，与历史里第一轮选的是什么无关。这里还没扫到多代理说明，按预热帧的所选判断。
		pass.decidePin(top)
	}

	if input.IsArray() {
		items := make([]string, 0, 16)
		itemsChanged := false
		index := -1
		input.ForEach(func(_, item gjson.Result) bool {
			index++
			if isCodexModelOutputItem(item) {
				if effort := pass.endRun(); effort != "" {
					items = append(items, codexConfigurationUpdateRaw(effort))
					itemsChanged = true
				}
			} else {
				pass.runOpen = true
				if isCodexUserInputMessage(item) {
					pass.decidePin(top)
				}
				if filter.Goal {
					pass.trackGoalSegment(item, index == goalMarkers.last)
				}
			}
			next, keep, changed := pass.filterItem(item)
			itemsChanged = itemsChanged || changed
			if keep {
				items = append(items, next)
			}
			return true
		})
		if effort := pass.endRun(); effort != "" {
			items = append(items, codexConfigurationUpdateRaw(effort))
			itemsChanged = true
		}
		if itemsChanged {
			replace(input, "["+strings.Join(items, ",")+"]")
		}
	}

	// 顶层档位只改等于 Ultra 实发值的，其它档位是用户自己选的：
	//   - 用换档记录的对话从 Ultra 开始时，顶层停在 Ultra 解析出的档位，每次请求都改成转发档位，前后请求一致；
	//   - 不发换档记录的模型上，顶层就是本轮的档位，本轮是 Ultra 时改；
	//   - 其余情况顶层是对话开始时用户自己的档位，不改（Ultra 这一轮靠换档记录生效），
	//     只有它高于分组推理上限时改成上限，免得被「超过上限时拒绝」挡掉。
	if filter.Ultra {
		currentUltra := pass.inUltraSegment()
		for _, path := range codexTopEffortPaths {
			effort := root.Get(path)
			if !pass.isUltraWireEffort(effort) || strings.EqualFold(strings.TrimSpace(effort.Str), filter.ultraEffort()) {
				continue
			}
			switch {
			case pass.state.updates && pass.state.pinUltra, !pass.state.updates && currentUltra:
				topEdits[path] = filter.ultraEffort()
			case currentUltra && filter.exceedsCeiling(effort.Str):
				topEdits[path] = filter.ceiling
			}
		}
	}
	// 不发换档记录的模型上，顶层档位就是本轮的档位：本轮处在目标续跑里时降到 Goal 的转发档位。
	// 用换档记录的模型顶层停在启动时那一档，由上面补在续跑末尾的换档记录生效。
	if filter.Goal && pass.state.goal && !pass.state.updates {
		for _, path := range codexTopEffortPaths {
			effort := root.Get(path)
			value := strings.TrimSpace(effort.Str)
			if effort.Type != gjson.String || value == "" {
				continue
			}
			if capped := filter.goalCapped(cmp.Or(topEdits[path], value)); capped != value {
				topEdits[path] = capped
			}
		}
	}
	for _, path := range codexTopEffortPaths {
		if target, ok := topEdits[path]; ok {
			replace(root.Get(path), `"`+target+`"`)
		}
	}
	chain.finish(prevID, start, pass.state)

	if pass.goalTurn && !goalMarkers.continuation && !goalMarkers.compaction && input.IsArray() && !root.Get("previous_response_id").Exists() {
		// 带完整历史的目标续跑里一定有续跑说明（或压缩摘要）；没认出来说明客户端换了文字，需要更新常量。
		logger.L().Warn("openai.codex_goal_filter_text_unrecognized",
			zap.String("model", root.Get("model").Str),
		)
	}

	if filter.Ultra && selected == codexReasoningEffortUltra && !pass.ultraReplaced && pass.sawMultiAgentMode &&
		!root.Get("previous_response_id").Exists() {
		// 带完整历史的 Ultra 请求里一定有那段主动派子代理的说明；没认出来说明客户端或模型清单换了文字，需要更新常量。
		logger.L().Warn("openai.codex_ultra_filter_text_unrecognized",
			zap.String("model", root.Get("model").Str),
		)
	}

	out, changed := body, false
	if len(edits) > 0 {
		slices.SortFunc(edits, func(a, b codexRawEdit) int { return cmp.Compare(a.at, b.at) })
		size := len(body)
		for _, edit := range edits {
			size += len(edit.text) - edit.size
		}
		out = make([]byte, 0, size)
		done := 0
		for _, edit := range edits {
			out = append(append(out, body[done:edit.at]...), edit.text...)
			done = edit.at + edit.size
		}
		out = append(out, body[done:]...)
		changed = true
	}

	// 公开 Responses API 的持续模式是一段独立配置，不是 Codex 的写法，用 sjson 改即可。
	if filter.Persistent && gjson.GetBytes(out, "reasoning.experimental.persistent").Exists() {
		if next, err := dropResponsesPersistentReasoning(out, filter.persistentEffort()); err == nil {
			out, changed = next, true
		}
	}
	return out, changed
}

func dropResponsesPersistentReasoning(body []byte, effort string) ([]byte, error) {
	out, err := sjson.DeleteBytes(body, "reasoning.experimental.persistent")
	if err != nil {
		return body, err
	}
	if experimental := gjson.GetBytes(out, "reasoning.experimental"); experimental.IsObject() && len(experimental.Map()) == 0 {
		if out, err = sjson.DeleteBytes(out, "reasoning.experimental"); err != nil {
			return body, err
		}
	}
	return sjson.SetBytes(out, "reasoning.effort", effort)
}

// codexModeFilterMayApply 用字节搜索快速排除不需要解析的请求体。
func codexModeFilterMayApply(body []byte, filter CodexModeFilter) bool {
	if filter.Ultra && (bytes.Contains(body, []byte(codexReasoningEffortUltra)) ||
		bytes.Contains(body, []byte(codexProactiveMultiAgentModeMarker))) {
		return true
	}
	if filter.Persistent && (bytes.Contains(body, []byte(codexReasoningEffortPersistent)) ||
		bytes.Contains(body, []byte("disabled"))) {
		return true
	}
	if filter.Goal && bytes.Contains(body, []byte("goal")) {
		return true
	}
	return JSONMayEscapePlainASCII(body)
}

// codexRawValueAt 确认 value 的位置信息指向 body 里的原文，才能按字节替换。
func codexRawValueAt(body []byte, value gjson.Result) bool {
	end := value.Index + len(value.Raw)
	return value.Raw != "" && value.Index > 0 && end <= len(body) && string(body[value.Index:end]) == value.Raw
}

func isCodexPersistentWireEffort(effort gjson.Result) bool {
	return effort.Type == gjson.String && strings.EqualFold(strings.TrimSpace(effort.Str), "disabled")
}

// codexInputHasPersistentMode 报告 input 里是否出现过持续模式：Persistent 档的 effort 或它的说明。
// 时间提醒只在这种会话里去掉，用户自己在配置里打开的时间提醒不受影响。
func codexInputHasPersistentMode(input gjson.Result) bool {
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").Str == responsesConfigurationUpdate {
			found = isCodexPersistentWireEffort(item.Get("reasoning.effort"))
			return !found
		}
		kinds := item.Get("internal_chat_message_metadata_passthrough.content_item_kinds")
		kinds.ForEach(func(_, kind gjson.Result) bool {
			found = strings.HasPrefix(kind.Str, codexContentKindPersistentPrefix)
			return !found
		})
		if !found && !kinds.IsArray() && item.Get("role").Str == "developer" {
			item.Get("content").ForEach(func(_, part gjson.Result) bool {
				found = strings.HasPrefix(part.Get("text").Str, codexPersistentModeTag)
				return !found
			})
		}
		return !found
	})
	return found
}

// codexMultiAgentMode 是扫描 input 时最近一段多代理模式说明的种类。
type codexMultiAgentMode int

const (
	codexMultiAgentModeUnknown codexMultiAgentMode = iota
	codexMultiAgentModeExplicit
	codexMultiAgentModeProactive
)

// codexMultiAgentModeOfPart 返回一段消息内容是哪种多代理模式说明，不是说明时返回 Unknown。
// aligned 表示 kind 标记和内容一一对应；没有标记的客户端只认 developer 消息。
func codexMultiAgentModeOfPart(kind string, aligned, developer bool, text gjson.Result) codexMultiAgentMode {
	if kind != codexContentKindMultiAgentMode &&
		(aligned || !developer || text.Type != gjson.String || !strings.Contains(text.Str, codexMultiAgentModeTag)) {
		return codexMultiAgentModeUnknown
	}
	if strings.Contains(text.Str, codexProactiveMultiAgentModeMarker) {
		return codexMultiAgentModeProactive
	}
	return codexMultiAgentModeExplicit
}

// codexInputMultiAgentMode 返回 input 里最近一段多代理模式说明的种类。
func codexInputMultiAgentMode(input gjson.Result) codexMultiAgentMode {
	mode := codexMultiAgentModeUnknown
	if !input.IsArray() {
		return mode
	}
	input.ForEach(func(_, item gjson.Result) bool {
		if itemType := item.Get("type").Str; itemType != "" && itemType != "message" {
			return true
		}
		content := item.Get("content")
		if !content.IsArray() {
			return true
		}
		parts := content.Array()
		kinds := item.Get("internal_chat_message_metadata_passthrough.content_item_kinds").Array()
		aligned := len(kinds) == len(parts)
		developer := item.Get("role").Str == "developer"
		for i, part := range parts {
			kind := ""
			if aligned {
				kind = kinds[i].Str
			}
			if next := codexMultiAgentModeOfPart(kind, aligned, developer, part.Get("text")); next != codexMultiAgentModeUnknown {
				mode = next
			}
		}
		return true
	})
	return mode
}

// codexModeFilterState 是扫描到某个位置时的档位状态。WebSocket 增量帧从同一连接上一帧结束时的状态接着算。
type codexModeFilterState struct {
	// known：起点可信。带完整历史的请求从顶层档位算起；接不上上一帧的增量帧只能拿本帧顶层档位估计。
	known bool
	// mode：客户端原文里最近一段多代理说明的种类。
	mode codexMultiAgentMode
	// clientEffort / sentEffort：客户端那边与转发后上游那边当前生效的档位，即最后一条换档记录，没有时为顶层档位。
	// clientUpdated / sentUpdated：这段对话里是否出现过客户端的换档记录、是否转发过换档记录（含网关补的）；
	// 没有时生效档位就是本次请求的顶层档位。
	clientEffort  string
	sentEffort    string
	clientUpdated bool
	sentUpdated   bool
	// pinDecided / pinUltra：是否已经知道顶层档位是在哪一处定下的（预热帧，没有预热时为对话第一轮的用户输入），
	// 以及定下时选的是不是 Ultra。是 Ultra 时顶层档位停在 Ultra 解析出的那一档，每次请求都改成转发档位。
	pinDecided bool
	pinUltra   bool
	// updates：这段对话用 configuration_update 换档（模型支持，或出现过换档记录）。
	updates bool
	// ultraWire：Ultra 换档记录改写前的值，即这个模型上 Ultra 的实发档位。
	ultraWire []string
	// goal：处在目标续跑里（续跑说明之后、下一次用户操作之前）。
	goal bool
}

func (s codexModeFilterState) clone() codexModeFilterState {
	s.ultraWire = slices.Clone(s.ultraWire)
	return s
}

// codexModeFilterChain 记住一条 WebSocket 连接上前一帧扫描完的状态。官方客户端只在上一帧的回复完整结束后才发增量帧
// （previous_response_id 指向上一帧的回复），失败或换了连接后改发完整历史，所以按连接记一份即可；
// 同一个 previous_response_id 再发一次（重试）时，从上一帧开始前的状态算。钩子按连接创建，帧按顺序处理，不需要加锁。
type codexModeFilterChain struct {
	has           bool
	prevID        string
	before, after codexModeFilterState
	// holdNext：下一帧是网关自己按上游失败重放的当前回合（内容已经过滤过），不覆盖记住的状态。
	holdNext bool
}

// start 返回本帧的起点状态：带完整历史的请求从头算；增量帧接着同一连接上一帧结束时的状态，
// 接不上时起点不可信（known=false）。
func (c *codexModeFilterChain) start(prevID string) codexModeFilterState {
	if prevID != "" && c != nil && c.has {
		if c.prevID != "" && prevID == c.prevID {
			return c.before
		}
		return c.after
	}
	return codexModeFilterState{known: prevID == ""}
}

// finish 记住本帧开始前与结束时的状态。
func (c *codexModeFilterChain) finish(prevID string, before, after codexModeFilterState) {
	if c == nil {
		return
	}
	if c.holdNext {
		c.holdNext = false
		return
	}
	c.has, c.prevID, c.before, c.after = true, prevID, before.clone(), after.clone()
}

type codexModeFilterPass struct {
	filter            CodexModeFilter
	persistentContext bool
	ultraReplaced     bool
	sawMultiAgentMode bool
	selectedUltra     bool
	// goalTurn：打开了 Goal 过滤，且本次请求是目标续跑的回合（回合信息 turn_trigger=goal）。
	goalTurn bool

	state codexModeFilterState
	// injectAllowed：可以在一段输入末尾补换档记录。
	injectAllowed bool
	// runOpen：正处在一段客户端输入里（还没遇到下一条模型输出）。
	runOpen bool
}

// codexModeFilterChainState 返回这条连接的过滤状态；没开过滤时返回 nil。
func (h *OpenAIWSIngressHooks) codexModeFilterChainState() *codexModeFilterChain {
	if h == nil || !h.CodexModeFilter.Enabled() {
		return nil
	}
	if h.codexModeFilterChain == nil {
		h.codexModeFilterChain = &codexModeFilterChain{}
	}
	return h.codexModeFilterChain
}

// holdCodexModeFilterChainForRetry 标记下一帧是网关按上游失败重放的当前回合：它带的是已经过滤过的完整历史，
// 照常过滤（结果不变），但不覆盖连接上记住的客户端状态，客户端之后的增量帧仍从原来那一帧结束时的状态接着算。
func (h *OpenAIWSIngressHooks) holdCodexModeFilterChainForRetry() {
	if chain := h.codexModeFilterChainState(); chain != nil {
		chain.holdNext = true
	}
}

// codexTopEffort 返回请求顶层档位的原文（去掉首尾空白）。
func codexTopEffort(root gjson.Result) string {
	for _, path := range codexTopEffortPaths {
		if effort := root.Get(path); effort.Type == gjson.String && strings.TrimSpace(effort.Str) != "" {
			return strings.TrimSpace(effort.Str)
		}
	}
	return ""
}

// codexModelUsesEffortUpdates 报告客户端在这个模型上是否用 configuration_update 换档。
func codexModelUsesEffortUpdates(model string) bool {
	return slices.Contains(codexEffortUpdateModels, strings.ToLower(strings.TrimSpace(model)))
}

func codexInputHasConfigurationUpdate(input gjson.Result) bool {
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		found = item.Get("type").Str == responsesConfigurationUpdate
		return !found
	})
	return found
}

// isCodexModelOutputItem 报告条目是不是模型的输出（回答、思考、工具调用）。客户端在一段输入末尾、
// 模型开始输出之前追加换档记录，网关补的换档记录也放在这个位置。
func isCodexModelOutputItem(item gjson.Result) bool {
	switch itemType := item.Get("type").Str; itemType {
	case "", "message":
		return item.Get("role").Str == "assistant"
	case "reasoning":
		return true
	default:
		return strings.HasSuffix(itemType, "_call")
	}
}

// isCodexUserInputMessage 报告条目是不是用户这一轮的输入：kind 以 user. 开头（文字、图片等）；
// 没有 kind 标记的客户端按 user 角色的消息算。环境信息等客户端自己写的 user 消息 kind 不是 user.*。
func isCodexUserInputMessage(item gjson.Result) bool {
	if itemType := item.Get("type").Str; (itemType != "" && itemType != "message") || item.Get("role").Str != "user" {
		return false
	}
	kinds := item.Get("internal_chat_message_metadata_passthrough.content_item_kinds")
	if !kinds.IsArray() {
		return true
	}
	found := false
	kinds.ForEach(func(_, kind gjson.Result) bool {
		found = strings.HasPrefix(kind.Str, "user.")
		return !found
	})
	return found
}

// codexConfigurationUpdateRaw 按官方客户端的写法生成一条换档记录。
func codexConfigurationUpdateRaw(effort string) string {
	return `{"type":"` + responsesConfigurationUpdate + `","reasoning":{"effort":` + string(appendCodexJSONString(nil, effort)) + `}}`
}

// isUltraWireEffort 报告顶层档位是否等于 Ultra 的实发值；还没看到 Ultra 换档记录时按 xhigh / max 判断。
func (p *codexModeFilterPass) isUltraWireEffort(effort gjson.Result) bool {
	if effort.Type != gjson.String {
		return false
	}
	return p.isUltraWireValue(effort.Str)
}

func (p *codexModeFilterPass) isUltraWireValue(raw string) bool {
	value := strings.ToLower(strings.TrimSpace(raw))
	if len(p.state.ultraWire) > 0 {
		return slices.Contains(p.state.ultraWire, value)
	}
	return slices.Contains(codexUltraWireEfforts, value)
}

// inUltraSegment 报告当前位置是否处在 Ultra 段：最近一段多代理说明是主动派子代理；
// WebSocket 增量帧里看不到前面的说明时，按本轮所选判断。
func (p *codexModeFilterPass) inUltraSegment() bool {
	switch p.state.mode {
	case codexMultiAgentModeProactive:
		return true
	case codexMultiAgentModeUnknown:
		return p.selectedUltra
	}
	return false
}

// decidePin 在定下顶层档位的那次请求处（预热帧，或对话第一轮的用户输入）判断顶层是不是 Ultra 定的；
// 是的话顶层会改成转发档位。
func (p *codexModeFilterPass) decidePin(top string) {
	if p.state.pinDecided || !p.state.known {
		return
	}
	p.state.pinDecided = true
	p.state.pinUltra = p.filter.Ultra && p.inUltraSegment()
	p.refreshFromTop(top)
}

// refreshFromTop 在这段对话还没有换档记录时，用本次请求的顶层档位作为生效档位（转发侧取改写后的值）。
func (p *codexModeFilterPass) refreshFromTop(top string) {
	if !p.state.clientUpdated {
		p.state.clientEffort = top
	}
	if !p.state.sentUpdated {
		p.state.sentEffort = p.forwardedTop(top)
	}
}

// forwardedTop 返回顶层档位转发出去的值，只算会决定上游生效档位的两种改写：Persistent 的 disabled，
// 以及用换档记录的对话从 Ultra 开始时停在 Ultra 实发值的顶层。
func (p *codexModeFilterPass) forwardedTop(top string) string {
	switch {
	case p.filter.Persistent && strings.EqualFold(top, "disabled"):
		return p.filter.persistentEffort()
	case p.filter.Ultra && p.state.updates && p.state.pinUltra && p.isUltraWireValue(top):
		return p.filter.ultraEffort()
	}
	return top
}

// desiredEffort 返回当前这段输入在上游应当生效的档位：Ultra 段用转发档位，客户端处在 Persistent 时用 Persistent 的
// 转发档位，其余跟客户端一致；处在目标续跑里时再降到 Goal 的转发档位（不调高）。第二个返回值报告是不是 Ultra 段。
func (p *codexModeFilterPass) desiredEffort() (string, bool) {
	effort, ultra := p.state.clientEffort, false
	switch {
	case p.filter.Ultra && p.inUltraSegment():
		effort, ultra = p.filter.ultraEffort(), true
	case p.filter.Persistent && strings.EqualFold(effort, "disabled"):
		effort = p.filter.persistentEffort()
	}
	if p.filter.Goal && p.state.goal && effort != "" {
		effort = p.filter.goalCapped(effort)
	}
	return effort, ultra
}

// trackGoalSegment 按条目更新是否处在目标续跑里：续跑说明开始，用户消息或 /goal 设定、修改结束。
// 压缩会把之前的续跑说明一起换成摘要：本次是目标续跑的回合时，最后一处压缩之后算作续跑。
func (p *codexModeFilterPass) trackGoalSegment(item gjson.Result, lastMarker bool) {
	if isCodexCompactionItem(item) {
		if lastMarker && p.goalTurn {
			p.state.goal = true
		}
		return
	}
	if !isCodexUserRoleMessage(item) {
		return
	}
	switch classifyCodexUserMessage(item) {
	case codexMessageGoalContinuation:
		p.state.goal = true
	case codexMessageHuman, codexMessageUserGoal:
		p.state.goal = false
	case codexMessageCompactionSummary:
		if lastMarker && p.goalTurn {
			p.state.goal = true
		}
	}
}

// codexGoalMarkers 是 input 里最后一处「一轮开头」（用户消息、/goal 设定或修改、续跑说明、压缩）的位置，
// 以及有没有续跑说明和压缩。
type codexGoalMarkers struct {
	last         int
	continuation bool
	compaction   bool
}

func scanCodexGoalMarkers(input gjson.Result) codexGoalMarkers {
	markers := codexGoalMarkers{last: -1}
	index := -1
	input.ForEach(func(_, item gjson.Result) bool {
		index++
		if isCodexCompactionItem(item) {
			markers.last, markers.compaction = index, true
			return true
		}
		if !isCodexUserRoleMessage(item) {
			return true
		}
		switch classifyCodexUserMessage(item) {
		case codexMessageGoalContinuation:
			markers.last, markers.continuation = index, true
		case codexMessageCompactionSummary:
			markers.last, markers.compaction = index, true
		case codexMessageHuman, codexMessageUserGoal:
			markers.last = index
		}
		return true
	})
	return markers
}

// convertCodexGoalContinuation 把目标续跑说明换成「当作这一轮的普通请求处理」的说明，外层标签原样保留。
func convertCodexGoalContinuation(text string) (string, bool) {
	header, rest, ok := strings.Cut(text, "\n")
	if !ok || !strings.HasPrefix(header, codexInternalContextPrefix) || !strings.HasSuffix(header, codexGoalSourceAttr) ||
		!strings.HasPrefix(strings.TrimSpace(rest), codexGoalContinuationText) {
		return text, false
	}
	out := header + "\n" + codexGoalConvertedBody
	if at := strings.LastIndex(rest, codexInternalContextClosingTag); at >= 0 {
		out += "\n" + rest[at:]
	}
	return out, true
}

// endRun 在一段客户端输入结束（下一条模型输出之前，或 input 末尾）时调用，返回要补在这段末尾的换档档位；
// 上游生效的档位已经是该用的档位时返回空串。起点不可信时只补 Ultra 段：不知道上游停在哪一档，宁可多补一条相同的。
func (p *codexModeFilterPass) endRun() string {
	if !p.runOpen {
		return ""
	}
	p.runOpen = false
	if !p.injectAllowed {
		return ""
	}
	desired, ultra := p.desiredEffort()
	if desired == "" || (!p.state.known && !ultra) || strings.EqualFold(desired, p.state.sentEffort) {
		return ""
	}
	p.state.sentEffort, p.state.sentUpdated = desired, true
	return desired
}

// filterItem 返回条目的新原文、是否保留，以及是否有改动。
func (p *codexModeFilterPass) filterItem(item gjson.Result) (string, bool, bool) {
	itemType := item.Get("type").Str
	if itemType == responsesConfigurationUpdate {
		effort := item.Get("reasoning.effort")
		value := strings.TrimSpace(effort.Str)
		persistentUpdate := isCodexPersistentWireEffort(effort)
		// Ultra 段里的换档记录都属于 Ultra，按位置认，不看它的值：不同模型上 Ultra 发 xhigh 或 max。
		ultraUpdate := p.filter.Ultra && !persistentUpdate && effort.Type == gjson.String && value != "" && p.inUltraSegment()
		target := ""
		switch {
		case p.filter.Persistent && persistentUpdate:
			target = p.filter.persistentEffort()
		case ultraUpdate:
			if wire := strings.ToLower(value); !slices.Contains(p.state.ultraWire, wire) {
				p.state.ultraWire = append(p.state.ultraWire, wire)
			}
			target = p.filter.ultraEffort()
		}
		if effort.Type == gjson.String && value != "" {
			p.state.updates, p.state.clientUpdated, p.state.sentUpdated = true, true, true
			p.state.clientEffort, p.state.sentEffort = value, cmp.Or(target, value)
		}
		if target != "" && effort.Str != target {
			if next, err := sjson.Set(item.Raw, "reasoning.effort", target); err == nil {
				return next, true, true
			}
		}
		return item.Raw, true, false
	}
	if itemType != "" && itemType != "message" {
		return item.Raw, true, false
	}
	return p.filterMessage(item)
}

func (p *codexModeFilterPass) filterMessage(item gjson.Result) (string, bool, bool) {
	content := item.Get("content")
	if !content.IsArray() {
		return item.Raw, true, false
	}
	parts := content.Array()
	metadata := item.Get("internal_chat_message_metadata_passthrough")
	kinds := metadata.Get("content_item_kinds").Array()
	aligned := len(kinds) == len(parts)
	developer := item.Get("role").Str == "developer"
	user := item.Get("role").Str == "user"

	dropped := make([]bool, len(parts))
	rewritten := make([]string, len(parts))
	anyDropped, changed := false, false
	for j, part := range parts {
		kind := ""
		if aligned {
			kind = kinds[j].Str
		}
		text := part.Get("text")
		// 按改写前的原文记下这段多代理说明的种类，后面的换档记录据此判断是否属于 Ultra。
		if mode := codexMultiAgentModeOfPart(kind, aligned, developer, text); mode != codexMultiAgentModeUnknown {
			p.sawMultiAgentMode = true
			p.state.mode = mode
		}
		if p.filter.Persistent && p.isPersistentModePart(kind, developer, text) {
			dropped[j], anyDropped, changed = true, true, true
			continue
		}
		// 只改客户端自己写的多代理说明；用户在对话里贴的同样文字 kind 是 user.text，不动。
		if p.filter.Ultra && text.Type == gjson.String && (kind == codexContentKindMultiAgentMode || (!aligned && developer)) {
			if next, ok := replaceCodexProactiveMultiAgentMode(text.Str); ok {
				if raw, err := sjson.SetRaw(part.Raw, "text", string(appendCodexJSONString(nil, next))); err == nil {
					rewritten[j], changed = raw, true
					p.ultraReplaced = true
				}
			}
		}
		// 目标续跑说明是客户端写的 user 消息；用户自己发的同样文字 kind 是 user.*，不动。
		if p.filter.Goal && user && text.Type == gjson.String && !strings.HasPrefix(kind, "user.") {
			if next, ok := convertCodexGoalContinuation(text.Str); ok {
				if raw, err := sjson.SetRaw(part.Raw, "text", string(appendCodexJSONString(nil, next))); err == nil {
					rewritten[j], changed = raw, true
				}
			}
		}
	}
	if !changed {
		return item.Raw, true, false
	}

	keptParts := make([]string, 0, len(parts))
	for j, part := range parts {
		switch {
		case dropped[j]:
		case rewritten[j] != "":
			keptParts = append(keptParts, rewritten[j])
		default:
			keptParts = append(keptParts, part.Raw)
		}
	}
	if len(keptParts) == 0 {
		return "", false, true
	}
	next, err := sjson.SetRaw(item.Raw, "content", "["+strings.Join(keptParts, ",")+"]")
	if err != nil {
		return item.Raw, true, false
	}
	if anyDropped {
		// content_item_kinds / content_item_metadata 与 content 按下标一一对应，删掉的片段要一起删。
		for _, path := range []string{"content_item_kinds", "content_item_metadata"} {
			values := metadata.Get(path).Array()
			if len(values) != len(parts) {
				continue
			}
			kept := make([]string, 0, len(keptParts))
			for j, value := range values {
				if !dropped[j] {
					kept = append(kept, value.Raw)
				}
			}
			if next, err = sjson.SetRaw(next, "internal_chat_message_metadata_passthrough."+path, "["+strings.Join(kept, ",")+"]"); err != nil {
				return item.Raw, true, false
			}
		}
	}
	return next, true, true
}

// isPersistentModePart 判断一段内容是否属于持续模式：说明与撤销说明、预算与截止时间、持续模式打开的时间提醒。
func (p *codexModeFilterPass) isPersistentModePart(kind string, developer bool, text gjson.Result) bool {
	switch {
	case strings.HasPrefix(kind, codexContentKindPersistentPrefix):
		return true
	case kind == codexContentKindCurrentTime:
		return p.persistentContext
	case kind != "":
		return false
	}
	// 没有 kind 标记的客户端：只认 developer 消息里客户端写出的固定开头。
	if !developer || text.Type != gjson.String {
		return false
	}
	s := text.Str
	switch {
	case strings.HasPrefix(s, codexPersistentModeTag), s == codexPersistentBudgetRetiredText:
		return true
	case strings.HasPrefix(s, codexCurrentTimeReminderTag):
		return p.persistentContext
	case strings.HasPrefix(s, "<developer_instructions>") && strings.Contains(s, codexPersistentBudgetDeadlineText):
		return p.persistentContext
	}
	return false
}

// replaceCodexProactiveMultiAgentMode 把主动派子代理的说明句换成官方其它档位发送的说明句。
func replaceCodexProactiveMultiAgentMode(text string) (string, bool) {
	for _, proactive := range codexProactiveMultiAgentModeTexts {
		if strings.Contains(text, proactive) {
			return strings.ReplaceAll(text, proactive, codexExplicitMultiAgentModeText), true
		}
	}
	return text, false
}

// appendCodexJSONString 按官方客户端（Rust serde_json）的规则写出 JSON 字符串：只转义引号、反斜杠和控制字符，
// 不像 Go 的 encoding/json 那样把 < > & 写成 \u003c 等，改写后的片段与客户端原文的写法一致。
func appendCodexJSONString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, s[start:i]...)
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		}
		start = i + 1
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}
