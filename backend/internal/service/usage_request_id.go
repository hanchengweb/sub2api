package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// MaxUsageRequestIDBytes is the width of usage_logs.request_id (VARCHAR(128), migration 255).
// A longer value makes the usage_logs insert fail after the balance was already charged,
// so every key that reaches usage_logs must fit.
const MaxUsageRequestIDBytes = 128

// usageFailureLogger returns the logger for billing and usage_logs failures. It is a
// variable so tests can capture what is written.
var usageFailureLogger = logger.L

// ErrUsageLogRequestIDTooLong reports a usage_logs.request_id that would not fit the column.
var ErrUsageLogRequestIDTooLong = errors.New("usage log request_id exceeds the usage_logs.request_id column width")

// boundUsageRequestID returns id unchanged when it fits usage_logs.request_id and is valid
// text. Otherwise it returns a deterministic "<prefix>~<128-bit sha256 hex>" form of at most
// MaxUsageRequestIDBytes bytes: the same input always maps to the same key, so retries still
// hit the billing dedup row, and different inputs stay different.
//
// The gateway middleware already caps client keys at 96 bytes, so this only applies to keys
// taken from an upstream response header (OpenAI WebSocket mode) or similar sources the
// gateway does not control. Before migration 255 and this guard such a key was charged and
// then silently missing from usage_logs.
func boundUsageRequestID(id string) string {
	if len(id) <= MaxUsageRequestIDBytes && utf8.ValidString(id) && !strings.ContainsRune(id, 0) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "~" + hex.EncodeToString(sum[:16])
	prefix := strings.ReplaceAll(strings.ToValidUTF8(id, ""), "\x00", "")
	if keep := MaxUsageRequestIDBytes - len(suffix); len(prefix) > keep {
		prefix = prefix[:keep]
		for !utf8.ValidString(prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	return prefix + suffix
}

// reportUsageBillingFailure logs a failed billing attempt with the keys needed to find the
// request again. A fingerprint conflict means the same request key was already billed with a
// different payload: this call was neither charged nor written to usage_logs.
func reportUsageBillingFailure(ctx context.Context, component, requestID string, usageLog *UsageLog, err error) {
	if err == nil {
		return
	}
	var clientRequestID string
	if ctx != nil {
		clientRequestID, _ = ctx.Value(ctxkey.ClientRequestID).(string)
	}
	fields := []zap.Field{
		zap.String("component", component),
		zap.String("request_id", requestID),
		zap.String("client_request_id", strings.TrimSpace(clientRequestID)),
		zap.Error(err),
	}
	if usageLog != nil {
		fields = append(fields,
			zap.Int64("user_id", usageLog.UserID),
			zap.Int64("api_key_id", usageLog.APIKeyID),
			zap.Int64("account_id", usageLog.AccountID),
			zap.String("model", usageLog.Model),
			zap.Int("input_tokens", usageLog.InputTokens),
			zap.Int("output_tokens", usageLog.OutputTokens),
			zap.Int("cache_read_tokens", usageLog.CacheReadTokens),
			zap.Float64("actual_cost", usageLog.ActualCost),
		)
	}
	if errors.Is(err, ErrUsageBillingRequestConflict) {
		usageFailureLogger().Error("usage_billing.request_conflict_not_billed", fields...)
		return
	}
	usageFailureLogger().Error("usage_billing.apply_failed", fields...)
}

// usageLogRequestIDFields identifies a usage log in error output without dumping the whole record.
func usageLogRequestIDFields(usageLog *UsageLog) []zap.Field {
	if usageLog == nil {
		return nil
	}
	return []zap.Field{
		zap.String("request_id", usageLog.RequestID),
		zap.Int("request_id_bytes", len(usageLog.RequestID)),
		zap.Int64("user_id", usageLog.UserID),
		zap.Int64("api_key_id", usageLog.APIKeyID),
		zap.Int64("account_id", usageLog.AccountID),
		zap.String("model", usageLog.Model),
		zap.Float64("actual_cost", usageLog.ActualCost),
	}
}

// CheckUsageLogRequestID returns ErrUsageLogRequestIDTooLong, wrapped with the key and its
// size, when requestID cannot be stored in usage_logs.request_id.
func CheckUsageLogRequestID(requestID string) error {
	if len(requestID) <= MaxUsageRequestIDBytes {
		return nil
	}
	// Only a prefix is echoed: the value may come from an upstream header of any size.
	prefix := requestID[:64]
	for !utf8.ValidString(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return fmt.Errorf("%w: %d bytes (max %d), starts with %q", ErrUsageLogRequestIDTooLong, len(requestID), MaxUsageRequestIDBytes, prefix)
}
