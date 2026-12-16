package service

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// openAICodexTurnStateHeader 是 Codex 的回合状态头。上游在响应头中铸造该
// 不透明 blob，客户端在同一回合的后续请求中原样回带（codex-rs 侧从
// /responses SSE、/responses/compact JSON 与 WS 握手三种响应中捕获，见
// codex-api/src/sse/responses.rs 与 endpoint/compact.rs）。
const openAICodexTurnStateHeader = "x-codex-turn-state"

// turn-state blob 是上游在"出站身份"（含 #5553 指纹收敛改写后的
// installation/session/thread 标识）下铸造的，同账号回放自洽；跨账号回放
// （failover 换号后客户端仍回带旧账号的 blob）是代理链独有、真实 Codex
// 永远不会产生的矛盾信号。
//
// 真实 Codex 一轮只保留第一次收到的 blob，并在该轮后续请求里一直回带；登录账号
// 变化时清掉，改用新账号铸造的（codex-rs core/src/client.rs
// ModelClientSession.turn_state）。网关换号时客户端并不知情，手里始终是旧账号的
// blob，所以溯源按 blob 的内容记录，不能按会话记录"最近一次由谁铸造"。
type openAICodexTurnStateOrigin struct {
	accountID int64
	// state 只在换号替换记录里填写：该账号在这一轮铸造的第一个 blob。
	state     string
	expiresAt time.Time
}

// openAICodexTurnStateKey 是溯源表键。accountID 为 0 时查 held 由哪个账号铸造；
// 否则查客户端持有 held 的这一轮里，该账号自己铸造的 blob。held 取摘要，因为
// blob 的长度由上游决定。
type openAICodexTurnStateKey struct {
	held      [sha256.Size]byte
	accountID int64
}

func newOpenAICodexTurnStateKey(held string, accountID int64) openAICodexTurnStateKey {
	return openAICodexTurnStateKey{held: sha256.Sum256([]byte(held)), accountID: accountID}
}

// relayOpenAICodexTurnState 将上游响应中的 turn-state 显式写入下游响应头，
// 并记录铸造账号。必须在响应头提交点调用（WriteHeader 之前、且确认本次
// 上游响应就是将要写回客户端的响应之后）。上游无该头时主动清除 writer 上
// 可能残留的上一 failover attempt 的值——否则换号后旧账号的 blob 会粘到
// 新账号的响应上，这正是本文件要防止的跨账号矛盾。
func (s *OpenAIGatewayService) relayOpenAICodexTurnState(c *gin.Context, account *Account, upstream http.Header) {
	if c == nil || c.Writer == nil {
		return
	}
	canonical := http.CanonicalHeaderKey(openAICodexTurnStateHeader)
	state := extractOpenAICodexTurnState(upstream)
	if state == "" {
		c.Writer.Header().Del(canonical)
		return
	}
	c.Writer.Header().Set(canonical, state)
	s.noteOpenAICodexTurnStateProvenance(c, account, state)
}

// stageOpenAICodexTurnState 将上游 turn-state 暂存到延迟提交的响应头集合
// （首输出守卫路径先缓存头、见到首个输出事件才提交）。此处**不**记录铸造
// 账号：该 attempt 仍可能在首输出超时后 failover，暂存头会被整体丢弃，
// 客户端从未收到该 blob。溯源必须在真正提交时记录，见
// noteStagedOpenAICodexTurnStateCommitted。
func stageOpenAICodexTurnState(dst *http.Header, upstream http.Header) {
	if dst == nil {
		return
	}
	canonical := http.CanonicalHeaderKey(openAICodexTurnStateHeader)
	state := extractOpenAICodexTurnState(upstream)
	if state == "" {
		if *dst != nil {
			dst.Del(canonical)
		}
		return
	}
	if *dst == nil {
		*dst = http.Header{}
	}
	dst.Set(canonical, state)
}

// noteStagedOpenAICodexTurnStateCommitted 在暂存响应头真正写入下游时记录
// 铸造账号——只有此刻客户端才确定收到了该 blob。
func (s *OpenAIGatewayService) noteStagedOpenAICodexTurnStateCommitted(c *gin.Context, account *Account, staged http.Header) {
	s.noteOpenAICodexTurnStateProvenance(c, account, extractOpenAICodexTurnState(staged))
}

func extractOpenAICodexTurnState(upstream http.Header) string {
	if upstream == nil {
		return ""
	}
	return strings.TrimSpace(upstream.Get(openAICodexTurnStateHeader))
}

