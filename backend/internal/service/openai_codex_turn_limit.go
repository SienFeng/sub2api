package service

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 单轮时长上限（分组开关）：从用户最近一次操作算起，同一轮干得太久时让模型自己总结收尾。
//
// 用户在普通对话里写「持续两小时」，模型会在同一轮里一直调工具，Ultra / Persistent / Goal 过滤和排队都管不到。
// 到点后网关在转发的请求末尾加一句收尾要求，并改用较低的档位；加过之后又来了 codexTurnLimitGraceRequests 次请求
// 还没结束，就换成更明确的措辞，要求不再调工具、直接总结。不用 tool_choice=none 硬拦：2026-12-23 真实上游实测，
// 想调工具的模型被禁后会一直产出推理条目、几分钟都不结束，白白消耗额度。
// 目标（Goal）超时后又自动开新一轮时，让客户端把目标设为已暂停，用户恢复目标或发话即可接着做。
// 开始要求总结后被用户配置的 Stop hook 拉回来 codexTurnLimitHookResumes 次的，只保留较低的档位，不再要求总结，避免反复总结。
// 不拒绝请求，也不回写死的文字；加的内容只在发往上游的请求里，客户端的历史里没有，用户再发话就重新计时。

const (
	CodexTurnLimitDefaultMinutes = 30
	CodexTurnLimitMinMinutes     = 5
	CodexTurnLimitMaxMinutes     = 1440

	codexDefaultTurnLimitEffort = "low"
	// codexTurnLimitGraceRequests 是第一次要求收尾之后，再来多少次请求还用原来的措辞。
	codexTurnLimitGraceRequests = 3
	// codexTurnLimitHookResumes 是要求收尾后被 Stop hook 拉回来多少次就不再要求。只拦一次的 hook 很常见，不能一次就放开。
	codexTurnLimitHookResumes = 2

	codexTurnWrapUpText       = `完成当前这一步后，向用户总结已完成的内容、未完成的内容和需要用户补充的材料，并告诉用户回复"继续"即可接着做，然后结束本轮。`
	codexTurnWrapUpInsistText = `现在不要再调用任何工具，也不要继续推进任务。直接用一条消息向用户总结已完成的内容、未完成的内容和需要用户补充的材料，并告诉用户回复"继续"即可接着做，然后结束本轮。`
)

// CodexTurnLimitTracker 记下每条对话这一轮从什么时候开始。只在本进程内记录：网关重启后从下一次请求重新计时。
type CodexTurnLimitTracker struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]*codexTurnLimitEntry
	sweep   time.Time
}

type codexTurnLimitEntry struct {
	start time.Time
	seen  time.Time
	// turnID / window / marker 是上一次请求的回合、上下文窗口和最近一次用户操作，用来判断用户有没有再次操作。
	turnID string
	window string
	marker string
	// wrapUps 是 wrapUpFor 开始的这一轮里已经要求收尾的请求数；lastInput 用来认出断线重发的同一请求。
	wrapUps   int
	wrapUpFor time.Time
	lastInput [sha256.Size]byte
	// hooksAtWrap 是开始要求收尾时已有的 Stop hook 次数；之后又增加 codexTurnLimitHookResumes 次时 hookResumed 为真，这一轮不再要求收尾。
	hooksAtWrap int
	hookResumed bool
}

// NewCodexTurnLimitTracker 创建计时表；ttl 内没有新请求的对话会被清掉。
func NewCodexTurnLimitTracker(ttl time.Duration) *CodexTurnLimitTracker {
	return &CodexTurnLimitTracker{ttl: ttl, entries: make(map[string]*codexTurnLimitEntry)}
}

// codexTurnLimitObservation 是一次请求里与计时有关的内容。
type codexTurnLimitObservation struct {
	key string
	// rootKey 非空表示这是子代理：按主对话的开始时间算，自己不重新计时。
	rootKey string
	turnID  string
	window  string
	marker  string
	// goal 表示目标自动续跑的回合，不算用户操作；markerFresh 表示最近一次用户操作之后还没有模型输出。
	goal        bool
	markerFresh bool
	// afterCompaction 表示最近一次用户操作排在压缩摘要之后；hooks 是那之后 Stop hook 不让结束的次数。
	afterCompaction bool
	hooks           int
	input           string
}

