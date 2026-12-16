package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
)

// AccountConcurrencyScheduleExtraKey 是账号分时段并发规则在 extra 中的键：
//
//	{
//	  "enabled": true,
//	  "rules": [{"days": [1,2,3,4,5], "start": "09:00", "end": "22:00", "concurrency": 2}],
//	  "fallback": {"closed": true}
//	}
//
// days 沿用 time.Weekday（0=周日）；时间按服务器时区，区间左闭右开，end 可为 "24:00"。
// end 早于 start 表示跨夜，到次日 end 结束；days 指开始那天。跨夜时段的次日部分优先于次日自身的规则，
// 例如周五 23:00-07:00 会持续到周六 07:00，之后周六的规则才生效。
// 未命中任何规则的时间使用 fallback。concurrency 与 closed 二选一：并发 0 在槽位层表示不限，不能用来表示关闭。
//
// 规则在每次读取时按当前时刻求值，不改写 concurrency / schedulable 列，
// 因此到点即生效，也不会与管理员的手动调度开关互相覆盖。
const AccountConcurrencyScheduleExtraKey = "concurrency_schedule"

const (
	concurrencyScheduleMinutesPerDay = 24 * 60
	concurrencyScheduleMaxRules      = 50
)

// AccountConcurrencyScheduleState 是规则在某一时刻的求值结果。
type AccountConcurrencyScheduleState struct {
	Closed bool `json:"closed"`
	// EffectiveConcurrency 是当前生效的并发上限；关闭时为 0。
	EffectiveConcurrency int `json:"effective_concurrency"`
	// NextChangeAt 是下一次状态变化的时刻；规则恒定不变时为空。
	NextChangeAt *time.Time `json:"next_change_at,omitempty"`
}

type concurrencyScheduleAction struct {
	closed      bool
	concurrency int
}

type concurrencyScheduleRule struct {
	days       [7]bool
	start, end int // 当日分钟数，[start, end)；end < start 时为次日分钟数
	action     concurrencyScheduleAction
}

func (r *concurrencyScheduleRule) overnight() bool { return r.end < r.start }

// sameDayEnd 返回规则在开始当天的结束分钟数。
func (r *concurrencyScheduleRule) sameDayEnd() int {
	if r.overnight() {
		return concurrencyScheduleMinutesPerDay
	}
	return r.end
}

type concurrencySchedule struct {
	enabled  bool
	rules    []concurrencyScheduleRule
	fallback concurrencyScheduleAction
}

func (s *concurrencySchedule) actionAt(now time.Time) concurrencyScheduleAction {
	now = now.In(timezone.Location())
	day, minute := int(now.Weekday()), now.Hour()*60+now.Minute()
	previousDay := (day + 6) % 7
	for i := range s.rules {
		rule := &s.rules[i]
		if rule.overnight() && rule.days[previousDay] && minute < rule.end {
			return rule.action
		}
	}
	for i := range s.rules {
		rule := &s.rules[i]
		if rule.days[day] && minute >= rule.start && minute < rule.sameDayEnd() {
			return rule.action
		}
	}
	return s.fallback
}

// nextChangeAfter 在未来一周的时段边界中查找首个使结果变化的时刻。
func (s *concurrencySchedule) nextChangeAfter(now time.Time) *time.Time {
	now = now.In(timezone.Location())
	current := s.actionAt(now)
	var next *time.Time
	// 从前一天开始：昨晚的跨夜时段可能在今天结束。
	for offset := -1; offset <= 7; offset++ {
		day := time.Date(now.Year(), now.Month(), now.Day()+offset, 0, 0, 0, 0, now.Location())
		for i := range s.rules {
			rule := &s.rules[i]
			if !rule.days[int(day.Weekday())] {
				continue
			}
			end := rule.end
			if rule.overnight() {
				end += concurrencyScheduleMinutesPerDay
			}
			for _, minute := range [2]int{rule.start, end} {
				at := time.Date(day.Year(), day.Month(), day.Day(), 0, minute, 0, 0, day.Location())
				if !at.After(now) || (next != nil && !at.Before(*next)) || s.actionAt(at) == current {
					continue
				}
				next = &at
			}
		}
	}
	return next
}

