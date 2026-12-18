package service

// 本文件用「一台电脑上的 Codex 会发什么」作为输入，检查 sub2api 最终交给上游的请求。
// 输入的字段与顺序取自官方 codex rust-v0.178.0：
//   - 请求头：core/src/client.rs build_responses_headers / build_websocket_headers，
//     codex-api/src/requests/headers.rs build_session_headers
//   - turn metadata：core/src/responses_metadata.rs CodexTurnMetadataPayload
//   - 正文：codex-api/src/common.rs ResponsesApiRequest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// codexWireTurn 是某台电脑上某个线程的一个回合。
type codexWireTurn struct {
	name, installation                            string
	session, thread, turn, rootTurn, contextWin   string
	parentThread, parentTurn, subagent, userAgent string
	extraHeaders                                  map[string]string
	input, promptCacheKey                         string // 留空时用一句普通的用户消息和会话编号
	searchSettings                                string // 只用于网页搜索请求
	bodyOriginator                                string // 0.179.0-alpha.3 起正文 client_metadata 里的程序名；留空表示更早的版本，不带这一项
	notLite                                       bool   // 模型不走 Responses Lite：HTTP 不带 Lite 头，WebSocket 帧不带 Lite 标记
	wsStreamStart                                 string // WebSocket 帧里的 x-codex-ws-stream-request-start-ms；留空不写
	// turnState 是同一回合里从上游拿到的回合令牌：HTTP 放在 x-codex-turn-state 请求头，WebSocket 放在帧的
	// client_metadata 里（core/src/client.rs）；官方从不把它写进 WebSocket 握手。留空表示回合的第一个请求。
	turnState string
}

func (p codexWireTurn) windowID() string { return p.thread + ":0" }

type codexWireField struct{ name, raw string }

// codexWireJSON 按给定顺序拼 JSON 对象；raw 为空的字段不写，与官方的 skip_serializing_if 一致。
func codexWireJSON(fields ...codexWireField) string {
	var b strings.Builder
	_ = b.WriteByte('{')
	for _, field := range fields {
		if field.raw == "" {
			continue
		}
		if b.Len() > 1 {
			_ = b.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&b, "%q:%s", field.name, field.raw)
	}
	_ = b.WriteByte('}')
	return b.String()
}

func codexWireString(value string) string {
	if value == "" {
		return ""
	}
	raw, _ := json.Marshal(value)
	return string(raw)
}

func (p codexWireTurn) turnMetadata() string {
	return codexWireJSON(
		codexWireField{"installation_id", codexWireString(p.installation)},
		codexWireField{"session_id", codexWireString(p.session)},
		codexWireField{"thread_id", codexWireString(p.thread)},
		codexWireField{"turn_id", codexWireString(p.turn)},
		codexWireField{"window_id", codexWireString(p.windowID())},
		codexWireField{"window_number", "0"},
		codexWireField{"context_window_id", codexWireString(p.contextWin)},
		codexWireField{"request_kind", `"turn"`},
		codexWireField{"parent_thread_id", codexWireString(p.parentThread)},
		codexWireField{"parent_turn_id", codexWireString(p.parentTurn)},
		codexWireField{"root_turn_id", codexWireString(p.rootTurn)},
		codexWireField{"thread_source", `"user"`},
		codexWireField{"sandbox", `"seatbelt"`},
		codexWireField{"workspaces", `{"/Users/demo/\u9879\u76ee":{"latest_git_commit_hash":"abc","has_changes":false}}`},
		codexWireField{"turn_started_at_unix_ms", "1765800000000"},
	)
}

func (p codexWireTurn) body(ws bool) []byte {
	metadata := []codexWireField{
		{"x-codex-installation-id", codexWireString(p.installation)},
		{"originator", codexWireString(p.bodyOriginator)},
		{"session_id", codexWireString(p.session)},
		{"thread_id", codexWireString(p.thread)},
		{"x-codex-window-id", codexWireString(p.windowID())},
		{"turn_id", codexWireString(p.turn)},
		{"x-openai-subagent", codexWireString(p.subagent)},
		{"x-codex-parent-thread-id", codexWireString(p.parentThread)},
		{"parent_turn_id", codexWireString(p.parentTurn)},
		{"root_turn_id", codexWireString(p.rootTurn)},
		{"x-codex-turn-metadata", codexWireString(p.turnMetadata())},
	}
	fields := []codexWireField{}
	if ws {
		fields = append(fields, codexWireField{"type", `"response.create"`})
		if !p.notLite {
			metadata = append(metadata, codexWireField{"ws_request_header_x_openai_internal_codex_responses_lite", `"true"`})
		}
		metadata = append(metadata, codexWireField{"x-codex-ws-stream-request-start-ms", codexWireString(p.wsStreamStart)})
		metadata = append(metadata, codexWireField{"x-codex-turn-state", codexWireString(p.turnState)})
	}
	return []byte(codexWireJSON(append(fields,
		codexWireField{"model", `"gpt-6.1-sol"`},
		codexWireField{"stream", "true"},
		codexWireField{"input", cmp.Or(p.input, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`)},
		codexWireField{"tool_choice", `"auto"`},
		codexWireField{"parallel_tool_calls", "false"},
		codexWireField{"reasoning", `{"effort":"medium","context":"all_turns"}`},
		codexWireField{"store", "false"},
		codexWireField{"include", `["reasoning.encrypted_content"]`},
		codexWireField{"prompt_cache_key", codexWireString(cmp.Or(p.promptCacheKey, p.session))},
		codexWireField{"text", `{"verbosity":"low"}`},
		codexWireField{"client_metadata", codexWireJSON(metadata...)},
	)...))
}

func (p codexWireTurn) headers(ws bool) http.Header {
	h := http.Header{}
	h.Set("User-Agent", p.userAgent)
	h.Set("originator", strings.SplitN(p.userAgent, "/", 2)[0])
	if ws {
		h.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	} else {
		h.Set("accept", "text/event-stream")
		h.Set("content-type", "application/json")
		if !p.notLite {
			h.Set("x-openai-internal-codex-responses-lite", "true")
		}
		if p.turnState != "" {
			h.Set("x-codex-turn-state", p.turnState)
		}
	}
	h.Set("x-codex-exclude", "tools")
	h.Set("x-codex-exclude-stream-fields", "delta.sequence_number,reasoning.added.encrypted_content")
	h.Set("x-codex-beta-features", "remote_compaction_v2")
	h.Set("session-id", p.session)
	h.Set("thread-id", p.thread)
	h.Set("x-client-request-id", p.thread)
	h.Set("x-codex-window-id", p.windowID())
	h.Set("x-codex-turn-metadata", p.turnMetadata())
	if p.parentThread != "" {
		h.Set("x-codex-parent-thread-id", p.parentThread)
	}
	if p.subagent != "" {
		h.Set("x-openai-subagent", p.subagent)
	}
	for name, value := range p.extraHeaders {
		h.Set(name, value)
	}
	return h
}

// 电脑 A 上有一个主线程和它派生的子代理线程，电脑 B 上有另一个会话。
var (
	codexWireMacRoot = codexWireTurn{
		name: "mac-root", installation: "0b5c9a52-6d1e-4c7a-9a39-2f6f0f1c1a01",
		session: "019b2000-0000-7000-8000-00000000000a", thread: "019b2000-0000-7000-8000-00000000000a",
		turn: "019b2000-0001-7000-8000-0000000000a1", rootTurn: "019b2000-0001-7000-8000-0000000000a1",
		contextWin: "019b2000-0009-7000-8000-000000000001",
		userAgent:  "Codex Desktop/0.178.0-alpha.5 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1212.21740)",
	}
	codexWireMacChild = codexWireTurn{
		name: "mac-child", installation: codexWireMacRoot.installation,
		session: codexWireMacRoot.session, thread: "019b2000-0000-7000-8000-00000000000c",
		turn: "019b2000-0001-7000-8000-0000000000c1", rootTurn: codexWireMacRoot.turn,
		contextWin:   "019b2000-0009-7000-8000-000000000003",
		parentThread: codexWireMacRoot.thread, parentTurn: codexWireMacRoot.turn, subagent: "collab_spawn",
		userAgent: codexWireMacRoot.userAgent,
	}
	codexWireWindowsRoot = codexWireTurn{
		name: "windows-root", installation: "7e0f3c11-2a8b-4f0d-8c55-90f2b7d4e902",
		session: "019b2000-0000-7000-8000-00000000000b", thread: "019b2000-0000-7000-8000-00000000000b",
		turn: "019b2000-0001-7000-8000-0000000000b1", rootTurn: "019b2000-0001-7000-8000-0000000000b1",
		contextWin: "019b2000-0009-7000-8000-000000000002",
		userAgent:  "codex-tui/0.177.4 (Windows 10.0.22631; x86_64) vscode/1.107.0 (codex-tui; 0.177.4)",
	}
)

// codexWireSent 是上游实际收到的一条请求：HTTP 请求，或一次 WebSocket 握手加它承载的各帧。
type codexWireSent struct {
	headers http.Header
	frames  [][]byte
	// bridged 是 HTTP 桥接时每个回合各自的请求头；其它线路为空。
	bridged []http.Header
}

// codexWireConn 记录写给上游的每一帧，并对每一帧应答一次 response.completed。metadataTurnState 非空时，
// 应答前先发一条带回合令牌的 response.metadata（令牌是它加帧序号），与真实上游一样。outputs 非空时，第 n 帧
// 先逐项发出它给的输出项（response.output_item.done）；reject 对某一帧给出错误事件时只回这个错误。
type codexWireConn struct {
	mu                sync.Mutex
	writes            [][]byte
	events            chan []byte
	done              chan struct{}
	once              sync.Once
	metadataTurnState string
	outputs           func(n int) []string
	reject            func(frame []byte) string
}

func (c *codexWireConn) record(raw []byte) {
	c.mu.Lock()
	c.writes = append(c.writes, append([]byte(nil), raw...))
	n := len(c.writes)
	c.mu.Unlock()
	if c.reject != nil {
		if event := c.reject(raw); event != "" {
			c.events <- []byte(event)
			return
		}
	}
	if c.metadataTurnState != "" {
		c.events <- []byte(fmt.Sprintf(`{"type":"response.metadata","headers":{"x-codex-turn-state":"%s-%d"}}`, c.metadataTurnState, n))
	}
	var items []string
	if c.outputs != nil {
		items = c.outputs(n)
	}
	for i, item := range items {
		c.events <- []byte(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
	}
	output := ""
	if len(items) > 0 {
		output = `"output":[` + strings.Join(items, ",") + `],`
	}
	c.events <- []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_wire_%d","model":"gpt-6.1-sol",%s"usage":{"input_tokens":1,"output_tokens":1}}}`, n, output))
}

func (c *codexWireConn) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *codexWireConn) frames() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.writes...)
}

// WriteJSON 与生产连接相同（coder/websocket wsjson.Write 用 json.Encoder）：转义 < > &，末尾带换行。
func (c *codexWireConn) WriteJSON(_ context.Context, value any) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(value); err != nil {
		return err
	}
	c.record(buf.Bytes())
	return nil
}

func (c *codexWireConn) ReadMessage(ctx context.Context) ([]byte, error) {
	select {
	case event := <-c.events:
		return event, nil
	case <-c.done:
		return nil, errOpenAIWSConnClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *codexWireConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	payload, err := c.ReadMessage(ctx)
	return coderws.MessageText, payload, err
}

func (c *codexWireConn) WriteFrame(_ context.Context, _ coderws.MessageType, payload []byte) error {
	c.record(payload)
	return nil
}

func (c *codexWireConn) Ping(context.Context) error { return nil }

func (c *codexWireConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

// codexWireDialer 记录每次握手；handshakeTurnState 非空时 101 应答带这个回合令牌，metadataTurnState、outputs、
// reject 交给每条连接。
type codexWireDialer struct {
	mu                 sync.Mutex
	headers            []http.Header
	conns              []*codexWireConn
	handshakeTurnState string
	metadataTurnState  string
	outputs            func(n int) []string
	reject             func(frame []byte) string
}

func (d *codexWireDialer) Dial(_ context.Context, _ string, headers http.Header, _ string) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	conn := &codexWireConn{events: make(chan []byte, 16), done: make(chan struct{}), metadataTurnState: d.metadataTurnState, outputs: d.outputs, reject: d.reject}
	d.headers = append(d.headers, cloneHeader(headers))
	d.conns = append(d.conns, conn)
	reply := http.Header{}
	if d.handshakeTurnState != "" {
		reply.Set("x-codex-turn-state", d.handshakeTurnState)
	}
	return conn, 0, reply, nil
}

func (d *codexWireDialer) sent(t *testing.T) codexWireSent {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	require.Len(t, d.conns, 1, "一个会话应只建立一条上游连接")
	return codexWireSent{headers: d.headers[0], frames: d.conns[0].frames()}
}

func codexWireWSConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	ws := &cfg.Gateway.OpenAIWS
	ws.Enabled, ws.OAuthEnabled, ws.ResponsesWebsocketsV2, ws.HTTPBridgeEnabled = true, true, true, true
	ws.MaxConnsPerAccount, ws.MaxIdlePerAccount, ws.QueueLimitPerConn = 8, 8, 8
	ws.DialTimeoutSeconds, ws.ReadTimeoutSeconds, ws.WriteTimeoutSeconds = 3, 3, 3
	return cfg
}

func codexWireAccount(id int64, mode codexFingerprintMode, extra map[string]any) *Account {
	merged := map[string]any{codexFingerprintModeExtraKey: string(mode)}
	for key, value := range extra {
		merged[key] = value
	}
	account := newTestOAuthAccount(id, merged)
	account.Name, account.Status, account.Schedulable, account.Concurrency = "codex-wire", StatusActive, true, 4
	account.Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": fmt.Sprintf("chatgpt-acc-%d", id)}
	return account
}

// codexWireRepo 只为影子账号提供仓库：影子没有自己的凭据，要从这里取「仅设备」档的母账号。
func codexWireRepo(account *Account) AccountRepository {
	if !account.IsShadow() {
		return nil
	}
	return stubOpenAIAccountRepo{accounts: []Account{*codexWireParentAccount(*account.ParentAccountID)}}
}

const codexWireParentTimezone = "Europe/Berlin"

func codexWireParentAccount(id int64) *Account {
	return codexWireAccount(id, codexFingerprintDevice, map[string]any{
		codexFingerprintSeedExtraKey: "44444444-4444-4444-8444-444444444444",
		codexTimezoneExtraKey:        codexWireParentTimezone,
	})
}

func codexWireSSE() *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_wire_1\",\"model\":\"gpt-6.1-sol\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")),
	}
}

func codexWireGinContext(headers http.Header) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header = headers
	c.Set("api_key", &APIKey{ID: 1, UserID: 1})
	return c
}

// codexWirePath 是电脑的请求到达上游所经过的一条线路。
type codexWirePath struct {
	name string
	send func(t *testing.T, account *Account, turns ...codexWireTurn) codexWireSent
}

func codexWireHTTPPath(name string, extra map[string]any) codexWirePath {
	return codexWirePath{name: name, send: func(t *testing.T, account *Account, turns ...codexWireTurn) codexWireSent {
		t.Helper()
		for key, value := range extra {
			account.Extra[key] = value
		}
		upstream := &httpUpstreamRecorder{resp: codexWireSSE()}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector(), accountRepo: codexWireRepo(account)}
		_, err := svc.Forward(context.Background(), codexWireGinContext(turns[0].headers(false)), account, turns[0].body(false))
		require.NoError(t, err)
		require.NotNil(t, upstream.lastReq)
		return codexWireSent{headers: upstream.lastReq.Header, frames: [][]byte{upstream.lastBody}}
	}}
}

// codexWireHTTPToWSPath：电脑用 HTTP 连 sub2api，sub2api 用 WebSocket 连上游。
func codexWireHTTPToWSPath() codexWirePath {
	return codexWirePath{name: "http_to_ws", send: func(t *testing.T, account *Account, turns ...codexWireTurn) codexWireSent {
		t.Helper()
		dialer := &codexWireDialer{}
		svc := codexWireHTTPToWSService(account, dialer)
		_, err := svc.Forward(context.Background(), codexWireGinContext(turns[0].headers(false)), account, turns[0].body(false))
		require.NoError(t, err)
		return dialer.sent(t)
	}}
}