// codexTurnHookResumed 是 observe 的一种返回值：已经要求过收尾，又一再被 Stop hook 拉回来继续。
const codexTurnHookResumed = -1

// observe 返回这一轮已经用掉的时间；超过 limit 时一并返回这是第几次要求收尾（从 1 起）或 codexTurnHookResumed，
// 没超过时为 0。
func (t *CodexTurnLimitTracker) observe(o codexTurnLimitObservation, limit time.Duration, now time.Time) (time.Duration, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.sweep) > t.ttl {
		for key, entry := range t.entries {
			if now.Sub(entry.seen) > t.ttl {
				delete(t.entries, key)
			}
		}
		t.sweep = now
	}
	entry := t.entries[o.key]
	switch {
	case entry == nil:
		entry = &codexTurnLimitEntry{start: now, turnID: o.turnID, window: o.window, marker: o.marker}
		t.entries[o.key] = entry
	case o.rootKey == "":
		newTurn := !o.goal && o.turnID != "" && o.turnID != entry.turnID
		// 刚压缩完的请求里，保留下来的旧用户消息之后也没有模型输出，不能当成用户刚发的话；它们都排在压缩摘要之前。
		// 换了窗口时不比较 marker：恢复目标的文字每次都一样，上一次的又可能被压缩去掉了。
		steered := o.markerFresh && (o.window == entry.window && o.marker != entry.marker || o.window != entry.window && o.afterCompaction)
		if newTurn || steered {
			entry.start = now
		}
		if !o.goal {
			entry.turnID = o.turnID
		}
		entry.window, entry.marker = o.window, o.marker
	}
	entry.seen = now

	start := entry.start
	if root := t.entries[o.rootKey]; o.rootKey != "" && root != nil {
		start = root.start
		root.seen = now
	}
	elapsed := now.Sub(start)
	if elapsed < limit {
		return elapsed, 0
	}
	if !entry.wrapUpFor.Equal(start) {
		entry.wrapUps, entry.wrapUpFor, entry.hooksAtWrap, entry.hookResumed = 0, start, o.hooks, false
	}
	if entry.hookResumed = entry.hookResumed || o.hooks >= entry.hooksAtWrap+codexTurnLimitHookResumes; entry.hookResumed {
		return elapsed, codexTurnHookResumed
	}
	if input := sha256.Sum256([]byte(o.input)); entry.wrapUps == 0 || input != entry.lastInput {
		entry.wrapUps++
		entry.lastInput = input
	}
	return elapsed, entry.wrapUps
}

// size 返回当前记录的对话数（测试用）。
func (t *CodexTurnLimitTracker) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// codexUserActionMarker 标识最近一次用户操作（发话、设定或恢复目标）：带上次数，连发两次一样的话也能分开。
func codexUserActionMarker(items []gjson.Result) string {
	count, last := 0, ""
	for _, item := range items {
		if !isCodexUserRoleMessage(item) {
			continue
		}
		switch classifyCodexUserMessage(item) {
		case codexMessageHuman, codexMessageUserGoal:
			count++
			last = item.Get("content").Raw
		}
	}
	return fmt.Sprintf("%d:%x", count, sha256.Sum256([]byte(last)))
}

