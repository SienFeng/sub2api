//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIResponsesUsageReportsConfigurationUpdateEffort(t *testing.T) {
	const input = `[{"role":"user","content":"hello"},{"type":"configuration_update","reasoning":{"effort":"high"}}]`
	const body = `{"model":"gpt-6.1-sol","input":` + input + `,"reasoning":{"effort":"medium"}}`
	upstream := newAstraProCapturedUpstream(&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_effort","model":"gpt-6.1-sol","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":1}}`)),
	})
	account := service.Account{
		ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test-key"},
	}
	usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 1)}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(
		&openAIWSUsageHandlerAccountRepoStub{account: account}, usageRepo, nil, nil, nil, nil, nil, cfg,
		nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	c, rec := newAstraProFailoverContext(t, body)
	h.Responses(c)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, _, bodies := upstream.snapshot()
	require.Len(t, bodies, 1)
	require.Equal(t, "medium", gjson.GetBytes(bodies[0], "reasoning.effort").String())
	require.JSONEq(t, input, gjson.GetBytes(bodies[0], "input").Raw)
	require.Len(t, usageRepo.created, 1)
	log := dto.UsageLogFromService(<-usageRepo.created)
	require.NotNil(t, log.ReasoningEffort)
	require.Equal(t, "high", *log.ReasoningEffort)
}

type compatEffortPolicyUpstream struct {
	service.HTTPUpstream
	bodies [][]byte
}

func (u *compatEffortPolicyUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.bodies = append(u.bodies, body)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(compatStreamUsagePartialStream + compatStreamUsageCompletion)),
	}, nil
}

func TestGatewayCompatibilityHandlersReasoningEffortPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "claude-sonnet-4.5"
	for _, endpoint := range []string{"chat/completions", "responses"} {
		for _, platform := range []string{service.PlatformAnthropic, service.PlatformComposite} {
			for _, stream := range []bool{false, true} {
				for _, tc := range []struct {
					name      string
					effort    string
					ceiling   string
					overLimit string
					mappings  []service.ReasoningEffortMapping
					want      string
					denied    bool
				}{
					{name: "ceiling", effort: "high", ceiling: "medium", want: "medium"},
					{name: "mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "low"}}, want: "low"},
					{name: "mapping then ceiling", effort: "low", ceiling: "medium", mappings: []service.ReasoningEffortMapping{{From: "low", To: "high"}}, want: "medium"},
					{name: "model mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "low", MatchType: "exact", Model: model}}, want: "low"},
					{name: "other model mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "low", MatchType: "exact", Model: "other-model"}}, want: "high"},
					{name: "deny ceiling", effort: "high", ceiling: "medium", overLimit: service.ReasoningEffortOverLimitDeny, denied: true},
					{name: "deny mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "deny"}}, denied: true},
					{name: "within ceiling", effort: "low", ceiling: "medium", want: "low"},
					{name: "no policy", effort: "high", want: "high"},
					{name: "omitted", ceiling: "medium"},
				} {
					t.Run(fmt.Sprintf("%s/%s/stream=%t/%s", endpoint, platform, stream, tc.name), func(t *testing.T) {
						cfg := &config.Config{}
						groupID := int64(9400)
						group := &service.Group{
							ID: groupID, Hydrated: true, Platform: platform, Status: service.StatusActive, RateMultiplier: 1,
							MaxReasoningEffort: tc.ceiling, MaxReasoningEffortOverLimit: tc.overLimit, ReasoningEffortMappings: tc.mappings,
						}
						account := &service.Account{
							ID: 9401, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
							Status: service.StatusActive, Schedulable: true, Concurrency: 1,
							Credentials:   map[string]any{"api_key": "test-key"},
							AccountGroups: []service.AccountGroup{{AccountID: 9401, GroupID: groupID}},
						}
						cache := &countingGatewaySchedulerCache{fakeSchedulerCache: &fakeSchedulerCache{accounts: []*service.Account{account}}}
						snapshot := service.NewSchedulerSnapshotService(cache, nil, nil, nil, nil)
						upstream := &compatEffortPolicyUpstream{}
						usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 1)}
						billingRepo := &compatStreamUsageBillingRepo{}
						billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
						t.Cleanup(billingCache.Stop)
						gateway := service.NewGatewayService(
							nil, &fakeGroupRepo{group: group}, usageRepo, billingRepo, nil, nil, nil, nil, cfg,
							snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
							&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
						)
						h := &GatewayHandler{
							gatewayService: gateway, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
							concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
						}

						request := map[string]any{"model": model, "stream": stream}
						if endpoint == "chat/completions" {
							request["messages"] = []map[string]string{{"role": "user", "content": "hello"}}
							if tc.effort != "" {
								request["reasoning_effort"] = tc.effort
							}
						} else {
							request["input"] = "hello"
							if tc.effort != "" {
								request["reasoning"] = map[string]string{"effort": tc.effort}
							}
						}
						body, err := json.Marshal(request)
						require.NoError(t, err)
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						ctx := context.WithValue(context.Background(), ctxkey.Group, group)
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, bytes.NewReader(body)).WithContext(ctx)
						c.Request.Header.Set("Content-Type", "application/json")
						apiKey := &service.APIKey{
							ID: 9402, UserID: 9403, GroupID: &groupID, Group: group,
							User: &service.User{ID: 9403, Balance: 100},
						}
						c.Set(string(middleware.ContextKeyAPIKey), apiKey)
						c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})
						if endpoint == "chat/completions" {
							h.ChatCompletions(c)
						} else {
							h.Responses(c)
						}

						if tc.denied {
							require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
							errorField := "error.type"
							if endpoint == "responses" {
								errorField = "error.code"
							}
							require.Equal(t, "permission_error", gjson.Get(recorder.Body.String(), errorField).String())
							require.Empty(t, upstream.bodies)
							require.Zero(t, cache.snapshotCalls.Load(), "local policy denial precedes account selection")
							require.Empty(t, usageRepo.created)
							require.Empty(t, billingRepo.commands)
							return
						}
						// Check the final Anthropic request, beyond handler parsing and both protocol conversions.
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						require.Len(t, upstream.bodies, 1)
						require.Equal(t, tc.want, gjson.GetBytes(upstream.bodies[0], "output_config.effort").String())
						require.Equal(t, model, gjson.GetBytes(upstream.bodies[0], "model").String())
						require.Contains(t, recorder.Body.String(), "partial")
						require.Len(t, usageRepo.created, 1)
						usage := <-usageRepo.created
						if tc.effort == "" {
							require.Nil(t, usage.RequestedReasoningEffort)
						} else {
							require.Equal(t, &tc.effort, usage.RequestedReasoningEffort)
							require.Equal(t, &tc.want, usage.ReasoningEffort)
						}
					})
				}
			}
		}
	}
}