func codexWireHTTPToWSService(account *Account, dialer *codexWireDialer) *OpenAIGatewayService {
	account.Extra["openai_oauth_responses_websockets_v2_enabled"] = true
	cfg := codexWireWSConfig()
	pool := newOpenAIWSConnPool(cfg)
	pool.setClientDialerForTest(dialer)
	return &OpenAIGatewayService{
		cfg: cfg, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{},
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool,
		accountRepo: codexWireRepo(account),
	}
}

// codexWireWSPath：电脑用 WebSocket 连 sub2api。turns 依次在同一条连接上发出，每轮等应答后再发下一轮。
func codexWireWSPath(mode string) codexWirePath {
	return codexWirePath{name: "ws_" + mode, send: func(t *testing.T, account *Account, turns ...codexWireTurn) codexWireSent {
		t.Helper()
		c := codexWireGinContext(turns[0].headers(true))
		return codexWireSendWS(t, c, mode, account, turns...)
	}}
}

func codexWireSendWS(t *testing.T, ginCtx *gin.Context, mode string, account *Account, turns ...codexWireTurn) codexWireSent {
	t.Helper()
	svc, dialer, upstream := codexWireWSService(mode, account, codexWireWSConfig(), len(turns))
	codexWireRunWSSession(t, svc, ginCtx, mode, account, turns...)
	if len(upstream.requests) > 0 {
		sent := codexWireSent{headers: upstream.requests[0].Header, frames: upstream.bodies}
		for _, request := range upstream.requests {
			sent.bridged = append(sent.bridged, request.Header)
		}
		return sent
	}
	return dialer.sent(t)
}

// codexWireWSService 搭一个只连假上游的网关：WebSocket 上游由 dialer 记录，HTTP 桥接由 upstream 记录（预备 httpReplies 个应答）。
func codexWireWSService(mode string, account *Account, cfg *config.Config, httpReplies int) (*OpenAIGatewayService, *codexWireDialer, *httpUpstreamRecorder) {
	account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
	dialer := &codexWireDialer{}
	pool := newOpenAIWSConnPool(cfg)
	pool.setClientDialerForTest(dialer)
	upstream := &httpUpstreamRecorder{}
	for range httpReplies {
		upstream.responses = append(upstream.responses, codexWireSSE())
	}
	svc := &OpenAIGatewayService{
		cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{},
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(),
		openaiWSPool: pool, openaiWSPassthroughDialer: dialer, accountRepo: codexWireRepo(account),
	}
	return svc, dialer, upstream
}

// codexWireRunWSSession 让电脑开一条 WebSocket 连 sub2api，依次发出各回合（每轮等应答后再发下一轮），然后正常关闭。
func codexWireRunWSSession(t *testing.T, svc *OpenAIGatewayService, ginCtx *gin.Context, mode string, account *Account, turns ...codexWireTurn) {
	t.Helper()
	finished := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, first, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "oauth-token", first, nil)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	for _, turn := range turns {
		require.NoError(t, client.Write(ctx, coderws.MessageText, turn.body(true)))
		for {
			_, event, readErr := client.Read(ctx)
			require.NoError(t, readErr, "%s 的回合 %s 没有收到应答", mode, turn.name)
			if gjson.GetBytes(event, "type").String() == "response.completed" {
				break
			}
		}
	}
	_ = client.Close(coderws.StatusNormalClosure, "done")
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("等待 sub2api 结束 WebSocket 会话超时")
	}
}

// codexWireInstallations 收集一条请求里出现设备编号的所有位置，键是位置，值是编号。
func codexWireInstallations(t *testing.T, sent codexWireSent) map[string]string {
	t.Helper()
	found := map[string]string{
		"头 x-codex-installation-id": sent.headers.Get("x-codex-installation-id"),
		"头 turn-metadata":           gjson.Get(sent.headers.Get("x-codex-turn-metadata"), "installation_id").String(),
	}
	require.NotEmpty(t, sent.frames)
	for i, frame := range sent.frames {
		metadata := gjson.GetBytes(frame, "client_metadata")
		found[fmt.Sprintf("第 %d 帧 client_metadata", i+1)] = metadata.Get("x-codex-installation-id").String()
		found[fmt.Sprintf("第 %d 帧 turn-metadata", i+1)] = gjson.Get(metadata.Get("x-codex-turn-metadata").String(), "installation_id").String()
	}
	return found
}

func codexWirePaths() []codexWirePath {
	return []codexWirePath{
		codexWireHTTPPath("http", nil),
		codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}),
		codexWireHTTPToWSPath(),
		codexWireWSPath(OpenAIWSIngressModePassthrough),
		codexWireWSPath(OpenAIWSIngressModeCtxPool),
		codexWireWSPath(OpenAIWSIngressModeHTTPBridge),
	}
}

func codexWireConvergedInstallation(t *testing.T, account *Account) string {
	t.Helper()
	seed, ok := codexFingerprintSeed(account.Extra)
	require.True(t, ok)
	return resolveConvergedInstallationID(account, seed)
}

// 两台电脑走同一个账号时，不论用 HTTP 还是 WebSocket，上游看到的设备编号都只有这个账号的那一个。
func TestCodexWire_OneAccountSendsOneInstallationIDOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []codexFingerprintMode{codexFingerprintDevice, codexFingerprintSession, codexFingerprintFull} {
		for _, path := range codexWirePaths() {
			t.Run(string(mode)+"/"+path.name, func(t *testing.T) {
				for _, computer := range []codexWireTurn{codexWireMacRoot, codexWireWindowsRoot} {
					account := codexWireAccount(9001, mode, nil)
					want := codexWireConvergedInstallation(t, account)
					for place, got := range codexWireInstallations(t, path.send(t, account, computer)) {
						require.Equal(t, want, got, "%s：%s", computer.name, place)
					}
				}
			})
		}
	}
}

// 一条 WebSocket 连接会承载很多回合；握手之后的每一帧也必须带同一个设备编号。
func TestCodexWire_WebSocketFollowUpFramesKeepInstallationID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	second := codexWireWindowsRoot
	second.turn, second.rootTurn = "019b2000-0001-7000-8000-0000000000b2", "019b2000-0001-7000-8000-0000000000b2"
	for _, mode := range []string{OpenAIWSIngressModePassthrough, OpenAIWSIngressModeCtxPool} {
		t.Run(mode, func(t *testing.T) {
			account := codexWireAccount(9001, codexFingerprintDevice, nil)
			want := codexWireConvergedInstallation(t, account)

			sent := codexWireWSPath(mode).send(t, account, codexWireWindowsRoot, second)

			require.Len(t, sent.frames, 2)
			for place, got := range codexWireInstallations(t, sent) {
				require.Equal(t, want, got, place)
			}
		})
	}
}

// 调度换号时复用同一个 gin context：设备编号必须跟着换成新账号的，换到未开启收敛的账号则不得残留。
func TestCodexWire_WebSocketInstallationIDFollowsSelectedAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{OpenAIWSIngressModePassthrough, OpenAIWSIngressModeCtxPool} {
		t.Run(mode, func(t *testing.T) {
			c := codexWireGinContext(codexWireMacRoot.headers(true))
			first := codexWireAccount(9001, codexFingerprintDevice, map[string]any{codexFingerprintSeedExtraKey: "22222222-2222-4222-8222-222222222222"})
			second := codexWireAccount(9002, codexFingerprintDevice, map[string]any{codexFingerprintSeedExtraKey: "33333333-3333-4333-8333-333333333333"})
			off := codexWireAccount(9003, codexFingerprintOff, nil)
			firstID, secondID := codexWireConvergedInstallation(t, first), codexWireConvergedInstallation(t, second)
			require.NotEqual(t, firstID, secondID)

			for place, got := range codexWireInstallations(t, codexWireSendWS(t, c, mode, first, codexWireMacRoot)) {
				require.Equal(t, firstID, got, "第一个账号：%s", place)
			}
			for place, got := range codexWireInstallations(t, codexWireSendWS(t, c, mode, second, codexWireMacRoot)) {
				require.Equal(t, secondID, got, "换号后：%s", place)
			}
			sent := codexWireSendWS(t, c, mode, off, codexWireMacRoot)
			require.Empty(t, sent.headers.Get("x-codex-installation-id"), "未开启收敛时不补设备编号头")
			for place, got := range codexWireInstallations(t, sent) {
				require.NotContains(t, []string{firstID, secondID}, got, "换到未开启收敛的账号后残留：%s", place)
			}
		})
	}
}

// session.update 等事件没有 client_metadata 时不得凭空补出来：上游对这些事件的字段有自己的约束。
func TestCodexWire_WebSocketSessionUpdateWithoutMetadataStaysUntouched(t *testing.T) {
	account := codexWireAccount(9001, codexFingerprintDevice, nil)
	ids := resolveCodexDeviceFingerprintIDs(nil, account)
	require.NotNil(t, ids)

	bare := []byte(`{"type":"session.update","session":{"model":"gpt-6.1-sol"}}`)
	next, err := applyCodexWSFingerprintToFrame(bare, ids)
	require.NoError(t, err)
	require.Equal(t, string(bare), string(next))

	tagged := []byte(`{"type":"session.update","client_metadata":{"x-codex-installation-id":"computer-a"}}`)
	next, err = applyCodexWSFingerprintToFrame(tagged, ids)
	require.NoError(t, err)
	require.Equal(t, ids.installationID, gjson.GetBytes(next, "client_metadata.x-codex-installation-id").String())
}

// codexWireMetadataSources 返回一条请求里两份 turn metadata：请求头那份和正文那份。
func codexWireMetadataSources(t *testing.T, sent codexWireSent) map[string]string {
	t.Helper()
	require.NotEmpty(t, sent.frames)
	sources := map[string]string{
		"头": sent.headers.Get("x-codex-turn-metadata"),
		"体": gjson.GetBytes(sent.frames[0], "client_metadata.x-codex-turn-metadata").String(),
	}
	for place, raw := range sources {
		require.True(t, gjson.Valid(raw) && gjson.Parse(raw).IsObject(), "%s的 turn metadata 应是 JSON 对象：%s", place, raw)
	}
	return sources
}

// 官方编号之间的关系见 codex-rs core/src/responses_metadata.rs 与 core/src/client.rs：
// 根线程 session_id == thread_id == prompt_cache_key；x-client-request-id == thread_id；
// window_id == 「thread_id:序号」；子代理沿用根会话，并指回父线程、父回合和根回合。
func TestCodexWire_DeviceModeKeepsOfficialIdentityRelations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			account := codexWireAccount(9001, codexFingerprintDevice, nil)
			root := path.send(t, account, codexWireMacRoot)
			child := path.send(t, account, codexWireMacChild)
			field := func(sent codexWireSent, name string) string {
				return gjson.GetBytes(sent.frames[0], "client_metadata."+name).String()
			}

			session, turn := field(root, "session_id"), field(root, "turn_id")
			require.NotEmpty(t, session)
			require.NotEmpty(t, turn)
			require.Equal(t, session, field(root, "thread_id"))
			require.Equal(t, session+":0", field(root, "x-codex-window-id"))
			require.Equal(t, turn, field(root, "root_turn_id"))
			require.Equal(t, session, gjson.GetBytes(root.frames[0], "prompt_cache_key").String())
			require.Equal(t, session+":0", root.headers.Get("x-codex-window-id"))
			for place, raw := range codexWireMetadataSources(t, root) {
				metadata := gjson.Parse(raw)
				require.Equal(t, session, metadata.Get("session_id").String(), place)
				require.Equal(t, session, metadata.Get("thread_id").String(), place)
				require.Equal(t, session+":0", metadata.Get("window_id").String(), place)
				require.Equal(t, turn, metadata.Get("turn_id").String(), place)
				require.Equal(t, turn, metadata.Get("root_turn_id").String(), place)
			}

			childThread := field(child, "thread_id")
			require.NotEqual(t, session, childThread)
			require.Equal(t, session, field(child, "session_id"), "子代理沿用根会话")
			require.Equal(t, session, gjson.GetBytes(child.frames[0], "prompt_cache_key").String())
			require.Equal(t, session, field(child, "x-codex-parent-thread-id"))
			require.Equal(t, turn, field(child, "parent_turn_id"))
			require.Equal(t, turn, field(child, "root_turn_id"))
			require.Equal(t, childThread+":0", child.headers.Get("x-codex-window-id"))
			for place, raw := range codexWireMetadataSources(t, child) {
				metadata := gjson.Parse(raw)
				require.Equal(t, session, metadata.Get("session_id").String(), place)
				require.Equal(t, childThread, metadata.Get("thread_id").String(), place)
				require.Equal(t, childThread+":0", metadata.Get("window_id").String(), place)
				require.Equal(t, session, metadata.Get("parent_thread_id").String(), place)
				require.Equal(t, turn, metadata.Get("parent_turn_id").String(), place)
				require.Equal(t, turn, metadata.Get("root_turn_id").String(), place)
			}
		})
	}
}

// 电脑自己的安装、会话、线程、回合编号都不得原样到达上游：同一会话换号后，两个账号不能因此被关联。
func TestCodexWire_DeviceModeNeverSendsRawClientIdentifiers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			for _, turn := range []codexWireTurn{codexWireMacRoot, codexWireMacChild, codexWireWindowsRoot} {
				sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
				haystack := fmt.Sprintf("%v\n%s", sent.headers, bytes.Join(sent.frames, []byte("\n")))
				for name, raw := range map[string]string{
					"installation": turn.installation, "session": turn.session, "thread": turn.thread,
					"turn": turn.turn, "root turn": turn.rootTurn, "context window": turn.contextWin,
				} {
					require.NotContains(t, haystack, raw, "%s 的 %s 编号原样送出", turn.name, name)
				}
			}
		})
	}
}

// 官方按固定顺序序列化 turn metadata；只换算编号，字段顺序和其余内容必须一字不差。
func TestCodexWire_DeviceModeKeepsTurnMetadataLayout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	identity := map[string]bool{
		"installation_id": true, "session_id": true, "thread_id": true, "turn_id": true, "window_id": true,
		"context_window_id": true, "parent_thread_id": true, "parent_turn_id": true, "root_turn_id": true,
	}
	layout := func(raw string) []string {
		var fields []string
		gjson.Parse(raw).ForEach(func(key, value gjson.Result) bool {
			if identity[key.String()] {
				fields = append(fields, key.Raw)
			} else {
				fields = append(fields, key.Raw+":"+value.Raw)
			}
			return true
		})
		return fields
	}
	// 「仅设备」档去掉 workspaces（见 convergeCodexDeviceTurnMetadata），其余字段一字不差。
	official := layout(codexWireMacChild.turnMetadata())
	var want []string
	for _, field := range official {
		if !strings.HasPrefix(field, `"workspaces":`) {
			want = append(want, field)
		}
	}
	require.Len(t, want, len(official)-1)
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacChild)
			for place, raw := range codexWireMetadataSources(t, sent) {
				require.Equal(t, want, layout(raw), place)
			}
		})
	}
}

// workspaces 带着每台电脑的仓库路径、远程地址和提交号。「仅设备」档在每条线路的请求头、每一帧和桥接的
// 每个回合里都不发这一项（官方在非 git 目录工作时也不发）；其它档位保持原样。
func TestCodexWire_DeviceModeDropsWorkspacesOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.True(t, gjson.Get(codexWireMacChild.turnMetadata(), "workspaces").Exists(), "样例请求应带 workspaces")
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacChild)
			places := map[string]string{"头": sent.headers.Get("x-codex-turn-metadata")}
			for i, frame := range sent.frames {
				places[fmt.Sprintf("第 %d 帧", i+1)] = gjson.GetBytes(frame, "client_metadata.x-codex-turn-metadata").String()
			}
			for i, header := range sent.bridged {
				places[fmt.Sprintf("第 %d 个回合的头", i+1)] = header.Get("x-codex-turn-metadata")
			}
			for place, raw := range places {
				require.NotEmpty(t, raw, place)
				require.False(t, gjson.Get(raw, "workspaces").Exists(), "%s仍带 workspaces：%s", place, raw)
			}
		})
	}
	for _, path := range []codexWirePath{
		codexWireHTTPPath("http", nil),
		codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}),
	} {
		for _, mode := range []codexFingerprintMode{codexFingerprintOff, codexFingerprintSession, codexFingerprintFull} {
			t.Run(path.name+"/"+string(mode), func(t *testing.T) {
				sent := path.send(t, codexWireAccount(9001, mode, nil), codexWireMacChild)
				for place, raw := range codexWireMetadataSources(t, sent) {
					require.True(t, gjson.Get(raw, "workspaces").Exists(), "%s不该去掉 workspaces：%s", place, raw)
				}
			})
		}
	}
}

