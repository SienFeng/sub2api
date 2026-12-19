package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUpdateGroupRequestReasoningEffortMappingsTriState(t *testing.T) {
	t.Run("omitted means unchanged", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{}`), &req))
		require.Nil(t, req.ReasoningEffortMappings)
	})

	t.Run("empty array means clear", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{"reasoning_effort_mappings":[]}`), &req))
		require.NotNil(t, req.ReasoningEffortMappings)
		require.Empty(t, *req.ReasoningEffortMappings)
	})

	t.Run("non empty array means replace", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{"reasoning_effort_mappings":[{"from":"max","to":"xhigh"}]}`), &req))
		require.NotNil(t, req.ReasoningEffortMappings)
		require.Len(t, *req.ReasoningEffortMappings, 1)
		require.Equal(t, "max", (*req.ReasoningEffortMappings)[0].From)
		require.Equal(t, "xhigh", (*req.ReasoningEffortMappings)[0].To)
	})

	t.Run("accepts model scoped mappings", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{"reasoning_effort_mappings":[{"from":"max","to":"low","match_type":"prefix","model":"gpt"}]}`), &req))
		require.NotNil(t, req.ReasoningEffortMappings)
		require.Len(t, *req.ReasoningEffortMappings, 1)
		require.Equal(t, "max", (*req.ReasoningEffortMappings)[0].From)
		require.Equal(t, "low", (*req.ReasoningEffortMappings)[0].To)
		require.Equal(t, "prefix", (*req.ReasoningEffortMappings)[0].MatchType)
		require.Equal(t, "gpt", (*req.ReasoningEffortMappings)[0].Model)
	})
}

func TestBatchSetGroupReasoningEffortOverridesPassesEntries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newStubAdminService()
	h := NewGroupHandler(svc, nil, nil)
	r := gin.New()
	r.PUT("/groups/:id/reasoning-effort-overrides", h.BatchSetGroupReasoningEffortOverrides)
	r.DELETE("/groups/:id/reasoning-effort-overrides", h.ClearGroupReasoningEffortOverrides)

	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/groups/7/reasoning-effort-overrides",
		bytes.NewBufferString(`{"entries":[{"user_id":3,"max_reasoning_effort":"medium"},{"user_id":4,"max_reasoning_effort":null}]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Len(t, svc.lastReasoningEffortOverrides, 2)
	require.Equal(t, int64(3), svc.lastReasoningEffortOverrides[0].UserID)
	require.NotNil(t, svc.lastReasoningEffortOverrides[0].MaxReasoningEffort)
	require.Equal(t, "medium", *svc.lastReasoningEffortOverrides[0].MaxReasoningEffort)
	require.Nil(t, svc.lastReasoningEffortOverrides[1].MaxReasoningEffort)

	res = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/groups/7/reasoning-effort-overrides", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(res, req)
	require.Equal(t, http.StatusBadRequest, res.Code, "entries is required")

	res = httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest(http.MethodDelete, "/groups/7/reasoning-effort-overrides", nil))
	require.Equal(t, http.StatusOK, res.Code)
}
