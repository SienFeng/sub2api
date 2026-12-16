//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/stretchr/testify/require"
)

// 周一至周五 09:00-22:00 两并发，周末全天关闭，其余时间一并发。
const workweekSchedule = `{
	"enabled": true,
	"rules": [
		{"days": [1,2,3,4,5], "start": "09:00", "end": "22:00", "concurrency": 2},
		{"days": [0,6], "start": "00:00", "end": "24:00", "closed": true}
	],
	"fallback": {"concurrency": 1}
}`

func scheduleExtra(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value any
	require.NoError(t, json.Unmarshal([]byte(raw), &value))
	return map[string]any{AccountConcurrencyScheduleExtraKey: value}
}

// 2026-12-14 是周一。
func scheduleTime(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, timezone.Location())
}

func TestConcurrencyScheduleSwitchesByWeekdayAndTime(t *testing.T) {
	account := &Account{Concurrency: 2, Extra: scheduleExtra(t, workweekSchedule)}
	tests := []struct {
		name   string
		at     time.Time
		limit  int
		closed bool
	}{
		{"周一开工前", scheduleTime(14, 8, 59), 1, false},
		{"起点包含", scheduleTime(14, 9, 0), 2, false},
		{"终点前一分钟", scheduleTime(14, 21, 59), 2, false},
		{"终点不包含", scheduleTime(14, 22, 0), 1, false},
		{"周五深夜", scheduleTime(18, 23, 59), 1, false},
		{"周六零点", scheduleTime(19, 0, 0), 0, true},
		{"周日最后一分钟", scheduleTime(20, 23, 59), 0, true},
		{"下周一零点", scheduleTime(21, 0, 0), 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := account.ConcurrencyScheduleStateAt(tt.at)
			require.NotNil(t, state)
			require.Equal(t, tt.closed, state.Closed)
			require.Equal(t, tt.limit, state.EffectiveConcurrency)
		})
	}
}

func TestConcurrencyScheduleUsesServerTimezone(t *testing.T) {
	account := &Account{Concurrency: 2, Extra: scheduleExtra(t, workweekSchedule)}
	state := account.ConcurrencyScheduleStateAt(scheduleTime(14, 9, 0).In(time.FixedZone("other", -11*3600)))
	require.Equal(t, 2, state.EffectiveConcurrency)
}

func TestConcurrencyScheduleNextChange(t *testing.T) {
	account := &Account{Concurrency: 2, Extra: scheduleExtra(t, workweekSchedule)}

	saturday := account.ConcurrencyScheduleStateAt(scheduleTime(19, 12, 0))
	require.NotNil(t, saturday.NextChangeAt)
	// 周六零点到周日二十四点状态不变，应跳过周日零点这个无变化的边界。
	require.True(t, saturday.NextChangeAt.Equal(scheduleTime(21, 0, 0)))

	monday := account.ConcurrencyScheduleStateAt(scheduleTime(14, 12, 0))
	require.True(t, monday.NextChangeAt.Equal(scheduleTime(14, 22, 0)))

	// 每周只有一个时段、且此刻正处于其起点：下一次变化是本时段终点。
	always := &Account{Concurrency: 2, Extra: scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"closed":true}}`)}
	state := always.ConcurrencyScheduleStateAt(scheduleTime(14, 12, 0))
	require.True(t, state.Closed)
	require.Nil(t, state.NextChangeAt)
}

func TestConcurrencyScheduleNeverExceedsBaseConcurrency(t *testing.T) {
	account := &Account{Concurrency: 1, Extra: scheduleExtra(t, workweekSchedule)}
	require.Equal(t, 1, account.ConcurrencyScheduleStateAt(scheduleTime(14, 10, 0)).EffectiveConcurrency)

	// 基础并发 0 表示不限，时段上限仍须生效。
	unlimited := &Account{Concurrency: 0, Extra: scheduleExtra(t, workweekSchedule)}
	require.Equal(t, 2, unlimited.ConcurrencyScheduleStateAt(scheduleTime(14, 10, 0)).EffectiveConcurrency)
}

func TestConcurrencyScheduleAbsentOrDisabledKeepsBehavior(t *testing.T) {
	for _, extra := range []map[string]any{
		nil,
		{},
		{AccountConcurrencyScheduleExtraKey: nil},
		scheduleExtra(t, `{"enabled":false,"rules":[],"fallback":{"closed":true}}`),
	} {
		account := &Account{Status: StatusActive, Schedulable: true, Concurrency: 3, Extra: extra}
		require.Nil(t, account.ConcurrencyScheduleStateAt(time.Now()))
		require.True(t, account.IsSchedulable())
		require.Equal(t, 3, account.EffectiveConcurrency())
		require.Equal(t, 3, account.ScheduledCapacity())
		require.Equal(t, 3, account.EffectiveLoadFactor())
	}
}

func TestConcurrencyScheduleClosedBlocksSelectionOnly(t *testing.T) {
	account := &Account{
		Status: StatusActive, Schedulable: true, Concurrency: 2,
		Extra: scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"closed":true}}`),
	}
	require.False(t, account.IsSchedulable())
	require.True(t, account.isSchedulableIgnoringConcurrencySchedule(), "后台维护不受时段关闭影响")
	require.True(t, shouldClearStickySession(account, ""))
	require.Zero(t, account.ScheduledCapacity())
	// 并发槽把 0 当作不限，关闭时也不得返回 0。
	require.Positive(t, account.EffectiveConcurrency())

	account.Schedulable = false
	account.Extra = scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"concurrency":1}}`)
	require.False(t, account.IsSchedulable(), "手动关闭调度优先")
}

func TestConcurrencyScheduleLowersLoadFactorFallback(t *testing.T) {
	account := &Account{Concurrency: 5, Extra: scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"concurrency":1}}`)}
	require.Equal(t, 1, account.EffectiveConcurrency())
	require.Equal(t, 1, account.EffectiveLoadFactor())
}

