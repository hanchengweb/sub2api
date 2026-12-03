//go:build unit

package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// requestKeyOfLength builds a client key of exactly n bytes, like the tenant's
// "teaching-job:<uuid36>:<nonce10>" (60 bytes + "wxm:" = 64+) keys.
func requestKeyOfLength(n int) string {
	const stem = "wxm:teaching-job:0123456789abcdef0123456789abcdef0123:"
	return strings.Repeat(stem, n/len(stem)+1)[:n]
}

func captureUsageFailureLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	previous := usageFailureLogger
	usageFailureLogger = func() *zap.Logger { return zap.New(core) }
	t.Cleanup(func() { usageFailureLogger = previous })
	return logs
}

func logFields(entry observer.LoggedEntry) map[string]any {
	return entry.ContextMap()
}

func TestBoundUsageRequestID(t *testing.T) {
	t.Run("keeps every key that fits", func(t *testing.T) {
		for _, n := range []int{1, 64, 65, 71, 103, MaxUsageRequestIDBytes} {
			id := requestKeyOfLength(n)
			require.Equal(t, id, boundUsageRequestID(id), "length %d", n)
		}
	})

	t.Run("shortens deterministically and keeps distinct inputs distinct", func(t *testing.T) {
		a := requestKeyOfLength(MaxUsageRequestIDBytes + 1)
		b := a + "x"
		boundedA, boundedB := boundUsageRequestID(a), boundUsageRequestID(b)
		require.LessOrEqual(t, len(boundedA), MaxUsageRequestIDBytes)
		require.LessOrEqual(t, len(boundedB), MaxUsageRequestIDBytes)
		require.Equal(t, boundedA, boundUsageRequestID(a), "a retry must map to the same billing key")
		require.NotEqual(t, boundedA, boundedB)
		require.NoError(t, CheckUsageLogRequestID(boundedA))
	})

	t.Run("never splits a multi-byte character", func(t *testing.T) {
		id := strings.Repeat("计", 80) // 240 bytes
		bounded := boundUsageRequestID(id)
		require.LessOrEqual(t, len(bounded), MaxUsageRequestIDBytes)
		require.True(t, utf8.ValidString(bounded))
	})

	t.Run("removes bytes PostgreSQL text columns reject", func(t *testing.T) {
		bounded := boundUsageRequestID("req_\x00abc\xff")
		require.True(t, utf8.ValidString(bounded))
		require.NotContains(t, bounded, "\x00")
		require.NotEqual(t, bounded, boundUsageRequestID("req_\x00abc\xfe"))
	})
}

func TestCheckUsageLogRequestID(t *testing.T) {
	require.NoError(t, CheckUsageLogRequestID(requestKeyOfLength(MaxUsageRequestIDBytes)))

	err := CheckUsageLogRequestID(requestKeyOfLength(MaxUsageRequestIDBytes + 1))
	require.ErrorIs(t, err, ErrUsageLogRequestIDTooLong)
	require.Contains(t, err.Error(), "129 bytes")

	huge := CheckUsageLogRequestID(strings.Repeat("z", 100000))
	require.ErrorIs(t, huge, ErrUsageLogRequestIDTooLong)
	require.Less(t, len(huge.Error()), 300, "the error must not echo an unbounded key")
}

// X-Client-Request-ID values of 65, 71 and 96 bytes (the gateway limit) must be billed
// and logged under one identical, complete key. 65 and 71 bytes were the sizes that used
// to overflow VARCHAR(64) once the 7-byte "client:" prefix was added.
func TestGatewayServiceRecordUsage_KeepsClientKeysUpToGatewayLimit(t *testing.T) {
	for _, n := range []int{65, 71, 96} {
		clientKey := requestKeyOfLength(n)
		usageRepo := &openAIRecordUsageLogRepoStub{}
		billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
		svc := newGatewayRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})

		ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, clientKey)
		err := svc.RecordUsage(ctx, &RecordUsageInput{
			Result:  &ForwardResult{RequestID: "upstream-ignored", Usage: ClaudeUsage{InputTokens: 10, OutputTokens: 6}, Model: "claude-sonnet-4", Duration: time.Second},
			APIKey:  &APIKey{ID: 506},
			User:    &User{ID: 606},
			Account: &Account{ID: 706},
		})

		require.NoError(t, err, "length %d", n)
		require.Equal(t, "client:"+clientKey, billingRepo.lastCmd.RequestID, "length %d", n)
		require.Equal(t, billingRepo.lastCmd.RequestID, usageRepo.lastLog.RequestID, "billing and usage_logs must share one key (length %d)", n)
		require.NoError(t, CheckUsageLogRequestID(usageRepo.lastLog.RequestID), "length %d must fit usage_logs.request_id", n)
	}
}

