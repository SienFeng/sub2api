package service

// 对话中途换号后，客户端仍会把旧账号生成的密文随历史一起发来。本文件检查自动透传模式下，
// 上游拒收这些密文时 sub2api 交给上游和客户端的内容。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	encryptedRetryRejection = `{"error":{"message":"The encrypted content could not be verified. Reason: Encrypted content organization_id did not match the target organization.","type":"invalid_request_error","param":null,"code":"invalid_encrypted_content"}}`

	encryptedRetryCreated = `event: response.created
data: {"type":"response.created","response":{"id":"resp_rejected","model":"gpt-6.1-sol"}}

`
	encryptedRetryErrorEvent = `event: error
data: {"type":"error","sequence_number":1,"error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded.","param":null,"type":"invalid_request_error"}}

`
	// 官方 Responses 接口的失败事件只有 code 和 message，没有 type；现有规则会因此换到下一个账号。
	encryptedRetryFailedEvent = `event: response.failed
data: {"type":"response.failed","sequence_number":2,"response":{"id":"resp_rejected","status":"failed","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}

`
	// 带 type 的失败事件不换号，原样交给客户端。
	encryptedRetryTypedFailedEvent = `event: response.failed
data: {"type":"response.failed","sequence_number":2,"response":{"id":"resp_rejected","status":"failed","error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}

`
	encryptedRetryTextDelta = `event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"partial"}

`
)

