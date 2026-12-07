package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// --- mock: 只记录临时不可调度写入，其余方法不应被调用 ---

type capacityShedAccountRepoStub struct {
	AccountRepository // 嵌入接口，未实现的方法会 panic（不应被调用）

	tempUnschedCalls int
}

func (r *capacityShedAccountRepoStub) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, _ string) error {
	r.tempUnschedCalls++
	return nil
}

// 上游容量降载是请求级信号：故障因素（客户端身份、模型容量）与账号无关，
// 同账号重试用尽后不得把账号临时摘掉——否则一个被降载的请求会顺着 failover
// 把整池账号逐个封禁，而每个账号都会以同一个错误失败。
func TestTempUnscheduleRetryableErrorSkipsRequestScopedTransient(t *testing.T) {
	t.Run("请求级瞬时故障不写账号状态", func(t *testing.T) {
		repo := &capacityShedAccountRepoStub{}
		svc := &GatewayService{accountRepo: repo}

		svc.TempUnscheduleRetryableError(context.Background(), 1, &UpstreamFailoverError{
			StatusCode:             http.StatusBadGateway,
			RetryableOnSameAccount: true,
			RequestScopedTransient: true,
		})

		require.Zero(t, repo.tempUnschedCalls)
	})

	// 对照组：同样的 502 在未标记请求级瞬时故障时仍按原有语义临时摘号，
	// 确认上面的断言来自新增守卫而非其他前置条件。
	t.Run("未标记时保持原有临时摘号语义", func(t *testing.T) {
		repo := &capacityShedAccountRepoStub{}
		svc := &GatewayService{accountRepo: repo}

		svc.TempUnscheduleRetryableError(context.Background(), 1, &UpstreamFailoverError{
			StatusCode:             http.StatusBadGateway,
			RetryableOnSameAccount: true,
		})

		require.Equal(t, 1, repo.tempUnschedCalls)
	})
}

// 非池模式账号同样要先在同账号重试：换号不改变降载因素。
func TestStreamFailedEventCapacityShedRetriesOnSameAccount(t *testing.T) {
	nonPool := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	for _, code := range []string{"server_is_overloaded", "slow_down"} {
		payload := []byte(`{"type":"response.failed","response":{"error":{"code":"` + code + `"}}}`)
		require.True(t, isOpenAIUpstreamCapacityShedEvent(payload), code)
		require.True(t, openAIStreamFailedEventRetryableOnSameAccount(nonPool, payload, "overloaded"), code)
	}

	// 非降载的 failed 事件在非池模式下仍不做同账号重试，避免放大改动面。
	other := []byte(`{"type":"response.failed","response":{"error":{"code":"server_error"}}}`)
	require.False(t, isOpenAIUpstreamCapacityShedEvent(other))
	require.False(t, openAIStreamFailedEventRetryableOnSameAccount(nonPool, other, "boom"))
}

func TestOpenAIHTTPCapacityShedIsRequestScopedForOAuthAccounts(t *testing.T) {
	payload := []byte(`{"error":{"type":"server_error","message":"Our servers are currently overloaded. Please try again later."}}`)
	failoverErr := newOpenAIUpstreamFailoverError(
		http.StatusBadRequest,
		http.Header{"X-Request-Id": []string{"rid-http-capacity"}},
		payload,
		"Our servers are currently overloaded. Please try again later.",
		false,
	)

	require.True(t, failoverErr.RetryableOnSameAccount)
	require.True(t, failoverErr.RequestScopedTransient)

	repo := &capacityShedAccountRepoStub{}
	(&GatewayService{accountRepo: repo}).TempUnscheduleRetryableError(context.Background(), 1, failoverErr)
	require.Zero(t, repo.tempUnschedCalls)

	rateLimitService := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	gateway := &OpenAIGatewayService{rateLimitService: rateLimitService}
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	require.False(t, gateway.handleOpenAIAccountUpstreamError(
		context.Background(),
		account,
		http.StatusBadRequest,
		nil,
		payload,
		"gpt-5",
	))
	require.Zero(t, repo.tempUnschedCalls)
}

func TestOpenAICapacityShedHonorsRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name               string
		headers            http.Header
		body               string
		callerSameAccount  bool
		wantDelay          time.Duration
		wantUpstreamHint   time.Duration
		wantSameAccountTry bool
	}{
		{
			name: "missing retry-after keeps same-account retry",
			body: `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`,
			// NOTE(fork): fork 对容量降载保留 2s 驻留底线（见 TestCapacityShedRetryBudgetAndDwellAreConsistent）。
			wantDelay:          openAICapacityShedSameAccountRetryDelay,
			wantUpstreamHint:   0,
			wantSameAccountTry: true,
		},
		{
			name:               "http seconds within budget",
			headers:            http.Header{"Retry-After": []string{"6"}},
			wantDelay:          6 * time.Second,
			wantUpstreamHint:   6 * time.Second,
			wantSameAccountTry: true,
		},
		{
			name:               "http milliseconds within budget",
			headers:            http.Header{"Retry-After-Ms": []string{"6000"}},
			wantDelay:          6 * time.Second,
			wantUpstreamHint:   6 * time.Second,
			wantSameAccountTry: true,
		},
		{
			name:               "body seconds within budget",
			body:               `{"error":{"headers":{"retry-after":"7"},"message":"Our servers are currently overloaded. Please try again later."}}`,
			wantDelay:          7 * time.Second,
			wantUpstreamHint:   7 * time.Second,
			wantSameAccountTry: true,
		},
		{
			name:               "body milliseconds within budget",
			body:               `{"response":{"error":{"headers":{"retry-after-ms":"7000"},"message":"Our servers are currently overloaded. Please try again later."}}}`,
			wantDelay:          7 * time.Second,
			wantUpstreamHint:   7 * time.Second,
			wantSameAccountTry: true,
		},
		{
			name:               "exact max delay boundary still retries same account",
			headers:            http.Header{"Retry-After": []string{"8"}},
			wantDelay:          openAIRequestScopedRetryMaxDelay,
			wantUpstreamHint:   openAIRequestScopedRetryMaxDelay,
			wantSameAccountTry: true,
		},
		{
			name:               "long http retry-after skips non-pool same-account retry",
			headers:            http.Header{"Retry-After": []string{"60"}},
			wantDelay:          openAIRequestScopedRetryMaxDelay,
			wantUpstreamHint:   60 * time.Second,
			wantSameAccountTry: false,
		},
		{
			name:               "long event retry-after skips non-pool same-account retry",
			body:               `{"type":"error","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","headers":{"retry-after":"315"}}}`,
			wantDelay:          openAIRequestScopedRetryMaxDelay,
			wantUpstreamHint:   315 * time.Second,
			wantSameAccountTry: false,
		},
		{
			name:               "pool-mode caller retains bounded same-account retry on long hint",
			body:               `{"type":"error","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","headers":{"retry-after":"315"}}}`,
			callerSameAccount:  true,
			wantDelay:          openAIRequestScopedRetryMaxDelay,
			wantUpstreamHint:   315 * time.Second,
			wantSameAccountTry: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			failoverErr := newOpenAIUpstreamFailoverError(
				http.StatusServiceUnavailable,
				test.headers,
				[]byte(test.body),
				"Our servers are currently overloaded. Please try again later.",
				test.callerSameAccount,
			)
			require.True(t, failoverErr.RequestScopedTransient)
			require.Equal(t, test.wantDelay, failoverErr.SameAccountRetryDelay)
			require.Equal(t, test.wantUpstreamHint, failoverErr.UpstreamRetryAfter)
			require.Equal(t, test.wantSameAccountTry, failoverErr.RetryableOnSameAccount)
		})
	}
}

func TestOpenAIStreamCapacityShedLongRetryAfterSkipsSameAccountReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name            string
			retryAfter      string
			poolMode        bool
			wantSameAccount bool
			wantHint        time.Duration
		}{
			{name: "short_7s_oauth", retryAfter: "7", wantSameAccount: true, wantHint: 7 * time.Second},
			{name: "long_315s_oauth_switches", retryAfter: "315", wantSameAccount: false, wantHint: 315 * time.Second},
			{name: "long_315s_pool_keeps_retry", retryAfter: "315", poolMode: true, wantSameAccount: true, wantHint: 315 * time.Second},
		} {
			t.Run(fmt.Sprintf("passthrough=%t/%s", passthrough, tc.name), func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				stream := strings.Join([]string{
					"event: response.created",
					`data: {"type":"response.created","response":{"id":"resp_1"}}`,
					"",
					"event: error",
					fmt.Sprintf(`data: {"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","headers":{"retry-after":%q}}}`, tc.retryAfter),
					"",
				}, "\n")
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(stream)),
				}
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "acc"}
				if tc.poolMode {
					account.Type = AccountTypeAPIKey
					account.Credentials = map[string]any{"pool_mode": true}
				}
				var err error
				if passthrough {
					_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				} else {
					_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				}
				var failoverErr *UpstreamFailoverError
				require.ErrorAs(t, err, &failoverErr)
				require.True(t, failoverErr.RequestScopedTransient)
				require.Equal(t, tc.wantSameAccount, failoverErr.RetryableOnSameAccount)
				require.Equal(t, tc.wantHint, failoverErr.UpstreamRetryAfter)
			})
		}
	}
}

