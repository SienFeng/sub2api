package service

import "net/http"

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run.
	if err := applyCodexRequestCompression(request, account); err != nil {
		return nil, err
	}
	// 官方用 ChatGPT 登录时 HTTP 对话请求默认 zstd 压缩（codex-rs core/src/client.rs，EnableRequestCompression
	// 默认开启）。「仅设备」档发往 ChatGPT 的请求照做，不取决于账号开关；已压缩的请求不会重复压缩。
	if source, err := resolveCredentialAccount(request.Context(), s.accountRepo, account); err == nil && usesCodexDirectTransport(source) {
		if err := compressCodexRequestBody(request); err != nil {
			return nil, err
		}
	}
	return s.doCodexDirect(request, account, func() (*http.Response, error) {
		return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	})
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	return s.openaiGatewayService.doCodexDirect(request, account, func() (*http.Response, error) {
		if useTLSFallback {
			return s.httpUpstream.DoWithTLS(
				request,
				proxyURL,
				account.ID,
				account.Concurrency,
				s.tlsFPProfileService.ResolveTLSProfile(account),
			)
		}
		return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	})
}
