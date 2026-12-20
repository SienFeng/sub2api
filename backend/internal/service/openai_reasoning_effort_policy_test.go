package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGLMReasoningEffortPolicyPreservesNoneAndMinimal(t *testing.T) {
	for _, model := range []string{"glm-5.2", "glm-5.3"} {
		for _, field := range []string{`"reasoning":{"effort":"%s"}`, `"reasoning_effort":"%s"`} {
			for _, effort := range []string{"none", "minimal"} {
				for _, ceiling := range []string{"minimal", "low"} {
					for _, overLimit := range []string{ReasoningEffortOverLimitDowngrade, ReasoningEffortOverLimitDeny} {
						t.Run(model+"/"+field+"/"+effort+"/"+ceiling+"/"+overLimit, func(t *testing.T) {
							body := []byte(fmt.Sprintf(`{"model":%q,`+field+`}`, model, effort))
							ctx := WithOpenAIReasoningEffortPolicy(context.Background(), ceiling, nil, overLimit)
							normalized, normalizationChanged := NormalizeGLMOpenAIReasoningEffort(body, model)
							require.False(t, normalizationChanged)
							got, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, normalized)
							require.NoError(t, err)
							require.False(t, changed)
							require.Equal(t, body, got)
						})
					}
				}
			}
		}
	}
}

func TestCanonicalRequestedReasoningEffort(t *testing.T) {
	t.Parallel()

	max := CanonicalRequestedReasoningEffort([]byte(`{"model":"gpt-5.4","reasoning":{"effort":"MAX"}}`), "gpt-5.4")
	require.NotNil(t, max)
	require.Equal(t, "max", *max)

	fromSuffix := CanonicalRequestedReasoningEffort([]byte(`{"model":"gpt-5.4-max"}`), "gpt-5.4-max")
	require.NotNil(t, fromSuffix)
	require.Equal(t, "max", *fromSuffix)

	claude := CanonicalRequestedReasoningEffort([]byte(`{"model":"claude-sonnet-4","output_config":{"effort":"high"}}`))
	require.NotNil(t, claude)
	require.Equal(t, "high", *claude)

	require.Nil(t, CanonicalRequestedReasoningEffort([]byte(`{"model":"gpt-5.4"}`), "gpt-5.4"))
}

// Codex 的 turn metadata 记的是用户这一轮在界面上选的档位：Ultra / Persistent 只留在这里（请求体的 effort 是换算后的值）；
// 用换档记录的模型中途换档后，WebSocket 增量帧的顶层停在会话开始那一档，普通档位也要以这里为准（0.179 实测）。
// turn metadata 读不到、不是 Codex 写法或写的不是可识别的档位时，仍按请求体记录。
func TestCanonicalRequestedReasoningEffortReadsCodexUISelection(t *testing.T) {
	codexBody := func(wireEffort, clientMetadata string) []byte {
		return []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"` + wireEffort + `","summary":"auto"},` +
			`"input":[{"role":"user","content":"ultra persistent mode please"}],"client_metadata":` + clientMetadata + `}`)
	}
	turnMetadata := func(selected string) string {
		return `{"x-codex-installation-id":"install","x-codex-turn-metadata":"{\"installation_id\":\"install\",\"model\":\"gpt-6.3-astra\",\"reasoning_effort\":\"` + selected + `\"}"}`
	}
	for _, tc := range []struct {
		name, wire, clientMetadata, want string
	}{
		{"ultra", "xhigh", turnMetadata("ultra"), "ultra"},
		{"persistent", "disabled", turnMetadata("persistent"), "persistent"},
		{"case_insensitive", "disabled", turnMetadata("Persistent"), "persistent"},
		{"ordinary_selection_uses_wire", "high", turnMetadata("high"), "high"},
		{"prompt_words_do_not_count", "xhigh", turnMetadata("xhigh"), "xhigh"},
		{"stale_top_after_mid_session_switch", "max", turnMetadata("low"), "low"},
		{"ordinary_case_insensitive", "max", turnMetadata("Medium"), "medium"},
		{"unknown_selection_uses_wire", "high", turnMetadata("turbo"), "high"},
		{"metadata_not_string", "xhigh", `{"x-codex-turn-metadata":{"reasoning_effort":"ultra"}}`, "xhigh"},
		{"metadata_not_json", "xhigh", `{"x-codex-turn-metadata":"ultra"}`, "xhigh"},
		{"other_metadata_key", "max", `{"reasoning_effort":"ultra"}`, "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := codexBody(tc.wire, tc.clientMetadata)
			for name, got := range map[string]*string{
				"body":   CanonicalRequestedReasoningEffort(body, "gpt-6.3-astra"),
				"fields": CanonicalRequestedReasoningEffortWithFields(body, tc.wire, "", "", "gpt-6.3-astra"),
			} {
				if tc.want == "" {
					require.Nil(t, got, name)
					continue
				}
				require.NotNil(t, got, name)
				require.Equal(t, tc.want, *got, name)
			}
		})
	}
}

// 分组设了推理上限时，Codex 选 Ultra（请求体里是换算后的 xhigh）或 Persistent（"disabled"）都按上限转发；
// 使用记录的「用户所选」仍是界面档位，实际档位取转发出去的请求体。上限只往下压，不会把 Ultra 抬到 max。
func TestCodexUISelectionsFollowGroupCeiling(t *testing.T) {
	const model = "gpt-6.3-astra"
	body := func(wire, selected string) []byte {
		return []byte(`{"model":"` + model + `","reasoning":{"effort":"` + wire + `"},"client_metadata":{"x-codex-turn-metadata":"{\"reasoning_effort\":\"` + selected + `\"}"}}`)
	}
	for _, tc := range []struct {
		name, wire, selected, ceiling, overLimit string
		wantWire, wantForwarded                  string // wantForwarded 为空表示请求体里没有可识别的档位
		wantDenied                               bool
	}{
		{name: "ultra_capped", wire: "xhigh", selected: "ultra", ceiling: "high", overLimit: ReasoningEffortOverLimitDowngrade, wantWire: "high", wantForwarded: "high"},
		{name: "persistent_capped", wire: "disabled", selected: "persistent", ceiling: "high", overLimit: ReasoningEffortOverLimitDowngrade, wantWire: "high", wantForwarded: "high"},
		{name: "ultra_denied", wire: "xhigh", selected: "ultra", ceiling: "high", overLimit: ReasoningEffortOverLimitDeny, wantDenied: true},
		{name: "persistent_denied", wire: "disabled", selected: "persistent", ceiling: "high", overLimit: ReasoningEffortOverLimitDeny, wantDenied: true},
		{name: "ultra_unlimited", wire: "xhigh", selected: "ultra", wantWire: "xhigh", wantForwarded: "xhigh"},
		{name: "persistent_unlimited", wire: "disabled", selected: "persistent", wantWire: "disabled"},
		{name: "ultra_under_max_ceiling", wire: "xhigh", selected: "ultra", ceiling: "max", overLimit: ReasoningEffortOverLimitDowngrade, wantWire: "xhigh", wantForwarded: "xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := body(tc.wire, tc.selected)
			requested := CanonicalRequestedReasoningEffort(original, model)
			require.NotNil(t, requested)
			require.Equal(t, tc.selected, *requested)

			forwarded, _, err := ApplyOpenAIReasoningEffortPolicy(original, tc.ceiling, nil, tc.overLimit)
			if tc.wantDenied {
				require.True(t, IsReasoningEffortPolicyDenied(err), "err=%v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantWire, gjson.GetBytes(forwarded, "reasoning.effort").String())
			effective := extractOpenAIReasoningEffortFromBody(forwarded, model)
			if tc.wantForwarded == "" {
				require.Nil(t, effective)
			} else {
				require.NotNil(t, effective)
				require.Equal(t, tc.wantForwarded, *effective)
			}
		})
	}
}

func TestCanonicalRequestedReasoningEffortFromConfigurationUpdates(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"current turn", `[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"high"}}]`, "high"},
		{"history and partial updates", `[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"MAX"}},{"type":"configuration_update","text":{"verbosity":"low"}},{"role":"user","content":"next"}]`, "max"},
		{"thinking off", `[{"type":"configuration_update","reasoning":{"effort":"none"}}]`, "none"},
		{"escaped type", `[{"type":"configuration\u005fupdate","reasoning":{"effort":"low"}}]`, "low"},
		{"no effort selected", `[{"type":"configuration_update","text":{"verbosity":"low"}}]`, "medium"},
		{"non-string effort", `[{"type":"configuration_update","reasoning":{"effort":123}}]`, "medium"},
		{"nested in message", `[{"role":"user","content":[{"type":"configuration_update","reasoning":{"effort":"low"}}]}]`, "medium"},
		{"non-array input", `{"item":{"type":"configuration_update","reasoning":{"effort":"low"}}}`, "medium"},
		{"unknown explicit effort", `[{"type":"configuration_update","reasoning":{"effort":"unknown"}}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.1-sol","reasoning":{"effort":"medium"},"input":` + tc.input + `}`)
			var parsed map[string]any
			require.NoError(t, json.Unmarshal(body, &parsed))
			for _, got := range []*string{CanonicalRequestedReasoningEffort(body), CanonicalRequestedReasoningEffortFromReqBody(parsed)} {
				if tc.want == "" {
					require.Nil(t, got)
				} else {
					require.NotNil(t, got)
					require.Equal(t, tc.want, *got)
				}
			}
		})
	}
}