// codexTurnMetadataUpstream 记下每次发给上游的请求头和正文。「仅设备」档按官方默认用 zstd 压缩正文，解压后再记。
type codexTurnMetadataUpstream struct {
	service.HTTPUpstream
	headers []http.Header
	bodies  [][]byte
}

func (u *codexTurnMetadataUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(req.Header.Get("Content-Encoding")), "zstd") {
		decoder, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer decoder.Close()
		if body, err = decoder.DecodeAll(body, nil); err != nil {
			return nil, err
		}
	}
	u.headers = append(u.headers, req.Header.Clone())
	u.bodies = append(u.bodies, body)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_tm\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")),
	}, nil
}

func (u *codexTurnMetadataUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

// codexTurnMetadataRequest 是 Codex 0.179 的一个 HTTP 回合（回合信息字段与顺序取自 0.179 实抓），
// model / wire 是正文里的模型和档位，selected 是回合信息里的界面档位。
func codexTurnMetadataRequest(t *testing.T, model, wire, selected string) (http.Header, []byte) {
	t.Helper()
	const session, turn = codexTestSession, codexTestTurn
	turnMetadata, encodedTurnMetadata := codexTestTurnMetadata(t, model, selected)
	body := `{"model":"` + model + `","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],` +
		`"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"` + wire + `","summary":"auto","context":"all_turns"},` +
		`"store":false,"include":["reasoning.encrypted_content"],"prompt_cache_key":"` + session + `","text":{"verbosity":"low"},` +
		`"client_metadata":{"originator":"Codex Desktop","session_id":"` + session + `","x-codex-window-id":"` + session + `:0",` +
		`"root_turn_id":"` + turn + `","thread_id":"` + session + `","x-codex-turn-metadata":` + encodedTurnMetadata +
		`,"turn_id":"` + turn + `","x-codex-installation-id":"8c8c6a96-1111-4111-8111-111111111111"}}`
	h := http.Header{}
	h.Set("User-Agent", "Codex Desktop/0.179.0 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1219.0)")
	h.Set("originator", "Codex Desktop")
	h.Set("accept", "text/event-stream")
	h.Set("content-type", "application/json")
	h.Set("x-codex-exclude", "tools")
	h.Set("x-codex-beta-features", "remote_compaction_v2")
	h.Set("session-id", session)
	h.Set("thread-id", session)
	h.Set("x-client-request-id", session)
	h.Set("x-codex-window-id", session+":0")
	h.Set("x-codex-turn-metadata", turnMetadata)
	return h, []byte(body)
}

// sendCodexTurnThroughResponses 让一个 Codex 回合从 Responses 入口走完整个转发，返回发给上游的请求头和正文。
func sendCodexTurnThroughResponses(t *testing.T, account service.Account, ceiling string, headers http.Header, body []byte) (http.Header, []byte) {
	t.Helper()
	upstream := &codexTurnMetadataUpstream{}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(
		&openAIWSUsageHandlerAccountRepoStub{account: account}, &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 1)},
		nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	groupID := int64(3201)
	group := &service.Group{
		ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, Hydrated: true, RateMultiplier: 1,
		MaxReasoningEffort: ceiling, MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
	}
	// 与鉴权中间件一样把分组放进请求上下文：转发路径按它套 GPT-6.3 Persistent 上限。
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
	return upstream.headers[0], upstream.bodies[0]
}

