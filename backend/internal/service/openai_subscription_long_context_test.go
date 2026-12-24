//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAISubscriptionLongContextExempt(t *testing.T) {
	oauth := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	for _, tt := range []struct {
		name    string
		account *Account
		result  *OpenAIForwardResult
		want    bool
	}{
		{name: "空账号", result: &OpenAIForwardResult{Model: "gpt-6.1-sol"}},
		{name: "空结果", account: oauth},
		{name: "订阅", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6.1-sol"}, want: true},
		{name: "别名", account: oauth, result: &OpenAIForwardResult{Model: "openai/GPT_6.1_SOL-max"}, want: true},
		{name: "压缩", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6.1-sol-openai-compact"}, want: true},
		{name: "映射到目标", account: oauth, result: &OpenAIForwardResult{Model: "custom", UpstreamModel: "gpt-6.1-sol"}, want: true},
		{name: "映射离开目标", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6.1-sol", UpstreamModel: "gpt-6-sol"}},
		{name: "仅计费标签相同", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6-sol", BillingModel: "gpt-6.1-sol"}},
		{name: "仅响应标签相同", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6-sol", UpstreamResponseModel: "gpt-6.1-sol"}},
		{name: "其他模型", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6-astra"}},
		{name: "相似名称", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6.1-sol-preview"}},
		{name: "API账号", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result: &OpenAIForwardResult{Model: "gpt-6.1-sol"}},
		{name: "其他平台", account: &Account{Platform: PlatformGrok, Type: AccountTypeOAuth}, result: &OpenAIForwardResult{Model: "gpt-6.1-sol"}},
		{name: "订阅访问令牌", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, result: &OpenAIForwardResult{Model: "gpt-6.1-sol"}, want: true},
		{name: "Terra订阅", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6.1-terra"}, want: true},
		{name: "Terra别名", account: oauth, result: &OpenAIForwardResult{Model: "openai/GPT_6.1_TERRA-none"}, want: true},
		{name: "映射到Terra", account: oauth, result: &OpenAIForwardResult{Model: "custom", UpstreamModel: "gpt-6.1-terra"}, want: true},
		{name: "Terra映射离开", account: oauth, result: &OpenAIForwardResult{Model: "gpt-6.1-terra", UpstreamModel: "gpt-5.6-terra"}},
		{name: "Terra API账号", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result: &OpenAIForwardResult{Model: "gpt-6.1-terra"}},
		{name: "Terra订阅访问令牌", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, result: &OpenAIForwardResult{Model: "gpt-6.1-terra"}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, openAISubscriptionLongContextExempt(tt.account, tt.result))
		})
	}
}

// 同时覆盖远程目录更新、静态兜底、旧计费入口和分组入口，校验真实扣款与账号成本。
func TestOpenAIGatewayServiceRecordUsage_GPT61SolSubscriptionLongContext(t *testing.T) {
	for _, catalog := range []bool{false, true} {
		for _, groupMode := range []string{"无分组", "分组关闭", "分组开启"} {
			for _, accountEnabled := range []bool{false, true} {
				for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey} {
					for _, tier := range []string{"", "priority"} {
						name := fmt.Sprintf("目录=%t/%s/账号开关=%t/%s/%s", catalog, groupMode, accountEnabled, accountType, tier)
						t.Run(name, func(t *testing.T) {
							usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
							userRepo := &openAIRecordUsageUserRepoStub{}
							svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
							if catalog {
								svc.billingService = NewBillingService(svc.cfg, newStubPricingServiceFromJSON(t, `{
									"gpt-6.1-sol": {"litellm_provider": "openai", "mode": "chat",
									"input_cost_per_token": 2e-6, "output_cost_per_token": 10e-6,
									"cache_read_input_token_cost": 0.1e-6, "cache_creation_input_token_cost": 2.5e-6,
									"input_cost_per_token_above_272k_tokens": 4e-6,
									"output_cost_per_token_above_272k_tokens": 15e-6}
								}`))
							}
							apiKey := &APIKey{ID: 1}
							if groupMode != "无分组" {
								apiKey = openAIRecordUsageAPIKeyWithGroup(svc, 1, groupMode == "分组开启")
								apiKey.GroupID = i64p(1)
								apiKey.Group.RateMultiplier = 1.1
								svc.channelService = newTestChannelServiceForStats(t, &Channel{ID: 1, Status: StatusActive}, 1, PlatformOpenAI)
							}
							account := &Account{ID: 3, Platform: PlatformOpenAI, Type: accountType,
								Extra: map[string]any{openAILongContextBillingEnabledKey: accountEnabled}}
							err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
								Result: &OpenAIForwardResult{
									RequestID: name, Model: "gpt-6.1-sol", ServiceTier: &tier, Duration: time.Second,
									// 普通输入只有 200k，由缓存使总上下文越过 272k。
									Usage: OpenAIUsage{InputTokens: 300000, OutputTokens: 2000, CacheReadInputTokens: 80000, CacheCreationInputTokens: 20000},
								},
								APIKey: apiKey, User: &User{ID: 2}, Account: account,
							})
							require.NoError(t, err)
							wantLong := accountType == AccountTypeAPIKey && (accountEnabled || groupMode == "分组开启")
							inputFactor, outputFactor, tierFactor := 1.0, 1.0, 1.0
							if wantLong {
								inputFactor, outputFactor = 2, 1.5
							}
							if tier == "priority" {
								tierFactor = 2
							}
							log := usageRepo.lastLog
							require.NotNil(t, log)
							require.Equal(t, wantLong, log.LongContextBillingApplied)
							require.InDelta(t, 200000*2e-6*inputFactor*tierFactor, log.InputCost, 1e-12)
							require.InDelta(t, 80000*0.1e-6*inputFactor*tierFactor, log.CacheReadCost, 1e-12)
							require.InDelta(t, 20000*2.5e-6*inputFactor*tierFactor, log.CacheCreationCost, 1e-12)
							require.InDelta(t, 2000*10e-6*outputFactor*tierFactor, log.OutputCost, 1e-12)
							wantTotal := (0.458*inputFactor + 0.02*outputFactor) * tierFactor
							require.InDelta(t, wantTotal, log.TotalCost, 1e-12)
							require.InDelta(t, wantTotal*1.1, log.ActualCost, 1e-12)
							require.Equal(t, 1, userRepo.deductCalls)
							require.InDelta(t, wantTotal*1.1, userRepo.lastAmount, 1e-12)
							if groupMode != "无分组" {
								wantStats := 0.478 * tierFactor
								if accountType == AccountTypeAPIKey && accountEnabled {
									wantStats = (0.458*2 + 0.02*1.5) * tierFactor
								}
								require.NotNil(t, log.AccountStatsCost)
								require.InDelta(t, wantStats, *log.AccountStatsCost, 1e-12)
							}
						})
					}
				}
			}
		}
	}
}

func TestOpenAIGatewayServiceRecordUsage_GPT61SolUsesCredentialAndUpstreamModel(t *testing.T) {
	for _, tt := range []struct {
		name       string
		model      string
		upstream   string
		parentType string
		wantTotal  float64
		wantLong   bool
	}{
		{name: "客户别名映射到目标", model: "custom", upstream: "gpt-6.1-sol", parentType: AccountTypeOAuth, wantTotal: 0.62},
		{name: "请求目标映射到旧模型", model: "gpt-6.1-sol", upstream: "gpt-6-sol", parentType: AccountTypeOAuth, wantTotal: 1.23, wantLong: true},
		{name: "其他订阅模型", model: "gpt-6-sol", parentType: AccountTypeOAuth, wantTotal: 1.23, wantLong: true},
		{name: "订阅母账号", model: "gpt-6.1-sol", parentType: AccountTypeOAuth, wantTotal: 0.62},
	} {
		t.Run(tt.name, func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			parentID := int64(4)
			svc.accountRepo = &openAIRecordUsageAccountRepoStub{account: &Account{
				ID: parentID, Platform: PlatformOpenAI, Type: tt.parentType,
				Extra: map[string]any{openAILongContextBillingEnabledKey: true},
			}}
			err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{RequestID: tt.name, Model: tt.model, UpstreamModel: tt.upstream,
					Usage: OpenAIUsage{InputTokens: 300000, OutputTokens: 2000}, Duration: time.Second},
				APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 1, true), User: &User{ID: 2},
				Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parentID, QuotaDimension: QuotaDimensionSpark},
			})
			require.NoError(t, err)
			require.Equal(t, tt.wantLong, usageRepo.lastLog.LongContextBillingApplied)
			require.InDelta(t, tt.wantTotal, usageRepo.lastLog.TotalCost, 1e-12)
		})
	}
}