func TestRequestedReasoningEffortContext(t *testing.T) {
	t.Parallel()

	require.Nil(t, RequestedReasoningEffortFromContext(context.Background()))
	ctx := WithRequestedReasoningEffort(context.Background(), " max ")
	got := RequestedReasoningEffortFromContext(ctx)
	require.NotNil(t, got)
	require.Equal(t, "max", *got)
}

func TestNormalizeMaxReasoningEffort(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "separator", in: "x-high", want: "xhigh"},
		{name: "max is distinct", in: "max", want: "max"},
		{name: "none is unsupported", in: "none", want: ""},
		{name: "invalid", in: "banana", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, NormalizeMaxReasoningEffort(tt.in))
		})
	}
}

func TestNormalizeReasoningEffortMappings(t *testing.T) {
	t.Run("canonicalizes fixed OpenAI values", func(t *testing.T) {
		for _, platform := range []string{PlatformOpenAI, PlatformComposite} {
			got, err := NormalizeReasoningEffortMappings(platform, []ReasoningEffortMapping{
				{From: " MAX ", To: " x-high "},
				{From: "minimal", To: "high"},
			})
			require.NoError(t, err)
			require.Equal(t, []ReasoningEffortMapping{
				{From: "max", To: "xhigh"},
				{From: "minimal", To: "high"},
			}, got)
		}
	})

	t.Run("rejects empty values", func(t *testing.T) {
		_, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{{From: "max"}})
		require.ErrorContains(t, err, "empty or unknown")
	})

	t.Run("rejects duplicate sources case insensitively", func(t *testing.T) {
		_, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "xhigh"},
			{From: " MAX ", To: "high"},
		})
		require.ErrorContains(t, err, "duplicate")
	})

	t.Run("allows same source across different model scopes", func(t *testing.T) {
		got, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: "prefix", Model: " gpt "},
			{From: "max", To: "medium", MatchType: "exact", Model: "GPT-5.4"},
			{From: "max", To: "high"},
		})
		require.NoError(t, err)
		require.Equal(t, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"},
			{From: "max", To: "medium", MatchType: domain.ReasoningEffortMatchExact, Model: "GPT-5.4"},
			{From: "max", To: "high"},
		}, got)
	})

	t.Run("defaults missing match type to exact when model is set", func(t *testing.T) {
		got, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "low", Model: "gpt-5.4"},
		})
		require.NoError(t, err)
		require.Equal(t, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5.4"},
		}, got)
	})

	t.Run("empty type and model collapse to a global mapping", func(t *testing.T) {
		got, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: "prefix"},
			{From: "high", To: "low", MatchType: "suffix"},
		})
		require.NoError(t, err)
		require.Equal(t, []ReasoningEffortMapping{
			{From: "max", To: "low"},
			{From: "high", To: "low"},
		}, got)
	})

	t.Run("canonicalizes suffix match", func(t *testing.T) {
		got, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: " SUFFIX ", Model: " mini "},
		})
		require.NoError(t, err)
		require.Equal(t, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"},
		}, got)
	})

	t.Run("rejects invalid match type", func(t *testing.T) {
		_, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: "wildcard", Model: "gpt"},
		})
		require.ErrorContains(t, err, "invalid match_type")
	})

	t.Run("rejects duplicate source within the same model scope", func(t *testing.T) {
		_, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "max", To: "low", MatchType: "prefix", Model: "gpt"},
			{From: "MAX", To: "high", MatchType: "PREFIX", Model: " GPT "},
		})
		require.ErrorContains(t, err, "duplicate")
		require.ErrorContains(t, err, "gpt")
	})

	t.Run("rejects mappings for non OpenAI platforms", func(t *testing.T) {
		for _, platform := range []string{PlatformGemini, PlatformAntigravity, PlatformGrok} {
			_, err := NormalizeReasoningEffortMappings(platform, []ReasoningEffortMapping{{From: "low", To: "high"}})
			require.ErrorContains(t, err, "only supported for platforms")
		}

		_, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{{From: "ultra", To: "high"}})
		require.ErrorContains(t, err, "empty or unknown")
	})

	t.Run("allows none only as a source for OpenAI routes", func(t *testing.T) {
		for _, platform := range []string{PlatformOpenAI, PlatformComposite} {
			got, err := NormalizeReasoningEffortMappings(platform, []ReasoningEffortMapping{{From: " NONE ", To: "low"}})
			require.NoError(t, err)
			require.Equal(t, []ReasoningEffortMapping{{From: "none", To: "low"}}, got)
		}

		_, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{{From: "low", To: "none"}})
		require.ErrorContains(t, err, "empty or unknown")
	})

	t.Run("allows deny as a mapping target", func(t *testing.T) {
		for _, platform := range []string{PlatformOpenAI, PlatformComposite, PlatformAnthropic} {
			got, err := NormalizeReasoningEffortMappings(platform, []ReasoningEffortMapping{{From: " XHIGH ", To: " DENY "}})
			require.NoError(t, err)
			require.Equal(t, []ReasoningEffortMapping{{From: "xhigh", To: ReasoningEffortMappingDeny}}, got)
		}

		got, err := NormalizeReasoningEffortMappings(PlatformOpenAI, []ReasoningEffortMapping{
			{From: "none", To: "deny"},
			{From: "max", To: "deny", MatchType: "prefix", Model: "gpt"},
		})
		require.NoError(t, err)
		require.Equal(t, []ReasoningEffortMapping{
			{From: "none", To: ReasoningEffortMappingDeny},
			{From: "max", To: ReasoningEffortMappingDeny, MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"},
		}, got)

		_, err = NormalizeReasoningEffortMappings(PlatformGemini, []ReasoningEffortMapping{{From: "high", To: "deny"}})
		require.ErrorContains(t, err, "only supported for platforms")
	})

	t.Run("supports Anthropic values except minimal", func(t *testing.T) {
		got, err := NormalizeReasoningEffortMappings(PlatformAnthropic, []ReasoningEffortMapping{{From: " MAX ", To: " x-high "}})
		require.NoError(t, err)
		require.Equal(t, []ReasoningEffortMapping{{From: "max", To: "xhigh"}}, got)

		_, err = NormalizeReasoningEffortMappings(PlatformAnthropic, []ReasoningEffortMapping{{From: "minimal", To: "low"}})
		require.ErrorContains(t, err, "not supported for platform \"anthropic\"")
	})
}

func TestNormalizeMaxReasoningEffortForPlatform(t *testing.T) {
	value, err := normalizeMaxReasoningEffortForPlatform(PlatformOpenAI, "max")
	require.NoError(t, err)
	require.Equal(t, "max", value)
	value, err = normalizeMaxReasoningEffortForPlatform(PlatformComposite, "max")
	require.NoError(t, err)
	require.Equal(t, "max", value)

	value, err = normalizeMaxReasoningEffortForPlatform(PlatformAnthropic, "xhigh")
	require.NoError(t, err)
	require.Equal(t, "xhigh", value)
	_, err = normalizeMaxReasoningEffortForPlatform(PlatformAnthropic, "minimal")
	require.ErrorContains(t, err, "not supported")

	for _, platform := range []string{PlatformGemini, PlatformAntigravity, PlatformGrok} {
		_, err = normalizeMaxReasoningEffortForPlatform(platform, "low")
		require.ErrorContains(t, err, "only supported for platforms")
	}

	_, err = normalizeMaxReasoningEffortForPlatform(PlatformOpenAI, "none")
	require.ErrorContains(t, err, "not supported")
}

func TestNormalizeMaxReasoningEffortOverLimit(t *testing.T) {
	require.Equal(t, ReasoningEffortOverLimitDowngrade, NormalizeMaxReasoningEffortOverLimit(""))
	require.Equal(t, ReasoningEffortOverLimitDowngrade, NormalizeMaxReasoningEffortOverLimit(" downgrade "))
	require.Equal(t, ReasoningEffortOverLimitDeny, NormalizeMaxReasoningEffortOverLimit("DENY"))
	require.Empty(t, NormalizeMaxReasoningEffortOverLimit("block"))
}

func TestNormalizeMaxReasoningEffortOverLimitForPlatform(t *testing.T) {
	value, err := normalizeMaxReasoningEffortOverLimitForPlatform(PlatformOpenAI, "")
	require.NoError(t, err)
	require.Equal(t, ReasoningEffortOverLimitDowngrade, value)

	value, err = normalizeMaxReasoningEffortOverLimitForPlatform(PlatformComposite, "deny")
	require.NoError(t, err)
	require.Equal(t, ReasoningEffortOverLimitDeny, value)

	value, err = normalizeMaxReasoningEffortOverLimitForPlatform(PlatformAnthropic, "")
	require.NoError(t, err)
	require.Equal(t, ReasoningEffortOverLimitDowngrade, value)

	value, err = normalizeMaxReasoningEffortOverLimitForPlatform(PlatformAnthropic, "deny")
	require.NoError(t, err)
	require.Equal(t, ReasoningEffortOverLimitDeny, value)

	_, err = normalizeMaxReasoningEffortOverLimitForPlatform(PlatformOpenAI, "block")
	require.ErrorContains(t, err, "not supported")
}