func codexOutboundTurnMetadata(t *testing.T, headers http.Header, body []byte) (string, string) {
	t.Helper()
	header := headers.Get("x-codex-turn-metadata")
	inBody := gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String()
	require.NotEmpty(t, header)
	require.NotEmpty(t, inBody)
	return header, inBody
}

// 分组推理上限把 Codex 本轮档位压低后，发给上游的请求头和正文里的两份回合信息都写成实际发出的档位；
// 与不设上限时相比，出站请求只差这几处档位。透传、非透传和「仅设备」档各走一遍。
func TestOpenAIResponsesCodexTurnMetadataFollowsReasoningCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const seed = "44444444-4444-4444-8444-444444444444"
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{name: "http", extra: map[string]any{}},
		{name: "http_passthrough", extra: map[string]any{"openai_passthrough": true}},
		{name: "device_only", extra: map[string]any{"codex_fingerprint_mode": "device", "codex_fingerprint_seed": seed}},
		{name: "device_only_passthrough", extra: map[string]any{"codex_fingerprint_mode": "device", "codex_fingerprint_seed": seed, "openai_passthrough": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := service.Account{
				ID: 3202, Name: "codex", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, Concurrency: 4, Extra: tc.extra,
				Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc-3202"},
			}
			headers, body := codexTurnMetadataRequest(t, "gpt-6.3-astra", "max", "max")
			baseHeaders, baseBody := sendCodexTurnThroughResponses(t, account, "", headers, body)
			cappedHeaders, cappedBody := sendCodexTurnThroughResponses(t, account, "medium", headers, body)

			baseHeaderTM, baseBodyTM := codexOutboundTurnMetadata(t, baseHeaders, baseBody)
			require.Equal(t, "max", gjson.GetBytes(baseBody, "reasoning.effort").String())
			require.Equal(t, "max", gjson.Get(baseHeaderTM, "reasoning_effort").String())
			require.Equal(t, "max", gjson.Get(baseBodyTM, "reasoning_effort").String())

			cappedHeaderTM, cappedBodyTM := codexOutboundTurnMetadata(t, cappedHeaders, cappedBody)
			require.Equal(t, "medium", gjson.GetBytes(cappedBody, "reasoning.effort").String())
			require.Equal(t, "medium", gjson.Get(cappedHeaderTM, "reasoning_effort").String())
			require.Equal(t, "medium", gjson.Get(cappedBodyTM, "reasoning_effort").String())
			// 「仅设备」档确实生效：按官方直连写法用 zstd 压缩正文，其它档不压缩。
			require.Equal(t, tc.extra["codex_fingerprint_mode"] == "device", cappedHeaders.Get("Content-Encoding") == "zstd")

			lowered := func(raw string) string {
				return strings.Replace(raw, `"reasoning_effort":"max"`, `"reasoning_effort":"medium"`, 1)
			}
			require.Equal(t, lowered(baseHeaderTM), cappedHeaderTM)
			require.Equal(t, lowered(baseBodyTM), cappedBodyTM)
			wantBody := bytes.Replace(baseBody, []byte(`"effort":"max"`), []byte(`"effort":"medium"`), 1)
			wantBody = bytes.Replace(wantBody, []byte(`\"reasoning_effort\":\"max\"`), []byte(`\"reasoning_effort\":\"medium\"`), 1)
			require.Equal(t, string(wantBody), string(cappedBody))
			baseHeaders.Set("x-codex-turn-metadata", lowered(baseHeaderTM))
			require.Equal(t, baseHeaders, cappedHeaders)
		})
	}
}

