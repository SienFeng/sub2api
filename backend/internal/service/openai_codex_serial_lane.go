package service

import (
	"fmt"
	"sync"
	"time"
)

// CodexSerialLanes 让同一 key 的请求依次转发（子代理按主对话、codex exec 按 API Key）。
//
// 只在本进程内排队：生产是单实例部署；多实例时每个实例各排各的，并发上限变成实例数，仍不会报错。
// 排队的请求按到达顺序轮到（Go 运行时按先后唤醒阻塞在同一 channel 上的发送方）。
type CodexSerialLanes struct {
	mu    sync.Mutex
	lanes map[string]*codexSerialLane
}

type codexSerialLane struct {
	slot chan struct{}
	refs int
}

// NewCodexSerialLanes 创建排队表。
func NewCodexSerialLanes() *CodexSerialLanes {
	return &CodexSerialLanes{lanes: make(map[string]*codexSerialLane)}
}

// CodexSerialTicket 是一次请求在某个 key 上的排队凭证。
type CodexSerialTicket struct {
	lanes *CodexSerialLanes
	key   string
	lane  *codexSerialLane
	held  bool
	done  bool
}

// Join 加入 key 的队列；之后必须调用 Release。
func (l *CodexSerialLanes) Join(key string) *CodexSerialTicket {
	l.mu.Lock()
	defer l.mu.Unlock()
	lane := l.lanes[key]
	if lane == nil {
		lane = &codexSerialLane{slot: make(chan struct{}, 1)}
		l.lanes[key] = lane
	}
	lane.refs++
	return &CodexSerialTicket{lanes: l, key: key, lane: lane}
}

// Slot 返回用来占位的 channel：发送成功即轮到这次请求，随后调用 MarkHeld。
func (t *CodexSerialTicket) Slot() chan<- struct{} {
	return t.lane.slot
}

// MarkHeld 记下已经占到位置，Release 时让出。
func (t *CodexSerialTicket) MarkHeld() {
	t.held = true
}

// Held 报告是否占到了位置（等太久直接转发时为 false）。
func (t *CodexSerialTicket) Held() bool {
	return t.held
}

// Release 让出位置并离开队列；可重复调用。
func (t *CodexSerialTicket) Release() {
	if t == nil || t.done {
		return
	}
	t.done = true
	if t.held {
		<-t.lane.slot
	}
	t.lanes.mu.Lock()
	defer t.lanes.mu.Unlock()
	t.lane.refs--
	if t.lane.refs <= 0 && t.lanes.lanes[t.key] == t.lane {
		delete(t.lanes.lanes, t.key)
	}
}

// size 返回当前的队列数（测试用）。
func (l *CodexSerialLanes) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.lanes)
}

// CodexGuardReplyLimiter 限制网关对同一条对话连续回复的次数，作为最后一道防线：
// 万一客户端收到回复后立刻又发来同样的请求，超过次数就改为照常转发，不和客户端来回空转。
type CodexGuardReplyLimiter struct {
	mu     sync.Mutex
	window time.Duration
	max    int
	hits   map[string][]time.Time
	sweep  time.Time
}

// NewCodexGuardReplyLimiter 创建限制器：window 内同一 key 最多回复 max 次。
func NewCodexGuardReplyLimiter(window time.Duration, max int) *CodexGuardReplyLimiter {
	return &CodexGuardReplyLimiter{window: window, max: max, hits: make(map[string][]time.Time)}
}

// Allow 记一次回复并报告是否还在次数内；key 为空时总是允许。
func (l *CodexGuardReplyLimiter) Allow(key string, now time.Time) bool {
	if l == nil || key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	if now.Sub(l.sweep) > l.window {
		for k, times := range l.hits {
			if len(times) == 0 || !times[len(times)-1].After(cutoff) {
				delete(l.hits, k)
			}
		}
		l.sweep = now
	}
	recent := l.hits[key][:0]
	for _, at := range l.hits[key] {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	if len(recent) >= l.max {
		l.hits[key] = recent
		return false
	}
	l.hits[key] = append(recent, now)
	return true
}

// CodexGuardWindowTracker 记下每条对话在客户端压缩上下文之前数到的目标续跑次数。
//
// 压缩（回合信息里 window_number / context_window_id 变化）后，请求体里之前的续跑说明换成了一段摘要，
// 只看请求体会从零数起，目标就能一直续跑下去。这里按 API Key + 对话记下当前窗口里数到的最大值，
// 窗口变化时并入累计，累计到用户再次操作为止。
// 只在本进程内记录；重启、多实例或客户端没带回合信息时退回只看请求体。
type CodexGuardWindowTracker struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]*codexGuardWindowEntry
	sweep   time.Time
}

type codexGuardWindowEntry struct {
	window string
	// goalRounds 是当前窗口里、最近一次用户操作之后的续跑次数，carriedGoal 是之前窗口里的续跑次数。
	goalRounds  int
	carriedGoal int
	seen        time.Time
}

// codexGuardWindowObservation 是一次请求在当前窗口里数到的结果。
type codexGuardWindowObservation struct {
	key    string
	window string
	// humanTurn 表示这一轮由用户发起；markerFresh 表示请求体里最近一次用户操作之后还没有模型输出（用户刚操作过）。
	// afterCompaction 表示那次用户操作排在压缩摘要之后（压缩保留下来的旧消息都在摘要之前）。
	humanTurn       bool
	markerFresh     bool
	afterCompaction bool
	goalRounds      int
}

// NewCodexGuardWindowTracker 创建记录表；ttl 内没有新请求的对话会被清掉。
func NewCodexGuardWindowTracker(ttl time.Duration) *CodexGuardWindowTracker {
	return &CodexGuardWindowTracker{ttl: ttl, entries: make(map[string]*codexGuardWindowEntry)}
}

func codexGuardWindowKey(apiKeyID int64, threadID string) string {
	if threadID == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s", apiKeyID, threadID)
}

// observe 记下这次请求的续跑次数，返回加上压缩之前部分的次数；缺少对话或窗口信息时原样返回。
func (t *CodexGuardWindowTracker) observe(o codexGuardWindowObservation, now time.Time) int {
	if t == nil || o.key == "" || o.window == "" {
		return o.goalRounds
	}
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
	if entry == nil {
		entry = &codexGuardWindowEntry{window: o.window}
		t.entries[o.key] = entry
	}
	windowChanged := entry.window != o.window
	if windowChanged {
		// 压缩过上下文：之前窗口里的续跑次数并入累计。
		entry.carriedGoal += entry.goalRounds
		entry.window, entry.goalRounds = o.window, 0
	}
	// 用户发起这一轮或刚操作过，续跑从头数。刚压缩完的那次请求里，压缩保留下来的旧用户消息之后也没有模型输出，不能算；
	// 排在压缩摘要之后的才是新操作，比如先 /compact 再恢复目标。
	if o.humanTurn || (o.markerFresh && (!windowChanged || o.afterCompaction)) {
		entry.carriedGoal, entry.goalRounds = 0, 0
	}
	entry.goalRounds = max(entry.goalRounds, o.goalRounds)
	entry.seen = now
	return entry.carriedGoal + o.goalRounds
}

// size 返回当前记录的对话数（测试用）。
func (t *CodexGuardWindowTracker) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}
