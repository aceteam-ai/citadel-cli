package worklock

import "testing"

// TestPaddedRecordDecodesFromEitherOffset pins the #1875 layout: a reader that
// can read byte 0 decodes the padded record as before, and one that cannot
// (Windows, while the holder locks byte 0) decodes it from offset 1.
func TestPaddedRecordDecodesFromEitherOffset(t *testing.T) {
	rec := lockRecord{PID: 4242, StartUnix: 1700000000, Version: "2.75.0"}
	data := encodePaddedRecord(rec)
	if data[0] != recordPad {
		t.Fatalf("byte 0 = %q, want the pad", data[0])
	}
	if got := decodeRecord(data); got != rec {
		t.Fatalf("decodeRecord(padded) = %+v, want %+v", got, rec)
	}
	if got := decodeRecordAfterPad(data[1:]); got != rec {
		t.Fatalf("decodeRecordAfterPad(padded[1:]) = %+v, want %+v", got, rec)
	}
}

// TestDecodeRecordAfterPadOlderHolder covers a holder from a build that wrote
// its record at offset 0: the unreadable byte is the record's '{', and the rest
// is still decoded.
func TestDecodeRecordAfterPadOlderHolder(t *testing.T) {
	rec := lockRecord{PID: 4242, StartUnix: 1700000000, Version: "2.75.0"}
	data := encodeRecord(rec)
	if got := decodeRecordAfterPad(data[1:]); got != rec {
		t.Fatalf("decodeRecordAfterPad(old[1:]) = %+v, want %+v", got, rec)
	}
}

// TestDecodeRecordAfterPadRefusesGuesses pins that a truncated bare-PID line or
// garbage never yields a PID: a wrong holder PID is worse than none.
func TestDecodeRecordAfterPadRefusesGuesses(t *testing.T) {
	for _, in := range []string{"", "2345\n", "garbage", `"pid":`, "  \n"} {
		if got := decodeRecordAfterPad([]byte(in)); got.PID != 0 {
			t.Fatalf("decodeRecordAfterPad(%q) = %+v, want no PID", in, got)
		}
	}
}