// encryptedRetryHistory 是一段用过子代理的对话历史，其中的密文都来自另一个账号。
func encryptedRetryHistory(extra ...string) string {
	return `[` + strings.Join(append([]string{
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"first question"}]}`,
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"old-reasoning"}`,
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec_command","arguments":"{\"cmd\":\"ls\"}","encrypted_content":"old-call"}`,
		`{"type":"function_call_output","call_id":"call_1","output":"plain result"}`,
		`{"type":"function_call","id":"fc_2","call_id":"call_2","name":"send_message","namespace":"collaboration","arguments":"{\"target\":\"worker\",\"message\":\"old-argument\"}","encrypted_function_args":["message"]}`,
		`{"type":"function_call_output","call_id":"call_2","output":[{"type":"encrypted_content","encrypted_content":"old-output"}]}`,
		`{"type":"agent_message","id":"amsg_1","author":"/root/worker","recipient":"/root","content":[{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"old-mail"}]}`,
		`{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}`,
	}, extra...), ",") + `]`
}

// encryptedRetryReadableHistory 是同一段历史去掉读不到的密文之后的样子：推理整条去掉，工具调用、工具结果和
// 子代理消息保留，读不到的地方写明原因。
func encryptedRetryReadableHistory(extra ...string) string {
	notice := codexWireString(openAIUnreadableContentNotice)
	return `[` + strings.Join(append([]string{
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"first question"}]}`,
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec_command","arguments":"{\"cmd\":\"ls\"}"}`,
		`{"type":"function_call_output","call_id":"call_1","output":"plain result"}`,
		`{"type":"function_call","id":"fc_2","call_id":"call_2","name":"send_message","namespace":"collaboration","arguments":` +
			codexWireString(`{"target":"worker","message":`+notice+`}`) + `,"encrypted_function_args":[]}`,
		`{"type":"function_call_output","call_id":"call_2","output":[{"type":"input_text","text":` + notice + `}]}`,
		`{"type":"agent_message","id":"amsg_1","author":"/root/worker","recipient":"/root","content":[{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},{"type":"input_text","text":` + notice + `}]}`,
		`{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}`,
	}, extra...), ",") + `]`
}

type encryptedRetryLab struct {
	svc      *OpenAIGatewayService
	upstream *httpUpstreamRecorder
}

func newEncryptedRetryLab() encryptedRetryLab {
	gin.SetMode(gin.TestMode)
	upstream := &httpUpstreamRecorder{}
	return encryptedRetryLab{upstream: upstream, svc: &OpenAIGatewayService{
		cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector(),
		responseHeaderFilter: responseheaders.CompileHeaderFilter(config.ResponseHeaderConfig{}),
	}}
}

func encryptedRetryAccount(id int64) *Account {
	return codexWireAccount(id, codexFingerprintDevice, map[string]any{"openai_passthrough": true})
}

func encryptedRetryHTTP400(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"req-rejected"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func encryptedRetryStream(events ...string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"req-rejected"}, "Date": {"Wed, 16 Dec 2026 08:00:00 GMT"}},
		Body:       io.NopCloser(strings.NewReader(strings.Join(events, ""))),
	}
}

func encryptedRetryAccepted() *http.Response {
	resp := codexWireSSE()
	resp.Header.Set("X-Request-Id", "req-accepted")
	resp.Header.Set("Date", "Wed, 16 Dec 2026 08:00:01 GMT")
	return resp
}

// send 以官方客户端的形态发一次请求，返回客户端收到的响应，以及这次请求期间上游收到的各个正文。
func (lab encryptedRetryLab) send(t *testing.T, account *Account, history string, responses ...*http.Response) (*httptest.ResponseRecorder, *gin.Context, [][]byte, error) {
	t.Helper()
	turn := codexWireMacRoot
	turn.input = history
	before := len(lab.upstream.bodies)
	lab.upstream.responses = responses
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = codexWireGinContext(turn.headers(false)).Request
	c.Set("api_key", &APIKey{ID: 1, UserID: 1})
	_, err := lab.svc.Forward(context.Background(), c, account, turn.body(false))
	require.Empty(t, lab.upstream.responses, "上游响应没有用完")
	return rec, c, lab.upstream.bodies[before:], err
}

func encryptedRetryInput(body []byte) string { return gjson.GetBytes(body, "input").Raw }

// 上游拒收旧账号的密文时，去掉读不到的密文，用同一个账号重试一次，客户端看不到这次失败。真实上游有两种拒收
// 方式：直接返回 400，或者先返回 200 再在事件流里报错。
func TestOpenAIPassthroughEncryptedRetryRecoversAfterRejection(t *testing.T) {
	for _, tt := range []struct {
		name     string
		rejected func() *http.Response
	}{
		{"http_400", func() *http.Response { return encryptedRetryHTTP400(encryptedRetryRejection) }},
		{"stream_failed", func() *http.Response { return encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent) }},
		{"stream_typed_failed", func() *http.Response {
			return encryptedRetryStream(encryptedRetryCreated, encryptedRetryTypedFailedEvent)
		}},
		{"stream_error_then_failed", func() *http.Response {
			return encryptedRetryStream(encryptedRetryCreated, encryptedRetryErrorEvent, encryptedRetryFailedEvent)
		}},
		{"stream_error_only", func() *http.Response { return encryptedRetryStream(encryptedRetryCreated, encryptedRetryErrorEvent) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lab := newEncryptedRetryLab()
			rec, c, bodies, err := lab.send(t, encryptedRetryAccount(9001), encryptedRetryHistory(), tt.rejected(), encryptedRetryAccepted())

			require.NoError(t, err)
			require.Len(t, bodies, 2)
			require.JSONEq(t, encryptedRetryHistory(), encryptedRetryInput(bodies[0]), "第一次原样发送")
			require.JSONEq(t, encryptedRetryReadableHistory(), encryptedRetryInput(bodies[1]))
			restored, err := sjson.SetRawBytes(bodies[1], "input", []byte(encryptedRetryInput(bodies[0])))
			require.NoError(t, err)
			require.Equal(t, string(bodies[0]), string(restored), "历史以外的内容不变")

			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "resp_wire_1")
			require.NotContains(t, rec.Body.String(), "resp_rejected")
			require.NotContains(t, rec.Body.String(), "invalid_encrypted_content")
			for name, values := range rec.Header() {
				require.Len(t, values, 1, "响应头 %s 重复", name)
			}
			require.Equal(t, "req-accepted", rec.Header().Get("X-Request-Id"))

			events, _ := c.Get(OpsUpstreamErrorsKey)
			recorded, _ := events.([]*OpsUpstreamErrorEvent)
			require.Len(t, recorded, 1, "被拒收的这次要能在运维日志里查到")
			require.Equal(t, "retry", recorded[0].Kind)
			require.Equal(t, "invalid_encrypted_content", recorded[0].Reason)
			require.Equal(t, "req-rejected", recorded[0].UpstreamRequestID)
		})
	}
}

// 压缩条目是压缩前内容的唯一副本，去掉等于让模型忘掉它，所以始终保留；但只有压缩它的账号读得了。这个账号读不了
// 就换下一个，既不向客户端写任何内容，也不算账号故障。上游拒收的每种方式都一样。
func TestOpenAIPassthroughEncryptedCompactionMovesToNextAccount(t *testing.T) {
	const message = `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`
	compacted := func(kind string) string {
		return `{"type":"` + kind + `","id":"cmp_1","encrypted_content":"old-compaction"}`
	}
	named := strings.Replace(encryptedRetryRejection, "The encrypted content could", "The encrypted content for item cmp_1 could", 1)
	only := `[` + compacted("compaction") + `,` + message[1:]

	for _, tt := range []struct {
		name, history string
		responses     []*http.Response
		wantLast      string // 最后一次发给上游的历史
		wantMessage   string
	}{
		{"只有压缩条目", only, []*http.Response{encryptedRetryHTTP400(encryptedRetryRejection)}, only, "organization_id did not match"},
		{"报错点名压缩条目", encryptedRetryHistory(compacted("compaction")), []*http.Response{encryptedRetryHTTP400(named)},
			encryptedRetryHistory(compacted("compaction")), "item cmp_1 could not be verified"},
		{"去掉其它密文后仍被拒收", encryptedRetryHistory(compacted("compaction")),
			[]*http.Response{encryptedRetryHTTP400(encryptedRetryRejection), encryptedRetryHTTP400(encryptedRetryRejection)},
			encryptedRetryReadableHistory(compacted("compaction")), "organization_id did not match"},
		{"旧式压缩条目", encryptedRetryHistory(compacted("compaction_summary")),
			[]*http.Response{encryptedRetryHTTP400(encryptedRetryRejection), encryptedRetryHTTP400(encryptedRetryRejection)},
			encryptedRetryReadableHistory(compacted("compaction_summary")), "organization_id did not match"},
		{"上下文压缩条目", encryptedRetryHistory(compacted("context_compaction")),
			[]*http.Response{encryptedRetryHTTP400(encryptedRetryRejection), encryptedRetryHTTP400(encryptedRetryRejection)},
			encryptedRetryReadableHistory(compacted("context_compaction")), "organization_id did not match"},
		{"流内失败事件", only, []*http.Response{encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent)}, only, "could not be decrypted or decoded"},
		{"流内带类型的失败事件", only, []*http.Response{encryptedRetryStream(encryptedRetryCreated, encryptedRetryTypedFailedEvent)}, only, "could not be decrypted or decoded"},
		{"流内先报错再失败", only, []*http.Response{encryptedRetryStream(encryptedRetryCreated, encryptedRetryErrorEvent, encryptedRetryFailedEvent)}, only, "could not be decrypted or decoded"},
		{"流内只有报错", only, []*http.Response{encryptedRetryStream(encryptedRetryCreated, encryptedRetryErrorEvent)}, only, "could not be decrypted or decoded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lab := newEncryptedRetryLab()
			account := encryptedRetryAccount(9001)
			attempts := len(tt.responses)
			rec, c, bodies, err := lab.send(t, account, tt.history, tt.responses...)

			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, OpenAIEncryptedContentUnreadableReason, failover.Reason)
			require.Equal(t, http.StatusBadRequest, failover.StatusCode)
			require.True(t, failover.ShouldRetryNextAccount())
			require.False(t, failover.ShouldReportAccountScheduleFailure(), "不是账号的问题")
			require.False(t, failover.RetryableOnSameAccount)
			require.Contains(t, failover.ClientMessage, tt.wantMessage)
			require.Equal(t, "invalid_encrypted_content", gjson.GetBytes(failover.ResponseBody, "error.code").String())
			require.Equal(t, failover.ClientMessage, gjson.GetBytes(failover.ResponseBody, "error.message").String())

			require.Len(t, bodies, attempts)
			require.JSONEq(t, tt.history, encryptedRetryInput(bodies[0]))
			require.JSONEq(t, tt.wantLast, encryptedRetryInput(bodies[attempts-1]))
			require.Empty(t, rec.Body.String())
			require.Empty(t, c.Writer.Header(), "被拒收的响应头不能留给下一个账号")

			events, _ := c.Get(OpsUpstreamErrorsKey)
			recorded, _ := events.([]*OpsUpstreamErrorEvent)
			require.Len(t, recorded, attempts)
			require.Equal(t, "failover", recorded[attempts-1].Kind)
			require.Equal(t, "invalid_encrypted_content", recorded[attempts-1].Reason)

			// 没有恢复成功，说明被拒收的未必是去掉的那些：不能记下来。
			_, _, bodies, err = lab.send(t, account, tt.history, encryptedRetryAccepted())
			require.NoError(t, err)
			require.JSONEq(t, tt.history, encryptedRetryInput(bodies[0]))
		})
	}
}

// 换到当初压缩它的账号后照常继续：收到完整历史，客户端只看到这一次的响应。
func TestOpenAIPassthroughEncryptedCompactionContinuesOnItsOwnAccount(t *testing.T) {
	turn := codexWireMacRoot
	turn.input = encryptedRetryHistory(`{"type":"compaction","id":"cmp_1","encrypted_content":"old-compaction"}`)
	lab := newEncryptedRetryLab()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = codexWireGinContext(turn.headers(false)).Request
	c.Set("api_key", &APIKey{ID: 1, UserID: 1})

	lab.upstream.responses = []*http.Response{
		encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent), encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent),
	}
	_, err := lab.svc.Forward(context.Background(), c, encryptedRetryAccount(9001), turn.body(false))
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)

	lab.upstream.responses = []*http.Response{encryptedRetryAccepted()}
	_, err = lab.svc.Forward(context.Background(), c, encryptedRetryAccount(9002), turn.body(false))
	require.NoError(t, err)
	require.Len(t, lab.upstream.bodies, 3)
	require.JSONEq(t, turn.input, encryptedRetryInput(lab.upstream.bodies[2]))
	require.Contains(t, rec.Body.String(), "resp_wire_1")
	require.NotContains(t, rec.Body.String(), "resp_rejected")
	for name, values := range rec.Header() {
		require.Len(t, values, 1, "响应头 %s 重复", name)
	}
}

// 重试不可能有帮助，或者已经有内容发给客户端时，不重试，客户端看到的与以前一样。
func TestOpenAIPassthroughEncryptedRejectionWithoutRecoveryReachesClient(t *testing.T) {
	plain := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`
	other := `{"error":{"message":"Invalid value","type":"invalid_request_error","param":"input","code":"invalid_value"}}`

	for _, tt := range []struct {
		name, history string
		response      *http.Response
		wantStatus    int
		want          []string
	}{
		{"没有可去掉的密文", plain, encryptedRetryHTTP400(encryptedRetryRejection), http.StatusBadRequest, []string{"invalid_encrypted_content"}},
		{"别的请求错误", encryptedRetryHistory(), encryptedRetryHTTP400(other), http.StatusBadRequest, []string{"Upstream request failed"}},
		{"没有可去掉的密文，流内报错", plain, encryptedRetryStream(encryptedRetryCreated, encryptedRetryTypedFailedEvent), http.StatusOK,
			[]string{"response.failed", "invalid_encrypted_content"}},
		{"已经有内容发给客户端", encryptedRetryHistory(), encryptedRetryStream(encryptedRetryCreated, encryptedRetryTextDelta, encryptedRetryFailedEvent), http.StatusOK,
			[]string{"partial", "response.failed", "invalid_encrypted_content"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lab := newEncryptedRetryLab()
			rec, _, bodies, err := lab.send(t, encryptedRetryAccount(9001), tt.history, tt.response)
			require.Error(t, err)
			require.Len(t, bodies, 1)
			require.Equal(t, tt.wantStatus, rec.Code)
			for _, want := range tt.want {
				require.Contains(t, rec.Body.String(), want)
			}
		})
	}
}