// 官方客户端会用 x-codex-exclude / x-codex-exclude-stream-fields 要求上游省略 tools、增量事件的
// sequence_number 等字段（core/src/client.rs build_responses_headers、with_default_stream_exclusions）。
// 转发这两个头之前必须保证：上游真的省略后，回复内容和用量统计都不受影响。
func TestCodexWire_StreamWithoutExcludedFieldsStaysUsable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	events := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_lean","object":"response","created_at":1765800000,"status":"in_progress","model":"gpt-6.1-sol","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"cipher"}}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":1,"content_index":0,"item_id":"msg_1","delta":"Hel"}`,
		`{"type":"response.output_text.delta","output_index":1,"content_index":0,"item_id":"msg_1","delta":"lo"}`,
		`{"type":"response.output_item.done","sequence_number":6,"output_index":1,"item":{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}`,
		`{"type":"response.completed","sequence_number":7,"response":{"id":"resp_lean","object":"response","created_at":1765800000,"status":"completed","model":"gpt-6.1-sol","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}],"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}}`,
	}
	upstreamResponse := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: " + strings.Join(events, "\n\ndata: ") + "\n\ndata: [DONE]\n\n")),
		}
	}
	requireComplete := func(t *testing.T, delivered []string) {
		t.Helper()
		var types, text []string
		for _, event := range delivered {
			eventType := gjson.Get(event, "type").String()
			types = append(types, eventType)
			if eventType == "response.output_text.delta" {
				text = append(text, gjson.Get(event, "delta").String())
			}
		}
		require.Equal(t, []string{"Hel", "lo"}, text)
		require.Equal(t, "response.completed", types[len(types)-1])
		require.NotContains(t, types, "response.failed")
		require.NotContains(t, types, "error")
		require.Equal(t, "cipher", gjson.Get(delivered[2], "item.encrypted_content").String(), "已完成的推理条目必须保留密文")
	}

	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "http", true: "http_passthrough"}[passthrough], func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header = codexWireMacRoot.headers(false)
			c.Set("api_key", &APIKey{ID: 1, UserID: 1})
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: &httpUpstreamRecorder{resp: upstreamResponse()}, toolCorrector: NewCodexToolCorrector()}

			result, err := svc.Forward(context.Background(), c,
				codexWireAccount(9001, codexFingerprintDevice, map[string]any{"openai_passthrough": passthrough}), codexWireMacRoot.body(false))

			require.NoError(t, err)
			require.Equal(t, 11, result.Usage.InputTokens)
			require.Equal(t, 7, result.Usage.OutputTokens)
			var delivered []string
			for _, line := range strings.Split(recorder.Body.String(), "\n") {
				if payload, ok := strings.CutPrefix(line, "data: "); ok && strings.HasPrefix(payload, "{") {
					delivered = append(delivered, payload)
				}
			}
			requireComplete(t, delivered)
		})
	}

	t.Run("ws_http_bridge", func(t *testing.T) {
		c := codexWireGinContext(codexWireMacRoot.headers(true))
		svc := &OpenAIGatewayService{cfg: codexWireWSConfig(), httpUpstream: &httpUpstreamRecorder{resp: upstreamResponse()}, toolCorrector: NewCodexToolCorrector()}
		var delivered []string
		payload := codexWireMacRoot.body(true)
		result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c,
			codexWireAccount(9001, codexFingerprintDevice, nil), "oauth-token", payload, len(payload), "gpt-6.1-sol",
			"", "", "", "", 1, nil, func(message []byte) error {
				delivered = append(delivered, string(message))
				return nil
			})
		require.NoError(t, err)
		require.Equal(t, 11, result.Usage.InputTokens)
		require.Equal(t, 7, result.Usage.OutputTokens)
		requireComplete(t, delivered)
	})
}

// codexWireOfficialHeaders 列出官方 App 用 ChatGPT 账号直连时，这个回合的请求会带哪些请求头，
// 依据是 codex rust-v0.178.0 的源码位置。故意不列 x-oai-attestation：那是 App 宿主签发的设备证明，
// 网关没有也不伪造。
func codexWireOfficialHeaders(turn codexWireTurn, ws bool) []string {
	names := []string{
		"authorization",                 // model-provider/src/bearer_auth_provider.rs:39
		"chatgpt-account-id",            // model-provider/src/bearer_auth_provider.rs
		"originator",                    // login/src/auth/default_client.rs:495
		"user-agent",                    // login/src/auth/default_client.rs:497
		"version",                       // model-provider-info/src/lib.rs:601
		"session-id",                    // codex-api/src/requests/headers.rs:27
		"thread-id",                     // codex-api/src/requests/headers.rs:27
		"x-client-request-id",           // HTTP codex-api/src/endpoint/responses.rs:106；WS core/src/client.rs:1811
		"x-codex-beta-features",         // core/src/client.rs:3196 build_responses_headers
		"x-codex-exclude",               // core/src/client.rs:3196 build_responses_headers
		"x-codex-exclude-stream-fields", // core/src/client.rs:3221 with_default_stream_exclusions
		"x-codex-installation-id",       // core/src/client.rs:3166 add_responses_installation_id
		"x-codex-routing-hint",          // core/src/client.rs:1659 build_routing_hint_header
		"x-codex-turn-metadata",         // core/src/responses_metadata.rs:464 compatibility_headers
		"x-codex-window-id",             // core/src/responses_metadata.rs:464 compatibility_headers
	}
	if ws {
		names = append(names, "openai-beta") // core/src/client.rs:1826
	} else {
		names = append(names,
			"accept",                                 // codex-api/src/endpoint/responses.rs:186
			"accept-encoding",                        // http-client/Cargo.toml 的 reqwest gzip、zstd 特性
			"content-encoding",                       // core/src/client.rs 请求压缩（EnableRequestCompression 默认开启）
			"content-type",                           // http-client/src/request.rs
			"x-openai-internal-codex-responses-lite", // core/src/client.rs:3234 add_responses_lite_header
		)
	}
	if turn.parentThread != "" {
		names = append(names, "x-codex-parent-thread-id") // core/src/responses_metadata.rs:485
	}
	if turn.subagent != "" {
		names = append(names, "x-openai-subagent") // core/src/responses_metadata.rs:490
	}
	return names
}

func codexWireHeaderNames(headers http.Header) []string {
	var names []string
	for name := range headers {
		names = append(names, strings.ToLower(name))
	}
	return names
}

func codexWireRequireHeaders(t *testing.T, turn codexWireTurn, ws bool, sent codexWireSent) {
	t.Helper()
	require.ElementsMatch(t, codexWireOfficialHeaders(turn, ws), codexWireHeaderNames(sent.headers), turn.name)
	for name, values := range sent.headers {
		require.Len(t, values, 1, "%s 重复", name)
	}

	metadata := gjson.Parse(sent.headers.Get("x-codex-turn-metadata"))
	thread := metadata.Get("thread_id").String()
	require.NotEmpty(t, thread)
	require.Equal(t, thread, sent.headers.Get("thread-id"))
	require.Equal(t, thread, sent.headers.Get("x-client-request-id"))
	require.Equal(t, metadata.Get("session_id").String(), sent.headers.Get("session-id"))
	require.Equal(t, gjson.GetBytes(sent.frames[0], "prompt_cache_key").String(), sent.headers.Get("session-id"))
	require.Equal(t, metadata.Get("parent_thread_id").String(), sent.headers.Get("x-codex-parent-thread-id"))
	require.Equal(t, turn.subagent, sent.headers.Get("x-openai-subagent"))
	require.Equal(t, "tools", sent.headers.Get("x-codex-exclude"))
	require.Equal(t, "delta.sequence_number,reasoning.added.encrypted_content", sent.headers.Get("x-codex-exclude-stream-fields"))
	if !ws {
		require.Equal(t, "text/event-stream", sent.headers.Get("accept"))
		require.Equal(t, "zstd,gzip", sent.headers.Get("accept-encoding"))
		require.Equal(t, "zstd", sent.headers.Get("content-encoding"))
	}
}

// 「仅设备」档下，走 HTTP 或 WebSocket 透传发给上游的请求头，名称和编号关系与官方 App 直连时逐项相同。
func TestCodexWire_DeviceModeSendsOfficialHeaderSet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []struct {
		codexWirePath
		ws bool
	}{
		{codexWireHTTPPath("http", nil), false},
		{codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}), false},
		{codexWireWSPath(OpenAIWSIngressModeHTTPBridge), false},
		{codexWireWSPath(OpenAIWSIngressModePassthrough), true},
		// 连接池里的连接只属于握手时的那个线程（TestCodexWire_DeviceModePoolKeepsOneSocketPerThread），握手与官方相同。
		{codexWireWSPath(OpenAIWSIngressModeCtxPool), true},
		{codexWireHTTPToWSPath(), true},
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, turn := range []codexWireTurn{codexWireMacRoot, codexWireMacChild, codexWireWindowsRoot} {
				codexWireRequireHeaders(t, turn, path.ws, path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn))
			}
		})
	}
}

// WebSocket 握手头属于整条连接，桥接成 HTTP 后每个回合各发一次请求：请求头里的回合与窗口信息必须取自
// 当前这一帧，不能一直停在建立连接时的那个回合。
func TestCodexWire_DeviceModeBridgeHeadersFollowCurrentTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	second := codexWireMacRoot
	second.turn, second.rootTurn = "019b2000-0001-7000-8000-0000000000a2", "019b2000-0001-7000-8000-0000000000a2"

	sent := codexWireWSPath(OpenAIWSIngressModeHTTPBridge).send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot, second)

	require.Len(t, sent.bridged, 2)
	require.Len(t, sent.frames, 2)
	for i, frame := range sent.frames {
		metadata := gjson.GetBytes(frame, "client_metadata")
		require.JSONEq(t, metadata.Get("x-codex-turn-metadata").String(), sent.bridged[i].Get("x-codex-turn-metadata"), "第 %d 个回合", i+1)
		require.Equal(t, metadata.Get("x-codex-window-id").String(), sent.bridged[i].Get("x-codex-window-id"), "第 %d 个回合", i+1)
	}
	require.NotEqual(t, sent.bridged[0].Get("x-codex-turn-metadata"), sent.bridged[1].Get("x-codex-turn-metadata"))
}

// 官方只在 client_metadata 里放 tool_namespaces_info，请求头那份不带（responses_metadata.rs
// compatibility_headers）；它可能很长，不能随桥接进入请求头。
func TestCodexWire_DeviceModeBridgeHeaderOmitsToolInventory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c := codexWireGinContext(codexWireMacRoot.headers(true))
	account := codexWireAccount(9001, codexFingerprintDevice, nil)
	body, err := sjson.SetBytes(codexWireMacRoot.body(true), "client_metadata.x-codex-turn-metadata",
		strings.TrimSuffix(codexWireMacRoot.turnMetadata(), "}")+`,"tool_namespaces_info":{"mcp__demo":["a","b"]}}`)
	require.NoError(t, err)
	upstream := &httpUpstreamRecorder{resp: codexWireSSE()}
	svc := &OpenAIGatewayService{cfg: codexWireWSConfig(), httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}

	_, err = svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "oauth-token", body, len(body), "gpt-6.1-sol",
		"", "", "", "", 1, nil, func([]byte) error { return nil })

	require.NoError(t, err)
	inHeader := upstream.lastReq.Header.Get("x-codex-turn-metadata")
	inBody := gjson.GetBytes(upstream.lastBody, "client_metadata.x-codex-turn-metadata").String()
	require.Equal(t, gjson.Get(inBody, "turn_id").String(), gjson.Get(inHeader, "turn_id").String())
	require.Contains(t, inBody, "tool_namespaces_info")
	require.NotContains(t, inHeader, "tool_namespaces_info")
}

// 官方从 0.175 起每个对话请求都带这两个协商头。账号对外只有一个版本，旧版电脑没带时补成同样的值，否则请求头和
// 自报的版本对不上。要求省略 usage 等网关自己要用的字段时不转发，否则用量统计会失效。
func TestCodexWire_DeviceModeForwardsOnlyVerifiedExclusions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct{ name, client, exclude, fields, wantExclude, wantFields string }{
		{name: "旧版官方客户端没带", wantExclude: "tools,usage.attribution", wantFields: "delta.sequence_number,reasoning.added.encrypted_content"},
		{name: "其它客户端没带", client: "my-agent/1.0"},
		{name: "只带了一个", exclude: "tools", wantExclude: "tools"},
		{name: "官方另一种取值", exclude: "tools,usage.attribution", wantExclude: "tools,usage.attribution"},
		{name: "只保留核实过的字段", exclude: "tools,usage", fields: "usage,delta.sequence_number", wantExclude: "tools", wantFields: "delta.sequence_number"},
		{name: "全是未核实的字段", exclude: "usage", fields: "output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			headers := codexWireMacRoot.headers(false)
			headers.Del("x-codex-exclude")
			headers.Del("x-codex-exclude-stream-fields")
			if tt.client != "" {
				headers.Set("User-Agent", tt.client)
				headers.Set("originator", tt.client)
			}
			if tt.exclude != "" {
				headers.Set("x-codex-exclude", tt.exclude)
			}
			if tt.fields != "" {
				headers.Set("x-codex-exclude-stream-fields", tt.fields)
			}
			out := http.Header{}
			applyCodexDirectHeaders(codexWireGinContext(headers), codexWireAccount(9001, codexFingerprintDevice, nil), out)
			require.Equal(t, tt.wantExclude, out.Get("x-codex-exclude"))
			require.Equal(t, tt.wantFields, out.Get("x-codex-exclude-stream-fields"))
			require.Empty(t, out.Get("x-openai-memgen-request"))
			require.Empty(t, out.Get("x-openai-subagent"))
		})
	}

	memory := codexWireMacRoot.headers(false)
	memory.Set("x-openai-memgen-request", "true")
	out := http.Header{}
	applyCodexDirectHeaders(codexWireGinContext(memory), codexWireAccount(9001, codexFingerprintDevice, nil), out)
	require.Equal(t, "true", out.Get("x-openai-memgen-request"), "记忆整理请求的标记随客户端转发")
}

// 官方请求头形态只属于「仅设备」档：其它档位，以及不带 session-id / thread-id 的第三方客户端，请求头不变。
// （「会话」「完全」两档本来就会写收敛后的 session-id / thread-id，这里只核对它们没有多出别的头。）
func TestCodexWire_OtherModesAndClientsKeepExistingHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	added := []string{"x-codex-parent-thread-id", "x-openai-subagent", "x-codex-exclude", "x-codex-exclude-stream-fields"}
	for _, path := range []codexWirePath{
		codexWireHTTPPath("http", nil),
		codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}),
	} {
		for _, mode := range []codexFingerprintMode{codexFingerprintOff, codexFingerprintSession, codexFingerprintFull} {
			t.Run(path.name+"/"+string(mode), func(t *testing.T) {
				sent := path.send(t, codexWireAccount(9001, mode, nil), codexWireMacChild)
				require.NotEmpty(t, sent.headers.Get("session_id"))
				require.NotEmpty(t, sent.headers.Get("conversation_id"))
				require.Empty(t, sent.headers.Get("accept-encoding"))
				for _, name := range added {
					require.Empty(t, sent.headers.Get(name), name)
				}
				if mode == codexFingerprintOff {
					for _, name := range []string{"session-id", "thread-id", "x-client-request-id"} {
						require.Empty(t, sent.headers.Get(name), name)
					}
				}
			})
		}
	}

	thirdParty := codexWireMacRoot.headers(false)
	for _, name := range []string{"session-id", "thread-id"} {
		thirdParty.Del(name)
	}
	out := http.Header{"Session_id": {"kept"}}
	applyCodexDirectHeaders(codexWireGinContext(thirdParty), codexWireAccount(9001, codexFingerprintDevice, nil), out)
	require.Equal(t, http.Header{"Session_id": {"kept"}}, out)
}

