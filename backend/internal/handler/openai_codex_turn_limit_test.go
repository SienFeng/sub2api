//go:build unit

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 超过单轮时长上限：发给上游的正文和请求头都是收尾档位，使用记录里的「用户所选」仍是用户选的档位。
func TestResponsesTurnLimitKeepsRequestedEffortInUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := service.Account{
		ID: 3302, Name: "codex", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc-3302"},
	}
	upstream := &codexTurnMetadataUpstream{}
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 1)}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(
		&openAIWSUsageHandlerAccountRepoStub{account: account}, usage,
		nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)

	groupID := int64(3301)
	group := &service.Group{
		ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, Hydrated: true, RateMultiplier: 1,
		CodexTurnLimit: true, CodexTurnLimitMinutes: 30,
	}
	headers, body := codexTurnMetadataRequest(t, "gpt-6.3-astra", "max", "max")
	// 同一轮的第一次请求发生在 31 分钟前。
	service.DecideCodexAutomationGuard(service.CodexAutomationGuardForGroup(group), service.CodexGuardRequest{
		Body: body, Header: headers.Clone(), APIKeyID: 99, Turns: h.codexTurnLimits, Now: time.Now().Add(-31 * time.Minute),
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).
		WithContext(context.WithValue(context.Background(), ctxkey.Group, group))
	req.Header = headers.Clone()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 99, GroupID: &groupID, User: &service.User{ID: 100}, Group: group})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100, Concurrency: 0})
	h.Responses(c)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, upstream.bodies, 1)
	input := gjson.GetBytes(upstream.bodies[0], "input").Array()
	require.Equal(t, "low", input[len(input)-1].Get("reasoning.effort").Str)
	require.Contains(t, input[len(input)-2].Get("content.0.text").Str, "结束本轮")
	headerMeta, bodyMeta := codexOutboundTurnMetadata(t, upstream.headers[0], upstream.bodies[0])
	require.Equal(t, "low", gjson.Get(headerMeta, "reasoning_effort").Str)
	require.Equal(t, "low", gjson.Get(bodyMeta, "reasoning_effort").Str)

	select {
	case log := <-usage.created:
		require.Equal(t, "max", *log.RequestedReasoningEffort, "用户看到的仍是自己选的档位")
		require.Equal(t, "low", *log.ReasoningEffort)
	case <-time.After(5 * time.Second):
		t.Fatal("没有写使用记录")
	}
}