func TestCalculateCostUnified_ModelLongContextExemptionPreservesCustomIntervals(t *testing.T) {
	service := NewBillingService(nil, nil)
	for _, withResolver := range []bool{false, true} {
		input := CostInput{Model: "gpt-6.1-sol", Tokens: UsageTokens{InputTokens: 300000}, RateMultiplier: 1,
			LongContextBillingEnabled: boolPtr(true), DisableModelLongContextPricing: true}
		if withResolver {
			input.Ctx = context.Background()
			input.Resolver = NewModelPricingResolver(nil, service)
		}
		cost, err := service.CalculateCostUnified(input)
		require.NoError(t, err)
		require.InDelta(t, 0.6, cost.TotalCost, 1e-12)
		require.False(t, cost.LongContextBillingApplied)
		if withResolver {
			input.Resolved = &ResolvedPricing{
				BasePricing:               &ModelPricing{InputPricePerToken: 2e-6},
				Intervals:                 []PricingInterval{{MinTokens: 272000, InputMultiplier: pricingMultiplier(3)}},
				longContextPricingEnabled: true,
			}
			cost, err = service.CalculateCostUnified(input)
			require.NoError(t, err)
			require.InDelta(t, 1.8, cost.TotalCost, 1e-12, "管理员显式区间价格应保留")
		}
	}
}

