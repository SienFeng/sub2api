//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// effortCapRateRepoStub 只实现鉴权快照会调到的两个查询。
type effortCapRateRepoStub struct {
	UserGroupRateRepository
	effort      *string
	err         error
	effortCalls int
}

func (s *effortCapRateRepoStub) GetRPMOverrideByUserAndGroup(context.Context, int64, int64) (*int, error) {
	return nil, nil
}

func (s *effortCapRateRepoStub) GetMaxReasoningEffortByUserAndGroup(context.Context, int64, int64) (*string, error) {
	s.effortCalls++
	return s.effort, s.err
}

func effortCapGroup(platform, maxEffort, overLimit string, mappings ...ReasoningEffortMapping) *Group {
	return &Group{
		ID:                          9,
		Platform:                    platform,
		Status:                      StatusActive,
		SubscriptionType:            SubscriptionTypeStandard,
		RateMultiplier:              1,
		MaxReasoningEffort:          maxEffort,
		MaxReasoningEffortOverLimit: overLimit,
		ReasoningEffortMappings:     mappings,
	}
}

func effortCapString(v string) *string { return &v }

func TestApplyUserGroupReasoningEffortCap(t *testing.T) {
	tests := []struct {
		name          string
		group         *Group
		cap           string
		changed       bool
		wantMax       string
		wantOverLimit string
	}{
		{"group without ceiling", effortCapGroup(PlatformOpenAI, "", ""), "medium", true, "medium", ReasoningEffortOverLimitDowngrade},
		{"tighter than a denying group", effortCapGroup(PlatformOpenAI, "high", ReasoningEffortOverLimitDeny), "medium", true, "medium", ReasoningEffortOverLimitDowngrade},
		{"equal to a denying group", effortCapGroup(PlatformOpenAI, "medium", ReasoningEffortOverLimitDeny), " Medium ", true, "medium", ReasoningEffortOverLimitDowngrade},
		{"looser than the group does nothing", effortCapGroup(PlatformOpenAI, "low", ReasoningEffortOverLimitDeny), "medium", false, "low", ReasoningEffortOverLimitDeny},
		{"no cap", effortCapGroup(PlatformOpenAI, "high", ReasoningEffortOverLimitDeny), "", false, "high", ReasoningEffortOverLimitDeny},
		{"unknown value", effortCapGroup(PlatformOpenAI, "", ""), "turbo", false, "", ""},
		{"anthropic has no minimal", effortCapGroup(PlatformAnthropic, "", ""), "minimal", false, "", ""},
		{"anthropic", effortCapGroup(PlatformAnthropic, "max", ""), "high", true, "high", ReasoningEffortOverLimitDowngrade},
		{"composite", effortCapGroup(PlatformComposite, "", ""), "minimal", true, "minimal", ReasoningEffortOverLimitDowngrade},
		{"platform without a reasoning ceiling", effortCapGroup(PlatformGemini, "", ""), "medium", false, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.changed, applyUserGroupReasoningEffortCap(tt.group, tt.cap))
			require.Equal(t, tt.wantMax, tt.group.MaxReasoningEffort)
			require.Equal(t, tt.wantOverLimit, tt.group.MaxReasoningEffortOverLimit)
		})
	}
	require.False(t, applyUserGroupReasoningEffortCap(nil, "medium"))
}

func TestApplyUserGroupReasoningEffortCapDropsDenyMappingsAboveCap(t *testing.T) {
	mappings := []ReasoningEffortMapping{
		{From: "max", To: ReasoningEffortMappingDeny},
		{From: "xhigh", To: "high"},
		{From: "low", To: ReasoningEffortMappingDeny},
		{From: "none", To: ReasoningEffortMappingDeny},
	}
	group := effortCapGroup(PlatformOpenAI, "", "", mappings...)

	require.True(t, applyUserGroupReasoningEffortCap(group, "medium"))
	require.Equal(t, []ReasoningEffortMapping{
		{From: "xhigh", To: "high"},
		{From: "low", To: ReasoningEffortMappingDeny},
		{From: "none", To: ReasoningEffortMappingDeny},
	}, group.ReasoningEffortMappings)
	require.Len(t, mappings, 4)
	require.Equal(t, "max", mappings[0].From, "the cached snapshot's mappings must not be edited in place")
}