func TestOpenAIOAuth429WrappedCapacityShedLongRetryAfterSkipsDeadlineWindow(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{ID: 921, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	payload := []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"slow_down","message":"Our servers are currently overloaded. Please try again later.","headers":{"retry-after":"315"}}}`)
	err := svc.newOpenAIAccountFailoverError(account, http.StatusTooManyRequests, nil, payload, "Our servers are currently overloaded. Please try again later.", false, false)

	require.True(t, err.RequestScopedTransient)
	require.False(t, err.RetryableOnSameAccount)
	require.True(t, err.SameAccountRetryDeadline.IsZero())
	require.Equal(t, 315*time.Second, err.UpstreamRetryAfter)
}

// 上游降载的真实序列是「event: error → event: response.failed」。error 帧不算
// 客户端输出：若把它当首输出 flush，clientOutputStarted 被固化，随后的 failed
// 事件就进不了 pre-output failover 分支，只能把致命错误原样转发给客户端。
func TestOpenAIStreamErrorFrameDoesNotStartClientOutput(t *testing.T) {
	cases := []struct {
		data      string
		eventType string
		want      bool
	}{
		{`{"type":"error","error":{"code":"server_is_overloaded","message":"overloaded"}}`, "error", false},
		{`{"type":"error","error":{"code":"slow_down","message":"slow down"}}`, "error", false},
		{`{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"limited"}}`, "error", false},
		// 不可重试类错误帧维持原样转发（不进 failover），保留上游错误细节。
		{`{"type":"error","error":{"type":"invalid_request_error","code":"content_policy_violation","message":"blocked"}}`, "error", true},
		{`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"}}}`, "response.failed", false},
		{`{"type":"response.created","response":{"id":"resp_1"}}`, "response.created", false},
		{`{"type":"response.queued","response":{"id":"resp_1","status":"queued"}}`, "response.queued", false},
		{`{"type":"response.metadata","response_id":"resp_1","metadata":{"openai_chatgpt_moderation_metadata":{"prompt":{}}}}`, "response.metadata", false},
		{`{"type":"response.in_progress","response":{"id":"resp_1"}}`, "response.in_progress", false},
		// 中转网关自造的心跳事件（api.nexarelay.com 实测形态）不是客户端输出。
		{`{"type":"keepalive","sequence_number":2}`, "keepalive", false},
		{`{"type":"keepalive","sequence_number":2}`, "", false},
		{`{"type":"ping"}`, "ping", false},
		// ChatGPT Codex 后端在 created 之前推的元数据侧信道事件（抓包实测形态）。
		{`{"type":"codex.rate_limits","plan_type":"pro","rate_limits":{"allowed":true,"primary":{"used_percent":2}}}`, "codex.rate_limits", false},
		{`{"type":"codex.response.metadata","headers":{"x-codex-turn-state":"gAAAA"}}`, "codex.response.metadata", false},
		// 中转 pigcode.ai 在裸 error 之前推的审核元数据事件（抓包实测形态）。
		{`{"type":"response.metadata","metadata":{"moderation":{"is_blocked":false}},"generation":{},"tool_call":{}}`, "response.metadata", false},
		{`{"type":"keepalive"}`, "keepalive", false},
		{`{"type":"unknown_event"}`, "unknown_event", true},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`, "response.output_item.added", false},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","encrypted_content":"ciphertext"}}`, "response.output_item.added", true},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":""}}`, "response.reasoning_summary_part.added", false},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":"thinking"}}`, "response.reasoning_summary_part.added", true},
		{`{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`, "response.content_part.added", false},
		{`{"type":"response.output_text.delta","delta":"hi"}`, "response.output_text.delta", true},
		{`[DONE]`, "", true},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, openAIStreamDataStartsClientOutput(tc.data, tc.eventType), "data=%s type=%s", tc.data, tc.eventType)
	}
}

func TestOpenAIStreamMetadataAndKeepaliveBeforeOverloadFailOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	largeMetadata := strings.Repeat("x", 16*1024)
	stream := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1","metadata":{"padding":"` + largeMetadata + `"}}}`,
		"",
		"event: response.queued",
		`data: {"type":"response.queued","response":{"id":"resp_1","status":"queued"}}`,
		"",
		"event: response.metadata",
		`data: {"type":"response.metadata","response_id":"resp_1","metadata":{"openai_chatgpt_moderation_metadata":{"prompt":{}}}}`,
		"",
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`,
		"",
		"event: response.reasoning_summary_part.added",
		`data: {"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":""}}`,
		"",
		"event: keepalive",
		`data: {"type":"keepalive"}`,
		"",
		`data: {"type":"keepalive"}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"service_unavailable_error","message":"Our servers are currently overloaded. Please try again later."}}`,
		"",
	}, "\n")

	tests := []struct {
		name string
		run  func(*OpenAIGatewayService, *gin.Context, *http.Response, *Account) error
	}{
		{
			name: "native",
			run: func(svc *OpenAIGatewayService, c *gin.Context, resp *http.Response, account *Account) error {
				_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				return err
			},
		},
		{
			name: "passthrough",
			run: func(svc *OpenAIGatewayService, c *gin.Context, resp *http.Response, account *Account) error {
				_, err := svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(stream)),
				Header:     http.Header{"X-Request-Id": []string{"rid-message-only-overload"}},
			}
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "acc"}

			err := tt.run(svc, c, resp, account)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.True(t, failoverErr.RequestScopedTransient)
			require.Equal(t, http.StatusServiceUnavailable, failoverErr.ClientStatusCode)
			require.Contains(t, failoverErr.ClientMessage, "servers are currently overloaded")
			if tt.name == "native" {
				// Only the upstream keepalive events reach the client before first output.
				require.Equal(t, "event: keepalive\ndata: {\"type\":\"keepalive\"}\n\ndata: {\"type\":\"keepalive\"}\n\n", rec.Body.String())
				require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c))
				require.Empty(t, rec.Header().Get("X-Request-Id"))
				return
			}
			require.False(t, c.Writer.Written())
			require.Empty(t, rec.Body.String())
		})
	}
}

func TestOpenAIStreamEmptyContentBeforeFailureCanFailOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, payload := range []string{
		`{"type":"response.output_text.delta","delta":""}`,
		`{"type":"response.reasoning_summary_text.delta","delta":""}`,
		`{"type":"response.reasoning_text.delta","delta":""}`,
		`{"type":"response.function_call_arguments.delta","delta":""}`,
		`{"type":"response.custom_tool_call_input.delta","delta":""}`,
		`{"type":"response.output_text.done","text":""}`,
		`{"type":"response.reasoning_summary_text.done","text":""}`,
		`{"type":"response.reasoning_text.done","text":""}`,
		`{"type":"response.refusal.delta","delta":""}`,
		`{"type":"response.refusal.done","refusal":""}`,
		`{"type":"response.content_part.done","part":{"type":"output_text","text":""}}`,
		`{"type":"response.reasoning_summary_part.done","part":{"type":"summary_text","text":""}}`,
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", payload, passthrough), func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body: io.NopCloser(strings.NewReader("data: " + payload + "\n\n" +
						`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}}` + "\n\n")),
				}
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				var err error
				if passthrough {
					_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				} else {
					_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				}
				var failoverErr *UpstreamFailoverError
				require.ErrorAs(t, err, &failoverErr)
				require.True(t, failoverErr.RequestScopedTransient)
				require.Empty(t, rec.Body.String())
			})
		}
	}
}

func TestOpenAIStreamReplayBoundaryPreservesContentAndToolCompletion(t *testing.T) {
	for _, payload := range []string{
		`{"type":"response.output_text.delta","delta":" "}`,
		`{"type":"response.function_call_arguments.delta","delta":"{}"}`,
		`{"type":"response.custom_tool_call_input.delta","delta":"run"}`,
		`{"type":"response.function_call_arguments.done","arguments":""}`,
		`{"type":"response.custom_tool_call_input.done","input":""}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","arguments":""}}`,
		`{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"ciphertext"}}`,
		`{"type":"response.output_text.delta","delta":null}`,
		`{"type":"response.output_text.delta"}`,
		`{"type":"response.output_text.delta","delta":{}}`,
		`{"type":"response.new_kind.delta","delta":""}`,
	} {
		eventType := gjson.Get(payload, "type").String()
		require.True(t, openAIStreamDataStartsClientOutput(payload, eventType), payload)
	}
}