func TestOpenAIGatewayServiceRecordUsage_GPT61SolLongContextBoundary(t *testing.T) {
	for _, totalInput := range []int{271999, 272000, 272001} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
			t.Run(fmt.Sprintf("%s/%d", accountType, totalInput), func(t *testing.T) {
				usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
				svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
				err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
					Result: &OpenAIForwardResult{RequestID: "boundary", Model: "gpt-6.1-sol", Duration: time.Second,
						Usage: OpenAIUsage{InputTokens: totalInput, OutputTokens: 1000}},
					APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 1, true), User: &User{ID: 2},
					Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: accountType,
						Extra: map[string]any{openAILongContextBillingEnabledKey: true}},
				})
				require.NoError(t, err)
				wantLong := accountType == AccountTypeAPIKey && totalInput > 272000
				wantInput, wantOutput := float64(totalInput)*2e-6, 0.01
				if wantLong {
					wantInput *= 2
					wantOutput *= 1.5
				}
				require.Equal(t, wantLong, usageRepo.lastLog.LongContextBillingApplied)
				require.InDelta(t, wantInput, usageRepo.lastLog.InputCost, 1e-12)
				require.InDelta(t, wantOutput, usageRepo.lastLog.OutputCost, 1e-12)
			})
		}
	}
}

func TestOpenAIGatewayServiceRecordUsage_GPT61SolExemptionSurvivesRepricing(t *testing.T) {
	for _, charged := range []bool{false, true} {
		t.Run(fmt.Sprintf("订阅加收=%t", charged), func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			userRepo := &openAIRecordUsageUserRepoStub{}
			svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
			apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, true)
			apiKey.GroupID = i64p(1)
			apiKey.Group.Platform = PlatformOpenAI
			apiKey.Group.RateMultiplier = 1.1
			apiKey.Group.FreeOpenAIFast = true
			apiKey.Group.OpenAISubLongContextPricing = charged
			svc.channelService = newTestChannelServiceForStats(t, &Channel{ID: 1, Status: StatusActive}, 1, PlatformOpenAI)
			tier := "priority"
			err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{
					RequestID: "repricing", Model: "gpt-6-sol", UpstreamModel: "gpt-6.1-sol", BillingModel: "gpt-6-sol",
					UpstreamResponseModel: "gpt-6.1-sol", ServiceTier: &tier, Duration: time.Second,
					Usage: OpenAIUsage{InputTokens: 300000, OutputTokens: 2000, CacheReadInputTokens: 80000},
				},
				APIKey: apiKey, User: &User{ID: 2},
				Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Extra: map[string]any{openAILongContextBillingEnabledKey: true}},
				ChannelUsageFields: ChannelUsageFields{BillingModelSource: BillingModelSourceResponse},
			})
			require.NoError(t, err)
			// 响应模型改用较低的缓存价；免费 Fast 再按标准档扣款，两次重算都要沿用同一个豁免结论。
			const inputCost, outputCost = 220000*2e-6 + 80000*0.1e-6, 2000 * 10e-6
			standardCost := inputCost + outputCost
			if charged {
				standardCost = inputCost*2 + outputCost*1.5
			}
			require.InDelta(t, standardCost*2, usageRepo.lastLog.TotalCost, 1e-12)
			require.InDelta(t, standardCost*1.1, usageRepo.lastLog.ActualCost, 1e-12)
			require.InDelta(t, standardCost*1.1, userRepo.lastAmount, 1e-12)
			require.Equal(t, charged, usageRepo.lastLog.LongContextBillingApplied)
			require.NotNil(t, usageRepo.lastLog.AccountStatsCost)
			require.InDelta(t, (inputCost+outputCost)*2, *usageRepo.lastLog.AccountStatsCost, 1e-12)
		})
	}
}