func TestOpenAIReasoningEffortPolicyContext(t *testing.T) {
	body := []byte(`{"reasoning":{"effort":"max"}}`)

	unbound, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(context.Background(), body)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, body, unbound)

	mappings := []ReasoningEffortMapping{{From: "max", To: "xhigh"}}
	ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "medium", mappings, "")
	mappings[0].To = "low"
	got, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "medium", gjson.GetBytes(got, "reasoning.effort").String())

	denyCtx := WithOpenAIReasoningEffortPolicy(context.Background(), "medium", nil, ReasoningEffortOverLimitDeny)
	_, _, err = ApplyOpenAIReasoningEffortPolicyFromContext(denyCtx, body)
	require.Error(t, err)
	var overLimit *ReasoningEffortOverLimitError
	require.ErrorAs(t, err, &overLimit)
	require.Equal(t, "max", overLimit.Requested)
	require.Equal(t, "medium", overLimit.Max)
}

func TestApplyOpenAIReasoningEffortPolicy(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		max         string
		overLimit   string
		mappings    []ReasoningEffortMapping
		path        string
		want        string
		changed     bool
		deny        bool
		mappingDeny bool
	}{
		{name: "nested caps high", body: `{"reasoning":{"effort":"xhigh"}}`, max: "medium", path: "reasoning.effort", want: "medium", changed: true},
		{name: "flat caps high", body: `{"reasoning_effort":"high"}`, max: "low", path: "reasoning_effort", want: "low", changed: true},
		{name: "Anthropic output config caps max", body: `{"output_config":{"effort":"max"}}`, max: "xhigh", path: "output_config.effort", want: "xhigh", changed: true},
		{name: "Anthropic output config maps before cap", body: `{"output_config":{"effort":"max"}}`, max: "high", mappings: []ReasoningEffortMapping{{From: "max", To: "xhigh"}}, path: "output_config.effort", want: "high", changed: true},
		{name: "does not raise omitted", body: `{"model":"gpt-5"}`, max: "low", path: "reasoning_effort", want: "", changed: false},
		{name: "keeps lower value", body: `{"reasoning_effort":"low"}`, max: "high", path: "reasoning_effort", want: "low", changed: false},
		{name: "normalizes request alias", body: `{"reasoning_effort":"x-high"}`, max: "xhigh", path: "reasoning_effort", want: "xhigh", changed: true},
		{name: "caps max below its distinct rank", body: `{"reasoning_effort":"max"}`, max: "xhigh", path: "reasoning_effort", want: "xhigh", changed: true},
		{name: "keeps xhigh below max", body: `{"reasoning_effort":"xhigh"}`, max: "max", path: "reasoning_effort", want: "xhigh", changed: false},
		{name: "ignores stale none ceiling", body: `{"reasoning_effort":"high"}`, max: "none", path: "reasoning_effort", want: "high", changed: false},
		{name: "caps both shapes", body: `{"reasoning":{"effort":"high"},"reasoning_effort":"xhigh"}`, max: "low", path: "reasoning.effort", want: "low", changed: true},
		{name: "maps before cap", body: `{"reasoning":{"effort":"MAX"}}`, max: "medium", mappings: []ReasoningEffortMapping{{From: "max", To: "xhigh"}}, path: "reasoning.effort", want: "medium", changed: true},
		{name: "does not chain mappings", body: `{"reasoning_effort":"max"}`, mappings: []ReasoningEffortMapping{{From: "max", To: "xhigh"}, {From: "xhigh", To: "low"}}, path: "reasoning_effort", want: "xhigh", changed: true},
		{name: "maps nested none", body: `{"reasoning":{"effort":"none"}}`, mappings: []ReasoningEffortMapping{{From: "none", To: "low"}}, path: "reasoning.effort", want: "low", changed: true},
		{name: "maps flat none", body: `{"reasoning_effort":"none"}`, mappings: []ReasoningEffortMapping{{From: "none", To: "low"}}, path: "reasoning_effort", want: "low", changed: true},
		{name: "none mapping runs before cap", body: `{"reasoning_effort":"none"}`, max: "low", mappings: []ReasoningEffortMapping{{From: "none", To: "high"}}, path: "reasoning_effort", want: "low", changed: true},
		{name: "keeps none byte for byte without mappings", body: `{ "reasoning_effort": " none " }`, max: "low", path: "reasoning_effort", want: " none ", changed: false},
		{name: "keeps none byte for byte when scope does not match", body: `{ "model":"o3", "reasoning_effort":"none" }`, mappings: []ReasoningEffortMapping{{From: "none", To: "low", MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5"}}, path: "reasoning_effort", want: "none", changed: false},
		{name: "exact scope maps none", body: `{"model":"gpt-5","reasoning_effort":"none"}`, mappings: []ReasoningEffortMapping{{From: "none", To: "low", MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5"}}, path: "reasoning_effort", want: "low", changed: true},
		{name: "prefix scope maps none", body: `{"model":"gpt-5-mini","reasoning_effort":"none"}`, mappings: []ReasoningEffortMapping{{From: "none", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt-5"}}, path: "reasoning_effort", want: "low", changed: true},
		{name: "suffix scope maps none", body: `{"model":"gpt-5-mini","reasoning_effort":"none"}`, mappings: []ReasoningEffortMapping{{From: "none", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"}}, path: "reasoning_effort", want: "low", changed: true},
		{name: "global scope maps none", body: `{"model":"o3","reasoning_effort":"none"}`, mappings: []ReasoningEffortMapping{{From: "none", To: "low"}}, path: "reasoning_effort", want: "low", changed: true},
		{name: "keeps unknown without mapping", body: `{"reasoning_effort":"future"}`, max: "low", path: "reasoning_effort", want: "future", changed: false},
		{name: "keeps non string value", body: `{"reasoning_effort":{"level":"high"}}`, max: "low", path: "reasoning_effort.level", want: "high", changed: false},
		{
			name:     "prefix mapping applies to matching model",
			body:     `{"model":"gpt-5.4","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"}},
			path:     "reasoning_effort",
			want:     "low",
			changed:  true,
		},
		{
			name:     "prefix mapping skips non matching model",
			body:     `{"model":"o3","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"}},
			path:     "reasoning_effort",
			want:     "max",
			changed:  false,
		},
		{
			name: "exact mapping beats prefix",
			body: `{"model":"gpt-5.4","reasoning":{"effort":"max"}}`,
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"},
				{From: "max", To: "medium", MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5.4"},
			},
			path:    "reasoning.effort",
			want:    "medium",
			changed: true,
		},
		{
			name: "longer prefix beats shorter prefix",
			body: `{"model":"gpt-5.4","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"},
				{From: "max", To: "high", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt-5"},
			},
			path:    "reasoning_effort",
			want:    "high",
			changed: true,
		},
		{
			name: "falls back to global mapping when no model scope hits",
			body: `{"model":"o3","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"},
				{From: "max", To: "medium"},
			},
			path:    "reasoning_effort",
			want:    "medium",
			changed: true,
		},
		{
			name: "model scoped mapping still respects ceiling",
			body: `{"model":"gpt-5.4","reasoning":{"effort":"max"}}`,
			max:  "medium",
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "xhigh", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt"},
			},
			path:    "reasoning.effort",
			want:    "medium",
			changed: true,
		},
		{
			name:     "model match is case insensitive",
			body:     `{"model":"GPT-5.4","reasoning_effort":"MAX"}`,
			mappings: []ReasoningEffortMapping{{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5.4"}},
			path:     "reasoning_effort",
			want:     "low",
			changed:  true,
		},
		{
			name:     "suffix mapping applies to matching model",
			body:     `{"model":"gpt-5.4-mini","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"}},
			path:     "reasoning_effort",
			want:     "low",
			changed:  true,
		},
		{
			name:     "suffix mapping skips non matching model",
			body:     `{"model":"gpt-5.4","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"}},
			path:     "reasoning_effort",
			want:     "max",
			changed:  false,
		},
		{
			name: "exact mapping beats suffix",
			body: `{"model":"gpt-5.4-mini","reasoning":{"effort":"max"}}`,
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"},
				{From: "max", To: "medium", MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5.4-mini"},
			},
			path:    "reasoning.effort",
			want:    "medium",
			changed: true,
		},
		{
			name: "longer suffix beats shorter suffix",
			body: `{"model":"gpt-5.4-mini","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "i"},
				{From: "max", To: "high", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"},
			},
			path:    "reasoning_effort",
			want:    "high",
			changed: true,
		},
		{
			name: "longer affix beats the other affix",
			body: `{"model":"gpt-5.4-mini","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{
				{From: "max", To: "low", MatchType: domain.ReasoningEffortMatchSuffix, Model: "mini"},
				{From: "max", To: "high", MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt-5.4"},
			},
			path:    "reasoning_effort",
			want:    "high",
			changed: true,
		},
		{
			name:     "empty type and model apply to every model",
			body:     `{"model":"o3","reasoning_effort":"max"}`,
			mappings: []ReasoningEffortMapping{{From: "max", To: "low"}},
			path:     "reasoning_effort",
			want:     "low",
			changed:  true,
		},
		{name: "deny rejects over ceiling", body: `{"reasoning_effort":"high"}`, max: "low", overLimit: ReasoningEffortOverLimitDeny, path: "reasoning_effort", want: "high", deny: true},
		{name: "deny keeps value at ceiling", body: `{"reasoning_effort":"low"}`, max: "low", overLimit: ReasoningEffortOverLimitDeny, path: "reasoning_effort", want: "low"},
		{name: "deny after mapping still over ceiling", body: `{"reasoning":{"effort":"max"}}`, max: "medium", overLimit: ReasoningEffortOverLimitDeny, mappings: []ReasoningEffortMapping{{From: "max", To: "xhigh"}}, path: "reasoning.effort", want: "max", deny: true},
		{name: "deny allows mapping under ceiling", body: `{"reasoning":{"effort":"max"}}`, max: "medium", overLimit: ReasoningEffortOverLimitDeny, mappings: []ReasoningEffortMapping{{From: "max", To: "low"}}, path: "reasoning.effort", want: "low", changed: true},
		{name: "deny ignored without ceiling", body: `{"reasoning_effort":"high"}`, overLimit: ReasoningEffortOverLimitDeny, path: "reasoning_effort", want: "high"},
		{name: "mapping deny rejects matching nested effort", body: `{"reasoning":{"effort":"xhigh"}}`, mappings: []ReasoningEffortMapping{{From: "xhigh", To: ReasoningEffortMappingDeny}}, path: "reasoning.effort", want: "xhigh", mappingDeny: true},
		{name: "mapping deny rejects matching flat effort", body: `{"reasoning_effort":"X-HIGH"}`, mappings: []ReasoningEffortMapping{{From: "xhigh", To: " DENY "}}, path: "reasoning_effort", want: "X-HIGH", mappingDeny: true},
		{name: "mapping deny rejects Anthropic output config", body: `{"output_config":{"effort":"max"}}`, mappings: []ReasoningEffortMapping{{From: "max", To: ReasoningEffortMappingDeny}}, path: "output_config.effort", want: "max", mappingDeny: true},
		{name: "mapping deny rejects none source", body: `{"reasoning_effort":"none"}`, mappings: []ReasoningEffortMapping{{From: "none", To: ReasoningEffortMappingDeny}}, path: "reasoning_effort", want: "none", mappingDeny: true},
		{
			name:        "mapping deny respects model scope",
			body:        `{"model":"gpt-5.6-sol","reasoning":{"effort":"xhigh"}}`,
			mappings:    []ReasoningEffortMapping{{From: "xhigh", To: ReasoningEffortMappingDeny, MatchType: domain.ReasoningEffortMatchPrefix, Model: "gpt-5.6-sol"}},
			path:        "reasoning.effort",
			want:        "xhigh",
			mappingDeny: true,
		},
		{
			name:     "mapping deny skips non matching model",
			body:     `{"model":"gpt-5.6-terra","reasoning":{"effort":"xhigh"}}`,
			mappings: []ReasoningEffortMapping{{From: "xhigh", To: ReasoningEffortMappingDeny, MatchType: domain.ReasoningEffortMatchExact, Model: "gpt-5.6-sol"}},
			path:     "reasoning.effort",
			want:     "xhigh",
		},
		{
			name:     "mapping deny leaves other efforts unchanged",
			body:     `{"reasoning_effort":"high"}`,
			mappings: []ReasoningEffortMapping{{From: "xhigh", To: ReasoningEffortMappingDeny}},
			path:     "reasoning_effort",
			want:     "high",
		},
		{
			name:        "mapping deny takes precedence over ceiling rewrite",
			body:        `{"reasoning":{"effort":"xhigh"}}`,
			max:         "medium",
			mappings:    []ReasoningEffortMapping{{From: "xhigh", To: ReasoningEffortMappingDeny}},
			path:        "reasoning.effort",
			want:        "xhigh",
			mappingDeny: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed, err := ApplyOpenAIReasoningEffortPolicy([]byte(tt.body), tt.max, tt.mappings, tt.overLimit)
			if tt.deny {
				require.Error(t, err)
				var overLimit *ReasoningEffortOverLimitError
				require.ErrorAs(t, err, &overLimit)
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.False(t, changed)
				require.Equal(t, tt.body, string(got))
				return
			}
			if tt.mappingDeny {
				require.Error(t, err)
				var mappingDenied *ReasoningEffortMappingDeniedError
				require.ErrorAs(t, err, &mappingDenied)
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.Contains(t, mappingDenied.Error(), "denied by this group's mapping policy")
				if requested := normalizeReasoningEffortMappingSource(tt.want); requested != "" {
					require.Equal(t, requested, mappingDenied.Requested)
				}
				require.False(t, changed)
				require.Equal(t, tt.body, string(got))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.changed, changed)
			if !tt.changed {
				require.Equal(t, tt.body, string(got))
			}
			if tt.path != "" {
				require.Equal(t, tt.want, gjson.GetBytes(got, tt.path).String())
			}
		})
	}
}

func TestReasoningEffortMappingDeniedError(t *testing.T) {
	t.Parallel()

	err := &ReasoningEffortMappingDeniedError{Requested: "xhigh"}
	require.Equal(t, `reasoning effort "xhigh" is denied by this group's mapping policy`, err.Error())
	require.True(t, IsReasoningEffortPolicyDenied(err))
	require.True(t, IsReasoningEffortPolicyDenied(&ReasoningEffortOverLimitError{Requested: "max", Max: "low"}))
	require.False(t, IsReasoningEffortPolicyDenied(nil))
	require.False(t, IsReasoningEffortPolicyDenied(context.Canceled))
}

// codexPolicyTurnMetadata 是 Codex 0.179 回合信息的一段（字段顺序与官方一致），只有 reasoning_effort 随用例变化。
func codexPolicyTurnMetadata(selected string) string {
	return `{"installation_id":"5917b487-ddb9-4065-a43b-b48cc8ed053e","session_id":"019b2000-0000-7000-8000-000000000001",` +
		`"turn_id":"019b2000-0000-7000-8000-000000000002","request_kind":"turn","thread_source":"user","turn_trigger":"exec",` +
		`"sandbox":"seatbelt","model":"gpt-6.3-astra","reasoning_effort":"` + selected + `"}`
}

// codexPolicyBody 按 Codex 的写法拼一个 Responses 请求：顶层档位、可选的换档记录，以及 client_metadata 里的回合信息。
func codexPolicyBody(t *testing.T, top, update, turnMetadata string) []byte {
	t.Helper()
	input := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	if update != "" {
		input += `,{"type":"configuration_update","reasoning":{"effort":"` + update + `"}}`
	}
	input += `]`
	encoded, err := json.Marshal(turnMetadata)
	require.NoError(t, err)
	return []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"` + top + `","context":"all_turns"},"input":` + input +
		`,"client_metadata":{"x-codex-window-id":"019b2000-0000-7000-8000-000000000001:0","x-codex-turn-metadata":` +
		string(encoded) + `,"originator":"codex_exec"}}`)
}

// codexPolicyIncrement 把 codexPolicyBody 拼出的请求改成 WebSocket 增量帧：接在上一轮响应后面，input 只有本轮新增的条目。
func codexPolicyIncrement(body []byte) []byte {
	return bytes.Replace(body, []byte(`{"model":"gpt-6.3-astra",`), []byte(`{"model":"gpt-6.3-astra","previous_response_id":"resp_prev",`), 1)
}

// codexPolicyTopEffortModel 不发换档记录（不在 codexEffortUpdateModels 里），每次请求的顶层就是本轮档位，Ultra 实发 max。
const codexPolicyTopEffortModel = "gpt-6-sol"

// codexPolicyOnModel 把 codexPolicyBody / codexPolicyTurnMetadata 拼出的内容换成 model 上的请求：正文的 model 和回合信息里
// 记的对话模型一起换。model 为空时去掉正文的 model 字段。
func codexPolicyOnModel(text, model string) string {
	if model == "" {
		text = strings.Replace(text, `{"model":"gpt-6.3-astra",`, `{`, 1)
	} else {
		text = strings.Replace(text, `{"model":"gpt-6.3-astra",`, `{"model":"`+model+`",`, 1)
	}
	text = strings.Replace(text, `\"model\":\"gpt-6.3-astra\"`, `\"model\":\"`+model+`\"`, 1)
	return strings.Replace(text, `"model":"gpt-6.3-astra","reasoning_effort"`, `"model":"`+model+`","reasoning_effort"`, 1)
}

// 推理强度上限、强度映射改了本轮实际发出的档位时，回合信息里的 reasoning_effort 跟着改成同一档：
// 官方客户端发出的请求里两者一致，只改正文会变成官方没有的组合。回合信息的其余字段和顺序不动。
func TestApplyOpenAIReasoningEffortPolicyKeepsCodexTurnMetadataInStep(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		top, update, selected         string
		increment                     bool   // WebSocket 增量帧（带 previous_response_id）
		model                         string // 不为空时换成这个模型上的请求（codexPolicyOnModel），"-" 表示正文不带 model
		ceiling, overLimit            string
		mappings                      []ReasoningEffortMapping
		wantTop, wantUpdate, wantTurn string
	}{
		{name: "ceiling_lowers_selected", top: "max", selected: "max", ceiling: "medium", wantTop: "medium", wantTurn: "medium"},
		{name: "mapping_lowers_selected", top: "max", selected: "max", mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, wantTop: "high", wantTurn: "high"},
		// 用换档记录的模型：顶层停在会话开始时的档位，本轮的档位是最后一条换档记录。
		{name: "latest_configuration_update_is_this_turn", top: "low", update: "max", selected: "max", ceiling: "medium", wantTop: "low", wantUpdate: "medium", wantTurn: "medium"},
		{name: "top_capped_but_this_turn_unchanged", top: "max", update: "low", selected: "low", ceiling: "medium", wantTop: "medium", wantUpdate: "low", wantTurn: "low"},
		// Ultra 发出去的是 xhigh 或 max、Persistent 是 disabled，回合信息里写界面档位；被上限压低后两边都是上限。
		{name: "ultra_selection_follows_ceiling", top: "xhigh", selected: "ultra", ceiling: "high", wantTop: "high", wantTurn: "high"},
		{name: "persistent_selection_follows_ceiling", top: "disabled", selected: "persistent", ceiling: "high", wantTop: "high", wantTurn: "high"},
		{name: "ultra_under_max_ceiling_untouched", top: "xhigh", selected: "ultra", ceiling: "max", wantTop: "xhigh", wantTurn: "ultra"},
		// 完整请求里看得到 Ultra 本轮实发的档位，按它换算：发 max 的模型被上限 xhigh 压成 xhigh，发 xhigh 的模型不受影响。
		{name: "ultra_max_wire_under_xhigh_ceiling", top: "max", selected: "ultra", ceiling: "xhigh", wantTop: "xhigh", wantTurn: "xhigh"},
		{name: "ultra_xhigh_wire_within_xhigh_ceiling", top: "xhigh", selected: "ultra", ceiling: "xhigh", wantTop: "xhigh", wantTurn: "ultra"},
		{name: "ultra_max_wire_mapped", top: "max", selected: "ultra", mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, wantTop: "high", wantTurn: "high"},
		{name: "ultra_mapping_covers_both_wires", top: "xhigh", selected: "ultra", mappings: []ReasoningEffortMapping{{From: "xhigh", To: "high"}, {From: "max", To: "high"}}, wantTop: "high", wantTurn: "high"},
		// 切到 Ultra 的那一帧带着换档记录，同样看得到实发档位。
		{name: "ultra_switch_frame_follows_ceiling", top: "low", update: "xhigh", selected: "ultra", increment: true, ceiling: "high", wantTop: "low", wantUpdate: "high", wantTurn: "high"},
		{name: "ultra_switch_frame_max_wire_under_xhigh_ceiling", top: "low", update: "max", selected: "ultra", increment: true, ceiling: "xhigh", wantTop: "low", wantUpdate: "xhigh", wantTurn: "xhigh"},
		// 用换档记录的模型上，切过去之后的增量帧既没有换档记录，顶层也停在会话开始的那一档，看不出实发档位：
		// Persistent 按 disabled 换算，Ultra 的 xhigh / max 两种都换成同一档时才改。
		{name: "ultra_increment_frame_follows_ceiling", top: "low", selected: "ultra", increment: true, ceiling: "high", wantTop: "low", wantTurn: "high"},
		{name: "persistent_increment_frame_follows_ceiling", top: "low", selected: "persistent", increment: true, ceiling: "high", wantTop: "low", wantTurn: "high"},
		{name: "ultra_increment_frame_ignores_stale_top", top: "max", selected: "ultra", increment: true, mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, wantTop: "high", wantTurn: "ultra"},
		{name: "ultra_increment_frame_ambiguous_under_xhigh_ceiling", top: "low", selected: "ultra", increment: true, ceiling: "xhigh", wantTop: "low", wantTurn: "ultra"},
		{name: "persistent_untouched_by_mappings", top: "max", selected: "persistent", increment: true, mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, wantTop: "high", wantTurn: "persistent"},
		// 不发换档记录的模型上，增量帧的顶层就是本轮档位，Ultra 按它的实发档位（max）换算。
		{name: "top_effort_model_ultra_increment_under_xhigh_ceiling", model: codexPolicyTopEffortModel, top: "max", selected: "ultra", increment: true, ceiling: "xhigh", wantTop: "xhigh", wantTurn: "xhigh"},
		{name: "top_effort_model_ultra_increment_max_mapped", model: codexPolicyTopEffortModel, top: "max", selected: "ultra", increment: true, mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, wantTop: "high", wantTurn: "high"},
		// 正文没带 model 时不知道客户端用不用换档记录，增量帧仍按看不出本轮档位处理。
		{name: "unknown_model_increment_ignores_top", model: "-", top: "max", selected: "ultra", increment: true, mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, wantTop: "high", wantTurn: "ultra"},
		// WebSocket 增量帧只带本轮新增的 input：换档记录留在之前的帧里，顶层仍是会话开始时的档位，
		// 回合信息写的才是用户此刻选的档位，按它自己换算。
		{name: "increment_frame_after_switch_down", top: "max", selected: "low", increment: true, ceiling: "medium", wantTop: "medium", wantTurn: "low"},
		{name: "increment_frame_after_switch_up", top: "low", selected: "max", increment: true, ceiling: "medium", wantTop: "low", wantTurn: "medium"},
		// 映射只套一次，连成链也不会继续往下映射。
		{name: "mapping_chain_applies_once", top: "max", selected: "max", mappings: []ReasoningEffortMapping{{From: "max", To: "high"}, {From: "high", To: "medium"}}, wantTop: "high", wantTurn: "high"},
		// 超限即拒绝时请求放不放行看正文的档位；回合信息这一档会被拒，不改。
		{name: "deny_keeps_selection_of_increment_frame", top: "low", selected: "max", increment: true, ceiling: "medium", overLimit: ReasoningEffortOverLimitDeny, wantTop: "low", wantTurn: "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := codexPolicyBody(t, tc.top, tc.update, codexPolicyTurnMetadata(tc.selected))
			if tc.increment {
				body = codexPolicyIncrement(body)
			}
			wantTurn := codexPolicyTurnMetadata(tc.wantTurn)
			if tc.model != "" {
				model := strings.TrimPrefix(tc.model, "-")
				body = []byte(codexPolicyOnModel(string(body), model))
				wantTurn = codexPolicyOnModel(wantTurn, model)
			}
			got, changed, err := ApplyOpenAIReasoningEffortPolicy(body, tc.ceiling, tc.mappings, cmp.Or(tc.overLimit, ReasoningEffortOverLimitDowngrade))
			require.NoError(t, err)
			// 只改了回合信息时也要报告改过：WebSocket 帧按这个返回值决定用不用改后的正文。
			require.Equal(t, !bytes.Equal(body, got), changed)
			require.Equal(t, tc.wantTop, gjson.GetBytes(got, "reasoning.effort").String())
			if tc.update != "" {
				require.Equal(t, tc.wantUpdate, gjson.GetBytes(got, "input.1.reasoning.effort").String())
			}
			require.Equal(t, wantTurn, gjson.GetBytes(got, "client_metadata.x-codex-turn-metadata").String())
			require.Equal(t, "codex_exec", gjson.GetBytes(got, "client_metadata.originator").String())
			require.Equal(t, "019b2000-0000-7000-8000-000000000001:0", gjson.GetBytes(got, "client_metadata.x-codex-window-id").String())
		})
	}
}

// 档位没被改时请求体逐字节不变；回合信息缺字段、不是字符串或不是 JSON 时不补不改，也不影响正文降档。
func TestApplyOpenAIReasoningEffortPolicyLeavesOtherTurnMetadataShapes(t *testing.T) {
	within := codexPolicyBody(t, "low", "", codexPolicyTurnMetadata("low"))
	got, changed, err := ApplyOpenAIReasoningEffortPolicy(within, "medium", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, string(within), string(got))

	for _, tc := range []struct{ name, clientMetadata string }{
		{name: "no_reasoning_effort_field", clientMetadata: `{"x-codex-turn-metadata":"{\"turn_id\":\"t1\",\"model\":\"gpt-6.3-astra\"}"}`},
		{name: "not_a_string", clientMetadata: `{"x-codex-turn-metadata":{"reasoning_effort":"max"}}`},
		{name: "not_json", clientMetadata: `{"x-codex-turn-metadata":"max"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":[],"client_metadata":` + tc.clientMetadata + `}`)
			got, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "medium", nil, ReasoningEffortOverLimitDowngrade)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, "medium", gjson.GetBytes(got, "reasoning.effort").String())
			require.JSONEq(t, tc.clientMetadata, gjson.GetBytes(got, "client_metadata").Raw)
		})
	}

	t.Run("no_client_metadata", func(t *testing.T) {
		got, changed, err := ApplyOpenAIReasoningEffortPolicy([]byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`), "medium", nil, ReasoningEffortOverLimitDowngrade)
		require.NoError(t, err)
		require.True(t, changed)
		require.JSONEq(t, `{"model":"gpt-6.3-astra","reasoning":{"effort":"medium"}}`, string(got))
	})
}

// 请求头里的回合信息由转发白名单原样带出，推理强度策略改了本轮档位后要同样改掉，和正文那份保持一致。
func TestApplyOpenAIReasoningEffortPolicyToRequestSyncsTurnMetadataHeader(t *testing.T) {
	header := func(raw string) http.Header {
		h := http.Header{}
		if raw != "" {
			h.Set(codexTurnMetadataHeader, raw)
		}
		return h
	}
	apply := func(h http.Header, body []byte) []byte {
		t.Helper()
		got, changed, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, body, "medium", nil, ReasoningEffortOverLimitDowngrade)
		require.NoError(t, err)
		require.True(t, changed)
		return got
	}

	t.Run("header_follows_body", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("max"))
		got := apply(h, codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("max")))
		require.Equal(t, codexPolicyTurnMetadata("medium"), h.Get(codexTurnMetadataHeader))
		require.Equal(t, gjson.GetBytes(got, "client_metadata.x-codex-turn-metadata").String(), h.Get(codexTurnMetadataHeader))
	})

	// 换号重试时 c.Request.Header 是同一份，原始正文再算一次，结果不变。
	t.Run("repeated_on_failover", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("max"))
		body := codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("max"))
		first := apply(h, body)
		second := apply(h, body)
		require.Equal(t, string(first), string(second))
		require.Equal(t, codexPolicyTurnMetadata("medium"), h.Get(codexTurnMetadataHeader))
	})

	// HTTP 请求带着完整的 input，看得到 Ultra 本轮实发的档位：发 max 的模型被上限 xhigh 压成 xhigh，两份回合信息都写 xhigh。
	t.Run("ultra_max_wire_under_xhigh_ceiling", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("ultra"))
		got, changed, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("ultra")), "xhigh", nil, ReasoningEffortOverLimitDowngrade)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, "xhigh", gjson.GetBytes(got, "reasoning.effort").String())
		require.Equal(t, codexPolicyTurnMetadata("xhigh"), gjson.GetBytes(got, "client_metadata.x-codex-turn-metadata").String())
		require.Equal(t, codexPolicyTurnMetadata("xhigh"), h.Get(codexTurnMetadataHeader))
	})

	// 正文里那份回合信息改不了（读得出档位，但不是合法 JSON）时，请求头那份也不改，免得两份对不上。
	t.Run("body_copy_not_rewritable", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("max"))
		broken := strings.TrimSuffix(codexPolicyTurnMetadata("max"), "}") + ",}"
		body := codexPolicyBody(t, "max", "", broken)
		got := apply(h, body)
		require.Equal(t, "medium", gjson.GetBytes(got, "reasoning.effort").String())
		require.Equal(t, broken, gjson.GetBytes(got, "client_metadata.x-codex-turn-metadata").String())
		require.Equal(t, codexPolicyTurnMetadata("max"), h.Get(codexTurnMetadataHeader))
	})

	// 写入的是算出来的档位，不看请求头原来写的是什么。
	t.Run("ultra_header", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("ultra"))
		got, changed, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, codexPolicyBody(t, "xhigh", "", codexPolicyTurnMetadata("ultra")), "high", nil, ReasoningEffortOverLimitDowngrade)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, codexPolicyTurnMetadata("high"), h.Get(codexTurnMetadataHeader))
		require.Equal(t, codexPolicyTurnMetadata("high"), gjson.GetBytes(got, "client_metadata.x-codex-turn-metadata").String())
	})

	// 旧版客户端只在请求头里带回合信息，正文没有 client_metadata 时照样按本轮档位改请求头。
	t.Run("header_only_client", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("max"))
		apply(h, []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":[]}`))
		require.Equal(t, codexPolicyTurnMetadata("medium"), h.Get(codexTurnMetadataHeader))
	})

	// 只在请求头里带回合信息时，按正文本轮档位改，不按请求头现在的值算：组合账号池换号后用原始正文再调用，
	// 请求头是同一份，映射连成链也只映射一档。
	t.Run("header_only_mapping_chain_on_failover", func(t *testing.T) {
		mappings := []ReasoningEffortMapping{{From: "max", To: "high"}, {From: "high", To: "medium"}}
		h := header(codexPolicyTurnMetadata("max"))
		body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":[]}`)
		for attempt := 1; attempt <= 2; attempt++ {
			_, changed, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, body, "", mappings, ReasoningEffortOverLimitDowngrade)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, codexPolicyTurnMetadata("high"), h.Get(codexTurnMetadataHeader), "attempt %d", attempt)
		}
	})

	// 用换档记录的模型接在上一轮响应后面、又没带换档记录时，正文看不出本轮档位（顶层停在会话开始的那一档）：
	// 只在请求头里的回合信息不改。
	t.Run("header_only_increment_without_update", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("low"))
		got := apply(h, []byte(`{"model":"gpt-6.3-astra","previous_response_id":"resp_prev","reasoning":{"effort":"max"},"input":[]}`))
		require.Equal(t, "medium", gjson.GetBytes(got, "reasoning.effort").String())
		require.Equal(t, codexPolicyTurnMetadata("low"), h.Get(codexTurnMetadataHeader))
	})
	// 不发换档记录的模型上，增量请求的顶层就是本轮档位：请求头那份跟着它改。
	t.Run("header_only_increment_on_top_effort_model", func(t *testing.T) {
		h := header(codexPolicyOnModel(codexPolicyTurnMetadata("max"), codexPolicyTopEffortModel))
		got := apply(h, []byte(`{"model":"`+codexPolicyTopEffortModel+`","previous_response_id":"resp_prev","reasoning":{"effort":"max"},"input":[]}`))
		require.Equal(t, "medium", gjson.GetBytes(got, "reasoning.effort").String())
		require.Equal(t, codexPolicyOnModel(codexPolicyTurnMetadata("medium"), codexPolicyTopEffortModel), h.Get(codexTurnMetadataHeader))
	})

	// 顶层被压低、本轮（最后一条换档记录）没变：回合信息不动。
	t.Run("top_capped_but_this_turn_unchanged", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("low"))
		apply(h, codexPolicyBody(t, "max", "low", codexPolicyTurnMetadata("low")))
		require.Equal(t, codexPolicyTurnMetadata("low"), h.Get(codexTurnMetadataHeader))
	})

	t.Run("nothing_to_sync", func(t *testing.T) {
		body := codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("max"))
		h := header("")
		apply(h, body)
		require.Empty(t, h.Values(codexTurnMetadataHeader))
		h = header(`{"turn_id":"t1"}`)
		apply(h, body)
		require.Equal(t, `{"turn_id":"t1"}`, h.Get(codexTurnMetadataHeader))
		require.Equal(t, "medium", gjson.GetBytes(apply(nil, body), "reasoning.effort").String())
	})

	t.Run("within_ceiling_untouched", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("low"))
		body := codexPolicyBody(t, "low", "", codexPolicyTurnMetadata("low"))
		got, changed, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, body, "medium", nil, ReasoningEffortOverLimitDowngrade)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, string(body), string(got))
		require.Equal(t, codexPolicyTurnMetadata("low"), h.Get(codexTurnMetadataHeader))
	})

	t.Run("deny_keeps_header", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("max"))
		_, _, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("max")), "medium", nil, ReasoningEffortOverLimitDeny)
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Equal(t, codexPolicyTurnMetadata("max"), h.Get(codexTurnMetadataHeader))
	})

	// 顶层停在会话开始时的档位：请求头那份和正文那份一样按回合信息自己的档位换算。
	t.Run("increment_frame_after_switch_up", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("max"))
		got := apply(h, codexPolicyBody(t, "low", "", codexPolicyTurnMetadata("max")))
		require.Equal(t, "low", gjson.GetBytes(got, "reasoning.effort").String())
		require.Equal(t, codexPolicyTurnMetadata("medium"), h.Get(codexTurnMetadataHeader))
	})
	t.Run("increment_frame_after_switch_down", func(t *testing.T) {
		h := header(codexPolicyTurnMetadata("low"))
		apply(h, codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("low")))
		require.Equal(t, codexPolicyTurnMetadata("low"), h.Get(codexTurnMetadataHeader))
	})

	// 组合账号池每次选号都用原始正文再算一次，请求头是同一份：映射连成链时也只映射一档。
	t.Run("mapping_chain_on_failover", func(t *testing.T) {
		mappings := []ReasoningEffortMapping{{From: "max", To: "high"}, {From: "high", To: "medium"}}
		h := header(codexPolicyTurnMetadata("max"))
		body := codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("max"))
		for attempt := 1; attempt <= 2; attempt++ {
			got, changed, err := ApplyOpenAIReasoningEffortPolicyToRequest(h, body, "", mappings, ReasoningEffortOverLimitDowngrade)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, codexPolicyTurnMetadata("high"), gjson.GetBytes(got, "client_metadata.x-codex-turn-metadata").String(), "attempt %d", attempt)
			require.Equal(t, codexPolicyTurnMetadata("high"), h.Get(codexTurnMetadataHeader), "attempt %d", attempt)
		}
	})
}