func TestOpenAIStreamKeepaliveOnlyFailureDoesNotRecordFirstToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, passthrough := range []bool{false, true} {
		name := "native"
		if passthrough {
			name = "passthrough"
		}
		t.Run(name, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{
				MaxLineSize: defaultMaxLineSize,
			}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body: io.NopCloser(strings.NewReader(strings.Join([]string{
					`data: {"type":"response.created","response":{"id":"resp_heartbeat"}}`,
					"",
					`data: {"type":"keepalive"}`,
					"",
					`data: {"type":"response.failed","response":{"id":"resp_heartbeat","status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}}`,
					"",
					"",
				}, "\n"))),
			}
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
			var err error
			if passthrough {
				var result *openaiStreamingResultPassthrough
				result, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				require.NotNil(t, result)
				require.Nil(t, result.firstTokenMs)
			} else {
				var result *openaiStreamingResult
				result, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
				require.NotNil(t, result)
				require.Nil(t, result.firstTokenMs)
			}
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.True(t, failoverErr.RequestScopedTransient)
			if !passthrough {
				// Only the upstream keepalive event reaches the client before first output.
				require.Equal(t, "data: {\"type\":\"keepalive\"}\n\n", rec.Body.String())
				require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c))
				return
			}
			require.Empty(t, rec.Body.String())
		})
	}
}

// 回归用例（真实上游降载序列）：created → in_progress → error 帧 → response.failed。
// 期望仍然走 pre-output failover（同账号重试 + 请求级瞬时标记），且不向客户端写出任何字节。
func TestOpenAIStreamCapacityShedErrorFramePrecedingFailedStillFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
	}
	svc := &OpenAIGatewayService{cfg: cfg}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			"event: response.created",
			`data: {"type":"response.created","response":{"id":"resp_1"},"sequence_number":0}`,
			"",
			"event: response.in_progress",
			`data: {"type":"response.in_progress","response":{"id":"resp_1"},"sequence_number":1}`,
			"",
			"event: error",
			`data: {"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."},"sequence_number":2}`,
			"",
			"event: response.failed",
			`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}},"sequence_number":3}`,
			"",
		}, "\n"))),
		Header: http.Header{"X-Request-Id": []string{"rid-shed-error-then-failed"}},
	}

	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "acc"}, time.Now(), "model", "model")
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.True(t, failoverErr.RetryableOnSameAccount)
	require.True(t, failoverErr.RequestScopedTransient)
	require.Less(t, OpenAICompactKeepaliveAdjustedWrittenSize(c), 0)
	require.Empty(t, rec.Body.String())
}