// 旧版 compact 端点不是官方 /responses 形态，「仅设备」档也保持既有请求头。
func TestCodexWire_DeviceModeLegacyCompactKeepsExistingHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c := codexWireGinContext(codexWireMacRoot.headers(false))
	c.Request.URL.Path = "/v1/responses/compact"
	out := http.Header{"Session_id": {"kept"}}
	applyCodexDirectHeaders(c, codexWireAccount(9001, codexFingerprintDevice, nil), out)
	require.Equal(t, http.Header{"Session_id": {"kept"}}, out)
}

// 连接池的握手属于子代理线程自己：带它的子代理、父线程和省略字段协商头，不写旧式下划线会话头
// （官方 build_websocket_headers 用 build_responses_headers 加 compatibility_headers）。
func TestCodexWire_DeviceModePooledHandshakeCarriesThreadNegotiation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sent := codexWireWSPath(OpenAIWSIngressModeCtxPool).send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacChild)
	for _, name := range []string{"session_id", "conversation_id"} {
		require.Empty(t, sent.headers.Get(name), name)
	}
	require.Equal(t, codexWireMacChild.subagent, sent.headers.Get("x-openai-subagent"))
	require.NotEmpty(t, sent.headers.Get("x-codex-parent-thread-id"))
	require.Equal(t, "tools", sent.headers.Get("x-codex-exclude"))
	require.Equal(t, "delta.sequence_number,reasoning.added.encrypted_content", sent.headers.Get("x-codex-exclude-stream-fields"))
	require.NotEmpty(t, sent.headers.Get("session-id"))
	require.Equal(t, sent.headers.Get("thread-id"), sent.headers.Get("x-client-request-id"))
}

// 官方客户端每个线程一条上游连接，跨回合复用，也不预建空闲连接（core/src/client.rs ModelClientSession、
// preconnect_websocket）。「仅设备」档下同一账号的几个线程先后经连接池连上游时，每个线程只握手一次，握手里的
// 会话、线程编号与这条连接上的每一帧一致；最少空闲连接数的设置不会让 sub2api 额外建连接。上游连接与电脑到
// sub2api 的连接同生共死：电脑断开后关闭，重新连上来时重新握手，握手里不带上一条连接拿到的回合令牌。
func TestCodexWire_DeviceModePoolKeepsOneSocketPerThread(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := codexWireWSConfig()
	cfg.Gateway.OpenAIWS.MinIdlePerAccount = 4
	account := codexWireAccount(9001, codexFingerprintDevice, nil)
	svc, dialer, _ := codexWireWSService(OpenAIWSIngressModeCtxPool, account, cfg, 0)
	dialer.handshakeTurnState = "handshake-turn-state"
	rootNext := codexWireMacRoot
	rootNext.name, rootNext.turn = "mac-root-2", "019b2000-0001-7000-8000-0000000000a2"
	rootLater := codexWireMacRoot
	rootLater.name, rootLater.turn = "mac-root-3", "019b2000-0001-7000-8000-0000000000a3"
	for _, session := range [][]codexWireTurn{{codexWireMacRoot, rootNext}, {codexWireWindowsRoot}, {codexWireMacChild}, {rootLater}} {
		codexWireRunWSSession(t, svc, codexWireGinContext(session[0].headers(true)), OpenAIWSIngressModeCtxPool, account, session...)
	}
	time.Sleep(300 * time.Millisecond) // 预建连接是异步的，留出它发生的时间

	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	require.Len(t, dialer.conns, 4, "每次连上来一条连接，不多建")
	for i, conn := range dialer.conns {
		frames := conn.frames()
		require.NotEmpty(t, frames, "第 %d 条连接没有承载请求", i+1)
		for _, frame := range frames {
			metadata := gjson.GetBytes(frame, "client_metadata")
			require.Equal(t, dialer.headers[i].Get("thread-id"), metadata.Get("thread_id").String(), "第 %d 条连接", i+1)
			require.Equal(t, dialer.headers[i].Get("session-id"), metadata.Get("session_id").String(), "第 %d 条连接", i+1)
		}
		require.Empty(t, dialer.headers[i].Get("x-codex-turn-state"), "第 %d 次握手", i+1)
		require.True(t, conn.closed(), "电脑断开后第 %d 条上游连接应关闭", i+1)
	}
	require.Len(t, dialer.conns[0].frames(), 2, "同一次连接里的下一回合复用这条连接")
	require.Equal(t, dialer.headers[0].Get("thread-id"), dialer.headers[3].Get("thread-id"))
}

// Spark 影子账号借用母账号的登录凭据，上游看到的是同一个 ChatGPT 账号：设备编号和请求头形态都必须
// 跟随母账号，否则同一个账号会冒出第二台设备。
// codexWireKeyOrderDiffs 逐层比较两份 JSON 里同时存在的键的先后顺序，返回顺序不同的位置。
func codexWireKeyOrderDiffs(client, upstream gjson.Result, path string) []string {
	var diffs []string
	switch {
	case client.IsObject() && upstream.IsObject():
		inUpstream, inClient := map[string]bool{}, map[string]bool{}
		upstream.ForEach(func(key, _ gjson.Result) bool { inUpstream[key.String()] = true; return true })
		client.ForEach(func(key, _ gjson.Result) bool { inClient[key.String()] = true; return true })
		var clientOrder, upstreamOrder []string
		client.ForEach(func(key, value gjson.Result) bool {
			if inUpstream[key.String()] {
				clientOrder = append(clientOrder, key.String())
				diffs = append(diffs, codexWireKeyOrderDiffs(value, upstream.Get(escapeCodexMetadataPathKey(key.String())), path+"."+key.String())...)
			}
			return true
		})
		upstream.ForEach(func(key, _ gjson.Result) bool {
			if inClient[key.String()] {
				upstreamOrder = append(upstreamOrder, key.String())
			}
			return true
		})
		if strings.Join(clientOrder, ",") != strings.Join(upstreamOrder, ",") {
			diffs = append(diffs, fmt.Sprintf("%s: 电脑 %v，上游 %v", cmp.Or(path, "."), clientOrder, upstreamOrder))
		}
	case client.IsArray() && upstream.IsArray():
		clientItems, upstreamItems := client.Array(), upstream.Array()
		for i := 0; i < len(clientItems) && i < len(upstreamItems); i++ {
			diffs = append(diffs, codexWireKeyOrderDiffs(clientItems[i], upstreamItems[i], fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return diffs
}

// 官方客户端用 serde_json 写正文：键按结构体字段顺序（client_metadata 是 HashMap，每个请求顺序都不同），
// < > & 不转义，WebSocket 帧末尾没有换行，additional_tools 编号是带连字符的 UUID。「仅设备」档转发官方客户端时，
// 每条线路都沿用电脑发来的写法，只替换按账号换算的值、补上直连才有的几项。
func TestCodexWire_DeviceModeForwardsClientBytesOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const declared = "at_01a287d9-1b33-7ac2-90f0-0997cdfa7315"
	turn := codexWire0179Senders()[0]
	turn.input = `[{"type":"additional_tools","id":"` + declared + `","role":"developer","tools":[{"type":"function","name":"exec","description":"run <cmd> && wait","strict":false,"parameters":{"type":"object","properties":{}}}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/tmp/a&b</cwd>\n</environment_context>"}]}]`
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
			require.NotEmpty(t, sent.frames)
			client := turn.body(strings.HasPrefix(path.name, "ws_"))
			upstream := sent.frames[0]
			require.NotContains(t, string(upstream), `\u003c`)
			require.NotContains(t, string(upstream), `\u0026`)
			require.False(t, bytes.HasSuffix(upstream, []byte("\n")), "末尾不应有换行")
			require.Equal(t, declared, gjson.GetBytes(upstream, "input.0.id").String())
			require.Empty(t, codexWireKeyOrderDiffs(gjson.ParseBytes(client), gjson.ParseBytes(upstream), ""))
		})
	}
}

// 除了按设计要换的值（client_metadata 里的编号、程序名和 prompt_cache_key），每条线路发给上游的正文与电脑发来的
// 逐字节相同：历史里 reasoning 的 id、工具调用的 call_ 编号、未转义的 < > & 都原样保留。
func TestCodexWire_DeviceModeKeepsClientBodyBytesOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	turn := codexWire0179Senders()[0]
	turn.input = `[{"type":"message","role":"user","content":[{"type":"input_text","text":"<run> a&b"}]},` +
		`{"type":"reasoning","id":"rs_keep_1","summary":[],"content":null,"encrypted_content":"enc_keep"},` +
		`{"type":"function_call","id":"fc_keep_1","name":"exec","arguments":"{\"cmd\":\"ls\"}","call_id":"call_keep_1"},` +
		`{"type":"function_call_output","call_id":"call_keep_1","output":"ok <done>"}]`
	strip := func(t *testing.T, raw []byte) string {
		t.Helper()
		for _, path := range []string{"type", "client_metadata", "prompt_cache_key"} {
			var err error
			raw, err = sjson.DeleteBytes(raw, path)
			require.NoError(t, err)
		}
		return string(raw)
	}
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9011, codexFingerprintDevice, nil), turn)
			require.NotEmpty(t, sent.frames)
			require.Equal(t, strip(t, turn.body(strings.HasPrefix(path.name, "ws_"))), strip(t, sent.frames[0]))
		})
	}
}

func TestCodexWire_ShadowAccountFollowsParentInstallationID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	parentID := int64(9100)
	want := codexWireConvergedInstallation(t, codexWireParentAccount(parentID))
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			for _, computer := range []codexWireTurn{codexWireMacRoot, codexWireWindowsRoot} {
				shadow := codexWireAccount(9101, codexFingerprintOff, nil)
				shadow.ParentAccountID, shadow.QuotaDimension = &parentID, QuotaDimensionSpark
				shadow.Credentials = map[string]any{}
				delete(shadow.Extra, codexFingerprintSeedExtraKey)
				sent := path.send(t, shadow, computer)
				for place, got := range codexWireInstallations(t, sent) {
					require.Equal(t, want, got, "%s：%s", computer.name, place)
				}
				require.Empty(t, sent.headers.Get("session_id"))
				require.NotEmpty(t, sent.headers.Get("session-id"))
			}
		})
	}
}

// codexWireImagePath 是 Codex 生图工具走的线路。它不经过 /responses，而是单独请求 /images/generations 或
// /images/edits；电脑的设备编号只出现在请求头的 turn metadata 里（codex-rs ext/image-generation/src/backend.rs）。
func codexWireImagePath(endpoint, body string) codexWirePath {
	return codexWirePath{name: "images_" + endpoint, send: func(t *testing.T, account *Account, turns ...codexWireTurn) codexWireSent {
		t.Helper()
		headers := http.Header{}
		headers.Set("User-Agent", turns[0].userAgent)
		headers.Set("originator", strings.SplitN(turns[0].userAgent, "/", 2)[0])
		headers.Set("content-type", "application/json")
		headers.Set("x-codex-image-turn-id", turns[0].turn)
		headers.Set("x-codex-turn-metadata", turns[0].turnMetadata())
		return codexWireSendImage(t, account, headers, endpoint, body)
	}}
}

func codexWireSendImage(t *testing.T, account *Account, headers http.Header, endpoint, body string) codexWireSent {
	t.Helper()
	c := codexWireGinContext(headers)
	c.Request.URL.Path = "/v1/images/" + endpoint
	upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
	svc := newOpenAIImagesTestService(upstream)
	svc.accountRepo = codexWireRepo(account)
	parsed, err := svc.ParseOpenAIImagesRequest(c, []byte(body))
	require.NoError(t, err)
	_, err = svc.ForwardImages(context.Background(), c, account, []byte(body), parsed, "")
	require.NoError(t, err)
	require.Equal(t, "/backend-api/codex/images/"+endpoint, upstream.lastReq.URL.Path)
	return codexWireSent{headers: upstream.lastReq.Header, frames: [][]byte{upstream.lastBody}}
}

func codexWireImagePaths() []codexWirePath {
	return []codexWirePath{
		codexWireImagePath("generations", `{"prompt":"draw","background":"auto","model":"gpt-image-2"}`),
		codexWireImagePath("edits", `{"images":[{"image_url":"data:image/png;base64,aGVsbG8="}],"prompt":"draw","model":"gpt-image-2"}`),
	}
}

func codexWireImageInstallation(sent codexWireSent) string {
	return gjson.Get(sent.headers.Get("x-codex-turn-metadata"), "installation_id").String()
}

// 生图与对话用的是同一个账号，上游看到的设备编号也必须是同一个，不能每台电脑各带各的。
func TestCodexWire_ImageRequestsSendAccountInstallationID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []codexFingerprintMode{codexFingerprintDevice, codexFingerprintSession, codexFingerprintFull} {
		for _, path := range codexWireImagePaths() {
			t.Run(string(mode)+"/"+path.name, func(t *testing.T) {
				for _, computer := range []codexWireTurn{codexWireMacRoot, codexWireWindowsRoot} {
					account := codexWireAccount(9001, mode, nil)
					sent := path.send(t, account, computer)
					require.Equal(t, codexWireConvergedInstallation(t, account), codexWireImageInstallation(sent), computer.name)
				}
			})
		}
	}
}

// 「仅设备」档下，生图的请求头与官方客户端直连时逐项相同：只比登录信息多出回合编号和 turn metadata，
// 不带对话请求才有的会话头、beta 特性和路由提示。两处回合编号一致，电脑自己的编号不得原样送出。
func TestCodexWire_DeviceModeImageRequestSendsOfficialHeaderSet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range codexWireImagePaths() {
		t.Run(path.name, func(t *testing.T) {
			for _, turn := range []codexWireTurn{codexWireMacRoot, codexWireMacChild, codexWireWindowsRoot} {
				sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
				require.ElementsMatch(t, []string{
					"authorization", "chatgpt-account-id", // model-provider/src/bearer_auth_provider.rs
					"originator", "user-agent", // login/src/auth/default_client.rs
					"version",                                   // model-provider-info/src/lib.rs
					"accept", "accept-encoding", "content-type", // 没有另外指定 accept，是 reqwest 的默认值
					"x-codex-image-turn-id", "x-codex-turn-metadata", // ext/image-generation/src/backend.rs image_request_headers
				}, codexWireHeaderNames(sent.headers), turn.name)
				require.Equal(t, "*/*", sent.headers.Get("accept"))
				require.Equal(t, "zstd,gzip", sent.headers.Get("accept-encoding"))
				require.Equal(t, gjson.Get(sent.headers.Get("x-codex-turn-metadata"), "turn_id").String(), sent.headers.Get("x-codex-image-turn-id"), turn.name)
				haystack := fmt.Sprintf("%v\n%s", sent.headers, sent.frames[0])
				for name, raw := range map[string]string{
					"installation": turn.installation, "session": turn.session, "thread": turn.thread, "turn": turn.turn,
				} {
					require.NotContains(t, haystack, raw, "%s 的 %s 编号原样送出", turn.name, name)
				}
			}
		})
	}
}

// 影子账号借用母账号的登录凭据：生图的设备编号跟随母账号，会话、回合编号也与母账号的换算结果一致。
func TestCodexWire_ShadowAccountImageRequestFollowsParent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	parentID := int64(9100)
	for _, path := range codexWireImagePaths() {
		t.Run(path.name, func(t *testing.T) {
			for _, computer := range []codexWireTurn{codexWireMacRoot, codexWireWindowsRoot} {
				shadow := codexWireAccount(9101, codexFingerprintOff, nil)
				shadow.ParentAccountID, shadow.QuotaDimension = &parentID, QuotaDimensionSpark
				shadow.Credentials = map[string]any{}
				delete(shadow.Extra, codexFingerprintSeedExtraKey)

				got := path.send(t, shadow, computer)
				want := path.send(t, codexWireParentAccount(parentID), computer)

				require.Equal(t, codexWireConvergedInstallation(t, codexWireParentAccount(parentID)), codexWireImageInstallation(got), computer.name)
				for _, name := range []string{"x-codex-turn-metadata", "x-codex-image-turn-id"} {
					require.Equal(t, want.headers.Get(name), got.headers.Get(name), "%s：%s", computer.name, name)
				}
			}
		})
	}
}