// 别名模型经账号映射成 GPT-6.3、用户选了 Persistent 时，转发路径按分组上限把 disabled 换成上限档，
// 两份回合信息同样从 persistent 改成上限档。透传不套账号映射，那条线路在服务层测
// （TestOpenAIForwardGPT63PersistentCeilingKeepsCodexTurnMetadataInStep）。
func TestOpenAIResponsesCodexTurnMetadataFollowsMappedPersistentCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := service.Account{
		ID: 3203, Name: "codex", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4, Extra: map[string]any{},
		Credentials: map[string]any{
			"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc-3203",
			"model_mapping": map[string]any{"codex-alias": "gpt-6.3-astra"},
		},
	}
	headers, body := codexTurnMetadataRequest(t, "codex-alias", "disabled", "persistent")
	baseHeaders, baseBody := sendCodexTurnThroughResponses(t, account, "", headers, body)
	baseHeaderTM, baseBodyTM := codexOutboundTurnMetadata(t, baseHeaders, baseBody)
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(baseBody, "model").String())
	require.Equal(t, "persistent", gjson.Get(baseHeaderTM, "reasoning_effort").String())
	require.Equal(t, "persistent", gjson.Get(baseBodyTM, "reasoning_effort").String())

	cappedHeaders, cappedBody := sendCodexTurnThroughResponses(t, account, "high", headers, body)
	cappedHeaderTM, cappedBodyTM := codexOutboundTurnMetadata(t, cappedHeaders, cappedBody)
	require.Equal(t, "high", gjson.GetBytes(cappedBody, "reasoning.effort").String())
	require.Equal(t, "high", gjson.Get(cappedHeaderTM, "reasoning_effort").String())
	require.Equal(t, "high", gjson.Get(cappedBodyTM, "reasoning_effort").String())
	require.Equal(t, strings.Replace(baseHeaderTM, `"reasoning_effort":"persistent"`, `"reasoning_effort":"high"`, 1), cappedHeaderTM)
}

// 别名经渠道映射成 GPT-6.3、用户选了 Persistent：帧在定下上游模型后按分组上限把 disabled 换成上限档，回合信息跟着改。
// 选号时只知道客户端模型，上游握手头（转 HTTP 时是每个请求的请求头）也要按第一帧的上游模型改成同一档。
func TestOpenAIResponsesWebSocketCodexTurnMetadataFollowsMappedPersistentCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeHTTPBridge} {
		previous := "resp_usage_e2e_1"
		if mode == service.OpenAIWSIngressModeHTTPBridge {
			previous = "resp_grok_test"
		}
		t.Run(mode, func(t *testing.T) {
			handshake := codexWSHandshake(t, "codex-alias", "persistent")
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4205, Platform: service.PlatformOpenAI,
					MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
				},
				channelMapping: map[string]string{"codex-alias": "gpt-6.3-astra"},
				clientHeaders:  handshake,
				firstPayload:   codexWSFrame(t, "codex-alias", "disabled", "", "persistent", ""),
				secondPayload:  codexWSFrame(t, "codex-alias", "disabled", "", "persistent", previous),
			})
			require.Len(t, got.upstreamPayloads, 2)
			for i, frame := range got.upstreamPayloads {
				require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(frame, "model").String(), "frame %d", i+1)
				require.Equal(t, "high", gjson.GetBytes(frame, "reasoning.effort").String(), "frame %d", i+1)
				require.Equal(t, "high", codexFrameSelectedEffort(frame), "frame %d", i+1)
			}
			require.NotEmpty(t, got.upstreamHeaders)
			want := strings.Replace(handshake["x-codex-turn-metadata"], `"reasoning_effort":"persistent"`, `"reasoning_effort":"high"`, 1)
			for i, headers := range got.upstreamHeaders {
				require.Equal(t, want, headers.Get("x-codex-turn-metadata"), "upstream request %d", i+1)
			}
		})
	}
}

// Codex 0.179 在支持换档记录的模型（codexWSUpdatesModel）上用 configuration_update 换档，顶层停在会话开始那一档；
// 其它模型（codexWSTopEffortModel）不发换档记录，每帧的顶层就是本轮档位，它的 Ultra 实发 max。
const (
	codexWSUpdatesModel   = "gpt-6.3-astra"
	codexWSTopEffortModel = "gpt-6-sol"
)