func TestOpenAIGatewayServiceRecordUsage_GPT61TerraLongContextBoundary(t *testing.T) {
	for _, totalInput := range []int{271999, 272000, 272001} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey} {
			for _, tier := range []string{"", "priority"} {
				t.Run(fmt.Sprintf("%s/%d/%s", accountType, totalInput, tier), func(t *testing.T) {
					usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
					svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
					err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
						Result: &OpenAIForwardResult{RequestID: "terra-boundary", Model: "gpt-6.1-terra", ServiceTier: &tier, Duration: time.Second,
							Usage: OpenAIUsage{InputTokens: totalInput, OutputTokens: 1000}},
						APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 1, true), User: &User{ID: 2},
						Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: accountType,
							Extra: map[string]any{openAILongContextBillingEnabledKey: true}},
					})
					require.NoError(t, err)
					wantLong := accountType == AccountTypeAPIKey && totalInput > 272000
					wantInput, wantOutput := float64(totalInput)*1e-6, 1000*5e-6
					if wantLong {
						wantInput *= 2
						wantOutput *= 1.5
					}
					if tier == "priority" {
						wantInput *= 2
						wantOutput *= 2
					}
					require.Equal(t, wantLong, usageRepo.lastLog.LongContextBillingApplied)
					require.InDelta(t, wantInput, usageRepo.lastLog.InputCost, 1e-12)
					require.InDelta(t, wantOutput, usageRepo.lastLog.OutputCost, 1e-12)
				})
			}
		}
	}
}

