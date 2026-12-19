//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIHandleFailoverExhausted_WAFBlocked400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	h := &OpenAIGatewayHandler{}
	failoverErr := &service.UpstreamFailoverError{
		StatusCode:   http.StatusBadRequest,
		ResponseBody: []byte(`{"error":{"code":"waf_blocked","message":"请求已被上游防火墙拦截。","type":"invalid_request_error"}}`),
	}

	h.handleFailoverExhausted(c, failoverErr, false)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var resp struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "invalid_request_error", resp.Error.Type)
	require.Equal(t, "waf_blocked", resp.Error.Code)
	require.Equal(t, "请求已被上游防火墙拦截。", resp.Error.Message)

	t.Run("empty message falls back cleanly", func(t *testing.T) {
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		h.handleFailoverExhausted(c2, &service.UpstreamFailoverError{
			StatusCode:   http.StatusBadRequest,
			ResponseBody: []byte(`{"error":{"code":"waf_blocked"}}`),
		}, false)
		require.Equal(t, http.StatusBadRequest, rec2.Code)
		require.Contains(t, rec2.Body.String(), "Upstream firewall blocked the request")
	})

	t.Run("streaming started writes SSE error event", func(t *testing.T) {
		rec3 := httptest.NewRecorder()
		c3, _ := gin.CreateTestContext(rec3)
		c3.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		h.handleFailoverExhausted(c3, failoverErr, true)
		require.Contains(t, rec3.Body.String(), `"code":"waf_blocked"`)
	})
}