// 未开启收敛的账号，以及不带 x-codex-image-turn-id 的第三方生图客户端，请求头保持不变。
func TestCodexWire_OtherImageRequestsKeepExistingHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := codexWireImagePaths()[0]
	off := path.send(t, codexWireAccount(9001, codexFingerprintOff, nil), codexWireMacRoot)
	thirdParty := codexWireSendImage(t, codexWireAccount(9001, codexFingerprintDevice, nil),
		http.Header{"Content-Type": {"application/json"}}, "generations", `{"prompt":"draw","model":"gpt-image-2"}`)
	for name, sent := range map[string]codexWireSent{"未开启收敛": off, "第三方客户端": thirdParty} {
		require.NotEmpty(t, sent.headers.Get("session_id"), name)
		require.NotEmpty(t, sent.headers.Get("conversation_id"), name)
		require.NotEmpty(t, sent.headers.Get("x-codex-beta-features"), name)
		require.Empty(t, sent.headers.Get("x-codex-image-turn-id"), name)
		require.Equal(t, "application/json", sent.headers.Get("accept"), name)
	}
	require.NotEqual(t, codexWireConvergedInstallation(t, codexWireAccount(9001, codexFingerprintDevice, nil)), codexWireImageInstallation(off))
	require.Empty(t, thirdParty.headers.Get("x-codex-turn-metadata"), "第三方客户端没带 turn metadata 时不补")
}

// 电脑上可能是 App、命令行或手机远程控制，系统也各不相同；在系统设置里填好 App 的 User-Agent 后，
// 发给上游的客户端身份只有这一个，电脑的地址、Cookie 等信息不会跟着出去。
func TestCodexWire_MixedClientsShareOneOutboundIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const appUA = "Codex Desktop/0.178.0-alpha.5 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1212.41730)"
	codexCanonicalUAMu.RLock()
	previous := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	SetCodexCanonicalUserAgentResolver(func() string { return appUA })
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(previous) })

	private := map[string]string{
		"X-Forwarded-For": "203.0.113.7", "X-Real-Ip": "203.0.113.7", "Cf-Connecting-Ip": "203.0.113.7",
		"True-Client-Ip": "203.0.113.7", "Forwarded": "for=203.0.113.7", "Cookie": "session=home-computer",
		"Referer": "https://home.example/", "X-Api-Key": "sk-home-computer",
	}
	for _, path := range []codexWirePath{
		codexWireHTTPPath("http", nil),
		codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}),
		codexWireWSPath(OpenAIWSIngressModePassthrough),
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, ua := range []string{
				"Codex Desktop/0.178.0-alpha.5 (Windows 10.0.22631; x86_64) unknown (Codex Desktop; 26.1212.41730)",
				"Codex Desktop/0.177.4 (Mac OS 15.6.1; arm64) unknown (codex_chatgpt_ios_remote; 1.2026.336)",
				"codex-tui/0.177.4 (Ubuntu 24.4.0; x86_64) vscode/1.107.0 (codex-tui; 0.177.4)",
				"codex_cli_rs/0.170.0 (Debian 13.0.0; x86_64) xterm-256color",
			} {
				turn := codexWireMacRoot
				turn.userAgent, turn.extraHeaders = ua, private
				sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
				require.Equal(t, appUA, sent.headers.Get("User-Agent"), ua)
				require.Equal(t, "Codex Desktop", sent.headers.Get("originator"), ua)
				require.Equal(t, "0.178.0-alpha.5", sent.headers.Get("version"), ua)
				haystack := fmt.Sprintf("%v\n%s", sent.headers, bytes.Join(sent.frames, []byte("\n")))
				for name, value := range private {
					require.Empty(t, sent.headers.Get(name), name)
					require.NotContains(t, haystack, value, name)
				}
			}
		})
	}
}

// codexWire0179Senders 是 0.179 系列的几种官方程序，正文 client_metadata 里各自写着自己的程序名。
func codexWire0179Senders() []codexWireTurn {
	app := codexWireMacRoot
	app.name, app.bodyOriginator = "app-0.179.0-alpha.5.1", "Codex Desktop"
	app.userAgent = "Codex Desktop/0.179.0-alpha.5.1 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1215.22330)"
	exec := codexWireWindowsRoot
	exec.name, exec.bodyOriginator = "exec-0.179.0", "codex_exec"
	exec.userAgent = "codex_exec/0.179.0 (Windows 10.0.22631; x86_64) WindowsTerminal (codex_exec; 0.179.0)"
	tui := codexWireWindowsRoot
	tui.name, tui.bodyOriginator = "tui-0.179.0", "codex-tui"
	tui.userAgent = "codex-tui/0.179.0 (Windows 10.0.22631; x86_64) vscode/1.107.0 (codex-tui; 0.179.0)"
	return []codexWireTurn{app, exec, tui}
}

// codexWireFollowUp 是同一线程的下一个回合：WebSocket 线路上用它检查握手之后的帧。
func codexWireFollowUp(turn codexWireTurn) codexWireTurn {
	turn.turn, turn.rootTurn = "019b2000-0001-7000-8000-0000000000b2", "019b2000-0001-7000-8000-0000000000b2"
	return turn
}

// codexWireNoBodyOriginator 表示这一帧正文的 client_metadata 里没有 originator。
const codexWireNoBodyOriginator = "（正文没有 originator）"

// codexWireBodyOriginators 取出每一帧正文里的 client_metadata.originator。
func codexWireBodyOriginators(t *testing.T, path codexWirePath, sent codexWireSent) []string {
	t.Helper()
	frames := 1
	if strings.HasPrefix(path.name, "ws_") {
		frames = 2
	}
	require.Len(t, sent.frames, frames, "上游收到的帧数")
	got := make([]string, 0, len(sent.frames))
	for _, frame := range sent.frames {
		if value := gjson.GetBytes(frame, "client_metadata.originator"); value.Exists() {
			got = append(got, value.String())
		} else {
			got = append(got, codexWireNoBodyOriginator)
		}
	}
	return got
}

// 0.179.0-alpha.3 起官方客户端在 originator 请求头和正文 client_metadata.originator 里写同一个程序名
// （codex-rs core/src/responses_metadata.rs client_metadata；alpha.2 及 0.178.x 的正文没有这一项）。
// sub2api 对外只声明一个版本和一个程序名，正文跟着对外版本走：版本带这一项时写与请求头相同的程序名，
// 还没有这一项时去掉。电脑上实际运行的是哪个程序、哪个版本都不影响上游看到的结果。
func TestCodexWire_BodyOriginatorFollowsDeclaredVersion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(nil) })
	// codexWireMacRoot 是 0.178.0-alpha.5 的 App，正文里没有 originator。
	senders := append([]codexWireTurn{codexWireMacRoot}, codexWire0179Senders()...)

	// 分界两侧各取一个版本；其余版本的先后由 TestCodexVersionSendsBodyOriginator 覆盖。
	for _, declared := range []struct{ version, userAgent, want string }{
		{"0.179.0-alpha.2", "Codex Desktop/0.179.0-alpha.2 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1212.41730)", codexWireNoBodyOriginator},
		{"0.179.0-alpha.3", "Codex Desktop/0.179.0-alpha.3 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1215.22330)", "Codex Desktop"},
	} {
		SetCodexCanonicalUserAgentResolver(func() string { return declared.userAgent })
		for _, path := range codexWirePaths() {
			t.Run(declared.version+"/"+path.name, func(t *testing.T) {
				for _, sender := range senders {
					sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), sender, codexWireFollowUp(sender))
					require.Equal(t, "Codex Desktop", sent.headers.Get("originator"), sender.name)
					require.Equal(t, declared.version, sent.headers.Get("version"), sender.name)
					for i, got := range codexWireBodyOriginators(t, path, sent) {
						require.Equal(t, declared.want, got, "%s 第 %d 帧", sender.name, i+1)
					}
				}
			})
		}
	}
}

// 账号单独配置了 User-Agent 时，请求头的程序名取自账号配置，正文必须写同一个。
func TestCodexWire_BodyOriginatorFollowsAccountUserAgent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetCodexCanonicalUserAgentResolver(func() string {
		return "Codex Desktop/0.179.0-alpha.5.1 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1215.22330)"
	})
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(nil) })
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			// 一个正文没有这一项（要补上），一个写着别的程序名（要改掉）。
			for _, sender := range []codexWireTurn{codexWireMacRoot, codexWire0179Senders()[1]} {
				account := codexWireAccount(9001, codexFingerprintDevice, nil)
				account.Credentials["user_agent"] = "codex_vscode/0.170.0 (Ubuntu 24.4.0; x86_64) vscode/1.107.0"
				sent := path.send(t, account, sender, codexWireFollowUp(sender))
				require.Equal(t, "codex_vscode", sent.headers.Get("originator"), sender.name)
				for i, got := range codexWireBodyOriginators(t, path, sent) {
					require.Equal(t, "codex_vscode", got, "%s 第 %d 帧", sender.name, i+1)
				}
			}
		})
	}
}

// 关闭强制统一后，请求头保留每台电脑自己的程序名；正文也保持客户端原样，两处仍然一致。
func TestCodexWire_BodyOriginatorUntouchedWhenIdentityEnforcementOff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetCodexCanonicalUserAgentResolver(func() string {
		return "Codex Desktop/0.179.0-alpha.5.1 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1215.22330)"
	})
	SetCodexIdentityEnforcementEnabled(false)
	t.Cleanup(func() {
		SetCodexCanonicalUserAgentResolver(nil)
		SetCodexIdentityEnforcementEnabled(true)
	})
	exec := codexWire0179Senders()[1]

	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), exec, codexWireFollowUp(exec))
			require.Equal(t, "codex_exec", sent.headers.Get("originator"))
			for i, got := range codexWireBodyOriginators(t, path, sent) {
				require.Equal(t, "codex_exec", got, "第 %d 帧", i+1)
			}

			sent = path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot, codexWireFollowUp(codexWireMacRoot))
			for i, got := range codexWireBodyOriginators(t, path, sent) {
				require.Equal(t, codexWireNoBodyOriginator, got, "0.178 的正文没有这一项，不得补上：第 %d 帧", i+1)
			}
		})
	}
}

// 「关闭」档不收敛设备编号，但请求头的程序名照样统一（强制统一与指纹档位无关），正文也要跟着请求头走。
func TestCodexWire_BodyOriginatorAlignedWhenFingerprintOff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetCodexCanonicalUserAgentResolver(func() string {
		return "Codex Desktop/0.179.0-alpha.3 (Mac OS 26.0.1; arm64) unknown (Codex Desktop; 26.1215.22330)"
	})
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(nil) })
	exec := codexWire0179Senders()[1]

	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintOff, nil), exec, codexWireFollowUp(exec))
			require.Equal(t, "Codex Desktop", sent.headers.Get("originator"))
			for i, got := range codexWireBodyOriginators(t, path, sent) {
				require.Equal(t, "Codex Desktop", got, "第 %d 帧", i+1)
			}
		})
	}
}

// codexWireAcceptLanguage 返回请求头里所有 Accept-Language 的值，头名不分大小写。
func codexWireAcceptLanguage(headers http.Header) []string {
	var values []string
	for name, value := range headers {
		if strings.EqualFold(name, "accept-language") {
			values = append(values, value...)
		}
	}
	return values
}

// 官方客户端的任何请求都不带 Accept-Language（codex-rs 源码里没有这个头，0.179 的命令行和 App 内置版本抓包也没有）。
// 电脑上的程序或中间的工具带了这个头，Codex 账号转出去时也要去掉：每条线路、每个回合、生图请求都一样，与指纹档位无关。
func TestCodexWire_NeverSendsAcceptLanguage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	turn := codexWireMacRoot
	turn.extraHeaders = map[string]string{"Accept-Language": "zh-CN,zh;q=0.9"}

	for _, mode := range []codexFingerprintMode{codexFingerprintDevice, codexFingerprintOff} {
		for _, path := range codexWirePaths() {
			t.Run(string(mode)+"/"+path.name, func(t *testing.T) {
				sent := path.send(t, codexWireAccount(9001, mode, nil), turn, codexWireFollowUp(turn))
				for i, headers := range append([]http.Header{sent.headers}, sent.bridged...) {
					require.Empty(t, codexWireAcceptLanguage(headers), "第 %d 组请求头", i+1)
				}
			})
		}
		t.Run(string(mode)+"/images_generations", func(t *testing.T) {
			headers := http.Header{}
			headers.Set("content-type", "application/json")
			headers.Set("Accept-Language", "zh-CN,zh;q=0.9")
			sent := codexWireSendImage(t, codexWireAccount(9001, mode, nil), headers, "generations",
				`{"prompt":"draw","background":"auto","model":"gpt-image-2"}`)
			require.Empty(t, codexWireAcceptLanguage(sent.headers))
		})
	}
}

// 几台电脑同时用同一个账号时，程序、系统、本机打开的实验开关都可能不同。官方把实验开关写进
// x-codex-beta-features（codex-rs core/src/session/mod.rs build_model_client_beta_features_header），照转会让
// 电脑之间对不上。除了随对话变化的编号，上游收到的请求头名称和取值都必须逐项相同。
func TestCodexWire_ComputersWithDifferentSettingsSendSameHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	computer := func(turn codexWireTurn, userAgent, betaFeatures string) codexWireTurn {
		turn.name, turn.userAgent = userAgent, userAgent
		turn.extraHeaders = map[string]string{"x-codex-beta-features": betaFeatures}
		return turn
	}
	computers := []codexWireTurn{
		computer(codexWireMacRoot, codexWireMacRoot.userAgent, "remote_compaction_v2"),
		computer(codexWireMacRoot, codexWireMacRoot.userAgent, "prevent_idle_sleep,remote_compaction_v2"),
		computer(codexWireWindowsRoot, codexWireWindowsRoot.userAgent, "login_shell_package_path,network_proxy,respect_system_proxy,remote_compaction_v2"),
		computer(codexWireWindowsRoot, "codex-tui/0.177.4 (Ubuntu 24.4.0; x86_64) xterm-256color (codex-tui; 0.177.4)", "prevent_idle_sleep"),
		computer(codexWireMacRoot, "codex_exec/0.178.0 (Debian 13.0.0; x86_64) unknown (codex_exec; 0.178.0)", ""),
	}
	perConversation := []string{"session-id", "thread-id", "x-client-request-id", "x-codex-window-id", "x-codex-turn-metadata", "session_id", "conversation_id"}
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			var want http.Header
			for _, turn := range computers {
				got := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn).headers
				for _, name := range perConversation {
					got.Del(name)
				}
				require.Equal(t, "remote_compaction_v2", got.Get("x-codex-beta-features"), turn.name)
				if want == nil {
					want = got
				}
				require.Equal(t, want, got, turn.name)
			}
		})
	}
}

// 官方客户端一轮只保留第一次收到的 x-codex-turn-state，并在这一轮的后续请求里一直回带；登录账号变化时清掉它，
// 让新账号发放自己的（codex-rs core/src/client.rs ModelClientSession.turn_state）。sub2api 中途换号时电脑并不知情，
// 仍回带旧账号的那个，因此每个账号看到的必须由 sub2api 保证：只有它自己在这一轮发放的第一个。
func TestCodexWire_TurnStateStaysWithIssuingAccountAcrossFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, extra := range map[string]map[string]any{"http": nil, "http_passthrough": {"openai_passthrough": true}} {
		t.Run(name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
			first, second := codexWireAccount(9001, codexFingerprintDevice, extra), codexWireAccount(9002, codexFingerprintDevice, extra)
			held := ""
			send := func(account *Account, issued string) string {
				response := codexWireSSE()
				response.Header.Set("x-codex-turn-state", issued)
				upstream.responses = append(upstream.responses, response)
				turn := codexWireMacRoot
				if held != "" {
					turn.extraHeaders = map[string]string{"x-codex-turn-state": held}
				}
				c := codexWireGinContext(turn.headers(false))
				_, err := svc.Forward(context.Background(), c, account, turn.body(false))
				require.NoError(t, err)
				if held == "" {
					held = c.Writer.Header().Get("x-codex-turn-state")
				}
				return upstream.lastReq.Header.Get("x-codex-turn-state")
			}

			require.Empty(t, send(first, "first-1"), "一轮的第一个请求还没有令牌")
			require.Equal(t, "first-1", send(first, "first-2"))
			require.Empty(t, send(second, "second-1"), "换号后的第一个请求：新账号还没发放过")
			require.Equal(t, "second-1", send(second, "second-2"), "之后回带新账号发放的第一个")
			require.Equal(t, "second-1", send(second, "second-3"))
			require.Equal(t, "first-1", send(first, "first-3"), "换回原账号")
		})
	}
}