func TestOpenAIGatewayServiceRecordUsage_KeepsClientKeysUpToGatewayLimit(t *testing.T) {
	for _, n := range []int{65, 71, 96} {
		clientKey := requestKeyOfLength(n)
		usageRepo := &openAIRecordUsageLogRepoStub{}
		billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
		svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)

		ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, clientKey)
		err := svc.RecordUsage(ctx, &OpenAIRecordUsageInput{
			Result:  &OpenAIForwardResult{RequestID: "upstream-ignored", Usage: OpenAIUsage{InputTokens: 8, OutputTokens: 4}, Model: "gpt-5.1", Duration: time.Second},
			APIKey:  &APIKey{ID: 10049},
			User:    &User{ID: 20049},
			Account: &Account{ID: 30049},
		})

		require.NoError(t, err, "length %d", n)
		require.Equal(t, "client:"+clientKey, billingRepo.lastCmd.RequestID, "length %d", n)
		require.Equal(t, billingRepo.lastCmd.RequestID, usageRepo.lastLog.RequestID, "length %d", n)
		require.NoError(t, CheckUsageLogRequestID(usageRepo.lastLog.RequestID), "length %d", n)
	}
}

// An upstream-provided key (OpenAI WebSocket mode) is not bounded by the gateway middleware.
func TestOpenAIGatewayServiceRecordUsage_WSModeBoundsOverlongUpstreamRequestID(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{}
	billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)

	upstreamKey := "resp_" + strings.Repeat("a", 300)
	err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result:  &OpenAIForwardResult{RequestID: upstreamKey, OpenAIWSMode: true, Usage: OpenAIUsage{InputTokens: 8, OutputTokens: 4}, Model: "gpt-5.1", Duration: time.Second},
		APIKey:  &APIKey{ID: 10051},
		User:    &User{ID: 20051},
		Account: &Account{ID: 30051},
	})

	require.NoError(t, err)
	require.Equal(t, boundUsageRequestID(upstreamKey), billingRepo.lastCmd.RequestID)
	require.Equal(t, billingRepo.lastCmd.RequestID, usageRepo.lastLog.RequestID)
	require.LessOrEqual(t, len(usageRepo.lastLog.RequestID), MaxUsageRequestIDBytes)
}

// The dedup rule is unchanged: a request key that was already billed with a different
// payload is not billed again and writes no usage log. What changed is that the refusal
// is now logged with the keys needed to find the request, not as an anonymous error.
func TestGatewayServiceRecordUsage_ConflictStaysUnbilledAndIsLoggedWithKeys(t *testing.T) {
	logs := captureUsageFailureLogs(t)
	usageRepo := &openAIRecordUsageLogRepoStub{}
	billingRepo := &openAIRecordUsageBillingRepoStub{err: ErrUsageBillingRequestConflict}
	svc := newGatewayRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})

	clientKey := requestKeyOfLength(71)
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, clientKey)
	err := svc.RecordUsage(ctx, &RecordUsageInput{
		Result:  &ForwardResult{Usage: ClaudeUsage{InputTokens: 10, OutputTokens: 6}, Model: "claude-sonnet-4", Duration: time.Second},
		APIKey:  &APIKey{ID: 506},
		User:    &User{ID: 606},
		Account: &Account{ID: 706},
	})

	require.ErrorIs(t, err, ErrUsageBillingRequestConflict)
	require.Zero(t, usageRepo.calls, "a conflicting request must not write a usage log")

	entries := logs.FilterMessage("usage_billing.request_conflict_not_billed").All()
	require.Len(t, entries, 1)
	fields := logFields(entries[0])
	require.Equal(t, "client:"+clientKey, fields["request_id"])
	require.Equal(t, clientKey, fields["client_request_id"])
	require.EqualValues(t, 606, fields["user_id"])
	require.EqualValues(t, 506, fields["api_key_id"])
	require.EqualValues(t, 10, fields["input_tokens"])
	require.EqualValues(t, 6, fields["output_tokens"])
}