// codexWSFrame 是 Codex 0.179 经 WebSocket 发出的 response.create 帧：top 是顶层档位，update 不为空时在用户消息后面
// 追加一条换档记录（客户端的顺序），selected 是回合信息里的界面档位。previousResponseID 不为空时是只带本轮新增 input 的增量帧。
func codexWSFrame(t *testing.T, model, top, update, selected, previousResponseID string) string {
	t.Helper()
	const session, turn = codexTestSession, codexTestTurn
	_, encodedTurnMetadata := codexTestTurnMetadata(t, model, selected)
	input := `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	if update != "" {
		input += `,{"type":"configuration_update","reasoning":{"effort":"` + update + `"}}`
	}
	previous := ""
	if previousResponseID != "" {
		previous = `"previous_response_id":"` + previousResponseID + `",`
	}
	return `{"type":"response.create","model":"` + model + `",` + previous + `"stream":true,"input":[` + input + `],` +
		`"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"` + top + `","summary":"auto","context":"all_turns"},` +
		`"store":false,"include":["reasoning.encrypted_content"],"prompt_cache_key":"` + session + `",` +
		`"client_metadata":{"originator":"Codex Desktop","session_id":"` + session + `","x-codex-window-id":"` + session + `:0",` +
		`"thread_id":"` + session + `","x-codex-turn-metadata":` + encodedTurnMetadata + `,"turn_id":"` + turn + `"}}`
}

// codexWSHandshake 是 Codex 0.179 建 WebSocket 连接时带的请求头，回合信息写的是建连时所选的档位。
func codexWSHandshake(t *testing.T, model, selected string) map[string]string {
	t.Helper()
	headers, _ := codexTurnMetadataRequest(t, model, selected, selected)
	out := map[string]string{}
	for _, name := range []string{"User-Agent", "originator", "session-id", "thread-id", "x-codex-window-id", "x-codex-turn-metadata"} {
		out[name] = headers.Get(name)
	}
	return out
}

func codexFrameSelectedEffort(frame []byte) string {
	return gjson.Get(gjson.GetBytes(frame, "client_metadata.x-codex-turn-metadata").String(), "reasoning_effort").String()
}

// lastCodexFrameUpdateEffort 返回 input 里最后一条换档记录的档位，没有换档记录时用例失败。
func lastCodexFrameUpdateEffort(t *testing.T, frame []byte) string {
	t.Helper()
	efforts := codexFrameUpdateEfforts(frame)
	require.NotEmpty(t, efforts, "frame has no configuration_update")
	return efforts[len(efforts)-1]
}

// codexFrameUpdateEfforts 返回 input 里每条换档记录的档位（转 HTTP 时增量帧会被补成完整 input）。
func codexFrameUpdateEfforts(frame []byte) []string {
	var efforts []string
	gjson.GetBytes(frame, "input").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").String() == "configuration_update" {
			efforts = append(efforts, item.Get("reasoning.effort").String())
		}
		return true
	})
	return efforts
}