// applyCodexTurnLimit 在 decision 已定为照常转发之后套用单轮时长上限，需要收尾时改写 decision.Body 和请求头里的回合信息。
func applyCodexTurnLimit(guard CodexAutomationGuard, req CodexGuardRequest, decision *CodexGuardDecision) {
	if guard.TurnLimit <= 0 || req.Turns == nil || req.Compact {
		return
	}
	input := gjson.GetBytes(req.Body, "input")
	if !input.IsArray() {
		return
	}
	header := req.Header
	if header == nil {
		header = http.Header{}
	}
	turn := readCodexGuardTurnContext(req.Body, header)
	if !turn.codex || turn.ambiguous || !turn.isMainTurn() || turn.threadID == "" {
		return
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	items := input.Array()
	scan := scanCodexGuardInput(items)
	observation := codexTurnLimitObservation{
		key:             codexGuardWindowKey(req.APIKeyID, turn.threadID),
		turnID:          turn.turnID,
		window:          turn.window,
		marker:          codexUserActionMarker(items),
		goal:            turn.trigger == "goal",
		markerFresh:     scan.humanMarkerFresh,
		afterCompaction: scan.humanAfterCompaction,
		hooks:           scan.hookPrompts,
		input:           input.Raw,
	}
	if turn.subagent == "collab_spawn" {
		observation.rootKey = codexGuardWindowKey(req.APIKeyID, turn.threadKey)
	}
	elapsed, wrapUps := req.Turns.observe(observation, guard.TurnLimit, now)
	decision.TurnElapsed = elapsed
	if wrapUps == 0 {
		return
	}
	// 目标没完成时客户端每结束一轮就自动再开一轮，只要求总结会变成一轮接一轮地总结。所以超时后新开的续跑回合改为
	// 让客户端把目标设为已暂停；暂停过仍在续跑（客户端没接受），就照常转发，不和它来回空转。
	// 目标已经暂停、只是这一轮被 Stop hook 拉回来的，和普通回合一样往下收尾。
	if observation.goal && turn.subagent == "" && !scan.goalPaused {
		if scan.pauseAttempted {
			decision.PauseRetried = !decision.PauseFailed
			return
		}
		if scan.goalTurnFresh && canSynthesizeCodexGuardReply(req.Body, turn) {
			decision.Action, decision.Reason = CodexGuardReplyGoalPause, CodexGuardReasonGoalTurnLimit
			return
		}
	}
	insist := wrapUps > codexTurnLimitGraceRequests+1
	effort := codexTurnWrapUpEffort(decision.Body, guard.TurnLimitEffort)
	note := codexTurnWrapUpText
	switch {
	case wrapUps == codexTurnHookResumed:
		note = ""
	case insist:
		note = codexTurnWrapUpInsistText
	}
	body, err := applyCodexTurnWrapUp(decision.Body, note, effort)
	if err != nil {
		return
	}
	syncCodexTurnMetadataHeaderEffort(req.Header, effort)
	decision.Body, decision.WrapUp, decision.WrapUpInsisted = body, note != "", insist
}

// codexTurnWrapUpEffort 返回收尾时要改成的档位，只降不升；不用改时返回空串。
func codexTurnWrapUpEffort(body []byte, target string) string {
	current := strings.ToLower(cmp.Or(codexFrameTurnWireEffort(body), codexTopEffort(gjson.ParseBytes(body))))
	if slices.Contains([]string{"none", "minimal"}, current) {
		return ""
	}
	targetRank, ok := reasoningEffortRank(target)
	if !ok {
		return ""
	}
	if rank, ok := reasoningEffortRank(current); ok && rank <= targetRank {
		return ""
	}
	return target
}

// applyCodexTurnWrapUp 在 input 末尾加上收尾要求 text（为空时不加）；effort 非空时把这次请求改成该档位。
// 原有条目一个字节都不动：长对话的提示缓存按前缀命中。
func applyCodexTurnWrapUp(body []byte, text, effort string) ([]byte, error) {
	root := gjson.ParseBytes(body)
	out, err := body, error(nil)
	if text != "" {
		note := `{"type":"message","role":"developer","content":[{"type":"input_text","text":` +
			string(appendCodexJSONString(nil, text)) + `}]}`
		if out, err = sjson.SetRawBytes(body, "input.-1", []byte(note)); err != nil {
			return nil, err
		}
	}
	if effort != "" {
		if codexModelUsesEffortUpdates(root.Get("model").Str) || codexInputHasConfigurationUpdate(root.Get("input")) {
			// 用换档记录的模型和官方客户端一样只在末尾补一条，顶层档位不动。
			out, err = sjson.SetRawBytes(out, "input.-1", []byte(codexConfigurationUpdateRaw(effort)))
		} else {
			path := "reasoning.effort"
			if root.Get("reasoning_effort").Exists() && !root.Get(path).Exists() {
				path = "reasoning_effort"
			}
			out, err = sjson.SetBytes(out, path, effort)
		}
		if err != nil {
			return nil, err
		}
		metaPath := "client_metadata." + codexTurnMetadataHeader
		if raw := root.Get(metaPath); raw.Type == gjson.String {
			if next, ok := setCodexTurnMetadataEffort(raw.Str, effort); ok {
				if out, err = sjson.SetRawBytes(out, metaPath, appendCodexJSONString(nil, next)); err != nil {
					return nil, err
				}
			}
		}
	}
	return bytes.Clone(out), nil
}