// 重试后仍在事件流里被拒收：同一个账号不再重试，失败按原有规则处理。
func TestOpenAIPassthroughEncryptedRetryStopsAfterSecondStreamRejection(t *testing.T) {
	lab := newEncryptedRetryLab()
	rec, _, bodies, err := lab.send(t, encryptedRetryAccount(9001), encryptedRetryHistory(),
		encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent),
		encryptedRetryStream(encryptedRetryCreated, encryptedRetryErrorEvent, encryptedRetryTypedFailedEvent))

	require.Error(t, err)
	require.Len(t, bodies, 2)
	require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed"))
	require.Contains(t, rec.Body.String(), "invalid_encrypted_content")

	lab = newEncryptedRetryLab()
	rec, _, bodies, err = lab.send(t, encryptedRetryAccount(9001), encryptedRetryHistory(),
		encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent),
		encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent))

	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Len(t, bodies, 2)
	require.Empty(t, rec.Body.String())
}

// 换号时同一个请求会接着交给下一个账号：每个 ChatGPT 账号各有一次重试机会；API Key 账号不参与这套恢复，
// 也不能沿用上一个账号留下的状态。
func TestOpenAIPassthroughEncryptedRetryStateFollowsSelectedAccount(t *testing.T) {
	apiKey := &Account{
		ID: 9004, Name: "api-key", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://relay.example/v1"},
		Extra:       map[string]any{"openai_passthrough": true},
	}
	turn := codexWireMacRoot
	turn.input = encryptedRetryHistory()
	overloaded := func() *http.Response {
		resp := encryptedRetryHTTP400(`{"error":{"message":"slow down","type":"rate_limit_error"}}`)
		resp.StatusCode = http.StatusTooManyRequests
		return resp
	}
	for _, tt := range []struct {
		name          string
		first, second []*http.Response
		next          *Account
		wantCalls     int
		wantErr       bool
	}{
		{"下一个 ChatGPT 账号", []*http.Response{
			encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent), encryptedRetryStream(encryptedRetryCreated, encryptedRetryFailedEvent),
		}, []*http.Response{encryptedRetryHTTP400(encryptedRetryRejection), encryptedRetryAccepted()}, encryptedRetryAccount(9002), 4, false},
		{"下一个是 API Key 账号", []*http.Response{overloaded()}, []*http.Response{encryptedRetryHTTP400(encryptedRetryRejection)}, apiKey, 2, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lab := newEncryptedRetryLab()
			c := codexWireGinContext(turn.headers(false))
			lab.upstream.responses = tt.first
			var failover *UpstreamFailoverError
			_, err := lab.svc.Forward(context.Background(), c, encryptedRetryAccount(9001), turn.body(false))
			require.ErrorAs(t, err, &failover)

			lab.upstream.responses = tt.second
			_, err = lab.svc.Forward(context.Background(), c, tt.next, turn.body(false))
			require.Equal(t, tt.wantErr, err != nil)
			require.Len(t, lab.upstream.bodies, tt.wantCalls)
		})
	}
}