// 流中途（已有真实输出）降载时无法再 failover，此时必须把降载码改写为客户端
// 可重试的 server_error 再通过唯一 response.failed 终态转发——Codex 对
// server_is_overloaded/slow_down 判致命并终止会话，对其余错误码执行内置退避重试。
func TestOpenAIStreamCapacityShedAfterOutputRewritesCodeForClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logSink, restore := captureStructuredLog(t)
	defer restore()
	cfg := &config.Config{
		Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
	}
	svc := &OpenAIGatewayService{cfg: cfg}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			"event: response.created",
			`data: {"type":"response.created","response":{"id":"resp_1"}}`,
			"",
			"event: response.output_text.delta",
			`data: {"type":"response.output_text.delta","delta":"partial"}`,
			"",
			"event: error",
			`data: {"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."},"sequence_number":2}`,
			"",
			"event: response.failed",
			`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}},"sequence_number":3}`,
			"",
		}, "\n"))),
		Header: http.Header{"X-Request-Id": []string{"rid-shed-after-output"}},
	}

	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "acc"}, time.Now(), "model", "model")
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr))

	body := rec.Body.String()
	require.Contains(t, body, "partial")
	require.NotContains(t, body, "event: error")
	require.Equal(t, 1, strings.Count(body, "event: response.failed"))
	require.Equal(t, 1, strings.Count(body, `"code":"server_error"`))
	require.Contains(t, body, `"code":"server_error"`)
	require.NotContains(t, body, "server_is_overloaded")
	require.Contains(t, body, "Our servers are currently overloaded")
	require.True(t, logSink.ContainsMessage("gateway.failover_suppressed_after_semantic_output"))
	require.True(t, logSink.ContainsFieldValue("path", "native_sse"))
	require.True(t, logSink.ContainsFieldValue("upstream_request_id", "rid-shed-after-output"))
}

func TestOpenAIStreamProcessingFailureAfterOutputIsRecorded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stream := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_processing_failure"}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"partial"}`,
		"",
		"event: response.failed",
		`data: {"type":"response.failed","response":{"id":"resp_processing_failure","status":"failed","error":{"code":"server_error","message":"An error occurred while processing your request. Please include the request ID rid-processing-failure in your message."}}}`,
		"",
	}, "\n")

	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "passthrough"}[passthrough], func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(stream)),
				Header:     http.Header{"X-Request-Id": []string{"rid-processing-failure"}},
			}
			account := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "codex-account"}

			var err error
			if passthrough {
				_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-terra", "gpt-5.6-terra")
			} else {
				_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-terra", "gpt-5.6-terra")
			}

			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr))
			require.NotEmpty(t, rec.Body.String())
			require.Contains(t, rec.Body.String(), "response.failed")
			require.NotNil(t, c)
			rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, events)
			event := events[len(events)-1]
			require.Equal(t, "stream_failed_after_output", event.Kind)
			require.Equal(t, "rid-processing-failure", event.UpstreamRequestID)
			require.Contains(t, event.Message, "An error occurred while processing your request")
		})
	}
}

// 真实降载序列里上游可能只推 event: error 就直接断流。该帧在 Codex 账号上会被
// 抑制并在 EOF 合成 response.failed，在 API-key 账号上则原样转发；两种情况下
// 都必须留下 stream_failed_after_output 运维记录，且保留原始错误体。
func TestOpenAIStreamBareErrorAfterOutputIsRecorded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stream := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_bare_capacity"}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"partial"}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"invalid_request_error","message":"Selected model is at capacity. Please try a different model."},"sequence_number":2}`,
		"",
	}, "\n")

	tests := []struct {
		name             string
		passthrough      bool
		accountType      string
		wantsSynthesized bool
	}{
		{name: "native OAuth synthesizes terminal failure", accountType: AccountTypeOAuth, wantsSynthesized: true},
		{name: "passthrough OAuth synthesizes terminal failure", passthrough: true, accountType: AccountTypeOAuth, wantsSynthesized: true},
		// API-key accounts do not use the Codex terminal synthesis; the bare error
		// frame is forwarded as-is and has to be recorded when it is seen.
		{name: "native API key records forwarded error", accountType: AccountTypeAPIKey},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(stream)),
				Header:     http.Header{"X-Request-Id": []string{"rid-bare-capacity-after-output"}},
			}
			account := &Account{ID: 42, Platform: PlatformOpenAI, Type: tt.accountType, Name: "codex-account"}

			var err error
			if tt.passthrough {
				_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-terra", "gpt-5.6-terra")
			} else {
				_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-terra", "gpt-5.6-terra")
			}

			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr), "post-output failures must not fail over")
			body := rec.Body.String()
			require.Contains(t, body, "partial")
			if tt.wantsSynthesized {
				require.NotContains(t, body, "event: error")
				require.Equal(t, 1, strings.Count(body, "event: response.failed"))
			} else {
				require.Contains(t, body, "event: error")
				require.NotContains(t, body, "event: response.failed")
			}
			require.Contains(t, body, "Selected model is at capacity")

			rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.Len(t, events, 1, "one post-output failure must produce exactly one ops record")
			event := events[0]
			require.Equal(t, "stream_failed_after_output", event.Kind)
			require.Equal(t, "rid-bare-capacity-after-output", event.UpstreamRequestID)
			require.Equal(t, int64(42), event.AccountID)
			require.Equal(t, http.StatusBadGateway, event.UpstreamStatusCode)
			require.Contains(t, event.Message, "Selected model is at capacity")
		})
	}
}

