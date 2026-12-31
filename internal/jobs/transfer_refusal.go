package jobs

import (
	"errors"
	"strings"
)

// TerminalTransferRefusal identifies static transfer refusals that cannot be
// fixed by redelivering the same job. Transient I/O and cancellation remain
// retryable. The reason is a fixed code, never payload or transport text.
func TerminalTransferRefusal(err error) (string, bool) {
	var refusal interface{ transferRefusalReason() string }
	if !errors.As(err, &refusal) {
		return "", false
	}
	reason := refusal.transferRefusalReason()
	// Every FILE_WRITE_CHUNK refusal is terminal: any chunk can be resent
	// safely, so the sender decides, and must hear the reason right away.
	var chunk *fileWriteChunkError
	if errors.As(err, &chunk) {
		return reason, true
	}
	if strings.HasPrefix(reason, "invalid_") {
		return reason, true
	}
	switch reason {
	case "destination_exists", "size_exceeded", "size_mismatch", "sha256_mismatch", "files_disabled", "untrusted_origin", "redirect_refused", "insufficient_space", "progress_timeout":
		return reason, true
	default:
		return "", false
	}
}