// WebSocket 握手头里的回合信息写的是建连时所选的档位：先过 Ultra / Persistent 过滤，再与帧里一样套映射和上限。
// 每次选号都从客户端原值改起，换号后映射不会套两遍，换到没有策略的账号时恢复原值。
func TestApplyCodexWebSocketHandshakeTurnMetadataPolicy(t *testing.T) {
	handshake := func(inbound string, filter CodexModeFilter, ceiling, overLimit string, mappings []ReasoningEffortMapping) http.Header {
		h := http.Header{}
		h.Set(codexTurnMetadataHeader, inbound)
		ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h, inbound, nil, filter, "gpt-6.3-astra", ceiling, mappings, cmp.Or(overLimit, ReasoningEffortOverLimitDowngrade))
		return h
	}
	for _, tc := range []struct {
		name, selected     string
		filter             CodexModeFilter
		ceiling, overLimit string
		mappings           []ReasoningEffortMapping
		want               string
	}{
		{name: "ceiling", selected: "max", ceiling: "medium", want: "medium"},
		{name: "mapping", selected: "max", mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, want: "high"},
		{name: "within_ceiling", selected: "low", ceiling: "medium", want: "low"},
		{name: "no_policy", selected: "max", want: "max"},
		// 超限即拒绝：帧会被拒，握手头这一档不改。
		{name: "deny_keeps_selection", selected: "max", ceiling: "medium", overLimit: ReasoningEffortOverLimitDeny, want: "max"},
		// 不过滤时 Ultra / Persistent 按它们的实发档位换算，与帧里的结果相同；没有第一帧可对照时，Ultra 的 xhigh / max
		// 两种都换成同一档才改。
		{name: "ultra_without_filter", selected: "ultra", ceiling: "high", want: "high"},
		{name: "persistent_without_filter", selected: "persistent", ceiling: "high", want: "high"},
		{name: "ultra_ambiguous_under_xhigh_ceiling", selected: "ultra", ceiling: "xhigh", want: "ultra"},
		{name: "ultra_untouched_by_max_mapping", selected: "ultra", mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, want: "ultra"},
		{name: "persistent_untouched_by_mappings", selected: "persistent", mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, want: "persistent"},
		// 先过滤成 xhigh，再按映射换成 high，与帧里的顺序相同。
		{name: "filter_then_mapping", selected: "ultra", filter: codexFilterAll(), mappings: []ReasoningEffortMapping{{From: "xhigh", To: "high"}}, want: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handshake(codexPolicyTurnMetadata(tc.selected), tc.filter, tc.ceiling, tc.overLimit, tc.mappings)
			require.Equal(t, codexPolicyTurnMetadata(tc.want), h.Get(codexTurnMetadataHeader))
		})
	}

	t.Run("failover_restarts_from_inbound", func(t *testing.T) {
		inbound := codexPolicyTurnMetadata("max")
		chain := []ReasoningEffortMapping{{From: "max", To: "high"}, {From: "high", To: "medium"}}
		h := http.Header{}
		h.Set(codexTurnMetadataHeader, inbound)
		for attempt := 1; attempt <= 2; attempt++ {
			ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h, inbound, nil, CodexModeFilter{}, "gpt-6.3-astra", "", chain, ReasoningEffortOverLimitDowngrade)
			require.Equal(t, codexPolicyTurnMetadata("high"), h.Get(codexTurnMetadataHeader), "attempt %d", attempt)
		}
		// 换到没有策略的账号：恢复客户端原值。
		ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h, inbound, nil, CodexModeFilter{}, "gpt-6.3-astra", "", nil, "")
		require.Equal(t, inbound, h.Get(codexTurnMetadataHeader))
	})

	t.Run("nothing_to_do", func(t *testing.T) {
		ApplyCodexWebSocketHandshakeTurnMetadataPolicy(nil, codexPolicyTurnMetadata("max"), nil, CodexModeFilter{}, "gpt-6.3-astra", "medium", nil, "")
		h := http.Header{}
		ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h, "", nil, CodexModeFilter{}, "gpt-6.3-astra", "medium", nil, "")
		require.Empty(t, h.Values(codexTurnMetadataHeader))
		h.Set(codexTurnMetadataHeader, `{"turn_id":"t1"}`)
		ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h, `{"turn_id":"t1"}`, nil, CodexModeFilter{}, "gpt-6.3-astra", "medium", nil, "")
		require.Equal(t, `{"turn_id":"t1"}`, h.Get(codexTurnMetadataHeader))
	})
}

