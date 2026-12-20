package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type wsReplayFailoverUpstream struct {
	mu     sync.Mutex
	calls  map[int64]int
	bodies map[int64][][]byte
}

func (u *wsReplayFailoverUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	body, _ := io.ReadAll(req.Body)
	u.calls[accountID]++
	u.bodies[accountID] = append(u.bodies[accountID], body)
	n := u.calls[accountID]
	sse := func(id string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"" + id + "\",\"output\":[{\"id\":\"msg_" + id + "\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok-" + id + "\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
			)),
		}
	}
	if accountID == 9921 {
		switch n {
		case 1:
			return sse("resp_f1_seed"), nil
		case 2:
			return sse("resp_f1_turn1"), nil
		default:
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"600"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)),
			}, nil
		}
	}
	return sse("resp_f1_replayed"), nil
}

func (u *wsReplayFailoverUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestOpenAIResponsesWebSocket_CurrentTurnReplayAfterContinuationIsNotRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &wsReplayFailoverUpstream{calls: map[int64]int{}, bodies: map[int64][][]byte{}}

	groupID := int64(4291)
	accounts := []service.Account{
		{
			ID: 9921, Name: "f1-apikey", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: 0,
			Credentials: map[string]any{"api_key": "sk-a", "base_url": "http://127.0.0.1:1"},
			Extra: map[string]any{
				"openai_apikey_responses_websockets_v2_enabled": true,
				"openai_apikey_responses_websockets_v2_mode":    service.OpenAIWSIngressModeHTTPBridge,
			},
		},
		{
			ID: 9922, Name: "f1-oauth", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: 5,
			Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acct"},
			Extra: map[string]any{
				"openai_oauth_responses_websockets_v2_enabled": true,
				"openai_oauth_responses_websockets_v2_mode":    service.OpenAIWSIngressModeHTTPBridge,
			},
		},
	}

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
	cfg.Gateway.MaxAccountSwitches = 2

	accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: accounts}
	rateLimitSvc := service.NewRateLimitService(accountRepo, nil, cfg, nil, nil)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)
	gatewaySvc := service.NewOpenAIGatewayService(
		accountRepo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
		service.NewBillingService(cfg, nil), rateLimitSvc, billingCacheSvc,
		upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)
	cache := &concurrencyCacheMock{
		acquireUserSlotFn: func(ctx context.Context, userID int64, maxConcurrency int, requestID string) (bool, error) {
			return true, nil
		},
		acquireAccountSlotFn: func(ctx context.Context, accountID int64, maxConcurrency int, requestID string) (bool, error) {
			return true, nil
		},
	}
	h := &OpenAIGatewayHandler{
		gatewayService:      gatewaySvc,
		billingCacheService: billingCacheSvc,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second),
		maxAccountSwitches:  2,
	}
	apiKey := &service.APIKey{
		ID: 1891, GroupID: &groupID,
		User:  &service.User{ID: 1791, Status: service.StatusActive},
		Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
		c.Next()
	})
	router.GET("/openai/v1/responses", h.ResponsesWebSocket)
	srv := httptest.NewServer(router)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/openai/v1/responses"

	dial := func() *coderws.Conn {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c, _, err := coderws.Dial(ctx, wsURL, nil)
		require.NoError(t, err)
		return c
	}
	write := func(c *coderws.Conn, s string) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, c.Write(ctx, coderws.MessageText, []byte(s)))
	}
	readUntilTerminal := func(c *coderws.Conn) ([]byte, error) {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, msg, err := c.Read(ctx)
			cancel()
			if err != nil {
				return nil, err
			}
			switch gjson.GetBytes(msg, "type").String() {
			case "response.completed", "error", "response.failed":
				return msg, nil
			}
		}
	}

	// Seed connection binds resp_f1_seed to the API-key account 9921.
	c1 := dial()
	write(c1, `{"type":"response.create","model":"gpt-5.1","input":[{"type":"message","role":"user","content":"seed"}]}`)
	msg, err := readUntilTerminal(c1)
	require.NoError(t, err)
	require.Equal(t, "resp_f1_seed", gjson.GetBytes(msg, "response.id").String(), string(msg))
	require.NoError(t, c1.Close(coderws.StatusNormalClosure, "done"))

	// Continuation connection: first frame continues resp_f1_seed (sticky hit 9921).
	c2 := dial()
	defer func() { _ = c2.CloseNow() }()
	write(c2, `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_f1_seed","input":[{"type":"message","role":"user","content":"turn1"}]}`)
	msg, err = readUntilTerminal(c2)
	require.NoError(t, err)
	require.Equal(t, "resp_f1_turn1", gjson.GetBytes(msg, "response.id").String(), string(msg))

	// Turn 2 fails on 9921 with 429 -> current-turn failover replay on 9922.
	write(c2, `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_f1_turn1","input":[{"type":"message","role":"user","content":"turn2"}]}`)
	msg, err = readUntilTerminal(c2)
	require.NoError(t, err, "connection closed instead of replaying on replacement account")
	require.Equal(t, "response.completed", gjson.GetBytes(msg, "type").String(), string(msg))
	require.Equal(t, "resp_f1_replayed", gjson.GetBytes(msg, "response.id").String())

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	require.Len(t, upstream.bodies[9922], 1)
	require.False(t, gjson.GetBytes(upstream.bodies[9922][0], "previous_response_id").Exists())
}

