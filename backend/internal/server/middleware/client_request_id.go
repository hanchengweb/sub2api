package middleware

import (
	"context"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const clientRequestIDHeader = "X-Client-Request-ID"

// ClientRequestID ensures every request has a unique client_request_id in request.Context().
//
// This is used by the Ops monitoring module for end-to-end request correlation, and
// the billing request key ("client:" + this value) is derived from it.
//
// A client-supplied value that is empty or longer than maxPersistentRequestIDBytes is
// neither rejected nor truncated: it is ignored and replaced by a server-generated
// UUID (returned in the X-Client-Request-ID response header). The request is still
// served and billed, under the generated key. The replacement is logged at WARN level
// so that an over-long key is visible instead of silently losing correlation.
func ClientRequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request == nil {
			c.Next()
			return
		}

		if v, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string); strings.TrimSpace(v) != "" {
			original := v
			var valid bool
			v, valid = normalizeCorrelationID(v)
			if !valid {
				v = uuid.New().String()
				warnClientRequestIDReplaced(c.Request.Context(), original, v)
			}
			c.Header(clientRequestIDHeader, v)
			ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, v)
			c.Request = c.Request.WithContext(ctx)
			c.Next()
			return
		}

		incoming := strings.TrimSpace(c.GetHeader(clientRequestIDHeader))
		if incoming != "" {
			if id, valid := normalizeCorrelationID(incoming); valid {
				c.Header(clientRequestIDHeader, id)
				ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, id)
				requestLogger := logger.FromContext(ctx).With(zap.String("client_request_id", id))
				ctx = logger.IntoContext(ctx, requestLogger)
				c.Request = c.Request.WithContext(ctx)
				c.Next()
				return
			}
		}

		id := uuid.New().String()
		if incoming != "" {
			warnClientRequestIDReplaced(c.Request.Context(), incoming, id)
		}
		c.Header(clientRequestIDHeader, id)
		ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, id)
		requestLogger := logger.FromContext(ctx).With(zap.String("client_request_id", strings.TrimSpace(id)))
		ctx = logger.IntoContext(ctx, requestLogger)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// warnClientRequestIDReplaced records that a client-supplied correlation ID was not
// usable and was replaced. Only the length and a short prefix are logged: the value
// is attacker-controlled and may be as large as the HTTP header limit.
func warnClientRequestIDReplaced(ctx context.Context, original, replacement string) {
	logger.FromContext(ctx).Warn("client_request_id.replaced",
		zap.String("reason", "empty_or_over_limit"),
		zap.Int("length", len(strings.TrimSpace(original))),
		zap.Int("max_bytes", maxPersistentRequestIDBytes),
		zap.String("prefix", normalizePersistentText(original, 32)),
		zap.String("replacement_client_request_id", replacement),
	)
}
