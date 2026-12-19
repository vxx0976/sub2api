//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIRelayWAFBlocked400Failover(t *testing.T) {
	svc := &OpenAIGatewayService{}
	apiKeyAccount := &Account{
		ID:       269,
		Name:     "GPT-Pro-zr1",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Status:   StatusActive,
	}
	oauthAccount := &Account{
		ID:       270,
		Name:     "GPT-OAuth",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
	}

	wafBody := []byte(`{"error":{"code":"waf_blocked","message":"请求已被上游防火墙拦截。","type":"invalid_request_error"}}`)
	wafBodyUpper := []byte(`{"error":{"code":"WAF_BLOCKED","message":"Blocked by WAF","type":"invalid_request_error"}}`)
	plain400Body := []byte(`{"error":{"code":"invalid_request","message":"bad parameter","type":"invalid_request_error"}}`)

	require.True(t, svc.shouldFailoverOpenAIUpstreamResponse(apiKeyAccount, http.StatusBadRequest, "请求已被上游防火墙拦截。", wafBody))
	require.True(t, svc.shouldFailoverOpenAIUpstreamResponse(apiKeyAccount, http.StatusBadRequest, "Blocked by WAF", wafBodyUpper))

	// OAuth 账号不豁免。
	require.False(t, svc.shouldFailoverOpenAIUpstreamResponse(oauthAccount, http.StatusBadRequest, "请求已被上游防火墙拦截。", wafBody))
	// 普通 400 不应误触发换号。
	require.False(t, svc.shouldFailoverOpenAIUpstreamResponse(apiKeyAccount, http.StatusBadRequest, "bad parameter", plain400Body))
	// 账号为空不触发。
	require.False(t, svc.shouldFailoverOpenAIUpstreamResponse(nil, http.StatusBadRequest, "请求已被上游防火墙拦截。", wafBody))

	// 中转侧 WAF 误拦截不得处罚/禁用账号。
	shouldDisable := svc.handleOpenAIAccountUpstreamError(
		context.Background(),
		apiKeyAccount,
		http.StatusBadRequest,
		http.Header{},
		wafBody,
		"gpt-6.3-astra",
	)
	require.False(t, shouldDisable)
}