// 客户端会一直带着整段历史。重试成功后记下这个账号读不到哪些密文，之后的请求发出前就去掉，不必每次先被拒收。
// 记录只对这个账号有效：它自己新生成的密文保留，别的账号收到的历史不受影响。
func TestOpenAIPassthroughEncryptedRetryRemembersPerAccount(t *testing.T) {
	lab := newEncryptedRetryLab()
	first, second := encryptedRetryAccount(9001), encryptedRetryAccount(9002)

	_, _, bodies, err := lab.send(t, second, encryptedRetryHistory(), encryptedRetryHTTP400(encryptedRetryRejection), encryptedRetryAccepted())
	require.NoError(t, err)
	require.Len(t, bodies, 2)

	own := `{"type":"reasoning","id":"rs_2","summary":[],"encrypted_content":"second-reasoning"}`
	history, readable := encryptedRetryHistory(own), encryptedRetryReadableHistory(own)
	_, _, bodies, err = lab.send(t, second, history, encryptedRetryAccepted())
	require.NoError(t, err)
	require.Len(t, bodies, 1, "不再先被拒收一次")
	require.JSONEq(t, readable, encryptedRetryInput(bodies[0]))

	sameLogin := encryptedRetryAccount(9003)
	sameLogin.Credentials["chatgpt_account_id"] = second.GetChatGPTAccountID()
	_, _, bodies, err = lab.send(t, sameLogin, history, encryptedRetryAccepted())
	require.NoError(t, err)
	require.JSONEq(t, readable, encryptedRetryInput(bodies[0]), "同一个 ChatGPT 账号的另一条记录")

	_, _, bodies, err = lab.send(t, first, encryptedRetryHistory(), encryptedRetryAccepted())
	require.NoError(t, err)
	require.JSONEq(t, encryptedRetryHistory(), encryptedRetryInput(bodies[0]), "生成这些密文的账号仍收到完整历史")

	// 换回原账号：历史里多了另一个账号的密文，最多再被拒收一次，之后不再重复。
	_, _, bodies, err = lab.send(t, first, history, encryptedRetryHTTP400(encryptedRetryRejection), encryptedRetryAccepted())
	require.NoError(t, err)
	require.Len(t, bodies, 2)
	require.JSONEq(t, encryptedRetryReadableHistory(), encryptedRetryInput(bodies[1]), "报错没说是哪一条，只能全部去掉")
	_, _, bodies, err = lab.send(t, first, history, encryptedRetryAccepted())
	require.NoError(t, err)
	require.Len(t, bodies, 1)
	require.JSONEq(t, encryptedRetryReadableHistory(), encryptedRetryInput(bodies[0]))
}