// helper 单测：只有降载码被改写，其余错误码（尤其 rate_limit_exceeded，客户端
// 依赖其原码解析重试延时）必须原样保留。
func TestSanitizeOpenAICapacityShedErrorCodeForClient(t *testing.T) {
	cases := []struct {
		name           string
		payload        string
		wantChanged    bool
		wantContain    string
		wantNotContain []string
	}{
		{
			name:        "failed事件嵌套code改写",
			payload:     `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"overloaded"}}}`,
			wantChanged: true,
			wantContain: `"code":"server_error"`,
		},
		{
			name:        "error帧裸code改写",
			payload:     `{"type":"error","error":{"code":"slow_down","message":"slow down"}}`,
			wantChanged: true,
			wantContain: `"code":"server_error"`,
		},
		{
			name:        "failed事件只有过载文案时补充code",
			payload:     `{"type":"response.failed","response":{"error":{"message":"Our servers are currently overloaded. Please try again later."}}}`,
			wantChanged: true,
			wantContain: `"code":"server_error"`,
		},
		{
			name:        "error帧只有过载文案时补充code",
			payload:     `{"type":"error","error":{"message":"Server is overloaded. Please try again later."}}`,
			wantChanged: true,
			wantContain: `"code":"server_error"`,
		},
		{
			name:           "剥离error帧headers中的retry-after并清理空headers",
			payload:        `{"type":"error","error":{"code":"server_is_overloaded","headers":{"retry-after":"326","retry-after-ms":"326000"},"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error"},"sequence_number":3}`,
			wantChanged:    true,
			wantContain:    `"code":"server_error"`,
			wantNotContain: []string{`"retry-after"`, `"retry-after-ms"`, `"headers"`},
		},
		{
			name:           "上游中转已改写为server_error时仍剥离retry-after与直接重试延时字段",
			payload:        `{"type":"error","error":{"code":"server_error","headers":{"retry-after":"326","retry-after-ms":"326000","x-request-id":"req_123"},"retry_after":326,"resets_in_seconds":326,"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error"},"sequence_number":3}`,
			wantChanged:    true,
			wantContain:    `"x-request-id":"req_123"`,
			wantNotContain: []string{`"retry-after"`, `"retry-after-ms"`, `"retry_after"`, `"resets_in_seconds"`},
		},
		{
			name:           "rate_limit保留原码与retry-after",
			payload:        `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","headers":{"retry-after":"30"},"resets_in_seconds":30,"message":"try again in 30s"}}}`,
			wantChanged:    false,
			wantContain:    `"retry-after":"30"`,
			wantNotContain: nil,
		},
		{
			name:        "普通server_error不改写",
			payload:     `{"type":"response.failed","response":{"error":{"code":"server_error","message":"boom"}}}`,
			wantChanged: false,
			wantContain: `"code":"server_error"`,
		},
		{
			name:        "非JSON不改写",
			payload:     `not-json`,
			wantChanged: false,
			wantContain: `not-json`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := sanitizeOpenAICapacityShedErrorCodeForClient([]byte(tc.payload))
			require.Equal(t, tc.wantChanged, changed)
			require.Contains(t, string(out), tc.wantContain)
			if changed {
				require.NotContains(t, string(out), "server_is_overloaded")
				require.NotContains(t, string(out), "slow_down")
			}
			for _, forbidden := range tc.wantNotContain {
				require.NotContains(t, string(out), forbidden)
			}
		})
	}
}

// 出站身份的版本声明只能有一个来源：UA 的版本段、version 头、探针版本三处必须同源，
// 各自硬编码会漂移成互相矛盾的身份，而自相矛盾或陈旧的身份会被上游优先降载。
func TestCodexOutboundVersionHasSingleSource(t *testing.T) {
	require.True(t,
		strings.HasPrefix(codexCLIUserAgent, openai.CodexDefaultOriginator+"/"+codexCLIVersion+" "),
		"codexCLIUserAgent=%q 必须以 codexCLIVersion=%q 作为版本段", codexCLIUserAgent, codexCLIVersion,
	)
	require.GreaterOrEqual(t, CompareVersions(codexCLIVersion, codexUpstreamMinVersion), 0,
		"codexCLIVersion=%q 不得低于上游最低门槛 %q", codexCLIVersion, codexUpstreamMinVersion,
	)
}