func TestValidateAccountConcurrencySchedule(t *testing.T) {
	require.NoError(t, ValidateAccountConcurrencySchedule(nil))
	require.NoError(t, ValidateAccountConcurrencySchedule(map[string]any{AccountConcurrencyScheduleExtraKey: nil}))
	require.NoError(t, ValidateAccountConcurrencySchedule(scheduleExtra(t, workweekSchedule)))

	invalid := map[string]string{
		"非对象":     `"x"`,
		"缺少其余时间":  `{"enabled":true,"rules":[]}`,
		"并发为零":    `{"enabled":true,"rules":[],"fallback":{"concurrency":0}}`,
		"并发非整数":   `{"enabled":true,"rules":[],"fallback":{"concurrency":1.5}}`,
		"星期越界":    `{"enabled":true,"rules":[{"days":[7],"start":"09:00","end":"10:00","concurrency":1}],"fallback":{"concurrency":1}}`,
		"未选星期":    `{"enabled":true,"rules":[{"days":[],"start":"09:00","end":"10:00","concurrency":1}],"fallback":{"concurrency":1}}`,
		"起止相同":    `{"enabled":true,"rules":[{"days":[1],"start":"22:00","end":"22:00","concurrency":1}],"fallback":{"concurrency":1}}`,
		"跨夜当天重叠":  `{"enabled":true,"rules":[{"days":[1],"start":"22:00","end":"07:00","concurrency":1},{"days":[1],"start":"07:00","end":"23:00","concurrency":1}],"fallback":{"concurrency":1}}`,
		"时间格式":    `{"enabled":true,"rules":[{"days":[1],"start":"9点","end":"10:00","concurrency":1}],"fallback":{"concurrency":1}}`,
		"同日时段重叠":  `{"enabled":true,"rules":[{"days":[1,2],"start":"09:00","end":"12:00","concurrency":1},{"days":[2],"start":"11:59","end":"13:00","closed":true}],"fallback":{"concurrency":1}}`,
		"停用也校验结构": `{"enabled":false,"rules":[{"days":[1],"start":"x","end":"y","concurrency":1}],"fallback":{"concurrency":1}}`,
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			require.Error(t, ValidateAccountConcurrencySchedule(scheduleExtra(t, raw)))
		})
	}

	// 首尾相接不算重叠。
	require.NoError(t, ValidateAccountConcurrencySchedule(scheduleExtra(t,
		`{"enabled":true,"rules":[{"days":[1],"start":"09:00","end":"12:00","concurrency":1},{"days":[1],"start":"12:00","end":"24:00","closed":true}],"fallback":{"concurrency":1}}`)))
}

type concurrencyLimitRecorder struct {
	stubConcurrencyCache
	limits map[int64]int
}

func (c concurrencyLimitRecorder) AcquireAccountSlot(_ context.Context, accountID int64, maxConcurrency int, _ string) (bool, error) {
	c.limits[accountID] = maxConcurrency
	return true, nil
}

func (c concurrencyLimitRecorder) ReleaseAccountSlot(context.Context, int64, string) error {
	return nil
}