// 去掉密文时只动密文所在的位置。encrypted_function_args 三种取值的含义见 codex-rs core/src/tools/router.rs：
// 列出名字的参数是密文；空数组明确表示明文；子代理工具没写这个字段时按密文处理。
func TestStripOpenAIUnreadableContent(t *testing.T) {
	notice := codexWireString(openAIUnreadableContentNotice)
	call := func(name, namespace, arguments, marker string) string {
		return codexWireJSON(
			codexWireField{"type", `"function_call"`}, codexWireField{"call_id", `"c"`},
			codexWireField{"name", codexWireString(name)}, codexWireField{"namespace", codexWireString(namespace)},
			codexWireField{"arguments", codexWireString(arguments)}, codexWireField{"encrypted_function_args", marker},
		)
	}
	for _, tt := range []struct{ name, item, want string }{
		{"明文消息", `{"type":"message","role":"user","content":[{"type":"input_text","text":"encrypted_content"}]}`, ""},
		{"没有密文的推理", `{"type":"reasoning","id":"rs_1","summary":[]}`, ""},
		{"空密文", `{"type":"message","role":"assistant","content":[],"encrypted_content":null}`, ""},
		{"明文参数", call("send_message", "collaboration", `{"message":"hello"}`, `[]`), ""},
		{"普通工具没写标记", call("send_message", "other", `{"message":"hello"}`, ""), ""},
		{"子代理工具没写标记", call("followup_task", "collaboration", `{"target":"w","message":"cipher"}`, ""),
			call("followup_task", "collaboration", `{"target":"w","message":`+notice+`}`, `[]`)},
		{"多个密文参数", call("custom", "", `{"a.b":"cipher","n":1,"c":"cipher"}`, `["a.b","c"]`),
			call("custom", "", `{"a.b":`+notice+`,"n":1,"c":`+notice+`}`, `[]`)},
		{"参数不是合法 JSON", call("custom", "", `not json`, `["message"]`), ""},
		{"工具结果里的图片保留",
			`{"type":"custom_tool_call_output","call_id":"c","output":[{"type":"encrypted_content","encrypted_content":"x"},{"type":"input_image","image_url":"data:,"}]}`,
			`{"type":"custom_tool_call_output","call_id":"c","output":[{"type":"input_text","text":` + notice + `},{"type":"input_image","image_url":"data:,"}]}`},
		{"助手消息的密文字段", `{"type":"message","id":"msg_1","role":"assistant","encrypted_content":"x","content":[{"type":"output_text","text":"hi"}]}`,
			`{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"hi"}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"m","input":[%s],"stream":true}`, tt.item))
			stripped, removed := stripOpenAIUnreadableContent(body, nil)
			if tt.want == "" {
				require.Empty(t, removed)
				require.Equal(t, string(body), string(stripped))
				return
			}
			require.NotEmpty(t, removed)
			require.Equal(t, fmt.Sprintf(`{"model":"m","input":[%s],"stream":true}`, tt.want), string(stripped))
		})
	}

	for _, body := range []string{`{"model":"m"}`, `{"model":"m","input":"hi"}`, ``} {
		stripped, removed := stripOpenAIUnreadableContent([]byte(body), nil)
		require.Empty(t, removed)
		require.Equal(t, body, string(stripped))
	}
}