// codexWireGuardianTurn 是自动审核子会话的一个回合：沿用被审会话的编号，提示词里用单独一段文字写明审的是哪个会话
// （codex-rs guardian-context/src/composition.rs）。
func codexWireGuardianTurn(reviewed codexWireTurn) codexWireTurn {
	turn := codexWireMacChild
	turn.name, turn.session, turn.parentThread, turn.subagent = "guardian", reviewed.session, reviewed.thread, "guardian"
	turn.promptCacheKey = "guardian:" + reviewed.session
	turn.input = `[{"type":"message","role":"user","content":[{"type":"input_text","text":">>> TRANSCRIPT END\n"},{"type":"input_text","text":"Reviewed Codex session id: ` +
		reviewed.session + `\n"}]}]`
	return turn
}

// 自动审核的提示词里写着被审会话的编号：它必须与同一请求里的会话编号一致，不能把电脑上的原始编号送出去。
func TestCodexWire_GuardianPromptNamesScopedSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	turn := codexWireGuardianTurn(codexWireMacRoot)
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
			session := gjson.GetBytes(sent.frames[0], "client_metadata.session_id").String()
			require.NotEmpty(t, session)
			require.Equal(t, "guardian:"+session, gjson.GetBytes(sent.frames[0], "prompt_cache_key").String())
			require.Contains(t, string(sent.frames[0]), `"Reviewed Codex session id: `+session+`\n"`)
			require.NotContains(t, string(sent.frames[0]), turn.session)
		})
	}
}

// searchBody 是官方独立网页搜索的正文：id 是会话编号，input 是最近几条消息，各自带着所属回合的编号
// （codex-rs ext/web-search/src/tool.rs、history.rs）。
func (p codexWireTurn) searchBody(previousTurn string) string {
	message := func(text, turnID string) string {
		return `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text +
			`"}],"internal_chat_message_metadata_passthrough":{"turn_id":"` + turnID + `","create_time":1765800000.25}}`
	}
	return codexWireJSON(
		codexWireField{"id", codexWireString(p.session)},
		codexWireField{"model", `"gpt-6.1-sol"`},
		codexWireField{"input", `[` + message("上一轮", previousTurn) + `,` + message("这一轮", p.turn) + `]`},
		codexWireField{"commands", `{"search_query":[{"q":"lab"}]}`},
		codexWireField{"settings", p.searchSettings},
		codexWireField{"max_output_tokens", "10000"},
	)
}

