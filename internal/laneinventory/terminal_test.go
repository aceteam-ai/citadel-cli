package laneinventory

import (
	"context"
	"testing"
)

func TestStatTTYReadsAfterLastParen(t *testing.T) {
	// pts/7 is major 136 minor 7; tty_nr = 136<<8 | 7 = 34823.
	dev, ok, err := statTTY([]byte("42 (a) b ) 34823 9) S 1 42 42 34823 42 4194560 0 0"))
	if err != nil || !ok || dev != (ttyDevice{major: 136, minor: 7}) {
		t.Fatalf("name with parens and numbers misread: %+v %v %v", dev, ok, err)
	}
	if _, ok, err := statTTY([]byte("1 (init) S 0 1 1 0 -1")); err != nil || ok {
		t.Fatal("tty_nr 0 must report no terminal")
	}
	for _, raw := range []string{"", "1 init S 0 1 1 0", "1 (x) S 0 1", "1 (x) S 0 1 1 -5", "1 (x) S 0 1 1 nope"} {
		if _, _, err := statTTY([]byte(raw)); err == nil {
			t.Fatalf("malformed stat accepted: %q", raw)
		}
	}
}

func TestDecodeTTYNr(t *testing.T) {
	cases := []struct {
		nr   uint32
		want ttyDevice
	}{
		{4<<8 | 1, ttyDevice{4, 1}},
		{136<<8 | 7, ttyDevice{136, 7}},
		// Minor 300 spills into bits 20+: (300 & 0xff) | (136 << 8) | ((300 &^ 0xff) << 12).
		{(300 & 0xff) | 136<<8 | (300&^0xff)<<12, ttyDevice{136, 300}},
	}
	for _, tc := range cases {
		if got := decodeTTYNr(tc.nr); got != tc.want {
			t.Fatalf("decode %d = %+v, want %+v", tc.nr, got, tc.want)
		}
	}
}

func TestConsoleTTYNamesMatchPaneTTY(t *testing.T) {
	// Every name the resolver can report must be one parsePanes accepts, or a
	// console pane could never match its processes.
	for _, name := range []string{"/dev/tty1", "/dev/tty63", "/dev/pts/0", "/dev/pts/4096"} {
		if !paneTTY.MatchString(name) {
			t.Fatalf("resolver name %q rejected by pane framing", name)
		}
	}
	for _, name := range []string{"ttyS0", "tty", "ttyprintk", "tty1x"} {
		if consoleTTYName.MatchString(name) {
			t.Fatalf("non-console device %q accepted", name)
		}
	}
}

func TestTTYReaderOverridesOnlyTerminal(t *testing.T) {
	inner := fakeReaderWithTTY{tty: "/dev/pts/9"}
	r := ttyReader{processReader: inner, terminal: func(context.Context) (string, error) { return "/dev/tty2", nil }}
	got, err := nativeProcesses(context.Background(), 1000, func(context.Context) ([]processRef, error) {
		return []processRef{{pid: 5, reader: r}}, nil
	})
	if err != nil || len(got) != 1 || got[0].TTY != "/dev/tty2" || got[0].Parent != 1 {
		t.Fatalf("override not applied: %+v %v", got, err)
	}
	failing := ttyReader{processReader: inner, terminal: func(context.Context) (string, error) { return "", ErrUnavailable }}
	got, err = nativeProcesses(context.Background(), 1000, func(context.Context) ([]processRef, error) {
		return []processRef{{pid: 5, reader: failing}}, nil
	})
	if err != nil || len(got) != 1 || got[0].TTY != "" {
		t.Fatalf("failed lookup must report no terminal: %+v %v", got, err)
	}
}

type fakeReaderWithTTY struct{ tty string }

func (fakeReaderWithTTY) UidsWithContext(context.Context) ([]int32, error) {
	return []int32{1000, 1000}, nil
}
func (fakeReaderWithTTY) PpidWithContext(context.Context) (int32, error)        { return 1, nil }
func (fakeReaderWithTTY) CreateTimeWithContext(context.Context) (int64, error)  { return 123, nil }
func (f fakeReaderWithTTY) TerminalWithContext(context.Context) (string, error) { return f.tty, nil }
