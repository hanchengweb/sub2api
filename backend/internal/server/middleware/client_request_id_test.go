package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestClientRequestIDGeneratesAndExposesID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ClientRequestID())
	router.GET("/", func(c *gin.Context) {
		value, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
		c.String(http.StatusOK, value)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.NotEmpty(t, w.Body.String())
	require.Equal(t, w.Body.String(), w.Header().Get(clientRequestIDHeader))
}

func TestClientRequestIDBoundsExistingContextID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ClientRequestID())
	router.GET("/", func(c *gin.Context) {
		value, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
		c.String(http.StatusOK, value)
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxkey.ClientRequestID, strings.Repeat("x", 200)))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Len(t, w.Body.String(), 36)
	require.NotEqual(t, strings.Repeat("x", maxPersistentRequestIDBytes), w.Body.String())
	require.Equal(t, w.Body.String(), w.Header().Get(clientRequestIDHeader))
}

func TestClientRequestIDPreservesExistingContextID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ClientRequestID())
	router.GET("/", func(c *gin.Context) {
		value, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
		c.String(http.StatusOK, value)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxkey.ClientRequestID, "existing-client-request-id"))
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "existing-client-request-id", w.Body.String())
	require.Equal(t, "existing-client-request-id", w.Header().Get(clientRequestIDHeader))
}

func TestClientRequestIDPreservesValidIncomingHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ClientRequestID())
	router.GET("/", func(c *gin.Context) {
		value, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
		c.String(http.StatusOK, value)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(clientRequestIDHeader, "wxm-correlation-123")
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "wxm-correlation-123", w.Body.String())
	require.Equal(t, "wxm-correlation-123", w.Header().Get(clientRequestIDHeader))
}

func clientRequestIDEcho() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ClientRequestID())
	router.GET("/", func(c *gin.Context) {
		value, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
		c.String(http.StatusOK, value)
	})
	return router
}

// The billing key is "client:" + this value and must fit usage_logs.request_id VARCHAR(128).
func TestClientRequestIDLimitLeavesRoomForBillingPrefix(t *testing.T) {
	require.Equal(t, 96, maxPersistentRequestIDBytes)
	require.LessOrEqual(t, len("client:")+maxPersistentRequestIDBytes, 128)
	require.LessOrEqual(t, len("local:")+maxPersistentRequestIDBytes, 128)
}

// 65 and 71 bytes are the sizes of the tenant's real keys ("wxm:" + 60-byte reservation
// key + prefix overhead) that overflowed the old 64-byte column; 96 is the new limit.
func TestClientRequestIDKeepsKeysUpToTheLimit(t *testing.T) {
	for _, n := range []int{64, 65, 71, 96} {
		key := strings.Repeat("k", n)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(clientRequestIDHeader, key)
		clientRequestIDEcho().ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, key, w.Body.String(), "length %d must be preserved", n)
		require.Equal(t, key, w.Header().Get(clientRequestIDHeader), "length %d", n)
	}
}

// Over the limit the key is neither rejected nor truncated: the request is served under a
// server-generated UUID and the replacement is logged, not silent.
func TestClientRequestIDReplacesKeysOverTheLimitAndLogsIt(t *testing.T) {
	for _, n := range []int{97, 200} {
		key := strings.Repeat("k", n)
		core, logs := observer.New(zap.WarnLevel)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(clientRequestIDHeader, key)
		req = req.WithContext(logger.IntoContext(req.Context(), zap.New(core)))
		clientRequestIDEcho().ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "an over-long key must not reject the request")
		require.Len(t, w.Body.String(), 36, "length %d is replaced by a generated UUID", n)
		require.NotContains(t, w.Body.String(), "kkkk")
		require.Equal(t, w.Body.String(), w.Header().Get(clientRequestIDHeader))

		entries := logs.FilterMessage("client_request_id.replaced").All()
		require.Len(t, entries, 1, "length %d", n)
		fields := entries[0].ContextMap()
		require.EqualValues(t, n, fields["length"])
		require.EqualValues(t, 96, fields["max_bytes"])
		require.Equal(t, w.Body.String(), fields["replacement_client_request_id"])
		require.Len(t, fields["prefix"], 32, "only a short prefix of the value is logged")
	}
}

func TestClientRequestIDDoesNotWarnForMissingHeader(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(logger.IntoContext(req.Context(), zap.New(core)))
	clientRequestIDEcho().ServeHTTP(w, req)

	require.Len(t, w.Body.String(), 36)
	require.Zero(t, logs.Len())
}