// parseConcurrencySchedule 解析 extra 中的规则；键不存在或为 null 时返回 (nil, nil)。
func parseConcurrencySchedule(extra map[string]any) (*concurrencySchedule, error) {
	raw, ok := extra[AccountConcurrencyScheduleExtraKey]
	if !ok || raw == nil {
		return nil, nil
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("must be an object")
	}
	enabled, ok := object["enabled"].(bool)
	if !ok {
		return nil, fmt.Errorf("enabled must be a boolean")
	}
	schedule := &concurrencySchedule{enabled: enabled}

	fallback, ok := object["fallback"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("fallback is required")
	}
	var err error
	if schedule.fallback, err = parseConcurrencyScheduleAction(fallback); err != nil {
		return nil, fmt.Errorf("fallback: %w", err)
	}

	rawRules, ok := object["rules"].([]any)
	if !ok {
		return nil, fmt.Errorf("rules must be an array")
	}
	if len(rawRules) > concurrencyScheduleMaxRules {
		return nil, fmt.Errorf("at most %d rules are allowed", concurrencyScheduleMaxRules)
	}
	schedule.rules = make([]concurrencyScheduleRule, 0, len(rawRules))
	for i, rawRule := range rawRules {
		rule, err := parseConcurrencyScheduleRule(rawRule)
		if err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", i, err)
		}
		schedule.rules = append(schedule.rules, rule)
	}
	return schedule, nil
}

func parseConcurrencyScheduleRule(raw any) (concurrencyScheduleRule, error) {
	var rule concurrencyScheduleRule
	object, ok := raw.(map[string]any)
	if !ok {
		return rule, fmt.Errorf("must be an object")
	}
	days, _ := object["days"].([]any)
	if len(days) == 0 {
		return rule, fmt.Errorf("days must not be empty")
	}
	for _, rawDay := range days {
		day, ok := concurrencyScheduleInt(rawDay)
		if !ok || day < 0 || day > 6 {
			return rule, fmt.Errorf("days must be between 0 (Sunday) and 6 (Saturday)")
		}
		rule.days[day] = true
	}
	startText, _ := object["start"].(string)
	endText, _ := object["end"].(string)
	if rule.start, ok = parseMinutes(startText); !ok {
		return rule, fmt.Errorf("start must be HH:MM")
	}
	if endText == "24:00" {
		rule.end = concurrencyScheduleMinutesPerDay
	} else if rule.end, ok = parseMinutes(endText); !ok {
		return rule, fmt.Errorf("end must be HH:MM or 24:00")
	}
	if rule.end == rule.start {
		return rule, fmt.Errorf("start and end must differ; use 00:00-24:00 for a full day")
	}
	var err error
	rule.action, err = parseConcurrencyScheduleAction(object)
	return rule, err
}

func parseConcurrencyScheduleAction(object map[string]any) (concurrencyScheduleAction, error) {
	if closed, _ := object["closed"].(bool); closed {
		return concurrencyScheduleAction{closed: true}, nil
	}
	concurrency, ok := concurrencyScheduleInt(object["concurrency"])
	if !ok || concurrency < 1 {
		return concurrencyScheduleAction{}, fmt.Errorf("concurrency must be an integer >= 1 unless closed is true")
	}
	return concurrencyScheduleAction{concurrency: concurrency}, nil
}

// concurrencyScheduleInt 接受 extra 可能携带的各种数字形态（与 parseExtraInt 一致，但拒绝非整数）。
func concurrencyScheduleInt(raw any) (int, bool) {
	switch value := raw.(type) {
	case int:
		return value, true
	case int64:
		return int(value), true
	case json.Number:
		parsed, err := value.Int64()
		return int(parsed), err == nil
	case float64:
		if value != math.Trunc(value) || math.Abs(value) > math.MaxInt32 {
			return 0, false
		}
		return int(value), true
	default:
		return 0, false
	}
}

