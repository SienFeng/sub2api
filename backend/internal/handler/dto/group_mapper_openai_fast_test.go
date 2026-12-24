package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGroupMapperExposesForceOpenAIFastOnlyToAdmins(t *testing.T) {
	group := &service.Group{
		ID: 7, Name: "fast", Platform: service.PlatformOpenAI, Status: service.StatusActive, ForceOpenAIFast: true, FreeOpenAIFast: true,
	}

	userJSON, err := json.Marshal(GroupFromService(group))
	require.NoError(t, err)
	require.NotContains(t, string(userJSON), "force_openai_fast")
	require.NotContains(t, string(userJSON), "free_openai_fast")

	adminJSON, err := json.Marshal(GroupFromServiceAdmin(group))
	require.NoError(t, err)
	require.Contains(t, string(adminJSON), `"force_openai_fast":true`)
	require.Contains(t, string(adminJSON), `"free_openai_fast":true`)
}

func TestGroupMapperExposesForceOpenAIUltrafastOnlyToAdmins(t *testing.T) {
	group := &service.Group{
		ID: 7, Name: "ultrafast", Platform: service.PlatformOpenAI, Status: service.StatusActive, ForceOpenAIUltrafast: true,
	}

	userJSON, err := json.Marshal(GroupFromService(group))
	require.NoError(t, err)
	require.NotContains(t, string(userJSON), "force_openai_ultrafast")

	adminJSON, err := json.Marshal(GroupFromServiceAdmin(group))
	require.NoError(t, err)
	require.Contains(t, string(adminJSON), `"force_openai_ultrafast":true`)
	require.Contains(t, string(adminJSON), `"force_openai_fast":false`)
}

func TestGroupMapperExposesCodexModeFiltersOnlyToAdmins(t *testing.T) {
	group := &service.Group{
		ID: 7, Name: "codex", Platform: service.PlatformOpenAI, Status: service.StatusActive,
		CodexFilterUltra: true, CodexFilterPersistent: true,
		CodexFilterUltraEffort: "high", CodexFilterPersistentEffort: "low",
	}

	userJSON, err := json.Marshal(GroupFromService(group))
	require.NoError(t, err)
	require.NotContains(t, string(userJSON), "codex_filter_")

	adminJSON, err := json.Marshal(GroupFromServiceAdmin(group))
	require.NoError(t, err)
	require.Contains(t, string(adminJSON), `"codex_filter_ultra":true`)
	require.Contains(t, string(adminJSON), `"codex_filter_persistent":true`)
	require.Contains(t, string(adminJSON), `"codex_filter_ultra_effort":"high"`)
	require.Contains(t, string(adminJSON), `"codex_filter_persistent_effort":"low"`)
}

func TestGroupMapperExposesCodexAutomationGuardOnlyToAdmins(t *testing.T) {
	group := &service.Group{
		ID: 8, Name: "codex", Platform: service.PlatformOpenAI, Status: service.StatusActive,
		CodexFilterGoal: true, CodexFilterGoalEffort: "low", CodexExecSerial: true, CodexSubagentSerial: true,
		CodexTurnLimit: true, CodexTurnLimitMinutes: 45, CodexTurnLimitEffort: "medium", CodexDisableComputerUse: true,
		OpenAISubLongContextPricing: true,
		OpenAILongContextThreshold:  400000,
	}

	userJSON, err := json.Marshal(GroupFromService(group))
	require.NoError(t, err)
	for _, field := range []string{"codex_filter_goal", "codex_exec_serial", "codex_subagent_serial", "codex_turn_limit", "codex_disable_computer_use", "openai_sub_long_context_pricing", "openai_long_context_threshold"} {
		require.NotContains(t, string(userJSON), field)
	}

	adminJSON, err := json.Marshal(GroupFromServiceAdmin(group))
	require.NoError(t, err)
	require.Contains(t, string(adminJSON), `"codex_filter_goal":true`)
	require.Contains(t, string(adminJSON), `"codex_filter_goal_effort":"low"`)
	require.Contains(t, string(adminJSON), `"codex_exec_serial":true`)
	require.Contains(t, string(adminJSON), `"codex_subagent_serial":true`)
	require.Contains(t, string(adminJSON), `"codex_turn_limit":true`)
	require.Contains(t, string(adminJSON), `"codex_turn_limit_minutes":45`)
	require.Contains(t, string(adminJSON), `"codex_turn_limit_effort":"medium"`)
	require.Contains(t, string(adminJSON), `"codex_disable_computer_use":true`)
	require.Contains(t, string(adminJSON), `"openai_sub_long_context_pricing":true`)
	require.Contains(t, string(adminJSON), `"openai_long_context_threshold":400000`)
}
