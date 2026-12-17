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
		metadata = append(metadata, codexWireField{"ws_request_header_x_openai_internal_codex_responses_lite", `"true"`})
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
		h.Set("x-openai-internal-codex-responses-lite", "true")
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

// codexWireConn 记录写给上游的每一帧，并对每一帧应答一次 response.completed。
type codexWireConn struct {
	mu     sync.Mutex
	writes [][]byte
	events chan []byte
	done   chan struct{}
	once   sync.Once
}

func (c *codexWireConn) record(raw []byte) {
	c.mu.Lock()
	c.writes = append(c.writes, append([]byte(nil), raw...))
	n := len(c.writes)
	c.mu.Unlock()
	c.events <- []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_wire_%d","model":"gpt-6.1-sol","usage":{"input_tokens":1,"output_tokens":1}}}`, n))
}

func (c *codexWireConn) frames() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.writes...)
}

func (c *codexWireConn) WriteJSON(_ context.Context, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.record(raw)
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

type codexWireDialer struct {
	mu      sync.Mutex
	headers []http.Header
	conns   []*codexWireConn
}

func (d *codexWireDialer) Dial(_ context.Context, _ string, headers http.Header, _ string) (openAIWSClientConn, int, http.Header, error) {
	conn := &codexWireConn{events: make(chan []byte, 16), done: make(chan struct{})}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.headers = append(d.headers, cloneHeader(headers))
	d.conns = append(d.conns, conn)
	return conn, 0, http.Header{}, nil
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
		account.Extra["openai_oauth_responses_websockets_v2_enabled"] = true
		cfg := codexWireWSConfig()
		dialer := &codexWireDialer{}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		svc := &OpenAIGatewayService{
			cfg: cfg, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{},
			openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool,
			accountRepo: codexWireRepo(account),
		}
		_, err := svc.Forward(context.Background(), codexWireGinContext(turns[0].headers(false)), account, turns[0].body(false))
		require.NoError(t, err)
		return dialer.sent(t)
	}}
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
	account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
	cfg := codexWireWSConfig()
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
	dialer := &codexWireDialer{}
	pool := newOpenAIWSConnPool(cfg)
	pool.setClientDialerForTest(dialer)
	upstream := &httpUpstreamRecorder{}
	for range turns {
		upstream.responses = append(upstream.responses, codexWireSSE())
	}
	svc := &OpenAIGatewayService{
		cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{},
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(),
		openaiWSPool: pool, openaiWSPassthroughDialer: dialer, accountRepo: codexWireRepo(account),
	}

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

	if len(upstream.requests) > 0 {
		sent := codexWireSent{headers: upstream.requests[0].Header, frames: upstream.bodies}
		for _, request := range upstream.requests {
			sent.bridged = append(sent.bridged, request.Header)
		}
		return sent
	}
	return dialer.sent(t)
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
// 网关没有也不伪造；content-encoding 由传输层的 zstd 开关决定，不在构造请求头时出现。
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

// 连接池里的连接会被同账号的其它线程复用：不写旧式会话头，也不带只属于某个线程的子代理和协商头。
func TestCodexWire_DeviceModePooledHandshakeCarriesNoThreadNegotiation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sent := codexWireWSPath(OpenAIWSIngressModeCtxPool).send(t, codexWireAccount(9001, codexFingerprintDevice, nil), codexWireMacChild)
	for _, name := range []string{"session_id", "conversation_id", "x-openai-subagent", "x-codex-parent-thread-id", "x-codex-exclude", "x-codex-exclude-stream-fields"} {
		require.Empty(t, sent.headers.Get(name), name)
	}
	require.NotEmpty(t, sent.headers.Get("session-id"))
	require.Equal(t, sent.headers.Get("thread-id"), sent.headers.Get("x-client-request-id"))
}

// Spark 影子账号借用母账号的登录凭据，上游看到的是同一个 ChatGPT 账号：设备编号和请求头形态都必须
// 跟随母账号，否则同一个账号会冒出第二台设备。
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