func codexWireSendSearch(t *testing.T, account *Account, turn codexWireTurn, previousTurn string) codexWireSent {
	t.Helper()
	headers := http.Header{}
	headers.Set("User-Agent", turn.userAgent)
	headers.Set("originator", strings.SplitN(turn.userAgent, "/", 2)[0])
	headers.Set("content-type", "application/json")
	headers.Set("x-codex-turn-metadata", turn.toolTurnMetadata())
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"output":"ok"}`)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, accountRepo: codexWireRepo(account)}
	_, err := svc.ForwardAlphaSearch(context.Background(), codexWireGinContext(headers), account, []byte(turn.searchBody(previousTurn)))
	require.NoError(t, err)
	require.Equal(t, "/backend-api/codex/alpha/search", upstream.lastReq.URL.Path)
	return codexWireSent{headers: upstream.lastReq.Header, frames: [][]byte{upstream.lastBody}}
}

// toolTurnMetadata 是官方工具请求（网页搜索、生图）带的 turn metadata：没有设备编号，另外写明客户端版本
// （codex-rs core/src/turn_metadata.rs current_meta_value_for_tool_request）。
func (p codexWireTurn) toolTurnMetadata() string {
	return codexWireJSON(
		codexWireField{"session_id", codexWireString(p.session)},
		codexWireField{"thread_id", codexWireString(p.thread)},
		codexWireField{"turn_id", codexWireString(p.turn)},
		codexWireField{"thread_source", `"user"`},
		codexWireField{"sandbox", `"seatbelt"`},
		codexWireField{"codex_version", codexWireString(codexClientVersionFromUA(p.userAgent))},
	)
}

// 「仅设备」档下，网页搜索的请求头与官方客户端直连时逐项相同（codex-api/src/endpoint/search.rs、
// ext/web-search/src/tool.rs）；其它档位保持原来的 accept，也不带压缩协商头。
func TestCodexWire_DeviceModeSearchRequestSendsOfficialHeaderSet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, turn := range []codexWireTurn{codexWireMacRoot, codexWireWindowsRoot} {
		sent := codexWireSendSearch(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn, turn.turn)
		require.ElementsMatch(t, []string{
			"authorization", "chatgpt-account-id", "originator", "user-agent", "version",
			"accept", "accept-encoding", "content-type", "x-codex-turn-metadata",
		}, codexWireHeaderNames(sent.headers), turn.name)
		require.Equal(t, "*/*", sent.headers.Get("accept"))
		require.Equal(t, "zstd,gzip", sent.headers.Get("accept-encoding"))
	}
	for _, mode := range []codexFingerprintMode{codexFingerprintOff, codexFingerprintSession, codexFingerprintFull} {
		sent := codexWireSendSearch(t, codexWireAccount(9001, mode, nil), codexWireMacRoot, codexWireMacRoot.turn)
		require.Equal(t, "application/json", sent.headers.Get("accept"), mode)
		require.Empty(t, sent.headers.Get("accept-encoding"), mode)
	}
}

// 搜索正文里的会话、回合编号必须与请求头、与同一会话的对话请求一致；除此之外正文一字不差。
func TestCodexWire_SearchBodyKeepsIdentityRelations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previous := codexWireMacRoot
	previous.turn, previous.rootTurn = "019b2000-0001-7000-8000-0000000000a0", "019b2000-0001-7000-8000-0000000000a0"
	for _, mode := range []codexFingerprintMode{codexFingerprintOff, codexFingerprintDevice} {
		t.Run(string(mode), func(t *testing.T) {
			seen := map[string]bool{}
			for _, accountID := range []int64{9001, 9002} {
				account := codexWireAccount(accountID, mode, nil)
				sent := codexWireSendSearch(t, account, codexWireMacRoot, previous.turn)
				chat := codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}).send(t, account, previous)

				body, metadata := string(sent.frames[0]), gjson.Parse(sent.headers.Get("x-codex-turn-metadata"))
				turnPath := func(i int) string {
					return fmt.Sprintf("input.%d.internal_chat_message_metadata_passthrough.turn_id", i)
				}
				session, turn := gjson.Get(body, "id").String(), gjson.Get(body, turnPath(1)).String()
				require.Equal(t, metadata.Get("session_id").String(), session)
				require.Equal(t, metadata.Get("turn_id").String(), turn)
				require.Equal(t, gjson.GetBytes(chat.frames[0], "client_metadata.session_id").String(), session, "与对话请求是同一个会话")
				require.Equal(t, gjson.GetBytes(chat.frames[0], "client_metadata.turn_id").String(), gjson.Get(body, turnPath(0)).String(), "上一轮的编号")
				require.False(t, seen[session], "两个账号不能出现同一个会话编号")
				seen[session] = true

				restored := strings.NewReplacer(session, codexWireMacRoot.session, turn, codexWireMacRoot.turn,
					gjson.Get(body, turnPath(0)).String(), previous.turn).Replace(body)
				require.Equal(t, codexWireMacRoot.searchBody(previous.turn), restored, "编号以外的内容不变")
			}
		})
	}
}

// 官方客户端在请求头、User-Agent 和工具请求的 turn metadata 里写的是同一个版本；电脑各自的版本不得混进来。
func TestCodexWire_ToolRequestsReportUnifiedVersion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const appUA = "Codex Desktop/0.178.0-alpha.5 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.1212.21740)"
	SetCodexCanonicalUserAgentResolver(func() string { return appUA })
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(nil) })

	for _, computer := range []codexWireTurn{codexWireMacRoot, codexWireWindowsRoot} {
		for _, mode := range []codexFingerprintMode{codexFingerprintOff, codexFingerprintDevice} {
			headers := http.Header{}
			headers.Set("content-type", "application/json")
			headers.Set("x-codex-image-turn-id", computer.turn)
			headers.Set("x-codex-turn-metadata", computer.toolTurnMetadata())
			for name, sent := range map[string]codexWireSent{
				"search": codexWireSendSearch(t, codexWireAccount(9001, mode, nil), computer, computer.turn),
				"image": codexWireSendImage(t, codexWireAccount(9001, mode, nil), headers, "generations",
					`{"prompt":"draw","background":"auto","model":"gpt-image-2"}`),
			} {
				require.Equal(t, appUA, sent.headers.Get("User-Agent"))
				require.Equal(t, "0.178.0-alpha.5", sent.headers.Get("version"))
				require.Equal(t, "0.178.0-alpha.5", gjson.Get(sent.headers.Get("x-codex-turn-metadata"), "codex_version").String(),
					"%s/%s/%s", computer.name, mode, name)
			}
		}
	}

	// 对话请求的 turn metadata 本来就没有这个字段，不得补上。
	chat := codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}).
		send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot)
	for place, raw := range codexWireMetadataSources(t, chat) {
		require.False(t, gjson.Get(raw, "codex_version").Exists(), place)
	}
}

// codexWireUpstream 是并发安全的上游替身。
type codexWireUpstream func(*http.Request) *http.Response

func (u codexWireUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u(req), nil
}

func (u codexWireUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u(req), nil
}

type codexWireSender func(*http.Request, string, *Account) (*http.Response, error)

// codexWireExchange 经由 send 发出一条请求并返回上游看到的请求头；status 和 setCookies 是上游这次的应答。
func codexWireExchange(t *testing.T, svc *OpenAIGatewayService, send codexWireSender, account *Account, target string, status int, setCookies ...string) http.Header {
	t.Helper()
	var seen http.Header
	svc.httpUpstream = codexWireUpstream(func(req *http.Request) *http.Response {
		seen = req.Header.Clone()
		return &http.Response{StatusCode: status, Header: http.Header{"Set-Cookie": setCookies}, Body: http.NoBody}
	})
	request, err := http.NewRequest(http.MethodPost, target, strings.NewReader("{}"))
	require.NoError(t, err)
	response, err := send(request, "", account)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	return seen
}

// 官方客户端把 ChatGPT 边缘节点下发的 cookie 记在进程里，之后每个请求都带上；只认基础设施类的名字，登录类的绝不保存
// （codex-rs http-client/src/chatgpt_cloudflare_cookies.rs）。在 sub2api 这里，一个 ChatGPT 账号就是一台设备：
// 所有电脑、所有接口共用这个账号的 cookie，别的账号看不到。
func TestCodexWire_DeviceModeReplaysEdgeCookiesPerAccount(t *testing.T) {
	first, second := codexWireAccount(9001, codexFingerprintDevice, nil), codexWireAccount(9002, codexFingerprintDevice, nil)
	svc := &OpenAIGatewayService{}
	cookie := func(account *Account, target string, status int, setCookies ...string) string {
		return codexWireExchange(t, svc, svc.doOpenAIUpstream, account, target, status, setCookies...).Get("Cookie")
	}

	require.Empty(t, cookie(first, chatgptCodexURL, http.StatusOK,
		"__cf_bm=a1; Path=/; Domain=.chatgpt.com; HttpOnly; Secure; SameSite=None",
		"_cfuvid=a2; Path=/; Domain=.chatgpt.com; HttpOnly; Secure; SameSite=None",
		"__Secure-next-auth.session-token=login; Path=/; Secure", "oai-did=device; Path=/"))
	require.Equal(t, "__cf_bm=a1; _cfuvid=a2", cookie(first, chatgptCodexAlphaSearchURL, http.StatusOK))

	require.Empty(t, cookie(second, chatgptCodexURL, http.StatusForbidden, "__cf_bm=b1; Path=/; Domain=.chatgpt.com; Secure"))
	require.Equal(t, "__cf_bm=b1", cookie(second, chatgptCodexURL, http.StatusOK), "请求被拒时下发的 cookie 也要记住")

	require.Equal(t, "__cf_bm=a1; _cfuvid=a2", cookie(first, chatgptCodexURL, http.StatusOK,
		"__cf_bm=a3; Path=/; Domain=.chatgpt.com; Secure", "_cfuvid=; Path=/; Domain=.chatgpt.com; Max-Age=0"))
	require.Equal(t, "__cf_bm=a3", cookie(first, chatgptCodexURL, http.StatusOK), "换成新值，过期的不再带")

	twin := codexWireAccount(9003, codexFingerprintDevice, nil)
	twin.Credentials["chatgpt_account_id"] = first.Credentials["chatgpt_account_id"]
	require.Equal(t, "__cf_bm=a3", cookie(twin, chatgptCodexURL, http.StatusOK), "同一个 ChatGPT 账号的另一条记录")
}

func TestCodexWire_EdgeCookieNamesMatchOfficialAllowlist(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := codexWireAccount(9001, codexFingerprintDevice, nil)
	allowed := []string{"__cf_bm", "__cflb", "__cfruid", "__cfseq", "__cfwaitingroom", "__oailb", "_cfuvid", "cf_clearance", "cf_ob_info", "cf_use_ob", "cf_chl_rc_i"}
	var issued []string
	for _, name := range append([]string{"cf_chl", "__cf_bm2", "session", "_account", "__Host-next-auth.csrf-token"}, allowed...) {
		issued = append(issued, name+"=v; Path=/; Secure")
	}
	codexWireExchange(t, svc, svc.doOpenAIUpstream, account, chatgptCodexURL, http.StatusOK, issued...)

	var names []string
	for _, pair := range strings.Split(codexWireExchange(t, svc, svc.doOpenAIUpstream, account, chatgptCodexURL, http.StatusOK).Get("Cookie"), "; ") {
		names = append(names, strings.TrimSuffix(pair, "=v"))
	}
	require.ElementsMatch(t, allowed, names)
}

// 影子账号借用母账号的登录凭据，测试连接与真实转发用的也是同一个账号：它们都共用母账号的那一份 cookie。
func TestCodexWire_EdgeCookiesFollowCredentialAccount(t *testing.T) {
	parentID := int64(9100)
	parent := codexWireParentAccount(parentID)
	shadow := codexWireAccount(9101, codexFingerprintOff, nil)
	shadow.ParentAccountID, shadow.QuotaDimension, shadow.Credentials = &parentID, QuotaDimensionSpark, map[string]any{}
	delete(shadow.Extra, codexFingerprintSeedExtraKey)

	svc := &OpenAIGatewayService{accountRepo: codexWireRepo(shadow)}
	accountTest := func(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
		tester := &AccountTestService{accountRepo: svc.accountRepo, httpUpstream: svc.httpUpstream, openaiGatewayService: svc}
		return tester.doOpenAIAccountTestUpstream(request, proxyURL, account, false)
	}

	require.Empty(t, codexWireExchange(t, svc, svc.doOpenAIUpstream, parent, chatgptCodexURL, http.StatusOK, "__cf_bm=p1; Path=/; Secure").Get("Cookie"))
	for name, send := range map[string]codexWireSender{"转发": svc.doOpenAIUpstream, "测试连接": accountTest} {
		for _, account := range []*Account{parent, shadow} {
			seen := codexWireExchange(t, svc, send, account, chatgptCodexURL, http.StatusOK)
			require.Equal(t, "__cf_bm=p1", seen.Get("Cookie"), name)
			require.Equal(t, "zstd,gzip", seen.Get("Accept-Encoding"), name)
		}
	}
	codexWireExchange(t, svc, accountTest, parent, chatgptCodexURL, http.StatusOK, "__cf_bm=p2; Path=/; Secure")
	require.Equal(t, "__cf_bm=p2", codexWireExchange(t, svc, svc.doOpenAIUpstream, parent, chatgptCodexURL, http.StatusOK).Get("Cookie"))
}

// 其它档位、API Key 账号，以及不是 ChatGPT 的地址都保持原样：不带 cookie，也不主动协商压缩。
func TestCodexWire_EdgeCookiesOnlyApplyToDeviceModeChatGPTRequests(t *testing.T) {
	apiKey := codexWireAccount(9001, codexFingerprintDevice, nil)
	apiKey.Type = AccountTypeAPIKey
	device := codexWireAccount(9001, codexFingerprintDevice, nil)
	for _, tt := range []struct {
		name, target string
		account      *Account
	}{
		{"不收敛", chatgptCodexURL, codexWireAccount(9001, codexFingerprintOff, nil)},
		{"会话", chatgptCodexURL, codexWireAccount(9001, codexFingerprintSession, nil)},
		{"完全", chatgptCodexURL, codexWireAccount(9001, codexFingerprintFull, nil)},
		{"API Key", chatgptCodexURL, apiKey},
		{"明文 HTTP", strings.Replace(chatgptCodexURL, "https:", "http:", 1), device},
		{"名字相近的主机", "https://evilchatgpt.com/backend-api/codex/responses", device},
		{"别的主机", openaiPlatformAPIURL, device},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{}
			for range 2 {
				seen := codexWireExchange(t, svc, svc.doOpenAIUpstream, tt.account, tt.target, http.StatusOK, "__cf_bm=x; Path=/")
				require.Empty(t, seen.Get("Cookie"))
				require.Empty(t, seen.Get("Accept-Encoding"))
			}
		})
	}
}

// 边缘节点的 cookie 只留在 sub2api 里，不能随响应头发给电脑。
func TestCodexWire_EdgeCookiesNeverReachClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, extra := range map[string]map[string]any{"http": nil, "http_passthrough": {"openai_passthrough": true}} {
		t.Run(name, func(t *testing.T) {
			response := codexWireSSE()
			response.Header.Set("Set-Cookie", "__cf_bm=secret; Path=/; Secure")
			svc := &OpenAIGatewayService{
				cfg: &config.Config{}, httpUpstream: &httpUpstreamRecorder{resp: response}, toolCorrector: NewCodexToolCorrector(),
				responseHeaderFilter: responseheaders.CompileHeaderFilter(config.ResponseHeaderConfig{}),
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header = codexWireMacRoot.headers(false)
			c.Set("api_key", &APIKey{ID: 1, UserID: 1})

			_, err := svc.Forward(context.Background(), c, codexWireAccount(9001, codexFingerprintDevice, extra), codexWireMacRoot.body(false))

			require.NoError(t, err)
			require.NotContains(t, fmt.Sprint(recorder.Header()), "__cf_bm")
			require.Equal(t, "__cf_bm=secret", codexWireExchange(t, svc, svc.doOpenAIUpstream,
				codexWireAccount(9001, codexFingerprintDevice, extra), chatgptCodexURL, http.StatusOK).Get("Cookie"))
		})
	}
}

// 几台电脑同时发请求时，同一个账号的 cookie 会被并发读写；用 -race 检查，并确认账号之间不串。
func TestCodexWire_EdgeCookiesStaySeparateUnderConcurrency(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	svc := &OpenAIGatewayService{httpUpstream: codexWireUpstream(func(req *http.Request) *http.Response {
		owner := req.Header.Get("X-Test-Account")
		if cookie := req.Header.Get("Cookie"); cookie != "" {
			mu.Lock()
			seen[owner+" "+cookie] = true
			mu.Unlock()
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Set-Cookie": {"__cf_bm=" + owner + "; Path=/; Secure"}}, Body: http.NoBody}
	})}
	var group sync.WaitGroup
	for i := range 64 {
		group.Go(func() {
			account := codexWireAccount(9001+int64(i%2), codexFingerprintDevice, nil)
			request, err := http.NewRequest(http.MethodPost, chatgptCodexURL, nil)
			if err != nil {
				return
			}
			request.Header.Set("X-Test-Account", fmt.Sprint(account.ID))
			for range 20 {
				_, _ = svc.doOpenAIUpstream(request.Clone(context.Background()), "", account)
			}
		})
	}
	group.Wait()
	require.Equal(t, map[string]bool{"9001 __cf_bm=9001": true, "9002 __cf_bm=9002": true}, seen)
}

// 官方用 ChatGPT 登录连 Codex 后端时，每个对话请求的 client_metadata 都带 guardian_credits_requested="true"，
// 自动审核子会话（x-openai-subagent: guardian）除外（core/src/client.rs set_guardian_metadata）。电脑经 sub2api
// 用的是 API Key，客户端自己不会带；「仅设备」档替官方客户端补上，其它档位保持客户端原样。
func TestCodexWire_DeviceModeRequestsGuardianCreditsOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	guardian := codexWireMacChild
	guardian.name, guardian.subagent = "mac-guardian", "guardian"
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot)
			for i, frame := range sent.frames {
				require.Equal(t, "true", gjson.GetBytes(frame, "client_metadata.guardian_credits_requested").String(), "第 %d 帧", i+1)
			}
			sent = path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), guardian)
			for i, frame := range sent.frames {
				require.False(t, gjson.GetBytes(frame, "client_metadata.guardian_credits_requested").Exists(), "自动审核子会话第 %d 帧", i+1)
			}
		})
	}
	for _, mode := range []codexFingerprintMode{codexFingerprintOff, codexFingerprintSession, codexFingerprintFull} {
		sent := codexWireHTTPPath("http", nil).send(t, codexWireAccount(9001, mode, nil), codexWireMacRoot)
		require.False(t, gjson.GetBytes(sent.frames[0], "client_metadata.guardian_credits_requested").Exists(), mode)
	}
}

// 官方连 OpenAI 时保留每条消息的 internal_chat_message_metadata_passthrough，只在 !is_openai 时整段清掉；
// 逐段归属 content_item_metadata 只有 Responses Lite 接受，非 Lite 请求去掉（client.rs build_responses_request）。
// 「仅设备」档里消息所属的回合编号按账号换算，和同一请求 turn metadata 里的回合编号用同一套换算。
func TestCodexWire_DeviceModeKeepsMessageMetadataOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	base := codexWireMacRoot
	base.input = `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}],` +
		`"internal_chat_message_metadata_passthrough":{"turn_id":"` + codexWireMacRoot.turn + `","create_time":1797575465.277076,` +
		`"content_item_kinds":["user.text"],"content_item_metadata":[{"provenance":{"type":"user"}}]}}]`
	for _, lite := range []bool{true, false} {
		for _, path := range codexWirePaths() {
			t.Run(fmt.Sprintf("%s/lite=%v", path.name, lite), func(t *testing.T) {
				turn := base
				turn.notLite = !lite
				account := codexWireAccount(9001, codexFingerprintDevice, nil)
				wantTurn := scopeCodexAccountIdentityValue(account, 1, "turn", codexWireMacRoot.turn)
				require.NotEqual(t, codexWireMacRoot.turn, wantTurn)
				sent := path.send(t, account, turn)
				for i, frame := range sent.frames {
					metadata := gjson.GetBytes(frame, "input.0.internal_chat_message_metadata_passthrough")
					require.True(t, metadata.Exists(), "第 %d 帧丢了消息元数据：%s", i+1, frame)
					require.Equal(t, wantTurn, metadata.Get("turn_id").String())
					turnMetadata := gjson.GetBytes(frame, "client_metadata.x-codex-turn-metadata").String()
					require.Equal(t, gjson.Get(turnMetadata, "turn_id").String(), metadata.Get("turn_id").String())
					require.Equal(t, "1797575465.277076", metadata.Get("create_time").Raw)
					require.JSONEq(t, `["user.text"]`, metadata.Get("content_item_kinds").Raw)
					require.Equal(t, lite, metadata.Get("content_item_metadata").Exists(), "第 %d 帧", i+1)
				}
			})
		}
	}
}

// 0.179 起官方请求没有顶层 instructions，基础提示词是 input 里的第一条 developer 消息。「仅设备」档不再替官方
// 客户端补 instructions，否则同一段提示词发两遍；其它档位照旧补（9a48b2e94：旧版 Codex CLI 缺了会被拒）。
func TestCodexWire_DeviceModeInjectsNoInstructionsForOfficialClients(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot)
			for i, frame := range sent.frames {
				require.False(t, gjson.GetBytes(frame, "instructions").Exists(), "第 %d 帧", i+1)
			}
		})
	}
	sent := codexWireHTTPPath("http", nil).send(t, codexWireAccount(9001, codexFingerprintOff, nil), codexWireMacRoot)
	require.NotEmpty(t, gjson.GetBytes(sent.frames[0], "instructions").String())
}

// 官方走 WebSocket 时，Lite 请求在 client_metadata 里带 ws_request_header_x_openai_internal_codex_responses_lite
// （client.rs build_ws_client_metadata），每帧还带发出时刻 x-codex-ws-stream-request-start-ms
// （stamp_ws_stream_request_start_ms）。电脑用 HTTP 连 sub2api、sub2api 用 WebSocket 连上游时，换成 WebSocket 的写法。
func TestCodexWire_DeviceModeHTTPToWSUsesWebSocketMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	before := time.Now().UnixMilli()
	sent := codexWireHTTPToWSPath().send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot)
	after := time.Now().UnixMilli()
	require.Empty(t, sent.headers.Get("x-openai-internal-codex-responses-lite"))
	require.Len(t, sent.frames, 1)
	metadata := gjson.GetBytes(sent.frames[0], "client_metadata")
	require.Equal(t, "true", metadata.Get("ws_request_header_x_openai_internal_codex_responses_lite").String())
	stamp := metadata.Get("x-codex-ws-stream-request-start-ms")
	require.Equal(t, gjson.String, stamp.Type)
	ms, err := strconv.ParseInt(stamp.String(), 10, 64)
	require.NoError(t, err)
	require.GreaterOrEqual(t, ms, before)
	require.LessOrEqual(t, ms, after)

	notLite := codexWireMacRoot
	notLite.notLite = true
	sent = codexWireHTTPToWSPath().send(t, codexWireAccount(9001, codexFingerprintDevice, nil), notLite)
	metadata = gjson.GetBytes(sent.frames[0], "client_metadata")
	require.False(t, metadata.Get("ws_request_header_x_openai_internal_codex_responses_lite").Exists())
	require.True(t, metadata.Get("x-codex-ws-stream-request-start-ms").Exists())
}

// WebSocket 桥接成 HTTP 时改成官方 HTTP 请求的写法：去掉只属于 WebSocket 的 client_metadata 项，Lite 标记改用
// 请求头 x-openai-internal-codex-responses-lite（client.rs add_responses_lite_header）。
func TestCodexWire_DeviceModeBridgeUsesHTTPRequestShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, lite := range []bool{true, false} {
		t.Run(fmt.Sprintf("lite=%v", lite), func(t *testing.T) {
			turn := codexWireMacRoot
			turn.notLite, turn.wsStreamStart = !lite, "1797575465520"
			sent := codexWireWSPath(OpenAIWSIngressModeHTTPBridge).send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
			require.Len(t, sent.bridged, 1)
			if lite {
				require.Equal(t, "true", sent.bridged[0].Get("x-openai-internal-codex-responses-lite"))
			} else {
				require.Empty(t, sent.bridged[0].Get("x-openai-internal-codex-responses-lite"))
			}
			for key := range gjson.GetBytes(sent.frames[0], "client_metadata").Map() {
				require.False(t, strings.HasPrefix(key, "ws_request_header_"), key)
				require.NotEqual(t, "x-codex-ws-stream-request-start-ms", key)
			}
		})
	}
}

// 回合令牌只在同一回合内回带，下一回合重新开始（core/src/client.rs ModelClientSession）；WebSocket 握手从不带它，
// WebSocket 请求把它写在帧的 client_metadata 里，HTTP 请求写在请求头里。
func TestCodexWire_DeviceModeTurnStateStaysWithinTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Run("handshake", func(t *testing.T) {
		account := codexWireAccount(9001, codexFingerprintDevice, nil)
		c := codexWireGinContext(codexWireMacRoot.headers(true))
		svc := &OpenAIGatewayService{cfg: codexWireWSConfig()}
		headers, _, err := svc.buildOpenAIWSHeaders(context.Background(), c, account, "oauth-token",
			OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}, true,
			"turn-state-from-an-earlier-turn", codexWireMacRoot.turnMetadata(), codexWireMacRoot.session, "gpt-6.1-sol", "")
		require.NoError(t, err)
		require.Empty(t, headers.Get("x-codex-turn-state"))
	})
	t.Run("http_to_ws", func(t *testing.T) {
		turn := codexWireMacRoot
		turn.turnState = "turn-state-1"
		sent := codexWireHTTPToWSPath().send(t, codexWireAccount(9001, codexFingerprintDevice, nil), turn)
		require.Empty(t, sent.headers.Get("x-codex-turn-state"))
		require.Equal(t, "turn-state-1", gjson.GetBytes(sent.frames[0], "client_metadata.x-codex-turn-state").String())
	})
	t.Run("http_to_ws_response_metadata", func(t *testing.T) {
		account := codexWireAccount(9001, codexFingerprintDevice, nil)
		account.Extra["openai_oauth_responses_websockets_v2_enabled"] = true
		cfg := codexWireWSConfig()
		dialer := &codexWireDialer{handshakeTurnState: "handshake-turn-state", metadataTurnState: "meta-turn-state"}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		svc := &OpenAIGatewayService{
			cfg: cfg, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{},
			openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool,
		}
		first := codexWireMacRoot
		followUp, followUpAgain := first, first
		next := first
		next.turn = "019b2000-0001-7000-8000-0000000000a2"
		for _, turn := range []codexWireTurn{first, followUp, followUpAgain, next} {
			c := codexWireGinContext(turn.headers(false))
			_, err := svc.Forward(context.Background(), c, account, turn.body(false))
			require.NoError(t, err)
			require.Empty(t, c.Writer.Header().Get("x-codex-turn-state"), "官方不采用握手回的令牌")
		}
		dialer.mu.Lock()
		defer dialer.mu.Unlock()
		require.Len(t, dialer.conns, 1)
		frames := dialer.conns[0].frames()
		require.Len(t, frames, 4)
		for i, want := range []string{"", "meta-turn-state-1", "meta-turn-state-1", ""} {
			require.Equal(t, want, gjson.GetBytes(frames[i], "client_metadata.x-codex-turn-state").String(), "第 %d 帧", i+1)
		}
		require.Empty(t, dialer.headers[0].Get("x-codex-turn-state"))
	})
	t.Run("ws_http_bridge", func(t *testing.T) {
		first := codexWireMacRoot
		followUp := first
		followUp.name = "mac-root-tool-output"
		followUpAgain := first
		followUpAgain.name = "mac-root-tool-output-2"
		next := first
		next.name, next.turn = "mac-root-2", "019b2000-0001-7000-8000-0000000000a2"
		nextFollowUp := next
		nextFollowUp.name, nextFollowUp.turnState = "mac-root-2-tool-output", "turn-state-from-client"
		account := codexWireAccount(9001, codexFingerprintDevice, nil)
		svc, _, upstream := codexWireWSService(OpenAIWSIngressModeHTTPBridge, account, codexWireWSConfig(), 0)
		for i := range 5 {
			reply := codexWireSSE()
			reply.Header.Set("x-codex-turn-state", fmt.Sprintf("turn-state-%d", i+1))
			upstream.responses = append(upstream.responses, reply)
		}
		codexWireRunWSSession(t, svc, codexWireGinContext(first.headers(true)), OpenAIWSIngressModeHTTPBridge, account,
			first, followUp, followUpAgain, next, nextFollowUp)
		require.Len(t, upstream.requests, 5)
		// 同一回合用第一次拿到的令牌（官方 OnceLock），下一回合重新开始。
		for i, want := range []string{"", "turn-state-1", "turn-state-1", "", "turn-state-from-client"} {
			require.Equal(t, want, upstream.requests[i].Header.Get("x-codex-turn-state"), "第 %d 个请求", i+1)
			require.False(t, gjson.GetBytes(upstream.bodies[i], "client_metadata.x-codex-turn-state").Exists(), "第 %d 个请求", i+1)
		}
	})
}

// 官方用 ChatGPT 登录时，HTTP 对话请求的正文默认用 zstd 压缩（client.rs，EnableRequestCompression 默认开启）。
// 「仅设备」档发往 ChatGPT 的请求照做，不再取决于账号上的压缩开关；其它档位仍以开关为准。
func TestCodexWire_DeviceModeCompressesHTTPResponsesRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []codexWirePath{
		codexWireHTTPPath("http", nil),
		codexWireHTTPPath("http_passthrough", map[string]any{"openai_passthrough": true}),
		codexWireWSPath(OpenAIWSIngressModeHTTPBridge),
	} {
		t.Run(path.name, func(t *testing.T) {
			sent := path.send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacRoot)
			for i, headers := range append([]http.Header{sent.headers}, sent.bridged...) {
				require.Equal(t, "zstd", headers.Get("Content-Encoding"), "第 %d 个请求", i+1)
			}
			require.True(t, gjson.ValidBytes(sent.frames[0]))
		})
	}
	sent := codexWireHTTPPath("http", nil).send(t, codexWireAccount(9001, codexFingerprintOff, nil), codexWireMacRoot)
	require.Empty(t, sent.headers.Get("Content-Encoding"))
}

// codexWireContinuationOutputs 是上游对第 n 帧的输出项：第一帧是推理加一次工具调用，之后是推理加一句 ok。
func codexWireContinuationOutputs(n int) []string {
	if n == 1 {
		return []string{
			`{"id":"rs_wire_1","type":"reasoning","summary":[],"encrypted_content":"enc_1"}`,
			`{"id":"fc_wire_1","type":"function_call","status":"completed","arguments":"{}","call_id":"call_wire_1","name":"update_plan"}`,
		}
	}
	return []string{
		fmt.Sprintf(`{"id":"rs_wire_%d","type":"reasoning","summary":[],"encrypted_content":"enc_%d"}`, n, n),
		fmt.Sprintf(`{"id":"msg_wire_%d","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":"ok"}],"role":"assistant"}`, n),
	}
}

// codexWireContinuationTurns 是同一线程连续三个 HTTP 请求：第一回合的首个请求、工具结果回来后的续写，
// 以及下一回合。后两个请求按官方客户端的写法回放上一回复的输出项（serde 重新编码，带回合编号）。
func codexWireContinuationTurns() (first, toolFollowUp, nextTurn codexWireTurn) {
	first = codexWire0179Senders()[0]
	firstInput := `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	first.input = `[` + firstInput + `]`
	toolFollowUp = first
	toolFollowUp.input = `[` + firstInput +
		`,{"type":"reasoning","id":"rs_wire_1","summary":[],"content":null,"encrypted_content":"enc_1","internal_chat_message_metadata_passthrough":{"turn_id":"` + first.turn + `"}}` +
		`,{"type":"function_call","id":"fc_wire_1","status":"completed","name":"update_plan","arguments":"{}","call_id":"call_wire_1","internal_chat_message_metadata_passthrough":{"turn_id":"` + first.turn + `"}}` +
		`,{"type":"function_call_output","call_id":"call_wire_1","output":"done <a&b>","internal_chat_message_metadata_passthrough":{"turn_id":"` + first.turn + `","create_time":0}}]`
	nextTurn = codexWireFollowUp(first)
	nextTurn.input = strings.TrimSuffix(toolFollowUp.input, `]`) +
		`,{"type":"reasoning","id":"rs_wire_2","summary":[],"content":null,"encrypted_content":"enc_2","internal_chat_message_metadata_passthrough":{"turn_id":"` + first.turn + `"}}` +
		`,{"type":"message","id":"msg_wire_2","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}],"internal_chat_message_metadata_passthrough":{"turn_id":"` + first.turn + `","content_item_kinds":["unknown"]}}` +
		`,{"type":"message","role":"user","content":[{"type":"input_text","text":"again"}]}]`
	return first, toolFollowUp, nextTurn
}