// noteOpenAICodexTurnStateProvenance 记录 state 由 account 铸造。客户端手里若是
// 其他账号的 blob（本轮中途换过号），另外记下 state 是 account 在这一轮铸造的
// 第一个，供出站守卫替换。
func (s *OpenAIGatewayService) noteOpenAICodexTurnStateProvenance(c *gin.Context, account *Account, state string) {
	if s == nil || account == nil || account.ID <= 0 || state == "" {
		return
	}
	s.storeOpenAICodexTurnStateOrigin(newOpenAICodexTurnStateKey(state, 0), openAICodexTurnStateOrigin{accountID: account.ID})
	if c != nil && c.Request != nil {
		held := extractOpenAICodexTurnState(c.Request.Header)
		origin, known := s.loadOpenAICodexTurnStateOrigin(newOpenAICodexTurnStateKey(held, 0))
		if known && origin.accountID != account.ID {
			own := newOpenAICodexTurnStateKey(held, account.ID)
			if _, exists := s.loadOpenAICodexTurnStateOrigin(own); !exists {
				s.storeOpenAICodexTurnStateOrigin(own, openAICodexTurnStateOrigin{accountID: account.ID, state: state})
			}
		}
	}
	s.sweepOpenAICodexTurnStateOrigins()
}

// guardOpenAICodexTurnStateEcho 出站守卫：客户端回带的 turn-state 若已知由
// 其他账号铸造，换成当前账号在这一轮自己铸造的；当前账号还没铸造过则剥离，与真实
// Codex 换账号后的行为一致。同账号或无溯源记录时保持原样。客户端没有回带时不
// 注入——/responses 路径的客户端是真实 Codex，会按自身回合语义自行回带；服务端
// 注入是 Claude 兼容桥（无法回带的客户端）的专属行为。
func (s *OpenAIGatewayService) guardOpenAICodexTurnStateEcho(account *Account, h http.Header) {
	if s == nil || h == nil || account == nil {
		return
	}
	held := extractOpenAICodexTurnState(h)
	if held == "" {
		return
	}
	origin, known := s.loadOpenAICodexTurnStateOrigin(newOpenAICodexTurnStateKey(held, 0))
	if !known || origin.accountID == account.ID {
		return
	}
	if own, ok := s.loadOpenAICodexTurnStateOrigin(newOpenAICodexTurnStateKey(held, account.ID)); ok {
		h.Set(openAICodexTurnStateHeader, own.state)
		return
	}
	h.Del(openAICodexTurnStateHeader)
}

func (s *OpenAIGatewayService) storeOpenAICodexTurnStateOrigin(key openAICodexTurnStateKey, origin openAICodexTurnStateOrigin) {
	origin.expiresAt = time.Now().Add(s.openAIWSSessionStickyTTL())
	s.openaiCodexTurnStateOrigins.Store(key, origin)
}

// loadOpenAICodexTurnStateOrigin 读取未过期的记录并顺延有效期：客户端整轮回带同一个
// blob，而它只在铸造时记录一次，一轮超过有效期后不能因此失去溯源。
func (s *OpenAIGatewayService) loadOpenAICodexTurnStateOrigin(key openAICodexTurnStateKey) (openAICodexTurnStateOrigin, bool) {
	raw, ok := s.openaiCodexTurnStateOrigins.Load(key)
	if !ok {
		return openAICodexTurnStateOrigin{}, false
	}
	origin, ok := raw.(openAICodexTurnStateOrigin)
	if !ok || time.Now().After(origin.expiresAt) {
		s.openaiCodexTurnStateOrigins.Delete(key)
		return openAICodexTurnStateOrigin{}, false
	}
	s.storeOpenAICodexTurnStateOrigin(key, origin)
	return origin, true
}

// sweepOpenAICodexTurnStateOrigins 机会式清扫过期溯源记录：每 256 次铸造
// 全量遍历一轮，防止仅靠读侧惰性删除导致的慢泄漏（键无上界）。
func (s *OpenAIGatewayService) sweepOpenAICodexTurnStateOrigins() {
	if s.openaiCodexTurnStateWrites.Add(1)%256 != 0 {
		return
	}
	now := time.Now()
	s.openaiCodexTurnStateOrigins.Range(func(key, value any) bool {
		origin, ok := value.(openAICodexTurnStateOrigin)
		if !ok || (!origin.expiresAt.IsZero() && now.After(origin.expiresAt)) {
			s.openaiCodexTurnStateOrigins.Delete(key)
		}
		return true
	})
}
