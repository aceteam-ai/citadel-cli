package jobs

import (
	"errors"
	"testing"
)

func TestTerminalTransferRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"object_invalid", objectPullRefusal("invalid_url"), "invalid_url"},
		{"object_size", objectPullRefusal("size_exceeded"), "size_exceeded"},
		{"object_exists", objectPullRefusal("destination_exists"), "destination_exists"},
		{"object_space", objectPullRefusal("insufficient_space"), "insufficient_space"},
		{"object_progress_timeout", objectPullRefusal("progress_timeout"), "progress_timeout"},
		{"object_permission", objectPullRefusal("files_disabled"), "files_disabled"},
		{"fetch_invalid", fileFetchRefusal("invalid_capability"), "invalid_capability"},
		{"fetch_exists", fileFetchRefusal("destination_exists"), "destination_exists"},
		{"fetch_hash", fileFetchRefusal("sha256_mismatch"), "sha256_mismatch"},
		{"fetch_permission", fileFetchRefusal("files_disabled"), "files_disabled"},
		{"object_transient", objectPullRefusal("transfer_failed"), ""},
		{"fetch_transient", fileFetchRefusal("write_failed"), ""},
		{"unrelated", errors.New("invalid_url"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, terminal := TerminalTransferRefusal(tc.err)
			if reason != tc.want || terminal != (tc.want != "") {
				t.Fatalf("reason=%q terminal=%t, want %q", reason, terminal, tc.want)
			}
		})
	}
}