// 握手头选了 Ultra 时，按客户端第一帧里看得到的 Ultra 实发档位换算，与第一帧的回合信息得到同一档。第一帧选的不是
// Ultra，或看不出它的本轮档位时（用换档记录的模型上没带换档记录的增量帧），仍是两种都换成同一档才改。
func TestApplyCodexWebSocketHandshakeTurnMetadataPolicyUsesFirstFrameUltraWire(t *testing.T) {
	sol := codexPolicyTopEffortModel
	onSol := func(text string) string { return codexPolicyOnModel(text, sol) }
	frame := func(top, selected string) []byte {
		return codexPolicyBody(t, top, "", codexPolicyTurnMetadata(selected))
	}
	for _, tc := range []struct {
		name       string
		model      string
		firstFrame []byte
		ceiling    string
		mappings   []ReasoningEffortMapping
		want       string
	}{
		{name: "max_wire_under_xhigh_ceiling", model: sol, firstFrame: []byte(onSol(string(frame("max", "ultra")))), ceiling: "xhigh", want: "xhigh"},
		{name: "max_wire_mapped", model: sol, firstFrame: []byte(onSol(string(frame("max", "ultra")))), mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, want: "high"},
		{name: "xhigh_wire_within_xhigh_ceiling", model: "gpt-6.3-astra", firstFrame: frame("xhigh", "ultra"), ceiling: "xhigh", want: "ultra"},
		// 第一帧没带回合信息时网关会把握手头这份补进去，它的档位就是握手时选的 Ultra。
		{name: "first_frame_without_turn_metadata", model: sol, firstFrame: []byte(`{"model":"` + sol + `","reasoning":{"effort":"max"},"input":[]}`), ceiling: "xhigh", want: "xhigh"},
		{name: "first_frame_selected_other_effort", model: sol, firstFrame: []byte(onSol(string(frame("max", "max")))), ceiling: "xhigh", want: "ultra"},
		{name: "updates_model_increment_without_update", model: "gpt-6.3-astra", firstFrame: codexPolicyIncrement(frame("max", "ultra")), mappings: []ReasoningEffortMapping{{From: "max", To: "high"}}, want: "ultra"},
		{name: "first_frame_not_json", model: sol, firstFrame: []byte(`not json`), ceiling: "xhigh", want: "ultra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound := codexPolicyOnModel(codexPolicyTurnMetadata("ultra"), tc.model)
			h := http.Header{}
			h.Set(codexTurnMetadataHeader, inbound)
			ApplyCodexWebSocketHandshakeTurnMetadataPolicy(h, inbound, tc.firstFrame, CodexModeFilter{}, tc.model, tc.ceiling, tc.mappings, ReasoningEffortOverLimitDowngrade)
			require.Equal(t, codexPolicyOnModel(codexPolicyTurnMetadata(tc.want), tc.model), h.Get(codexTurnMetadataHeader))
		})
	}
}

