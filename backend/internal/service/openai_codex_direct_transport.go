package service

import (
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"sync"
)

// 官方客户端的 HTTP 层会自己加两样东西：压缩协商头，以及 ChatGPT 边缘节点下发的 cookie。「仅设备」档在请求
// 真正发出前补上它们，使同一个账号的所有请求像出自同一个客户端进程。

// codexDirectAcceptEncoding 是 reqwest 同时启用 zstd 和 gzip 时写出的值；响应由 HTTPUpstream 解压。
const codexDirectAcceptEncoding = "zstd,gzip"

// codexDirectAccept 是 reqwest 的默认值。官方只为 /responses 另外指定 accept，搜索、生图、模型清单都用它。
const codexDirectAccept = "*/*"

// codexEdgeCookies 按 ChatGPT 账号保存边缘节点下发的 cookie，只留在内存里。官方客户端是一个进程一份；这里一个账号
// 就是一台设备，所有电脑共用它的那一份，换号时不会把 cookie 带给另一个账号。
type codexEdgeCookies struct {
	jars sync.Map // codexAccountIdentityNamespace → *cookiejar.Jar
}

func (e *codexEdgeCookies) jar(namespace string) *cookiejar.Jar {
	value, ok := e.jars.Load(namespace)
	if !ok {
		created, _ := cookiejar.New(nil) // 只有自带公共后缀表时才可能出错
		value, _ = e.jars.LoadOrStore(namespace, created)
	}
	jar, _ := value.(*cookiejar.Jar)
	return jar
}

// isCodexEdgeCookie 与官方的名单一致（codex-rs http-client/src/chatgpt_cloudflare_cookies.rs）：只有基础设施类的
// cookie，登录、会话类的绝不能加进来。
func isCodexEdgeCookie(name string) bool {
	switch name {
	case "__cf_bm", "__cflb", "__cfruid", "__cfseq", "__cfwaitingroom", "__oailb", "_cfuvid", "cf_clearance", "cf_ob_info", "cf_use_ob":
		return true
	}
	return strings.HasPrefix(name, "cf_chl_")
}

// usesCodexDirectTransport 判断账号（影子账号取母账号）的请求是否按官方客户端直连的样子发出。
func usesCodexDirectTransport(credentialAccount *Account) bool {
	return activeCodexFingerprintMode(credentialAccount) == codexFingerprintDevice
}

// doCodexDirect 用 send 发出请求，并为「仅设备」档发往 ChatGPT 的请求补上压缩协商头、收发 cookie；其它请求原样发出。
// 走插件的请求不能经过这里：没有人替插件解压。
func (s *OpenAIGatewayService) doCodexDirect(request *http.Request, account *Account, send func() (*http.Response, error)) (*http.Response, error) {
	if s == nil || request.URL.Scheme != "https" || request.URL.Host != "chatgpt.com" {
		return send()
	}
	source, err := resolveCredentialAccount(request.Context(), s.accountRepo, account)
	namespace := codexAccountIdentityNamespace(source)
	if err != nil || namespace == "" || !usesCodexDirectTransport(source) {
		return send()
	}
	request.Header.Set("Accept-Encoding", codexDirectAcceptEncoding)
	jar := s.codexEdgeCookies.jar(namespace)
	var pairs []string
	for _, cookie := range jar.Cookies(request.URL) {
		pairs = append(pairs, cookie.String())
	}
	if len(pairs) > 0 {
		request.Header.Set("Cookie", strings.Join(pairs, "; "))
	}
	response, err := send()
	if response != nil {
		jar.SetCookies(request.URL, slices.DeleteFunc(response.Cookies(), func(cookie *http.Cookie) bool {
			return !isCodexEdgeCookie(cookie.Name)
		}))
	}
	return response, err
}