// ValidateAccountConcurrencySchedule 校验待写入的 extra；未配置时通过。
func ValidateAccountConcurrencySchedule(extra map[string]any) error {
	schedule, err := parseConcurrencySchedule(extra)
	if err != nil {
		return infraerrors.BadRequest("INVALID_CONCURRENCY_SCHEDULE", "concurrency_schedule: "+err.Error())
	}
	if schedule == nil {
		return nil
	}
	for i := range schedule.rules {
		for j := i + 1; j < len(schedule.rules); j++ {
			a, b := &schedule.rules[i], &schedule.rules[j]
			if a.start >= b.sameDayEnd() || b.start >= a.sameDayEnd() {
				continue
			}
			for day := range a.days {
				if a.days[day] && b.days[day] {
					return infraerrors.BadRequest("INVALID_CONCURRENCY_SCHEDULE",
						fmt.Sprintf("concurrency_schedule: rules[%d] and rules[%d] overlap", i, j))
				}
			}
		}
	}
	return nil
}

// activeConcurrencySchedule 返回已启用的规则。写入路径已做校验，
// 无法解析的存量数据按未配置处理，沿用账号的基础并发。
func (a *Account) activeConcurrencySchedule() *concurrencySchedule {
	if a == nil {
		return nil
	}
	schedule, err := parseConcurrencySchedule(a.Extra)
	if err != nil || schedule == nil || !schedule.enabled {
		return nil
	}
	return schedule
}

// limitConcurrency 以账号基础并发为上限：上游连接池按基础并发建立，超过它也无法真正并行。
func (a *Account) limitConcurrency(scheduled int) int {
	if a.Concurrency > 0 && a.Concurrency < scheduled {
		return a.Concurrency
	}
	return scheduled
}

// ConcurrencyScheduleStateAt 返回规则在 now 的求值结果；未启用分时段并发时返回 nil。
func (a *Account) ConcurrencyScheduleStateAt(now time.Time) *AccountConcurrencyScheduleState {
	schedule := a.activeConcurrencySchedule()
	if schedule == nil {
		return nil
	}
	state := &AccountConcurrencyScheduleState{NextChangeAt: schedule.nextChangeAfter(now)}
	if action := schedule.actionAt(now); action.closed {
		state.Closed = true
	} else {
		state.EffectiveConcurrency = a.limitConcurrency(action.concurrency)
	}
	return state
}

// IsClosedByConcurrencySchedule 报告账号此刻是否处于规则设定的关闭时段。
func (a *Account) IsClosedByConcurrencySchedule() bool {
	schedule := a.activeConcurrencySchedule()
	return schedule != nil && schedule.actionAt(time.Now()).closed
}

// EffectiveConcurrency 返回抢占并发槽时应使用的上限。
// 关闭由 IsSchedulable 拦截；此处对关闭时段返回基础并发而非 0，因为槽位层把 0 当作不限。
func (a *Account) EffectiveConcurrency() int {
	if a == nil {
		return 0
	}
	schedule := a.activeConcurrencySchedule()
	if schedule == nil {
		return a.Concurrency
	}
	action := schedule.actionAt(time.Now())
	if action.closed {
		return max(a.Concurrency, 1)
	}
	return a.limitConcurrency(action.concurrency)
}

// ScheduledCapacity 返回容量统计口径的并发数，关闭时段计 0。
func (a *Account) ScheduledCapacity() int {
	if a.IsClosedByConcurrencySchedule() {
		return 0
	}
	return a.EffectiveConcurrency()
}

// ConcurrencyScheduleAdmission 按最新账号配置返回当前并发上限，以及账号是否处于关闭时段。
// 供长连接在每个后续 turn 复核：连接绑定单一账号，建连时的上限会随时段变化而过期。
func (s *OpenAIGatewayService) ConcurrencyScheduleAdmission(ctx context.Context, selected *Account) (limit int, closed bool) {
	latest := selected
	if s != nil && s.schedulerSnapshot != nil && selected != nil {
		refreshed, err := s.schedulerSnapshot.GetAccount(ctx, selected.ID)
		if err != nil {
			slog.Warn("concurrency_schedule_account_refresh_failed", "account_id", selected.ID, "error", err)
		} else if refreshed != nil && !refreshed.UpdatedAt.Before(selected.UpdatedAt) {
			latest = refreshed
		}
	}
	return latest.EffectiveConcurrency(), latest.IsClosedByConcurrencySchedule()
}