// 生产回归（2026-09-16，GPT Pro 号池 apikey 中转 api.nexarelay.com）：抓包实测的
// 客户端字节序列是 created → in_progress → keepalive → keepalive → response.failed
// (server_error / overloaded)。中转的 keepalive 事件此前被当作语义输出，把暂存的
// 前导事件冲给客户端并提交流，随后的 failed 只能带内透传（该中转上 Codex 请求 0% 救回，
// ops_error_logs 里 attempts=1 / kind=stream_failed 的行全部来源于此）。
// 期望：两条路径都不向客户端写出任何字节，并抛出 pre-output failover 错误。
func TestOpenAIStreamRelayKeepaliveBeforeCapacityShedStillFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 中转会重新序列化 JSON（键按字母序、"type" 在最后），保持原样以覆盖事件类型只能从 data 推断的情况。
	stream := strings.Join([]string{
		"event: response.created",
		`data: {"response":{"created_at":1789546900,"id":"resp_1","object":"response","status":"in_progress"},"sequence_number":0,"type":"response.created"}`,
		"",
		"event: response.in_progress",
		`data: {"response":{"created_at":1789546900,"id":"resp_1","object":"response","status":"in_progress"},"sequence_number":1,"type":"response.in_progress"}`,
		"",
		"event: keepalive",
		`data: {"type":"keepalive","sequence_number":2}`,
		"",
		"event: keepalive",
		`data: {"type":"keepalive","sequence_number":3}`,
		"",
		"event: response.failed",
		`data: {"response":{"created_at":1789546900,"error":{"code":"server_error","message":"Our servers are currently overloaded. Please try again later."},"id":"resp_1","object":"response","status":"failed"},"sequence_number":5,"type":"response.failed"}`,
		"",
	}, "\n")

	tests := []struct {
		name string
		run  func(*OpenAIGatewayService, *gin.Context, *http.Response, *Account) error
	}{
		{
			name: "native",
			run: func(svc *OpenAIGatewayService, c *gin.Context, resp *http.Response, account *Account) error {
				_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "gpt-6-astra", "gpt-6-astra")
				return err
			},
		},
		{
			name: "passthrough",
			run: func(svc *OpenAIGatewayService, c *gin.Context, resp *http.Response, account *Account) error {
				_, err := svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "gpt-6-astra", "gpt-6-astra")
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(stream)),
				Header:     http.Header{"X-Request-Id": []string{"rid-relay-keepalive-shed"}},
			}
			// apikey 中转号：没有 OAuth 路径的裸 error 扣留逻辑，failover 只能靠 failed 事件本身。
			account := &Account{ID: 164, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Name: "relay"}

			err := tt.run(svc, c, resp, account)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.True(t, failoverErr.RequestScopedTransient)
			require.Equal(t, http.StatusServiceUnavailable, failoverErr.ClientStatusCode)
			// 生产默认开着 10s 的 ":" 注释心跳，Writer.Written() 可能为 true；真正的判据是
			// 扣除心跳字节后没有任何语义字节写出（与 handler 侧 openAIForwardMayFailover 同口径）。
			require.Less(t, OpenAICompactKeepaliveAdjustedWrittenSize(c), 0, "中转心跳不得提交响应，否则 failover 无法重放")
			// 0.2.22 起上游把 event: keepalive 改成 native 路径直通（字节只记成非语义输出，
			// 见 openai_gateway_stream_keepalive_forward_test.go）：客户端会看到心跳帧，但
			// created/in_progress/failed 这些生命周期事件仍然不得泄漏，failover 照旧重放
			// （OpenAICompactKeepaliveAdjustedWrittenSize < 0 就是这条判据）。
			body := rec.Body.String()
			require.NotContains(t, body, "response.created")
			require.NotContains(t, body, "response.in_progress")
			require.NotContains(t, body, "response.failed")
			if tt.name == "native" {
				require.Equal(t, 2, strings.Count(body, `"type":"keepalive"`), "两个上游心跳帧都应到达客户端：%q", body)
			} else {
				require.Empty(t, body, "passthrough 不直通心跳，暂存期必须零字节")
			}
		})
	}
}

