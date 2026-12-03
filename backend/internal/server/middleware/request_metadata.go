package middleware

import (
	"strings"
	"unicode/utf8"
)

const (
	// maxPersistentRequestIDBytes bounds X-Request-ID and X-Client-Request-ID.
	// The billing key is "client:" (7 bytes) + this value, and usage_logs.request_id,
	// media_task_charges.request_id and ops_error_logs.request_id/client_request_id
	// are VARCHAR(128) (migration 255): 96 + 7 = 103 leaves headroom under 128.
	// Raising this limit requires widening those columns first.
	maxPersistentRequestIDBytes = 96
	maxPersistentUserAgentBytes = 512
)

// normalizePersistentText bounds attacker-controlled metadata before it reaches
// logs or database columns while preserving valid UTF-8 content.
func normalizePersistentText(value string, maxBytes int) string {
	value = strings.TrimSpace(strings.ToValidUTF8(value, ""))
	if maxBytes <= 0 || len(value) <= maxBytes {
		return value
	}
	value = value[:maxBytes]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func normalizeCorrelationID(value string) (string, bool) {
	value = strings.TrimSpace(strings.ToValidUTF8(value, ""))
	return value, value != "" && len(value) <= maxPersistentRequestIDBytes
}