// 折进上限后的分组走现有推理策略：高于上限的一律按上限转发，分组自己的超限拒绝和高档 deny 映射对该用户不再拒绝。
func TestUserGroupReasoningEffortCapForwardsAtCapWithoutRejecting(t *testing.T) {
	group := effortCapGroup(PlatformOpenAI, "high", ReasoningEffortOverLimitDeny,
		ReasoningEffortMapping{From: "max", To: ReasoningEffortMappingDeny},
		ReasoningEffortMapping{From: "low", To: "xhigh"},
	)
	require.True(t, applyUserGroupReasoningEffortCap(group, "medium"))
	policy := func(body string) string {
		t.Helper()
		out, _, err := ApplyOpenAIReasoningEffortPolicy([]byte(body), group.MaxReasoningEffort, group.ReasoningEffortMappings, group.MaxReasoningEffortOverLimit)
		require.NoError(t, err)
		return string(out)
	}
	effort := func(body string) string { return gjson.Get(policy(body), "reasoning.effort").Str }

	require.Equal(t, "medium", effort(`{"model":"gpt-5.5","reasoning":{"effort":"max"}}`), "max is denied by the group but the capped user is forwarded at the cap")
	require.Equal(t, "medium", effort(`{"model":"gpt-5.5","reasoning":{"effort":"xhigh"}}`))
	require.Equal(t, "medium", effort(`{"model":"gpt-5.5","reasoning":{"effort":"low"}}`), "a mapping that raises the effort is capped afterwards")
	require.Equal(t, "minimal", effort(`{"model":"gpt-5.5","reasoning":{"effort":"minimal"}}`))
	require.Equal(t, "medium", effort(`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`), "Persistent is above any cap")

	out := policy(`{"model":"gpt-6.3-astra","reasoning":{"effort":"high","experimental":{"persistent":{}}}}`)
	require.False(t, gjson.Get(out, "reasoning.experimental").Exists())
	require.Equal(t, "medium", gjson.Get(out, "reasoning.effort").Str)

	out = policy(`{"model":"gpt-6.3-astra","reasoning":{"effort":"medium"},"input":[` +
		`{"type":"configuration_update","reasoning":{"effort":"minimal"}},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"configuration_update","reasoning":{"effort":"max"}}]}`)
	require.Equal(t, "minimal", gjson.Get(out, "input.0.reasoning.effort").Str, "superseded updates stay as they are")
	require.Equal(t, "medium", gjson.Get(out, "input.2.reasoning.effort").Str, "the latest mid-thread switch is capped")

	require.False(t, gjson.Get(policy(`{"model":"gpt-5.5","input":"hi"}`), "reasoning.effort").Exists(), "no effort is injected")
}

func TestUserGroupReasoningEffortCapLowersCodexFilterTargets(t *testing.T) {
	group := effortCapGroup(PlatformOpenAI, "", "")
	group.CodexFilterUltra, group.CodexFilterUltraEffort = true, "xhigh"
	group.CodexFilterPersistent, group.CodexFilterPersistentEffort = true, "high"
	group.CodexFilterGoal, group.CodexFilterGoalEffort = true, "high"
	require.True(t, applyUserGroupReasoningEffortCap(group, "low"))

	filter := CodexModeFilterForGroup(group)
	require.Equal(t, "low", filter.UltraEffort)
	require.Equal(t, "low", filter.PersistentEffort)
	require.Equal(t, "low", filter.GoalEffort)
}