// 正常流：codex.* 元数据与前导事件被暂存，首个可见输出到达时按原序一并送出；
// 0.2.22 起上游心跳在 native 路径直通（先于暂存事件到达客户端），passthrough 仍按暂存顺序回放。
func TestOpenAIStreamRelayKeepaliveIsReplayedOnFirstVisibleOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stream := strings.Join([]string{
		"event: codex.rate_limits",
		`data: {"type":"codex.rate_limits","rate_limits":{"allowed":true}}`,
		"",
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1"},"sequence_number":0}`,
		"",
		"event: keepalive",
		`data: {"type":"keepalive","sequence_number":1}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"hi","sequence_number":2}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":1}},"sequence_number":3}`,
		"",
	}, "\n")

	for _, path := range []string{"native", "passthrough"} {
		t.Run(path, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(stream)), Header: http.Header{}}
			account := &Account{ID: 164, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Name: "relay"}
			var err error
			if path == "native" {
				_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
			} else {
				_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
			}
			require.NoError(t, err)
			body := rec.Body.String()
			rateLimits := strings.Index(body, "event: codex.rate_limits")
			created := strings.Index(body, "event: response.created")
			keepalive := strings.Index(body, "event: keepalive")
			delta := strings.Index(body, "event: response.output_text.delta")
			require.GreaterOrEqual(t, rateLimits, 0, "codex.* 元数据事件必须原样回放给客户端")
			require.Greater(t, created, rateLimits)
			require.Greater(t, delta, created, "首个可见输出应在暂存事件之后")
			require.Equal(t, 1, strings.Count(body, "event: keepalive"), "心跳只能出现一次：%q", body)
			if path == "native" {
				require.Greater(t, created, keepalive, "native 路径心跳直通，先于暂存事件到达客户端")
			} else {
				require.Greater(t, keepalive, created, "passthrough 心跳随暂存事件按原序回放")
				require.Greater(t, delta, keepalive)
			}
			require.Contains(t, body, "event: response.completed")
		})
	}
}

// 生产回归（2026-09-16，抓包实测 OAuth 直连形态）：ChatGPT Codex 后端在 created 之前
// 先推 codex.rate_limits / codex.response.metadata，随后 created → in_progress →
// response.failed(server_is_overloaded)，全程 0.9s、零输出。此前 codex.* 被当作语义输出
// 提交流，OAuth 号上所有流内降载都丢失 failover。
func TestOpenAIStreamCodexMetadataEventsBeforeCapacityShedStillFailOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stream := strings.Join([]string{
		"event: codex.rate_limits",
		`data: {"type":"codex.rate_limits","plan_type":"self_serve_business_prolite","rate_limits":{"allowed":true,"limit_reached":false,"primary":{"used_percent":2,"window_minutes":10080}},"credits":{"has_credits":false}}`,
		"",
		"event: codex.response.metadata",
		`data: {"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"abc\"","x-codex-turn-state":"gAAAAABturnstate","x-codex-safety-buffering-enabled":"true"}}`,
		"",
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"},"sequence_number":0}`,
		"",
		"event: response.in_progress",
		`data: {"type":"response.in_progress","response":{"id":"resp_1","status":"in_progress"},"sequence_number":1}`,
		"",
		"event: response.failed",
		`data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}},"sequence_number":2}`,
		"",
	}, "\n")
	for _, path := range []string{"native", "passthrough"} {
		t.Run(path, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(stream)), Header: http.Header{"X-Request-Id": []string{"rid-codex-meta-shed"}}}
			account := &Account{ID: 206, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "oauth"}
			var err error
			if path == "native" {
				_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-sol", "gpt-5.6-sol")
			} else {
				_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-sol", "gpt-5.6-sol")
			}
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.True(t, failoverErr.RequestScopedTransient)
			require.Less(t, OpenAICompactKeepaliveAdjustedWrittenSize(c), 0, "codex.* 元数据事件不得提交响应")
			require.Empty(t, rec.Body.String())
		})
	}
}

// 生产回归（2026-09-16 第三次抓包，apikey 中转 pigcode.ai）：created → in_progress →
// response.metadata(审核分类元数据) → 裸 error("An error occurred while processing")，零输出。
// response.metadata 此前被当作语义输出提交流，之后的裸 error 只能带内透传。
func TestOpenAIStreamRelayResponseMetadataBeforeTransientErrorStillFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stream := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"},"sequence_number":0}`,
		"",
		"event: response.in_progress",
		`data: {"type":"response.in_progress","response":{"id":"resp_1","status":"in_progress"},"sequence_number":1}`,
		"",
		"event: response.metadata",
		`data: {"type":"response.metadata","metadata":{"moderation":{"results":[{"categories":{"S1":false,"V1":false},"is_blocked":false}]}},"generation":{},"tool_call":{},"tool_response":{}}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"code":"server_error","message":"An error occurred while processing your request. You can retry your request, or contact us through our help center at help.openai.com if the error persists. Please include the request ID 03a79833 in your message.","type":"server_error"},"sequence_number":2}`,
		"",
	}, "\n")
	for _, path := range []string{"native", "passthrough"} {
		t.Run(path, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(stream)), Header: http.Header{"X-Request-Id": []string{"rid-relay-metadata"}}}
			account := &Account{ID: 231, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Name: "relay"}
			var err error
			if path == "native" {
				_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-sol", "gpt-5.6-sol")
			} else {
				_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "gpt-5.6-sol", "gpt-5.6-sol")
			}
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			// 只钉「进 failover」：瞬时处理错误的同号重试资格取决于账号是否 pool_mode，
			// 与本用例要验证的前导事件分类无关。
			require.Less(t, OpenAICompactKeepaliveAdjustedWrittenSize(c), 0, "response.metadata 不得提交响应")
			require.Empty(t, rec.Body.String())
		})
	}
}