func TestOpenAIGatewayServiceRecordUsage_ConflictStaysUnbilledAndIsLoggedWithKeys(t *testing.T) {
	logs := captureUsageFailureLogs(t)
	usageRepo := &openAIRecordUsageLogRepoStub{}
	billingRepo := &openAIRecordUsageBillingRepoStub{err: ErrUsageBillingRequestConflict}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)

	clientKey := requestKeyOfLength(65)
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, clientKey)
	err := svc.RecordUsage(ctx, &OpenAIRecordUsageInput{
		Result:  &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 8, OutputTokens: 4}, Model: "gpt-5.1", Duration: time.Second},
		APIKey:  &APIKey{ID: 10049},
		User:    &User{ID: 20049},
		Account: &Account{ID: 30049},
	})

	require.ErrorIs(t, err, ErrUsageBillingRequestConflict)
	require.Zero(t, usageRepo.calls)

	entries := logs.FilterMessage("usage_billing.request_conflict_not_billed").All()
	require.Len(t, entries, 1)
	fields := logFields(entries[0])
	require.Equal(t, "client:"+clientKey, fields["request_id"])
	require.Equal(t, clientKey, fields["client_request_id"])
}

func TestGatewayServiceRecordUsage_OtherBillingFailuresAreLoggedToo(t *testing.T) {
	logs := captureUsageFailureLogs(t)
	billingRepo := &openAIRecordUsageBillingRepoStub{err: errors.New("pq: value too long for type character varying(255)")}
	svc := newGatewayRecordUsageServiceWithBillingRepoForTest(&openAIRecordUsageLogRepoStub{}, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})

	err := svc.RecordUsage(context.Background(), &RecordUsageInput{
		Result:  &ForwardResult{RequestID: "up-1", Usage: ClaudeUsage{InputTokens: 1, OutputTokens: 1}, Model: "claude-sonnet-4", Duration: time.Second},
		APIKey:  &APIKey{ID: 1},
		User:    &User{ID: 2},
		Account: &Account{ID: 3},
	})

	require.Error(t, err)
	require.Len(t, logs.FilterMessage("usage_billing.apply_failed").All(), 1)
}

// The usage_logs insert happens after billing succeeded, so a failure there is a charge
// without a row. It must be logged with the key, not just the database error text.
func TestWriteUsageLogBestEffort_FailureNamesTheRequestKey(t *testing.T) {
	logs := captureUsageFailureLogs(t)
	repo := &openAIRecordUsageLogRepoStub{err: errors.New("pq: value too long for type character varying(64)")}
	usageLog := &UsageLog{UserID: 9, APIKeyID: 8, AccountID: 7, RequestID: "client:" + requestKeyOfLength(71), Model: "gpt-5.1", ActualCost: 0.25}

	writeUsageLogBestEffort(context.Background(), repo, usageLog, "service.test")

	entries := logs.FilterMessage("usage_log.create_failed").All()
	require.Len(t, entries, 1)
	fields := logFields(entries[0])
	require.Equal(t, usageLog.RequestID, fields["request_id"])
	require.EqualValues(t, len(usageLog.RequestID), fields["request_id_bytes"])
	require.EqualValues(t, 9, fields["user_id"])
	require.EqualValues(t, 8, fields["api_key_id"])
	require.Equal(t, 0.25, fields["actual_cost"])
	require.Contains(t, fields["error"], "value too long")
}