// 分组开启「订阅账号也按长上下文阶梯收费」后，原本豁免的订阅模型按 API 阶梯向客户收费；
// 阶梯定价总开关关闭时不生效，账号统计成本仍按上游口径（订阅不加收）。
func TestOpenAIGatewayServiceRecordUsage_GroupBillsSubscriptionLongContext(t *testing.T) {
	type price struct{ input, cacheRead, output float64 }
	sol, astra := price{2e-6, 0.1e-6, 10e-6}, price{8e-6, 0.4e-6, 40e-6}
	const cacheRead, output = 296_100, 1_000
	for _, tt := range []struct {
		name, model, tier        string
		price                    price
		input                    int // 未命中缓存的输入
		cached                   int
		ladder, subscription     bool
		accountEnabled, wantLong bool
	}{
		{name: "默认不加收", model: "gpt-6.2-sol", price: sol, input: 1_610, cached: cacheRead, ladder: true},
		{name: "开启后加收", model: "gpt-6.2-sol", price: sol, input: 1_610, cached: cacheRead, ladder: true, subscription: true, wantLong: true},
		{name: "6.1 Sol", model: "gpt-6.1-sol", price: sol, input: 1_610, cached: cacheRead, ladder: true, subscription: true, wantLong: true},
		{name: "6.2 Astra", model: "gpt-6.2-astra", price: astra, input: 1_610, cached: cacheRead, ladder: true, subscription: true, wantLong: true},
		{name: "6.3 Astra", model: "gpt-6.3-astra", price: astra, input: 1_610, cached: cacheRead, ladder: true, subscription: true, wantLong: true},
		{name: "Fast 档同样加收", model: "gpt-6.2-sol", tier: "priority", price: sol, input: 1_610, cached: cacheRead, ladder: true, subscription: true, wantLong: true},
		{name: "刚好 272K 不加收", model: "gpt-6.2-sol", price: sol, input: 2_000, cached: 270_000, ladder: true, subscription: true},
		{name: "超过 272K 一个 token", model: "gpt-6.2-sol", price: sol, input: 2_001, cached: 270_000, ladder: true, subscription: true, wantLong: true},
		{name: "阶梯总开关关闭", model: "gpt-6.2-sol", price: sol, input: 1_610, cached: cacheRead, subscription: true},
		{name: "阶梯总开关关闭但账号开启", model: "gpt-6.2-sol", price: sol, input: 1_610, cached: cacheRead, subscription: true, accountEnabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			userRepo := &openAIRecordUsageUserRepoStub{}
			svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
			apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, tt.ladder)
			apiKey.GroupID = i64p(1)
			apiKey.Group.Platform = PlatformOpenAI
			apiKey.Group.RateMultiplier = 1.1
			apiKey.Group.OpenAISubLongContextPricing = tt.subscription
			svc.channelService = newTestChannelServiceForStats(t, &Channel{ID: 1, Status: StatusActive}, 1, PlatformOpenAI)
			err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{RequestID: tt.name, Model: tt.model, ServiceTier: &tt.tier, Duration: time.Second,
					Usage: OpenAIUsage{InputTokens: tt.input + tt.cached, CacheReadInputTokens: tt.cached, OutputTokens: output}},
				APIKey: apiKey, User: &User{ID: 2},
				Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Extra: map[string]any{openAILongContextBillingEnabledKey: tt.accountEnabled}},
			})
			require.NoError(t, err)

			tierFactor := 1.0
			if tt.tier == "priority" {
				tierFactor = 2
			}
			inputSide := (float64(tt.input)*tt.price.input + float64(tt.cached)*tt.price.cacheRead) * tierFactor
			outputSide := output * tt.price.output * tierFactor
			want := inputSide + outputSide
			if tt.wantLong {
				want = inputSide*2 + outputSide*1.5
			}
			log := usageRepo.lastLog
			require.NotNil(t, log)
			require.Equal(t, tt.wantLong, log.LongContextBillingApplied)
			require.InDelta(t, want, log.TotalCost, 1e-12)
			require.InDelta(t, want*1.1, log.ActualCost, 1e-12)
			require.InDelta(t, want*1.1, userRepo.lastAmount, 1e-12, "实际扣费")
			require.NotNil(t, log.AccountStatsCost)
			require.InDelta(t, inputSide+outputSide, *log.AccountStatsCost, 1e-12, "上游成本不加收")
		})
	}
}

// 免费 Fast 按 Standard 价重算客户费用，重算时也要带上阶梯。
func TestOpenAIGatewayServiceRecordUsage_GroupBillsSubscriptionLongContextWithFreeFast(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, true)
	apiKey.GroupID = i64p(1)
	apiKey.Group.Platform = PlatformOpenAI
	apiKey.Group.RateMultiplier = 1
	apiKey.Group.FreeOpenAIFast = true
	apiKey.Group.OpenAISubLongContextPricing = true
	tier := "priority"
	require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{RequestID: "free-fast", Model: "gpt-6.2-sol", ServiceTier: &tier, Duration: time.Second,
			Usage: OpenAIUsage{InputTokens: 300_000, OutputTokens: 1_000}},
		APIKey: apiKey, User: &User{ID: 2},
		Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
	}))
	standardLong := 300_000*4e-6 + 1_000*15e-6
	require.InDelta(t, standardLong, usageRepo.lastLog.ActualCost, 1e-12)
	require.InDelta(t, standardLong*2, usageRepo.lastLog.TotalCost, 1e-12)
}

// 分组没有关联渠道时，账号成本默认取客户价；加收只针对客户，账号成本要按未加收的价格单独记下。
func TestOpenAIGatewayServiceRecordUsage_GroupBillsSubscriptionLongContextKeepsAccountCostWithoutChannel(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("开关=%t", enabled), func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, true)
			apiKey.GroupID = i64p(1)
			apiKey.Group.Platform = PlatformOpenAI
			apiKey.Group.RateMultiplier = 1
			apiKey.Group.OpenAISubLongContextPricing = enabled
			tier := "priority"
			require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{RequestID: "no-channel", Model: "gpt-6.2-sol", ServiceTier: &tier, Duration: time.Second,
					Usage: OpenAIUsage{InputTokens: 300_000, OutputTokens: 1_000}},
				APIKey: apiKey, User: &User{ID: 2},
				Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
			}))
			log := usageRepo.lastLog
			base := (300_000*2e-6 + 1_000*10e-6) * 2
			if !enabled {
				require.InDelta(t, base, log.TotalCost, 1e-12)
				require.Nil(t, log.AccountStatsCost, "未加收时沿用客户价")
				return
			}
			require.InDelta(t, (300_000*4e-6+1_000*15e-6)*2, log.TotalCost, 1e-12)
			require.NotNil(t, log.AccountStatsCost)
			require.InDelta(t, base, *log.AccountStatsCost, 1e-12)
		})
	}
}

