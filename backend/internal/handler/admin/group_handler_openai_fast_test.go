package admin

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGroupRequestsDecodeForceOpenAIFast(t *testing.T) {
	var createReq CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"fast","force_openai_fast":true,"free_openai_fast":true}`), &createReq))
	require.True(t, createReq.ForceOpenAIFast)
	require.True(t, createReq.FreeOpenAIFast)

	var updateReq UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"force_openai_fast":false,"free_openai_fast":false}`), &updateReq))
	require.NotNil(t, updateReq.ForceOpenAIFast)
	require.False(t, *updateReq.ForceOpenAIFast)
	require.NotNil(t, updateReq.FreeOpenAIFast)
	require.False(t, *updateReq.FreeOpenAIFast)

	var omitted UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.Nil(t, omitted.ForceOpenAIFast)
	require.Nil(t, omitted.FreeOpenAIFast)
}

func TestGroupRequestsDecodeForceOpenAIUltrafast(t *testing.T) {
	var createReq CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"ultrafast","force_openai_ultrafast":true}`), &createReq))
	require.True(t, createReq.ForceOpenAIUltrafast)
	require.False(t, createReq.ForceOpenAIFast)

	var updateReq UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"force_openai_fast":false,"force_openai_ultrafast":true}`), &updateReq))
	require.NotNil(t, updateReq.ForceOpenAIUltrafast)
	require.True(t, *updateReq.ForceOpenAIUltrafast)
	require.NotNil(t, updateReq.ForceOpenAIFast)
	require.False(t, *updateReq.ForceOpenAIFast)

	var omitted UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.Nil(t, omitted.ForceOpenAIUltrafast)
}

func TestGroupRequestsDecodeCodexModeFilters(t *testing.T) {
	var createReq CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"codex","codex_filter_ultra":true,"codex_filter_persistent":true,`+
		`"codex_filter_ultra_effort":"high","codex_filter_persistent_effort":"low"}`), &createReq))
	require.True(t, createReq.CodexFilterUltra)
	require.True(t, createReq.CodexFilterPersistent)
	require.Equal(t, "high", createReq.CodexFilterUltraEffort)
	require.Equal(t, "low", createReq.CodexFilterPersistentEffort)

	var updateReq UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"codex_filter_ultra":false,"codex_filter_persistent_effort":""}`), &updateReq))
	require.NotNil(t, updateReq.CodexFilterUltra)
	require.False(t, *updateReq.CodexFilterUltra)
	require.Nil(t, updateReq.CodexFilterPersistent, "没传的开关不改")
	require.Nil(t, updateReq.CodexFilterUltraEffort, "没传的档位不改")
	require.NotNil(t, updateReq.CodexFilterPersistentEffort, "传空串表示恢复默认档位")
	require.Empty(t, *updateReq.CodexFilterPersistentEffort)
}

func TestGroupRequestsDecodeCodexAutomationGuard(t *testing.T) {
	var createReq CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"codex","codex_filter_goal":true,"codex_filter_goal_effort":"low",`+
		`"codex_exec_serial":true,"codex_subagent_serial":true}`), &createReq))
	require.True(t, createReq.CodexFilterGoal)
	require.Equal(t, "low", createReq.CodexFilterGoalEffort)
	require.True(t, createReq.CodexExecSerial)
	require.True(t, createReq.CodexSubagentSerial)

	var updateReq UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"codex_filter_goal":false,"codex_filter_goal_effort":""}`), &updateReq))
	require.NotNil(t, updateReq.CodexFilterGoal, "传 false 表示关闭")
	require.False(t, *updateReq.CodexFilterGoal)
	require.NotNil(t, updateReq.CodexFilterGoalEffort, "传空串表示改回默认档位")
	require.Empty(t, *updateReq.CodexFilterGoalEffort)
	require.Nil(t, updateReq.CodexExecSerial, "没传的开关不改")
	require.Nil(t, updateReq.CodexSubagentSerial)
}

func TestGroupRequestsDecodeCodexTurnLimit(t *testing.T) {
	var createReq CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"codex","codex_turn_limit":true,"codex_turn_limit_minutes":45,`+
		`"codex_turn_limit_effort":"medium","codex_disable_computer_use":true}`), &createReq))
	require.True(t, createReq.CodexTurnLimit)
	require.Equal(t, 45, createReq.CodexTurnLimitMinutes)
	require.Equal(t, "medium", createReq.CodexTurnLimitEffort)
	require.True(t, createReq.CodexDisableComputerUse)

	var updateReq UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"codex_turn_limit":false,"codex_turn_limit_minutes":60}`), &updateReq))
	require.False(t, *updateReq.CodexTurnLimit)
	require.Equal(t, 60, *updateReq.CodexTurnLimitMinutes)
	require.Nil(t, updateReq.CodexTurnLimitEffort, "没传的不改")
	require.Nil(t, updateReq.CodexDisableComputerUse)
}

func TestGroupRequestsDecodeOpenAISubLongContextPricing(t *testing.T) {
	var createReq CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"g","openai_sub_long_context_pricing":true}`), &createReq))
	require.True(t, createReq.OpenAISubLongContextPricing)

	var updateReq UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{}`), &updateReq))
	require.Nil(t, updateReq.OpenAISubLongContextPricing, "没传的不改")
	require.NoError(t, json.Unmarshal([]byte(`{"openai_sub_long_context_pricing":false}`), &updateReq))
	require.False(t, *updateReq.OpenAISubLongContextPricing)

	require.Nil(t, updateReq.OpenAILongContextThreshold, "没传的不改")
	require.NoError(t, json.Unmarshal([]byte(`{"openai_long_context_threshold":0}`), &updateReq))
	require.Zero(t, *updateReq.OpenAILongContextThreshold, "传 0 表示恢复跟随官方")
	require.NoError(t, json.Unmarshal([]byte(`{"openai_long_context_threshold":400000}`), &createReq))
	require.Equal(t, 400_000, createReq.OpenAILongContextThreshold)
}