// codexWireForwardHTTP 把一个 HTTP 请求交给 svc。
func codexWireForwardHTTP(t *testing.T, svc *OpenAIGatewayService, account *Account, turn codexWireTurn, body []byte) {
	t.Helper()
	_, err := svc.Forward(context.Background(), codexWireGinContext(turn.headers(false)), account, body)
	require.NoError(t, err)
}

// codexWireFullFrame 是这个请求单独发出时（新连接、没有可续写的上一回复）的完整帧。
func codexWireFullFrame(t *testing.T, accountID int64, turn codexWireTurn, body []byte) []byte {
	t.Helper()
	account := codexWireAccount(accountID, codexFingerprintDevice, nil)
	dialer := &codexWireDialer{outputs: codexWireContinuationOutputs}
	codexWireForwardHTTP(t, codexWireHTTPToWSService(account, dialer), account, turn, body)
	return dialer.sent(t).frames[0]
}

// codexWireIncrementalFrame 按官方 prepare_websocket_request 把完整帧改成续写帧：previous_response_id 排在 input 前
// （ResponseCreateWsRequest 的字段顺序），input 只留 skip 之后的新增项，其余字节不变。
func codexWireIncrementalFrame(t *testing.T, full []byte, previousResponseID string, skip int) string {
	t.Helper()
	input := gjson.GetBytes(full, "input")
	items := input.Array()
	require.GreaterOrEqual(t, len(items), skip)
	tail := make([]string, 0, len(items)-skip)
	for _, item := range items[skip:] {
		tail = append(tail, item.Raw)
	}
	old := `"input":` + input.Raw
	require.Equal(t, 1, strings.Count(string(full), old))
	return strings.Replace(string(full), old, `"previous_response_id":"`+previousResponseID+`","input":[`+strings.Join(tail, ",")+`]`, 1)
}

// codexWireStripSendTime 去掉每帧不同的发出时刻，便于逐字节比较。
func codexWireStripSendTime(t *testing.T, frame []byte) string {
	t.Helper()
	out, err := sjson.SetBytes(frame, "client_metadata.x-codex-ws-stream-request-start-ms", "0")
	require.NoError(t, err)
	return string(out)
}

// 电脑用 HTTP、sub2api 用 WebSocket 连上游时，同一条连接上的后续请求与官方 WebSocket 客户端一样改发续写帧：
// 上一回复完整走完、请求属性没变、input 是上一请求加上一回复输出项再追加新项，就只发 previous_response_id 和新增项
// （codex-rs core/src/client.rs prepare_websocket_request，跨回合也一样）。
func TestCodexWire_DeviceModeHTTPToWSContinuesLikeOfficialWebSocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, toolFollowUp, nextTurn := codexWireContinuationTurns()
	account := codexWireAccount(9301, codexFingerprintDevice, nil)
	dialer := &codexWireDialer{outputs: codexWireContinuationOutputs}
	svc := codexWireHTTPToWSService(account, dialer)
	codexWireForwardHTTP(t, svc, account, first, first.body(false))
	codexWireForwardHTTP(t, svc, account, toolFollowUp, toolFollowUp.body(false))
	codexWireForwardHTTP(t, svc, account, nextTurn, nextTurn.body(false))
	sent := dialer.sent(t)
	require.Len(t, sent.frames, 3)

	require.Equal(t, codexWireStripSendTime(t, codexWireFullFrame(t, 9301, first, first.body(false))), codexWireStripSendTime(t, sent.frames[0]))
	wantToolFollowUp := codexWireIncrementalFrame(t, codexWireFullFrame(t, 9301, toolFollowUp, toolFollowUp.body(false)), "resp_wire_1", 3)
	require.Equal(t, codexWireStripSendTime(t, []byte(wantToolFollowUp)), codexWireStripSendTime(t, sent.frames[1]))
	wantNextTurn := codexWireIncrementalFrame(t, codexWireFullFrame(t, 9301, nextTurn, nextTurn.body(false)), "resp_wire_2", 6)
	require.Equal(t, codexWireStripSendTime(t, []byte(wantNextTurn)), codexWireStripSendTime(t, sent.frames[2]))
}

// 有任何一处对不上就照官方发完整帧：请求属性变了、历史被改写（例如压缩）、回放的输出项与上游给的不是同一项。
func TestCodexWire_DeviceModeHTTPToWSSendsFullFrameWhenHistoryDiverges(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, toolFollowUp, _ := codexWireContinuationTurns()
	cases := map[string]func([]byte) []byte{
		"reasoning effort changed": func(body []byte) []byte {
			return bytes.Replace(body, []byte(`"effort":"medium"`), []byte(`"effort":"high"`), 1)
		},
		"earlier history rewritten": func(body []byte) []byte {
			return bytes.Replace(body, []byte(`"text":"hi"`), []byte(`"text":"hi (summarized)"`), 1)
		},
		"replayed output is another item": func(body []byte) []byte {
			return bytes.Replace(body, []byte(`"call_id":"call_wire_1","internal`), []byte(`"call_id":"call_other","internal`), 1)
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			account := codexWireAccount(9302, codexFingerprintDevice, nil)
			dialer := &codexWireDialer{outputs: codexWireContinuationOutputs}
			svc := codexWireHTTPToWSService(account, dialer)
			codexWireForwardHTTP(t, svc, account, first, first.body(false))
			body := edit(toolFollowUp.body(false))
			codexWireForwardHTTP(t, svc, account, toolFollowUp, body)
			sent := dialer.sent(t)
			require.Len(t, sent.frames, 2)
			require.Equal(t, codexWireStripSendTime(t, codexWireFullFrame(t, 9302, toolFollowUp, body)), codexWireStripSendTime(t, sent.frames[1]))
		})
	}
}

// 上游不认续写帧（例如连接上的上一回复已失效）时，换一条连接重发完整帧，电脑这边照常拿到回复。
func TestCodexWire_DeviceModeHTTPToWSResendsFullFrameWhenContinuationIsRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, toolFollowUp, _ := codexWireContinuationTurns()
	account := codexWireAccount(9303, codexFingerprintDevice, nil)
	dialer := &codexWireDialer{
		outputs: codexWireContinuationOutputs,
		reject: func(frame []byte) string {
			if !gjson.GetBytes(frame, "previous_response_id").Exists() {
				return ""
			}
			return `{"type":"error","error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"Previous response with id 'resp_wire_1' not found.","param":"previous_response_id"}}`
		},
	}
	svc := codexWireHTTPToWSService(account, dialer)
	codexWireForwardHTTP(t, svc, account, first, first.body(false))
	codexWireForwardHTTP(t, svc, account, toolFollowUp, toolFollowUp.body(false))

	dialer.mu.Lock()
	conns := append([]*codexWireConn(nil), dialer.conns...)
	dialer.mu.Unlock()
	require.Len(t, conns, 2, "被拒后换一条新连接")
	rejected := conns[0].frames()
	require.Len(t, rejected, 2)
	require.Equal(t, "resp_wire_1", gjson.GetBytes(rejected[1], "previous_response_id").String())
	resent := conns[1].frames()
	require.Len(t, resent, 1)
	require.Equal(t, codexWireStripSendTime(t, codexWireFullFrame(t, 9303, toolFollowUp, toolFollowUp.body(false))), codexWireStripSendTime(t, resent[0]))
}

// 上游出错后重连重试时，官方原样重发同一请求；「仅设备」档也不再删 include 等字段。
func TestCodexWire_DeviceModeHTTPToWSRetryResendsSameRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, _, _ := codexWireContinuationTurns()
	account := codexWireAccount(9304, codexFingerprintDevice, nil)
	var frames atomic.Int32
	dialer := &codexWireDialer{reject: func([]byte) string {
		if frames.Add(1) > 1 {
			return ""
		}
		return `{"type":"error","error":{"type":"server_error","code":"server_error","message":"temporary failure"}}`
	}}
	svc := codexWireHTTPToWSService(account, dialer)
	codexWireForwardHTTP(t, svc, account, first, first.body(false))

	dialer.mu.Lock()
	conns := append([]*codexWireConn(nil), dialer.conns...)
	dialer.mu.Unlock()
	require.Len(t, conns, 2)
	want := codexWireStripSendTime(t, codexWireFullFrame(t, 9304, first, first.body(false)))
	retried := conns[1].frames()
	require.Len(t, retried, 1)
	require.Equal(t, want, codexWireStripSendTime(t, retried[0]))
	require.True(t, gjson.GetBytes(retried[0], "include").Exists())
}

// 首帧超过上游 WebSocket 上限时，官方服务器会让客户端自己改走 HTTP（codex-api responses_websocket.rs：
// 回应前收到 1009 关闭即 WebsocketMessageTooLarge，core 随即 try_switch_fallback_transport），
// 客户端再用自己的完整历史发 HTTP 请求。「仅设备」档照此办理，不由 sub2api 拼接 HTTP 请求。
func TestCodexWire_DeviceModeOversizedFirstFrameLetsClientFallBackToHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, _, _ := codexWireContinuationTurns()
	for _, tc := range []struct {
		name       string
		mode       codexFingerprintMode
		ingress    string
		userAgent  string
		wantClosed bool
	}{
		{name: "device_ctx_pool", mode: codexFingerprintDevice, ingress: OpenAIWSIngressModeCtxPool, wantClosed: true},
		{name: "off_ctx_pool", mode: codexFingerprintOff, ingress: OpenAIWSIngressModeCtxPool, wantClosed: false},
		{name: "device_passthrough", mode: codexFingerprintDevice, ingress: OpenAIWSIngressModePassthrough, wantClosed: true},
		// rust-v0.170.0 之前的客户端把 1009 当普通断线反复重试，仍走原有的 HTTP 桥接。
		{name: "device_ctx_pool_before_0170", mode: codexFingerprintDevice, ingress: OpenAIWSIngressModeCtxPool,
			userAgent: "codex_cli_rs/0.169.0 (Mac OS 15.6.1; arm64) xterm-256color", wantClosed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := first
			if tc.userAgent != "" {
				first.userAgent = tc.userAgent
			}
			account := codexWireAccount(9305, tc.mode, nil)
			cfg := codexWireWSConfig()
			svc, dialer, upstream := codexWireWSService(tc.ingress, account, cfg, 1)
			if tc.ingress == OpenAIWSIngressModeCtxPool {
				cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = false // 生产默认，账号用旧开关启用 WebSocket
				account.Extra["openai_oauth_responses_websockets_v2_enabled"] = true
			}
			cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
			ginCtx := codexWireGinContext(first.headers(true))

			proxyErrs := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					proxyErrs <- err
					return
				}
				defer func() { _ = conn.CloseNow() }()
				_, frame, err := conn.Read(r.Context())
				if err != nil {
					proxyErrs <- err
					return
				}
				proxyErr := svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "oauth-token", frame, nil)
				// 与 handler 一致：带关闭码的错误按其状态码关闭客户端连接。
				var closeErr *OpenAIWSClientCloseError
				if errors.As(proxyErr, &closeErr) {
					_ = conn.Close(closeErr.StatusCode(), closeErr.Reason())
				}
				proxyErrs <- proxyErr
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer func() { _ = client.CloseNow() }()
			require.NoError(t, client.Write(ctx, coderws.MessageText, first.body(true)))
			_, event, readErr := client.Read(ctx)
			if tc.wantClosed {
				require.Error(t, readErr, "客户端在回应前应收到关闭，实际收到 %s", event)
				require.Equal(t, coderws.StatusMessageTooBig, coderws.CloseStatus(readErr))
				require.Empty(t, upstream.requests, "不应由 sub2api 代发 HTTP 请求")
				dialer.mu.Lock()
				dialed := len(dialer.conns)
				dialer.mu.Unlock()
				require.Zero(t, dialed, "不应连上游 WebSocket")
			} else {
				require.NoError(t, readErr)
				require.NotEmpty(t, event)
				require.Len(t, upstream.requests, 1, "保持原有的 HTTP 桥接")
			}
			_ = client.Close(coderws.StatusNormalClosure, "done")
			select {
			case proxyErr := <-proxyErrs:
				if tc.wantClosed {
					var closeErr *OpenAIWSClientCloseError
					require.ErrorAs(t, proxyErr, &closeErr)
					require.Equal(t, coderws.StatusMessageTooBig, closeErr.StatusCode())
				} else {
					require.NoError(t, proxyErr)
				}
			case <-ctx.Done():
				t.Fatal("等待 sub2api 结束 WebSocket 会话超时")
			}
		})
	}
}