// wsReplayEffortUpstream 按账号回第 n 次请求：fail 返回非 nil 时回该错误响应，否则回 response.completed。
type wsReplayEffortUpstream struct {
	mu    sync.Mutex
	calls map[int64]int
	fail  func(accountID int64, n int) *http.Response
}

func (u *wsReplayEffortUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	_, _ = io.ReadAll(req.Body)
	u.calls[accountID]++
	n := u.calls[accountID]
	if resp := u.fail(accountID, n); resp != nil {
		return resp, nil
	}
	id := fmt.Sprintf("resp_effort_%d_%d", accountID, n)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"" + id + "\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
		)),
	}, nil
}

func (u *wsReplayEffortUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

// 转 HTTP 时第 2 轮上游失败、网关重放当前回合：重放载荷里的回合信息已按上限从 ultra 改成 xhigh。不管是换号重放还是
// 同号重试，重放那一轮使用记录里的「用户所选」都要沿用原来读到的 ultra。
func TestOpenAIResponsesWebSocket_CurrentTurnReplayKeepsRequestedReasoningEffort(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jsonError := func(status int, body string) *http.Response {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"600"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
	}
	cases := []struct {
		name string
		fail func(accountID int64, n int) *http.Response
	}{
		{"switch_account", func(accountID int64, n int) *http.Response {
			if accountID == 9931 && n == 2 {
				return jsonError(http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
			}
			return nil
		}},
		// 换号之后，重放帧本身在新账号上又遇到同号重试：这次重试的第一帧仍是重放帧，原值要保留。
		{"switch_then_same_account_retry", func(accountID int64, n int) *http.Response {
			switch {
			case accountID == 9931 && n == 2:
				return jsonError(http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
			case accountID == 9932 && n == 1:
				resp := jsonError(http.StatusTooManyRequests, `{"error":{"type":"server_error","message":"Our servers are currently overloaded. Please try again later."}}`)
				resp.Header.Del("Retry-After")
				return resp
			}
			return nil
		}},
		{"same_account_retry", func(accountID int64, n int) *http.Response {
			if accountID == 9931 && n == 2 {
				resp := jsonError(http.StatusTooManyRequests, `{"error":{"type":"server_error","message":"Our servers are currently overloaded. Please try again later."}}`)
				resp.Header.Del("Retry-After")
				return resp
			}
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &wsReplayEffortUpstream{calls: map[int64]int{}, fail: tc.fail}
			groupID := int64(4292)
			bridgeAccount := func(id int64, priority int) service.Account {
				return service.Account{
					ID: id, Name: fmt.Sprintf("effort-%d", id), Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: priority,
					Credentials: map[string]any{"api_key": "sk-test", "base_url": "http://127.0.0.1:1"},
					Extra: map[string]any{
						"openai_apikey_responses_websockets_v2_enabled": true,
						"openai_apikey_responses_websockets_v2_mode":    service.OpenAIWSIngressModeHTTPBridge,
					},
				}
			}
			accounts := []service.Account{bridgeAccount(9931, 0), bridgeAccount(9932, 5)}

			cfg := &config.Config{}
			cfg.RunMode = config.RunModeSimple
			cfg.Default.RateMultiplier = 1
			cfg.Security.URLAllowlist.Enabled = false
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			cfg.Gateway.OpenAIWS.Enabled = true
			cfg.Gateway.OpenAIWS.APIKeyEnabled = true
			cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
			cfg.Gateway.MaxAccountSwitches = 2

			accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: accounts}
			usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
			rateLimitSvc := service.NewRateLimitService(accountRepo, nil, cfg, nil, nil)
			billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCacheSvc.Stop)
			gatewaySvc := service.NewOpenAIGatewayService(
				accountRepo, usageRepo, nil, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), rateLimitSvc, billingCacheSvc,
				upstream, &service.DeferredService{},
				nil, nil, nil, nil, nil, nil, nil,
			)
			cache := &concurrencyCacheMock{
				acquireUserSlotFn: func(ctx context.Context, userID int64, maxConcurrency int, requestID string) (bool, error) {
					return true, nil
				},
				acquireAccountSlotFn: func(ctx context.Context, accountID int64, maxConcurrency int, requestID string) (bool, error) {
					return true, nil
				},
			}
			h := &OpenAIGatewayHandler{
				gatewayService:      gatewaySvc,
				billingCacheService: billingCacheSvc,
				apiKeyService:       &service.APIKeyService{},
				concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second),
				maxAccountSwitches:  2,
			}
			apiKey := &service.APIKey{
				ID: 1892, GroupID: &groupID,
				User: &service.User{ID: 1792, Status: service.StatusActive},
				Group: &service.Group{
					ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive,
					MaxReasoningEffort: "xhigh", MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
				},
			}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyAPIKey), apiKey)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
				c.Next()
			})
			router.GET("/openai/v1/responses", h.ResponsesWebSocket)
			srv := httptest.NewServer(router)
			defer srv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/openai/v1/responses", nil)
			require.NoError(t, err)
			defer func() { _ = conn.CloseNow() }()
			const turnMetadata = `"client_metadata":{"x-codex-turn-metadata":"{\"model\":\"gpt-5.1\",\"reasoning_effort\":\"ultra\"}"}`
			readTerminal := func() []byte {
				for {
					_, msg, err := conn.Read(ctx)
					require.NoError(t, err)
					switch gjson.GetBytes(msg, "type").String() {
					case "response.completed", "error", "response.failed":
						return msg
					}
				}
			}
			require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(
				`{"type":"response.create","model":"gpt-5.1","reasoning":{"effort":"max"},"input":[{"type":"message","role":"user","content":"first"}],`+turnMetadata+`}`)))
			first := readTerminal()
			require.Equal(t, "response.completed", gjson.GetBytes(first, "type").String(), string(first))
			require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(
				`{"type":"response.create","model":"gpt-5.1","previous_response_id":"`+gjson.GetBytes(first, "response.id").String()+
					`","reasoning":{"effort":"max"},"input":[{"type":"message","role":"user","content":"second"}],`+turnMetadata+`}`)))
			second := readTerminal()
			require.Equal(t, "response.completed", gjson.GetBytes(second, "type").String(), string(second))

			for i := 1; i <= 2; i++ {
				select {
				case log := <-usageRepo.created:
					require.NotNil(t, log.RequestedReasoningEffort, "usage log %d", i)
					require.Equal(t, "ultra", *log.RequestedReasoningEffort, "usage log %d", i)
				case <-ctx.Done():
					t.Fatalf("usage log %d not recorded", i)
				}
			}
			upstream.mu.Lock()
			defer upstream.mu.Unlock()
			switch tc.name {
			case "same_account_retry":
				require.Equal(t, 3, upstream.calls[9931], "重放应留在原账号")
				require.Zero(t, upstream.calls[9932])
			case "switch_then_same_account_retry":
				require.Equal(t, 2, upstream.calls[9932], "重放帧换号后在新账号上同号重试一次")
			default:
				require.Equal(t, 1, upstream.calls[9932], "重放应换到另一个账号")
			}
		})
	}
}
