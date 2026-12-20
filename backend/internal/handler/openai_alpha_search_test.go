package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type alphaSearchUpstream struct {
	service.HTTPUpstream
	successAccount int64
	calls          []int64
}

const alphaSearchSuccess = `{"output":"search result"}`

func alphaSearchRejection(accountID int64) string {
	return fmt.Sprintf(`{ "error": {"message": "rejected by %d"} }`+"\n", accountID)
}

func (u *alphaSearchUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.calls = append(u.calls, accountID)
	status, contentType, body := http.StatusBadRequest, "application/problem+json", alphaSearchRejection(accountID)
	if accountID == u.successAccount {
		status, contentType, body = http.StatusOK, "application/json", alphaSearchSuccess
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func TestAlphaSearchBadRequestFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name           string
		accountCount   int
		successAccount int64
		maxSwitches    int
		firstType      string
		wantCalls      []int64
		wantStatus     int
		wantBody       string
	}{
		{"next account succeeds", 2, 2, 2, service.AccountTypeAPIKey, []int64{1, 2}, http.StatusOK, alphaSearchSuccess},
		{"single account", 1, 0, 2, service.AccountTypeAPIKey, []int64{1}, http.StatusBadRequest, alphaSearchRejection(1)},
		{"all accounts reject", 2, 0, 3, service.AccountTypeAPIKey, []int64{1, 2}, http.StatusBadRequest, alphaSearchRejection(2)},
		{"switch limit", 3, 3, 1, service.AccountTypeAPIKey, []int64{1, 2}, http.StatusBadRequest, alphaSearchRejection(2)},
		{"oauth passes through", 2, 2, 2, service.AccountTypeOAuth, []int64{1}, http.StatusBadRequest, alphaSearchRejection(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &openAIWSFailoverHandlerAccountRepoStub{}
			for i := 1; i <= tc.accountCount; i++ {
				account := newPinnedCodexAccount(int64(i), service.StatusActive, true, false)
				account.Concurrency = 0
				account.Credentials["pool_mode"] = true
				account.Credentials["pool_mode_retry_status_codes"] = []any{400}
				repo.accounts = append(repo.accounts, account)
			}
			if tc.firstType == service.AccountTypeOAuth {
				repo.accounts[0].Type = tc.firstType
				repo.accounts[0].Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-account"}
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			upstream := &alphaSearchUpstream{successAccount: tc.successAccount}
			usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(repo, usage, nil, nil, nil, nil, nil, cfg,
				nil, nil, service.NewBillingService(cfg, nil), service.NewRateLimitService(repo, nil, cfg, nil, nil), billing, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
			h.maxAccountSwitches = tc.maxSwitches
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-5.6-sol","commands":{"search_query":[{"q":"news"}]}}`))
			group := &service.Group{ID: 42, Platform: service.PlatformOpenAI}
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 2}})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 2})

			h.AlphaSearch(c)

			require.Equal(t, tc.wantCalls, upstream.calls)
			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, tc.wantBody, rec.Body.String())
			require.Empty(t, repo.rateLimitedIDs)
			if tc.wantStatus == http.StatusOK {
				require.Len(t, usage.created, 1)
				require.Equal(t, tc.successAccount, (<-usage.created).AccountID)
				require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			} else {
				require.Empty(t, usage.created)
				require.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
			}
		})
	}
}

// alphaSearchHeaderUpstream 记下发给上游的回合信息请求头。
type alphaSearchHeaderUpstream struct {
	service.HTTPUpstream
	turnMetadata []string
}

func (u *alphaSearchHeaderUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.turnMetadata = append(u.turnMetadata, req.Header.Get("X-Codex-Turn-Metadata"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(alphaSearchSuccess)),
	}, nil
}

// 搜索请求带着对话的回合信息头：分组推理强度上限把对话压到 medium 时，搜索请求里那份回合信息与对话请求一样
// 写 medium；没超上限时不改。
func TestAlphaSearchTurnMetadataFollowsReasoningCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ name, selected, want string }{
		{"ceiling_lowers_selected", "max", "medium"},
		{"within_ceiling", "low", "low"},
		{"ultra_follows_ceiling", "ultra", "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 同一个账号先不设上限发一次作基线：转发路径会按账号改写回合信息里的身份字段，设了上限后只能多改
			// reasoning_effort 这一处，其余字段、顺序和编码与基线逐字节相同。
			// 组合分组的账号池在 handler 里还没定下目标平台，同样按分组策略改。
			for _, platform := range []string{service.PlatformOpenAI, service.PlatformComposite} {
				base := runAlphaSearchTurnMetadataCaseOnPlatform(t, platform, tc.selected, "")
				capped := runAlphaSearchTurnMetadataCaseOnPlatform(t, platform, tc.selected, "medium")
				want := strings.Replace(base, `"reasoning_effort":"`+tc.selected+`"`, `"reasoning_effort":"`+tc.want+`"`, 1)
				require.Contains(t, base, `"reasoning_effort":"`+tc.selected+`"`, platform)
				require.Equal(t, want, capped, platform)
			}
		})
	}
}

// runAlphaSearchTurnMetadataCaseOnPlatform 用 OAuth 账号在平台为 platform 的分组里转发一次带 Codex 回合信息（所选档位
// selected）的搜索请求，分组推理上限为 ceiling（为空时不设），返回上游收到的回合信息请求头；组合分组按只含 OpenAI 的账号池处理。
func runAlphaSearchTurnMetadataCaseOnPlatform(t *testing.T, platform, selected, ceiling string) string {
	t.Helper()
	account := newPinnedCodexAccount(1, service.StatusActive, true, false)
	account.Concurrency = 0
	account.Type = service.AccountTypeOAuth
	account.Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-account"}
	repo := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{account}}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	upstream := &alphaSearchHeaderUpstream{}
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(repo, usage, nil, nil, nil, nil, nil, cfg,
		nil, nil, service.NewBillingService(cfg, nil), service.NewRateLimitService(repo, nil, cfg, nil, nil), billing, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"news"}]}}`))
	turnMetadata, _ := codexTestTurnMetadata(t, "gpt-5.4", selected)
	c.Request.Header.Set("X-Codex-Turn-Metadata", turnMetadata)
	if platform == service.PlatformComposite {
		c.Request = c.Request.WithContext(service.WithCompositeCandidatePlatforms(c.Request.Context(), []string{service.PlatformOpenAI}))
	}
	group := &service.Group{ID: 42, Platform: platform, MaxReasoningEffort: ceiling}
	if ceiling != "" {
		group.MaxReasoningEffortOverLimit = service.ReasoningEffortOverLimitDowngrade
	}
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 2}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 2})

	h.AlphaSearch(c)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, upstream.turnMetadata, 1)
	return upstream.turnMetadata[0]
}