func TestAPIKeyServiceGetByKeyFoldsUserGroupReasoningEffortCap(t *testing.T) {
	groupID := int64(9)
	rates := &effortCapRateRepoStub{effort: effortCapString("medium")}
	lookups := 0
	repo := &authRepoStub{
		getByKeyForAuth: func(ctx context.Context, key string) (*APIKey, error) {
			lookups++
			return &APIKey{
				ID:      21,
				UserID:  3,
				GroupID: &groupID,
				Status:  StatusActive,
				User:    &User{ID: 3, Status: StatusActive, Role: RoleUser, Balance: 5, Concurrency: 2},
				Group: effortCapGroup(PlatformOpenAI, "high", ReasoningEffortOverLimitDeny,
					ReasoningEffortMapping{From: "max", To: ReasoningEffortMappingDeny}),
			}, nil
		},
	}
	cfg := &config.Config{APIKeyAuth: config.APIKeyAuthCacheConfig{L1Size: 1000, L1TTLSeconds: 60}}
	svc := NewAPIKeyService(repo, nil, nil, nil, rates, &authCacheStub{}, cfg)
	require.NotNil(t, svc.authCacheL1)

	for i := 0; i < 2; i++ {
		apiKey, err := svc.GetByKey(context.Background(), "k-effort-cap")
		require.NoError(t, err)
		require.Equal(t, "medium", apiKey.Group.MaxReasoningEffort)
		require.Equal(t, ReasoningEffortOverLimitDowngrade, apiKey.Group.MaxReasoningEffortOverLimit)
		require.Empty(t, apiKey.Group.ReasoningEffortMappings)
		svc.authCacheL1.Wait()
	}
	require.Equal(t, 1, lookups)
	require.Equal(t, 1, rates.effortCalls, "the cap comes from the auth snapshot, not from one DB query per request")

	value, ok := svc.authCacheL1.Get(svc.authCacheKey("k-effort-cap"))
	require.True(t, ok)
	snapshot := value.(*APIKeyAuthCacheEntry).Snapshot
	require.Equal(t, "high", snapshot.Group.MaxReasoningEffort, "the cached group keeps its own policy")
	require.Equal(t, ReasoningEffortOverLimitDeny, snapshot.Group.MaxReasoningEffortOverLimit)
	require.Len(t, snapshot.Group.ReasoningEffortMappings, 1)
	require.Equal(t, "medium", snapshot.User.UserGroupMaxReasoningEffort)
	require.Equal(t, groupID, snapshot.User.UserGroupMaxReasoningEffortGroupID)
}

func TestAPIKeyServiceUserGroupReasoningEffortCapLookup(t *testing.T) {
	groupID := int64(9)
	newKey := func(group *Group, user *User) *APIKey {
		return &APIKey{UserID: 3, GroupID: &groupID, User: user, Group: group}
	}

	t.Run("snapshot without a marker falls back to the database", func(t *testing.T) {
		rates := &effortCapRateRepoStub{effort: effortCapString("low")}
		svc := NewAPIKeyService(nil, nil, nil, nil, rates, nil, &config.Config{})
		apiKey := newKey(effortCapGroup(PlatformOpenAI, "", ""), &User{ID: 3})
		svc.applyUserGroupReasoningEffortCapForAuth(context.Background(), apiKey)
		require.Equal(t, "low", apiKey.Group.MaxReasoningEffort)
		require.Equal(t, 1, rates.effortCalls)
	})

	t.Run("lookup failure keeps the group's own policy and does not fail the request", func(t *testing.T) {
		rates := &effortCapRateRepoStub{err: errors.New("db down")}
		svc := NewAPIKeyService(nil, nil, nil, nil, rates, nil, &config.Config{})
		apiKey := newKey(effortCapGroup(PlatformOpenAI, "high", ReasoningEffortOverLimitDeny), &User{ID: 3})
		svc.applyUserGroupReasoningEffortCapForAuth(context.Background(), apiKey)
		require.Equal(t, "high", apiKey.Group.MaxReasoningEffort)
		require.Equal(t, ReasoningEffortOverLimitDeny, apiKey.Group.MaxReasoningEffortOverLimit)
	})

	t.Run("snapshot marker for this group means no query, even without a cap", func(t *testing.T) {
		rates := &effortCapRateRepoStub{}
		svc := NewAPIKeyService(nil, nil, nil, nil, rates, nil, &config.Config{})
		apiKey := newKey(effortCapGroup(PlatformOpenAI, "high", ""), &User{ID: 3, UserGroupMaxReasoningEffortGroupID: groupID})
		svc.applyUserGroupReasoningEffortCapForAuth(context.Background(), apiKey)
		require.Zero(t, rates.effortCalls)
		require.Equal(t, "high", apiKey.Group.MaxReasoningEffort)
	})

	t.Run("platforms without a reasoning ceiling are not looked up", func(t *testing.T) {
		rates := &effortCapRateRepoStub{effort: effortCapString("low")}
		svc := NewAPIKeyService(nil, nil, nil, nil, rates, nil, &config.Config{})
		apiKey := newKey(effortCapGroup(PlatformGemini, "", ""), &User{ID: 3})
		svc.applyUserGroupReasoningEffortCapForAuth(context.Background(), apiKey)
		require.Zero(t, rates.effortCalls)
		require.Empty(t, apiKey.Group.MaxReasoningEffort)
	})
}

