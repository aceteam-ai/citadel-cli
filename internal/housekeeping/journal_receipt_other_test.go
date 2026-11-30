//go:build !linux && !darwin

package housekeeping

import (
	"strings"
	"testing"
)

func TestJournalReceiptUnsupportedPlatform(t *testing.T) {
	if _, err := ReadJournalReceipt(t.TempDir(), strings.Repeat("a", 32)); err != ErrJournalUnsupported {
		t.Fatal("unsupported platform did not refuse", err)
	}
}