// 被限档（medium）的用户用 Codex 0.179 经 WebSocket 连进来：上游握手头、每一帧的正文档位和回合信息都按分组上限换算。
// 第二个场景在会话中途换到 max：换档记录在第 2 帧，第 3 帧的顶层仍是会话开始时的 low，回合信息照样要压到上限。
// 连接池、透传和转 HTTP 三种模式各走一遍。
func TestOpenAIResponsesWebSocketCodexTurnMetadataFollowsReasoningCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ceilingGroup := func() *service.Group {
		return &service.Group{
			ID: 4201, Platform: service.PlatformOpenAI,
			MaxReasoningEffort: "medium", MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
		}
	}
	for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeHTTPBridge} {
		bridged := mode == service.OpenAIWSIngressModeHTTPBridge
		// 增量帧接在上一轮的响应后面：测试上游按 WebSocket 回合编号回 resp_usage_e2e_N，转 HTTP 时固定回 resp_grok_test。
		previous := func(turn int) string {
			if bridged {
				return "resp_grok_test"
			}
			return fmt.Sprintf("resp_usage_e2e_%d", turn)
		}
		t.Run(mode+"/connect_at_max", func(t *testing.T) {
			handshake := codexWSHandshake(t, codexWSUpdatesModel, "max")
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode:   mode,
				group:         ceilingGroup(),
				clientHeaders: handshake,
				firstPayload:  codexWSFrame(t, codexWSUpdatesModel, "max", "", "max", ""),
				secondPayload: codexWSFrame(t, codexWSUpdatesModel, "max", "", "max", previous(1)),
			})
			require.Len(t, got.upstreamPayloads, 2)
			for i, frame := range got.upstreamPayloads {
				require.Equal(t, "medium", gjson.GetBytes(frame, "reasoning.effort").String(), "frame %d", i+1)
				require.Equal(t, "medium", codexFrameSelectedEffort(frame), "frame %d", i+1)
			}
			if bridged {
				require.Len(t, got.upstreamHeaders, 2)
			} else {
				require.Len(t, got.upstreamHeaders, 1)
			}
			want := strings.Replace(handshake["x-codex-turn-metadata"], `"reasoning_effort":"max"`, `"reasoning_effort":"medium"`, 1)
			for i, headers := range got.upstreamHeaders {
				require.Equal(t, want, headers.Get("x-codex-turn-metadata"), "upstream request %d", i+1)
			}
		})
		t.Run(mode+"/switch_up_mid_session", func(t *testing.T) {
			handshake := codexWSHandshake(t, codexWSUpdatesModel, "low")
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode:   mode,
				group:         ceilingGroup(),
				clientHeaders: handshake,
				firstPayload:  codexWSFrame(t, codexWSUpdatesModel, "low", "", "low", ""),
				midPayload:    codexWSFrame(t, codexWSUpdatesModel, "low", "max", "max", previous(1)),
				secondPayload: codexWSFrame(t, codexWSUpdatesModel, "low", "", "max", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			first, switched, after := got.upstreamPayloads[0], got.upstreamPayloads[1], got.upstreamPayloads[2]
			require.Equal(t, "low", gjson.GetBytes(first, "reasoning.effort").String())
			require.Equal(t, "low", codexFrameSelectedEffort(first))
			require.Equal(t, []string{"medium"}, codexFrameUpdateEfforts(switched))
			require.Equal(t, "medium", codexFrameSelectedEffort(switched))
			require.Equal(t, "low", gjson.GetBytes(after, "reasoning.effort").String())
			require.Equal(t, "medium", codexFrameSelectedEffort(after), "没带换档记录的增量帧，回合信息也要压到上限")
			// 握手头建连时是 low，没超上限，不改。转 HTTP 模式每个回合的请求头沿用握手头（原有设计）。
			for i, headers := range got.upstreamHeaders {
				require.Equal(t, handshake["x-codex-turn-metadata"], headers.Get("x-codex-turn-metadata"), "upstream request %d", i+1)
			}
		})
		// 会话中途切到 Ultra：换档记录（xhigh）只在第 2 帧，第 3 帧既没有换档记录、顶层也仍是 low。
		// Ultra 实发的 xhigh / max 都超过上限 medium，两帧的回合信息都写 medium，同一回合里不能一帧 medium 一帧 ultra。
		t.Run(mode+"/switch_to_ultra_mid_session", func(t *testing.T) {
			handshake := codexWSHandshake(t, codexWSUpdatesModel, "low")
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode:   mode,
				group:         ceilingGroup(),
				clientHeaders: handshake,
				firstPayload:  codexWSFrame(t, codexWSUpdatesModel, "low", "", "low", ""),
				midPayload:    codexWSFrame(t, codexWSUpdatesModel, "low", "xhigh", "ultra", previous(1)),
				secondPayload: codexWSFrame(t, codexWSUpdatesModel, "low", "", "ultra", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			switched, after := got.upstreamPayloads[1], got.upstreamPayloads[2]
			require.Equal(t, "medium", lastCodexFrameUpdateEffort(t, switched))
			require.Equal(t, "medium", codexFrameSelectedEffort(switched))
			require.Equal(t, "low", gjson.GetBytes(after, "reasoning.effort").String())
			require.Equal(t, "medium", codexFrameSelectedEffort(after), "没带换档记录的增量帧，回合信息也要按 Ultra 的实发档位压到上限")
		})
		// 只把 max 映射成 high：会话从 max 开始，顶层一直是 max（每帧都被映射成 high）。中途切到 Ultra 后，
		// 换档记录 xhigh 不受这条映射影响，实际仍按 xhigh 推理，回合信息保持 ultra，不能被陈旧的顶层带成 high。
		t.Run(mode+"/switch_to_ultra_under_max_mapping", func(t *testing.T) {
			handshake := codexWSHandshake(t, codexWSUpdatesModel, "max")
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4202, Platform: service.PlatformOpenAI,
					ReasoningEffortMappings: []service.ReasoningEffortMapping{{From: "max", To: "high"}},
				},
				clientHeaders: handshake,
				firstPayload:  codexWSFrame(t, codexWSUpdatesModel, "max", "", "max", ""),
				midPayload:    codexWSFrame(t, codexWSUpdatesModel, "max", "xhigh", "ultra", previous(1)),
				secondPayload: codexWSFrame(t, codexWSUpdatesModel, "max", "", "ultra", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			first, switched, after := got.upstreamPayloads[0], got.upstreamPayloads[1], got.upstreamPayloads[2]
			require.Equal(t, "high", gjson.GetBytes(first, "reasoning.effort").String())
			require.Equal(t, "high", codexFrameSelectedEffort(first))
			require.Equal(t, "xhigh", lastCodexFrameUpdateEffort(t, switched))
			require.Equal(t, "ultra", codexFrameSelectedEffort(switched))
			require.Equal(t, "high", gjson.GetBytes(after, "reasoning.effort").String())
			require.Equal(t, "ultra", codexFrameSelectedEffort(after))
			want := strings.Replace(handshake["x-codex-turn-metadata"], `"reasoning_effort":"max"`, `"reasoning_effort":"high"`, 1)
			for i, headers := range got.upstreamHeaders {
				require.Equal(t, want, headers.Get("x-codex-turn-metadata"), "upstream request %d", i+1)
			}
		})
		// 同一个场景换成带日期的写法：网关的换档模型清单里没有这个名字，但 sub2api 下发的 Codex 模型目录给它的是 GPT-6.3 的
		// 官方描述，客户端照样用换档记录。连接上出现过换档记录后，第 3 帧停住的顶层 max 不是本轮档位，回合信息保持 ultra。
		t.Run(mode+"/switch_to_ultra_under_max_mapping_dated_model", func(t *testing.T) {
			const model = "gpt-6.3-astra-2026-12-11"
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4207, Platform: service.PlatformOpenAI,
					ReasoningEffortMappings: []service.ReasoningEffortMapping{{From: "max", To: "high"}},
				},
				clientHeaders: codexWSHandshake(t, model, "max"),
				firstPayload:  codexWSFrame(t, model, "max", "", "max", ""),
				midPayload:    codexWSFrame(t, model, "max", "xhigh", "ultra", previous(1)),
				secondPayload: codexWSFrame(t, model, "max", "", "ultra", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			switched, after := got.upstreamPayloads[1], got.upstreamPayloads[2]
			require.Equal(t, "xhigh", lastCodexFrameUpdateEffort(t, switched))
			require.Equal(t, "ultra", codexFrameSelectedEffort(switched))
			require.Equal(t, "high", gjson.GetBytes(after, "reasoning.effort").String())
			require.Equal(t, "ultra", codexFrameSelectedEffort(after), "连接上出现过换档记录，停住的顶层不是本轮档位")
		})
		// 0.179 实测：会话开头选 max，中途换成 low；第 3 帧没带换档记录，顶层还停在 max，回合信息是 low。使用记录的
		// 「用户所选」按回合信息记 low，实际档位按链上的换档记录记 low，不能记成 max（管理员会看到像被降档的假象）。
		t.Run(mode+"/usage_log_selection_after_mid_session_switch", func(t *testing.T) {
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode:   mode,
				group:         ceilingGroup(),
				clientHeaders: codexWSHandshake(t, codexWSUpdatesModel, "max"),
				firstPayload:  codexWSFrame(t, codexWSUpdatesModel, "max", "max", "max", ""),
				midPayload:    codexWSFrame(t, codexWSUpdatesModel, "max", "low", "low", previous(1)),
				secondPayload: codexWSFrame(t, codexWSUpdatesModel, "max", "", "low", previous(2)),
			})
			require.Len(t, got.logs, 3)
			for i, want := range []struct{ requested, effective string }{{"max", "medium"}, {"low", "low"}, {"low", "low"}} {
				require.NotNil(t, got.logs[i].RequestedReasoningEffort, "usage log %d", i+1)
				require.Equal(t, want.requested, *got.logs[i].RequestedReasoningEffort, "usage log %d", i+1)
				require.NotNil(t, got.logs[i].ReasoningEffort, "usage log %d", i+1)
				require.Equal(t, want.effective, *got.logs[i].ReasoningEffort, "usage log %d", i+1)
			}
		})
		// 0.179 实测：同一条连接上先在用换档记录的模型上发过换档记录，再换到不支持换档的 gpt-5.6-sol 并选 Ultra。客户端改发
		// 完整请求、删掉历史里的换档记录，之后增量帧的顶层就是 Ultra 实发的 max；上限 xhigh 把它压成 xhigh，回合信息跟着写 xhigh。
		t.Run(mode+"/model_switch_to_top_effort_model_after_updates", func(t *testing.T) {
			const solModel = "gpt-5.6-sol"
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4208, Platform: service.PlatformOpenAI,
					MaxReasoningEffort: "xhigh", MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
				},
				clientHeaders: codexWSHandshake(t, codexWSUpdatesModel, "max"),
				firstPayload:  codexWSFrame(t, codexWSUpdatesModel, "max", "max", "max", ""),
				midPayload:    codexWSFrame(t, solModel, "max", "", "ultra", ""),
				secondPayload: codexWSFrame(t, solModel, "max", "", "ultra", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			for i, frame := range got.upstreamPayloads[1:] {
				require.Equal(t, "xhigh", gjson.GetBytes(frame, "reasoning.effort").String(), "frame %d", i+2)
				require.Equal(t, "xhigh", codexFrameSelectedEffort(frame), "frame %d：换模型后的完整请求里没有换档记录，顶层就是本轮档位", i+2)
			}
		})
		// 建连时就选着 Ultra：握手头写 ultra。第一帧（完整请求）的顶层就是这个模型 Ultra 实发的 max，上限 xhigh 把它压成 xhigh；
		// 握手头（转 HTTP 时是每个请求的请求头）按第一帧的实发档位换算，也写 xhigh。
		t.Run(mode+"/connect_at_ultra_on_top_effort_model", func(t *testing.T) {
			handshake := codexWSHandshake(t, codexWSTopEffortModel, "ultra")
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4206, Platform: service.PlatformOpenAI,
					MaxReasoningEffort: "xhigh", MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
				},
				clientHeaders: handshake,
				firstPayload:  codexWSFrame(t, codexWSTopEffortModel, "max", "", "ultra", ""),
				secondPayload: codexWSFrame(t, codexWSTopEffortModel, "max", "", "ultra", previous(1)),
			})
			require.Len(t, got.upstreamPayloads, 2)
			for i, frame := range got.upstreamPayloads {
				require.Equal(t, "xhigh", gjson.GetBytes(frame, "reasoning.effort").String(), "frame %d", i+1)
				require.Equal(t, "xhigh", codexFrameSelectedEffort(frame), "frame %d", i+1)
			}
			require.NotEmpty(t, got.upstreamHeaders)
			want := strings.Replace(handshake["x-codex-turn-metadata"], `"reasoning_effort":"ultra"`, `"reasoning_effort":"xhigh"`, 1)
			for i, headers := range got.upstreamHeaders {
				require.Equal(t, want, headers.Get("x-codex-turn-metadata"), "upstream request %d", i+1)
			}
		})
		// 不发换档记录的模型：每帧的顶层就是本轮档位，切到 Ultra 后的增量帧顶层是 Ultra 实发的 max。上限 xhigh 把它压成
		// xhigh，实际按 xhigh 推理，这两帧的回合信息都写 xhigh，不能留着 ultra（这个模型的 Ultra 是 max）。
		t.Run(mode+"/top_effort_model_ultra_under_xhigh_ceiling", func(t *testing.T) {
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4203, Platform: service.PlatformOpenAI,
					MaxReasoningEffort: "xhigh", MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDowngrade,
				},
				clientHeaders: codexWSHandshake(t, codexWSTopEffortModel, "low"),
				firstPayload:  codexWSFrame(t, codexWSTopEffortModel, "low", "", "low", ""),
				midPayload:    codexWSFrame(t, codexWSTopEffortModel, "max", "", "ultra", previous(1)),
				secondPayload: codexWSFrame(t, codexWSTopEffortModel, "max", "", "ultra", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			for i, frame := range got.upstreamPayloads[1:] {
				require.Equal(t, "xhigh", gjson.GetBytes(frame, "reasoning.effort").String(), "frame %d", i+2)
				require.Equal(t, "xhigh", codexFrameSelectedEffort(frame), "frame %d", i+2)
			}
		})
		// 同一个模型只把 max 映射成 high：Ultra 实发的 max 换成了 high，回合信息写 high，不能出现「ultra + 实发 high」。
		t.Run(mode+"/top_effort_model_ultra_under_max_mapping", func(t *testing.T) {
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode: mode,
				group: &service.Group{
					ID: 4204, Platform: service.PlatformOpenAI,
					ReasoningEffortMappings: []service.ReasoningEffortMapping{{From: "max", To: "high"}},
				},
				clientHeaders: codexWSHandshake(t, codexWSTopEffortModel, "max"),
				firstPayload:  codexWSFrame(t, codexWSTopEffortModel, "max", "", "max", ""),
				midPayload:    codexWSFrame(t, codexWSTopEffortModel, "max", "", "ultra", previous(1)),
				secondPayload: codexWSFrame(t, codexWSTopEffortModel, "max", "", "ultra", previous(2)),
			})
			require.Len(t, got.upstreamPayloads, 3)
			for i, frame := range got.upstreamPayloads {
				require.Equal(t, "high", gjson.GetBytes(frame, "reasoning.effort").String(), "frame %d", i+1)
				require.Equal(t, "high", codexFrameSelectedEffort(frame), "frame %d", i+1)
			}
		})
	}
}