// 分组自定的加收起点只改客户售价：留空（0）跟随官方价格目录，账号成本始终按官方口径。
func TestOpenAIGatewayServiceRecordUsage_GroupLongContextThreshold(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		accountType            string
		platform               string
		threshold, input       int
		subscription           bool
		channel                bool
		catalogThreshold       int
		ladderOff              bool
		wantLong, upstreamLong bool
	}{
		{name: "留空跟随官方", accountType: AccountTypeOAuth, subscription: true, input: 272_001, wantLong: true},
		{name: "留空时目录调高自动跟随", accountType: AccountTypeOAuth, subscription: true, catalogThreshold: 400_000, input: 400_000},
		{name: "留空时超过目录新起点", accountType: AccountTypeOAuth, subscription: true, catalogThreshold: 400_000, input: 400_001, wantLong: true},
		{name: "调高后未超过", accountType: AccountTypeOAuth, subscription: true, threshold: 400_000, input: 400_000},
		{name: "调高后超过", accountType: AccountTypeOAuth, subscription: true, threshold: 400_000, input: 400_001, wantLong: true},
		{name: "调低后超过", accountType: AccountTypeOAuth, subscription: true, threshold: 100_000, input: 100_001, wantLong: true},
		{name: "订阅开关没开仍豁免", accountType: AccountTypeOAuth, threshold: 100_000, input: 300_000},
		{name: "总开关关闭不生效", accountType: AccountTypeOAuth, subscription: true, threshold: 100_000, input: 300_000, ladderOff: true},
		{name: "API Key 账号调高，成本仍按官方", accountType: AccountTypeAPIKey, threshold: 400_000, input: 300_000, upstreamLong: true},
		{name: "API Key 账号调低，成本仍按官方", accountType: AccountTypeAPIKey, threshold: 100_000, input: 200_000, wantLong: true},
		{name: "有渠道时成本仍按官方", accountType: AccountTypeOAuth, subscription: true, threshold: 100_000, input: 200_000, channel: true, wantLong: true},
		{name: "组合分组的 GPT 模型", accountType: AccountTypeOAuth, platform: PlatformComposite, subscription: true, threshold: 400_000, input: 400_001, wantLong: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			if tt.catalogThreshold > 0 {
				svc.billingService = NewBillingService(svc.cfg, newStubPricingServiceFromJSON(t, fmt.Sprintf(`{
					"gpt-6.2-sol": {"litellm_provider": "openai", "mode": "chat",
					"input_cost_per_token": 2e-6, "output_cost_per_token": 10e-6,
					"input_cost_per_token_above_%[1]dk_tokens": 4e-6,
					"output_cost_per_token_above_%[1]dk_tokens": 15e-6}}`, tt.catalogThreshold/1000)))
			}
			apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, !tt.ladderOff)
			apiKey.GroupID = i64p(1)
			apiKey.Group.Platform = PlatformOpenAI
			if tt.platform != "" {
				apiKey.Group.Platform = tt.platform
			}
			apiKey.Group.RateMultiplier = 1
			apiKey.Group.OpenAISubLongContextPricing = tt.subscription
			apiKey.Group.OpenAILongContextThreshold = tt.threshold
			if tt.channel {
				svc.channelService = newTestChannelServiceForStats(t, &Channel{ID: 1, Status: StatusActive}, 1, PlatformOpenAI)
			}
			require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{RequestID: tt.name, Model: "gpt-6.2-sol", Duration: time.Second,
					Usage: OpenAIUsage{InputTokens: tt.input, OutputTokens: 1_000}},
				APIKey: apiKey, User: &User{ID: 2},
				Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: tt.accountType},
			}))
			price := func(long bool) float64 {
				if long {
					return float64(tt.input)*4e-6 + 1_000*15e-6
				}
				return float64(tt.input)*2e-6 + 1_000*10e-6
			}
			log := usageRepo.lastLog
			require.InDelta(t, price(tt.wantLong), log.ActualCost, 1e-12, "客户售价")
			accountCost := log.TotalCost
			if log.AccountStatsCost != nil {
				accountCost = *log.AccountStatsCost
			}
			require.InDelta(t, price(tt.upstreamLong), accountCost, 1e-12, "账号成本")
		})
	}
}