// 回合信息按客户端原文的写法改：仓库路径里的 & < > 不能变成 \u0026 一类转义，已转义的中文保持 \uXXXX，
// 正文除两处档位外逐字节不变。
func TestApplyOpenAIReasoningEffortPolicyRewritesTurnMetadataInClientEncoding(t *testing.T) {
	const turnMetadata = `"{\"session_id\":\"019b2000-0000-7000-8000-000000000001\",\"workspaces\":{\"/Users/me/R&D/<draft>/\\u4e2a\\u4eba\":` +
		`{\"associated_remote_urls\":{\"origin\":\"https://example.test/a?x=1&y=<2>\"},\"latest_git_commit_hash\":\"abc123\"}},` +
		`\"model\":\"gpt-6.3-astra\",\"reasoning_effort\":\"max\"}"`
	body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max","summary":"auto"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"a & b <c>"}]}],` +
		`"client_metadata":{"x-codex-turn-metadata":` + turnMetadata + `,"originator":"codex_exec"}}`)
	want := bytes.Replace(body, []byte(`"effort":"max"`), []byte(`"effort":"medium"`), 1)
	want = bytes.Replace(want, []byte(`\"reasoning_effort\":\"max\"`), []byte(`\"reasoning_effort\":\"medium\"`), 1)

	got, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "medium", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, string(want), string(got))
}