func TestConcurrencyScheduleAppliesToOpenAISelection(t *testing.T) {
	groupID := int64(1)
	newAccount := func(id int64, priority int, schedule string) Account {
		return Account{
			ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
			Schedulable: true, Concurrency: 2, Priority: priority, Extra: scheduleExtra(t, schedule),
		}
	}
	closed := newAccount(1, 0, `{"enabled":true,"rules":[],"fallback":{"closed":true}}`)
	limited := newAccount(2, 1, `{"enabled":true,"rules":[],"fallback":{"concurrency":1}}`)
	recorder := concurrencyLimitRecorder{limits: map[int64]int{}}
	svc := &OpenAIGatewayService{
		accountRepo:        stubOpenAIAccountRepo{accounts: []Account{closed, limited}},
		concurrencyService: NewConcurrencyService(recorder),
	}

	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "", "gpt-5.2", nil)
	require.NoError(t, err)
	require.Equal(t, limited.ID, selection.Account.ID, "高优先级账号处于关闭时段，应选中下一个")
	require.Equal(t, map[int64]int{limited.ID: 1}, recorder.limits)
	selection.ReleaseFunc()

	onlyClosed := &OpenAIGatewayService{
		accountRepo:        stubOpenAIAccountRepo{accounts: []Account{closed}},
		concurrencyService: NewConcurrencyService(recorder),
	}
	_, err = onlyClosed.SelectAccountWithLoadAwareness(context.Background(), &groupID, "", "gpt-5.2", nil)
	require.Error(t, err)
}

func TestConcurrencyScheduleAdmissionForLongConnections(t *testing.T) {
	svc := &OpenAIGatewayService{}
	limit, closed := svc.ConcurrencyScheduleAdmission(context.Background(), &Account{
		ID: 1, Concurrency: 3, Extra: scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"concurrency":1}}`),
	})
	require.Equal(t, 1, limit)
	require.False(t, closed)

	_, closed = svc.ConcurrencyScheduleAdmission(context.Background(), &Account{
		ID: 1, Concurrency: 3, Extra: scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"closed":true}}`),
	})
	require.True(t, closed)
}

func TestAdminUpdateAccountConcurrencySchedule(t *testing.T) {
	const accountID = int64(301)
	svc := &adminServiceImpl{accountRepo: &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{
		accountID: {ID: accountID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 2},
	}}}
	ctx := context.Background()

	updated, err := svc.UpdateAccount(ctx, accountID, &UpdateAccountInput{Extra: scheduleExtra(t, workweekSchedule)})
	require.NoError(t, err)
	require.NotNil(t, updated.ConcurrencyScheduleStateAt(time.Now()))
	require.Equal(t, 2, updated.Concurrency, "规则不改写基础并发")
	require.True(t, updated.Schedulable, "规则不改写手动调度开关")

	invalid := scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"concurrency":0}}`)
	_, err = svc.UpdateAccount(ctx, accountID, &UpdateAccountInput{Extra: invalid})
	require.ErrorContains(t, err, "concurrency_schedule")

	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{AccountIDs: []int64{accountID}, Extra: invalid})
	require.ErrorContains(t, err, "concurrency_schedule")
}

// 保存一次后不再有任何写入，仅随时钟推进：同一账号应自动升降并发、关停并重新开启。
func TestConcurrencyScheduleRunsUnattendedAcrossWeek(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		groupID := int64(1)
		recorder := concurrencyLimitRecorder{limits: map[int64]int{}}
		svc := &OpenAIGatewayService{
			accountRepo: stubOpenAIAccountRepo{accounts: []Account{{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
				Schedulable: true, Concurrency: 2, Extra: scheduleExtra(t, workweekSchedule),
			}}},
			concurrencyService: NewConcurrencyService(recorder),
		}
		steps := []struct {
			at    time.Time
			limit int // 0 表示账号关闭
		}{
			{scheduleTime(14, 8, 59), 1},
			{scheduleTime(14, 9, 0), 2},
			{scheduleTime(14, 22, 0), 1},
			{scheduleTime(18, 21, 59), 2},
			{scheduleTime(19, 0, 0), 0},
			{scheduleTime(20, 23, 59), 0},
			{scheduleTime(21, 0, 0), 1},
			{scheduleTime(21, 9, 0), 2},
		}
		for _, step := range steps {
			time.Sleep(time.Until(step.at))
			clear(recorder.limits)
			selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "", "gpt-5.2", nil)
			if step.limit == 0 {
				require.Error(t, err, step.at)
				require.Empty(t, recorder.limits, step.at)
				continue
			}
			require.NoError(t, err, step.at)
			require.Equal(t, step.limit, recorder.limits[1], step.at)
			selection.ReleaseFunc()
		}
	})
}

// 粘性会话与续链都绑定到同一账号时，关闭时段也必须拒绝，不能经绑定绕过。
func TestConcurrencyScheduleClosedCoversBoundRequests(t *testing.T) {
	for _, loadBatch := range []bool{true, false} {
		for _, closed := range []bool{false, true} {
			t.Run(fmt.Sprintf("load_batch=%v/closed=%v", loadBatch, closed), func(t *testing.T) {
				ctx, groupID := context.Background(), int64(23)
				extra := scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"concurrency":1}}`)
				if closed {
					extra = scheduleExtra(t, `{"enabled":true,"rules":[],"fallback":{"closed":true}}`)
				}
				extra["openai_apikey_responses_websockets_v2_enabled"] = true
				cache := &stubGatewayCache{}
				store := NewOpenAIWSStateStore(cache)
				cfg := newOpenAIWSV2TestConfig()
				cfg.Gateway.Scheduling.LoadBatchEnabled = loadBatch
				recorder := concurrencyLimitRecorder{limits: map[int64]int{}}
				svc := &OpenAIGatewayService{
					accountRepo: stubOpenAIAccountRepo{accounts: []Account{{
						ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
						Schedulable: true, Concurrency: 2, Extra: extra,
					}}},
					cache: cache, cfg: cfg, openaiWSStateStore: store,
					concurrencyService: NewConcurrencyService(recorder),
				}
				require.NoError(t, svc.BindStickySession(ctx, &groupID, "session", 2))
				require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_1", 2, time.Hour))

				previous, err := svc.SelectAccountByPreviousResponseID(ctx, &groupID, "resp_1", "gpt-5.1", nil, false)
				require.NoError(t, err)
				sticky, stickyErr := svc.SelectAccountWithLoadAwareness(ctx, &groupID, "session", "gpt-5.1", nil)
				if closed {
					require.Nil(t, previous)
					require.Error(t, stickyErr)
					require.Empty(t, recorder.limits)
					return
				}
				require.NotNil(t, previous)
				require.NoError(t, stickyErr)
				require.True(t, sticky.Acquired)
				require.Equal(t, map[int64]int{2: 1}, recorder.limits)
			})
		}
	}
}