// 模型广场的阶梯表与扣费同源，自定起点要一起变；共享价卡不能被改动，其它平台的模型不受影响。
func TestGroupLongContextThreshold_ContextPricingSchedule(t *testing.T) {
	billing := NewBillingService(nil, nil)
	resolver := NewModelPricingResolver(nil, billing)
	bound := func(group *Group, model string) int {
		sched, err := billing.ResolveContextPricingSchedule(context.Background(), resolver, ContextPricingScheduleInput{Model: model, Group: group})
		require.NoError(t, err)
		require.Len(t, sched.Tiers, 2)
		return *sched.Tiers[0].MaxTokens
	}
	custom := &Group{ID: 1, Platform: PlatformComposite, LongContextPricingEnabled: true, OpenAILongContextThreshold: 400_000}
	official := &Group{ID: 2, Platform: PlatformOpenAI, LongContextPricingEnabled: true}
	grokBound := bound(official, "grok-4.5")
	require.Equal(t, 400_000, bound(custom, "gpt-6.2-sol"))
	require.Equal(t, 272_000, bound(official, "gpt-6.2-sol"))
	require.Equal(t, grokBound, bound(custom, "grok-4.5"))
	require.Equal(t, grokBound, bound(&Group{ID: 3, Platform: PlatformOpenAI, LongContextPricingEnabled: true, OpenAILongContextThreshold: 400_000}, "grok-4.5"))

	price := 3e-6
	custom.ModelPricing = []ChannelModelPricing{{Models: []string{"gpt-6.2-sol"}, BillingMode: BillingModeToken, InputPrice: &price}}
	require.Equal(t, 400_000, bound(custom, "gpt-6.2-sol"), "分组逐模型定价")
}

func TestApplyGroupLongContextThreshold_KeepsSharedPricing(t *testing.T) {
	shared := &ModelPricing{LongContextInputThreshold: 272_000}
	resolved := &ResolvedPricing{BasePricing: shared}
	applyGroupLongContextThreshold(&Group{Platform: PlatformOpenAI, LongContextPricingEnabled: true, OpenAILongContextThreshold: 400_000}, "gpt-6.2-sol", resolved)
	require.Equal(t, 400_000, resolved.BasePricing.LongContextInputThreshold)
	require.Equal(t, 272_000, shared.LongContextInputThreshold, "共享价卡不能被某个分组改掉")
}

// 渠道自设的区间价优先，分组的加收起点不参与。
func TestGroupLongContextThreshold_KeepsChannelIntervals(t *testing.T) {
	billing := NewBillingService(nil, nil)
	channels := NewChannelService(&mockChannelRepository{
		listAllFn: func(context.Context) ([]Channel, error) {
			return []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{1}, ModelPricing: []ChannelModelPricing{{
				Platform: PlatformOpenAI, Models: []string{"gpt-6.2-sol"}, BillingMode: BillingModeToken,
				Intervals: []PricingInterval{{MinTokens: 100_000, InputMultiplier: pricingMultiplier(3)}},
			}}}}, nil
		},
		getGroupPlatformsFn: func(context.Context, []int64) (map[int64]string, error) {
			return map[int64]string{1: PlatformOpenAI}, nil
		},
	}, nil, nil, nil, nil)
	group := &Group{ID: 1, Platform: PlatformOpenAI, LongContextPricingEnabled: true, OpenAISubLongContextPricing: true, OpenAILongContextThreshold: 400_000}
	for input, want := range map[int]float64{100_000: 0.2, 200_000: 1.2, 500_000: 3.0} {
		cost, err := billing.CalculateCostUnified(CostInput{Ctx: context.Background(), Model: "gpt-6.2-sol", GroupID: &group.ID, Group: group,
			Tokens: UsageTokens{InputTokens: input}, RateMultiplier: 1, Resolver: NewModelPricingResolver(channels, billing)})
		require.NoError(t, err)
		require.InDelta(t, want, cost.TotalCost, 1e-12, input)
	}
}