// 别名经渠道映射成 GPT-6.3 后，转发路径按分组上限把 Persistent（disabled）换成上限档：出站请求头和正文（HTTP 转
// WebSocket 时是握手头和帧）里的回合信息同样从 persistent 改成上限档。非透传、透传和 HTTP 转 WebSocket 各走一遍。
func TestOpenAIForwardGPT63PersistentCeilingKeepsCodexTurnMetadataInStep(t *testing.T) {
	gin.SetMode(gin.TestMode)
	group := &Group{
		ID: 9300, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
	}
	body := codexPolicyBody(t, "disabled", "", codexPolicyTurnMetadata("persistent"))
	forward := func(t *testing.T, svc *OpenAIGatewayService, account *Account, capped bool) {
		t.Helper()
		ctx := context.Background()
		if capped {
			ctx = context.WithValue(ctx, ctxkey.Group, group)
		}
		headers := http.Header{}
		headers.Set("User-Agent", "Codex Desktop/0.179.0 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1219.0)")
		headers.Set("originator", "Codex Desktop")
		headers.Set(codexTurnMetadataHeader, codexPolicyTurnMetadata("persistent"))
		c := codexWireGinContext(headers)
		c.Request = c.Request.WithContext(ctx)
		_, err := svc.Forward(ctx, c, account, append([]byte(nil), body...))
		require.NoError(t, err)
	}
	// 每条线路返回出站的正文档位、请求头（握手头）和正文（帧）里回合信息的界面档位。
	paths := []struct {
		name string
		send func(t *testing.T, capped bool) (string, string, string)
	}{
		{name: "http", send: func(t *testing.T, capped bool) (string, string, string) {
			upstream := &httpUpstreamRecorder{resp: codexWireSSE()}
			forward(t, &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()},
				codexWireAccount(9301, codexFingerprintOff, nil), capped)
			return gjson.GetBytes(upstream.lastBody, "reasoning.effort").String(), upstream.lastReq.Header.Get(codexTurnMetadataHeader),
				gjson.GetBytes(upstream.lastBody, "client_metadata.x-codex-turn-metadata").String()
		}},
		{name: "http_passthrough", send: func(t *testing.T, capped bool) (string, string, string) {
			upstream := &httpUpstreamRecorder{resp: codexWireSSE()}
			forward(t, &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()},
				codexWireAccount(9302, codexFingerprintOff, map[string]any{"openai_passthrough": true}), capped)
			return gjson.GetBytes(upstream.lastBody, "reasoning.effort").String(), upstream.lastReq.Header.Get(codexTurnMetadataHeader),
				gjson.GetBytes(upstream.lastBody, "client_metadata.x-codex-turn-metadata").String()
		}},
		{name: "http_to_ws", send: func(t *testing.T, capped bool) (string, string, string) {
			dialer := &codexWireDialer{}
			account := codexWireAccount(9303, codexFingerprintOff, nil)
			forward(t, codexWireHTTPToWSService(account, dialer), account, capped)
			sent := dialer.sent(t)
			require.Len(t, sent.frames, 1)
			return gjson.GetBytes(sent.frames[0], "reasoning.effort").String(), sent.headers.Get(codexTurnMetadataHeader),
				gjson.GetBytes(sent.frames[0], "client_metadata.x-codex-turn-metadata").String()
		}},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			effort, headerTM, bodyTM := path.send(t, false)
			require.Equal(t, "disabled", effort)
			require.Equal(t, "persistent", gjson.Get(headerTM, "reasoning_effort").String())
			require.Equal(t, "persistent", gjson.Get(bodyTM, "reasoning_effort").String())

			effort, headerTM, bodyTM = path.send(t, true)
			require.Equal(t, "high", effort)
			require.Equal(t, "high", gjson.Get(headerTM, "reasoning_effort").String())
			require.Equal(t, "high", gjson.Get(bodyTM, "reasoning_effort").String())
		})
	}
}