// 工作日白天两并发、夜间跨夜一并发，周末全天关闭，其余时间三并发（用于识别未命中规则的时间）。
const overnightSchedule = `{
	"enabled": true,
	"rules": [
		{"days": [1,2,3,4,5], "start": "07:00", "end": "23:00", "concurrency": 2},
		{"days": [1,2,3,4,5], "start": "23:00", "end": "07:00", "concurrency": 1},
		{"days": [0,6], "start": "00:00", "end": "24:00", "closed": true}
	],
	"fallback": {"concurrency": 3}
}`

func TestConcurrencyScheduleOvernight(t *testing.T) {
	extra := scheduleExtra(t, overnightSchedule)
	require.NoError(t, ValidateAccountConcurrencySchedule(extra), "周五跨夜与周六全天相接不算重叠")
	account := &Account{Concurrency: 5, Extra: extra}
	tests := []struct {
		name string
		at   time.Time
		want int // 0 表示关闭
		next time.Time
	}{
		{"周一凌晨属于周日夜里", scheduleTime(14, 6, 59), 3, scheduleTime(14, 7, 0)},
		{"周一白天", scheduleTime(14, 7, 0), 2, scheduleTime(14, 23, 0)},
		{"周一夜间", scheduleTime(14, 23, 0), 1, scheduleTime(15, 7, 0)},
		{"周二凌晨延续", scheduleTime(15, 0, 0), 1, scheduleTime(15, 7, 0)},
		{"周二白天", scheduleTime(15, 7, 0), 2, scheduleTime(15, 23, 0)},
		{"周六凌晨先走完周五夜间", scheduleTime(19, 6, 59), 1, scheduleTime(19, 7, 0)},
		{"周六七点起关闭", scheduleTime(19, 7, 0), 0, scheduleTime(21, 0, 0)},
		{"周日深夜", scheduleTime(20, 23, 59), 0, scheduleTime(21, 0, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := account.ConcurrencyScheduleStateAt(tt.at)
			require.Equal(t, tt.want, state.EffectiveConcurrency)
			require.Equal(t, tt.want == 0, state.Closed)
			require.NotNil(t, state.NextChangeAt)
			require.True(t, state.NextChangeAt.Equal(tt.next), state.NextChangeAt)
		})
	}
}

// 周六跨夜到周日，覆盖星期从 6 回到 0 的边界；并确认与拆成两段的写法逐分钟等价。
func TestConcurrencyScheduleOvernightMatchesSplitRules(t *testing.T) {
	overnight := &Account{Concurrency: 5, Extra: scheduleExtra(t, `{"enabled":true,"rules":[
		{"days":[5,6],"start":"22:30","end":"06:15","closed":true}],"fallback":{"concurrency":2}}`)}
	split := &Account{Concurrency: 5, Extra: scheduleExtra(t, `{"enabled":true,"rules":[
		{"days":[5,6],"start":"22:30","end":"24:00","closed":true},
		{"days":[6,0],"start":"00:00","end":"06:15","closed":true}],"fallback":{"concurrency":2}}`)}
	for at := scheduleTime(14, 0, 0); at.Before(scheduleTime(21, 0, 0)); at = at.Add(time.Minute) {
		require.Equal(t, split.ConcurrencyScheduleStateAt(at), overnight.ConcurrencyScheduleStateAt(at), at)
	}
}