func TestAdminService_BatchSetGroupReasoningEffortOverrides(t *testing.T) {
	newSvc := func(group *Group) (*adminServiceImpl, *userGroupRateRepoStubForGroupRate, *authCacheInvalidatorStub) {
		repo := &userGroupRateRepoStubForGroupRate{}
		invalidator := &authCacheInvalidatorStub{}
		groups := &groupRepoStubForAdmin{getByIDByID: map[int64]*Group{}}
		if group != nil {
			groups.getByIDByID[group.ID] = group
		}
		return &adminServiceImpl{userGroupRateRepo: repo, groupRepo: groups, authCacheInvalidator: invalidator}, repo, invalidator
	}
	ctx := context.Background()

	t.Run("normalizes values, treats empty as clear and invalidates the auth cache", func(t *testing.T) {
		svc, repo, invalidator := newSvc(&Group{ID: 10, Platform: PlatformOpenAI, MaxReasoningEffort: "high"})
		err := svc.BatchSetGroupReasoningEffortOverrides(ctx, 10, []GroupReasoningEffortOverrideInput{
			{UserID: 2, MaxReasoningEffort: effortCapString(" Medium ")},
			{UserID: 3, MaxReasoningEffort: effortCapString("")},
			{UserID: 4},
		})
		require.NoError(t, err)
		require.Equal(t, int64(10), repo.effortSyncedGroupID)
		require.Equal(t, []GroupReasoningEffortOverrideInput{
			{UserID: 2, MaxReasoningEffort: effortCapString("medium")},
			{UserID: 3},
			{UserID: 4},
		}, repo.effortSyncedEntries)
		require.Equal(t, []int64{10}, invalidator.groupIDs)
	})

	rejected := []struct {
		name  string
		group *Group
		value string
		code  int
	}{
		{"value the platform does not support", &Group{ID: 10, Platform: PlatformAnthropic}, "minimal", http.StatusBadRequest},
		{"unknown value", &Group{ID: 10, Platform: PlatformOpenAI}, "turbo", http.StatusBadRequest},
		{"above the group's ceiling", &Group{ID: 10, Platform: PlatformOpenAI, MaxReasoningEffort: "medium"}, "high", http.StatusBadRequest},
		{"group without a reasoning ceiling", &Group{ID: 10, Platform: PlatformGemini}, "medium", http.StatusBadRequest},
		{"missing group", nil, "medium", http.StatusNotFound},
	}
	for _, tt := range rejected {
		t.Run("rejects "+tt.name, func(t *testing.T) {
			svc, repo, invalidator := newSvc(tt.group)
			err := svc.BatchSetGroupReasoningEffortOverrides(ctx, 10, []GroupReasoningEffortOverrideInput{
				{UserID: 2, MaxReasoningEffort: effortCapString(tt.value)},
			})
			require.Error(t, err)
			require.Equal(t, tt.code, infraerrors.Code(err))
			require.Zero(t, repo.effortSyncCalls)
			require.Empty(t, invalidator.groupIDs)
		})
	}
}

func TestAdminService_ClearGroupReasoningEffortOverrides(t *testing.T) {
	repo := &userGroupRateRepoStubForGroupRate{}
	invalidator := &authCacheInvalidatorStub{}
	svc := &adminServiceImpl{userGroupRateRepo: repo, authCacheInvalidator: invalidator}

	require.NoError(t, svc.ClearGroupReasoningEffortOverrides(context.Background(), 10))
	require.Equal(t, int64(10), repo.effortClearedGroupID)
	require.Equal(t, []int64{10}, invalidator.groupIDs)
}