// 客户端在这条 WebSocket 连接上（当前这条响应链里）发过换档记录，说明它在用换档记录换档：之后没带换档记录的增量帧，顶层停在会话开始那一档，
// 不是本轮档位，Ultra 看不出实发档位时不改回合信息。带日期的写法不在换档模型清单里，客户端却按 sub2api 下发的模型目录
// （GPT-6.3 的官方描述）照样用换档记录，不能只按模型名判断。连接上没出现过换档记录时，增量帧的顶层就是本轮档位。
func TestApplyOpenAIWSReasoningEffortPolicyRemembersClientEffortUpdates(t *testing.T) {
	const model = "gpt-6.3-astra-2026-12-11"
	frame := func(update string) []byte {
		return []byte(codexPolicyOnModel(string(codexPolicyIncrement(codexPolicyBody(t, "max", update, codexPolicyTurnMetadata("ultra")))), model))
	}
	newHooks := func() *OpenAIWSIngressHooks {
		return &OpenAIWSIngressHooks{ReasoningEffortMappings: []ReasoningEffortMapping{{From: "max", To: "high"}}}
	}
	selected := func(payload []byte) string {
		return gjson.Get(gjson.GetBytes(payload, "client_metadata.x-codex-turn-metadata").String(), "reasoning_effort").String()
	}

	t.Run("after_client_update", func(t *testing.T) {
		hooks := newHooks()
		switched, err := applyOpenAIWSReasoningEffortPolicy(frame("xhigh"), hooks)
		require.NoError(t, err)
		require.Equal(t, "ultra", selected(switched))
		after, err := applyOpenAIWSReasoningEffortPolicy(frame(""), hooks)
		require.NoError(t, err)
		require.Equal(t, "high", gjson.GetBytes(after, "reasoning.effort").String())
		require.Equal(t, "ultra", selected(after), "停住的顶层 max 不是本轮档位，实际仍按换档记录的 xhigh 推理")
	})
	t.Run("no_update_on_connection", func(t *testing.T) {
		after, err := applyOpenAIWSReasoningEffortPolicy(frame(""), newHooks())
		require.NoError(t, err)
		require.Equal(t, "high", selected(after), "连接上没出现过换档记录：顶层 max 就是 Ultra 实发档位，映射成 high")
	})
}

// 0.179 实测：同一条连接上先在 gpt-6.3-astra 上换档（发换档记录），再换到不支持换档的 gpt-5.6-sol 并选 Ultra：客户端改发
// 完整请求，删掉历史里的换档记录，之后增量帧的顶层就是本轮档位（Ultra 实发 max）。完整请求带着客户端要的全部历史，
// 按它里面有没有换档记录重新判断，不沿用之前帧的结论；带着换档记录的完整请求（例如重连后的第一帧）照样算发过。
func TestApplyOpenAIWSReasoningEffortPolicyRederivesEffortUpdatesOnFullRequest(t *testing.T) {
	selected := func(payload []byte) string {
		return gjson.Get(gjson.GetBytes(payload, "client_metadata.x-codex-turn-metadata").String(), "reasoning_effort").String()
	}
	apply := func(t *testing.T, hooks *OpenAIWSIngressHooks, frame []byte) []byte {
		t.Helper()
		out, err := applyOpenAIWSReasoningEffortPolicy(frame, hooks)
		require.NoError(t, err)
		return out
	}

	t.Run("model_switch_drops_updates", func(t *testing.T) {
		const solModel = "gpt-5.6-sol"
		hooks := &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade}
		apply(t, hooks, codexPolicyBody(t, "max", "max", codexPolicyTurnMetadata("max")))
		apply(t, hooks, codexPolicyIncrement(codexPolicyBody(t, "max", "low", codexPolicyTurnMetadata("low"))))
		switched := apply(t, hooks, []byte(codexPolicyOnModel(string(codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("ultra"))), solModel)))
		require.Equal(t, "xhigh", selected(switched))
		after := apply(t, hooks, []byte(codexPolicyOnModel(string(codexPolicyIncrement(codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("ultra")))), solModel)))
		require.Equal(t, "xhigh", gjson.GetBytes(after, "reasoning.effort").String())
		require.Equal(t, "xhigh", selected(after), "换模型后的完整请求里没有换档记录，增量帧的顶层 max 就是 Ultra 实发档位")
	})
	t.Run("full_request_with_updates", func(t *testing.T) {
		const datedModel = "gpt-6.3-astra-2026-12-11"
		hooks := &OpenAIWSIngressHooks{ReasoningEffortMappings: []ReasoningEffortMapping{{From: "max", To: "high"}}}
		apply(t, hooks, []byte(codexPolicyOnModel(string(codexPolicyBody(t, "max", "xhigh", codexPolicyTurnMetadata("ultra"))), datedModel)))
		after := apply(t, hooks, []byte(codexPolicyOnModel(string(codexPolicyIncrement(codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("ultra")))), datedModel)))
		require.Equal(t, "high", gjson.GetBytes(after, "reasoning.effort").String())
		require.Equal(t, "ultra", selected(after), "完整请求的历史里有换档记录：停住的顶层 max 不是本轮档位")
	})
}

// 用换档记录的模型上切到 Ultra 后，之后没带换档记录的增量帧看不出实发档位，按这条响应链上最后一条换档记录的档位
// （套策略之前）换算：只配 max→high 时，Ultra 实发 max 就写 high，不能因为 xhigh 不受影响就留着 ultra。
func TestApplyOpenAIWSReasoningEffortPolicyUsesChainUltraWire(t *testing.T) {
	selected := func(payload []byte) string {
		return gjson.Get(gjson.GetBytes(payload, "client_metadata.x-codex-turn-metadata").String(), "reasoning_effort").String()
	}
	hooks := &OpenAIWSIngressHooks{ReasoningEffortMappings: []ReasoningEffortMapping{{From: "max", To: "high"}}}
	apply := func(frame []byte) []byte {
		out, err := applyOpenAIWSReasoningEffortPolicy(frame, hooks)
		require.NoError(t, err)
		return out
	}
	apply(codexPolicyBody(t, "low", "low", codexPolicyTurnMetadata("low")))
	switched := apply(codexPolicyIncrement(codexPolicyBody(t, "low", "max", codexPolicyTurnMetadata("ultra"))))
	require.Equal(t, "high", selected(switched))
	after := apply(codexPolicyIncrement(codexPolicyBody(t, "low", "", codexPolicyTurnMetadata("ultra"))))
	require.Equal(t, "low", gjson.GetBytes(after, "reasoning.effort").String())
	require.Equal(t, "high", selected(after), "链上最后一条换档记录是 max，Ultra 实发 max，映射成 high")

	// 换成完整请求、历史里没有换档记录时，记住的档位跟着清掉：顶层 low 就是本轮档位。
	apply(codexPolicyBody(t, "low", "", codexPolicyTurnMetadata("low")))
	again := apply(codexPolicyIncrement(codexPolicyBody(t, "max", "", codexPolicyTurnMetadata("ultra"))))
	require.Equal(t, "ultra", selected(again), "记住的档位已清掉；gpt-6.3-astra 在换档模型清单里，看不出实发档位，不改")
}
