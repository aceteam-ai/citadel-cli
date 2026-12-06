package meshclient

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const procHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

// Literal rows in the little-endian layout the kernel prints on x86 and arm.
const (
	// 127.0.0.1:50000 -> 127.0.0.1:18080, established, uid 1001
	rowV4Client = "   0: 0100007F:C350 0100007F:46A0 01 00000000:00000000 00:00000000 00000000  1001        0 11111 1 0000000000000000 20 4 30 10 -1\n"
	// the server's end of the same connection, uid 1000
	rowV4Server = "   1: 0100007F:46A0 0100007F:C350 01 00000000:00000000 00:00000000 00000000  1000        0 22222 1 0000000000000000 20 4 30 10 -1\n"
	// listener (state 0A)
	rowListen = "   2: 0100007F:46A0 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 33333 1 0000000000000000 20 4 30 10 -1\n"
	// ::1 port 50001 -> ::1 port 18080, uid 1002
	rowV6Client = "   0: 00000000000000000000000001000000:C351 00000000000000000000000001000000:46A0 01 00000000:00000000 00:00000000 00000000  1002        0 44444 1 0000000000000000 20 4 30 10 -1\n"
	// ::ffff:127.0.0.1 port 50002 -> ::ffff:127.0.0.1 port 18080, uid 1003
	rowMapped = "   0: 0000000000000000FFFF00000100007F:C352 0000000000000000FFFF00000100007F:46A0 01 00000000:00000000 00:00000000 00000000  1003        0 55555 1 0000000000000000 20 4 30 10 -1\n"
)

func parseLE(t *testing.T, s string) []SocketEntry {
	t.Helper()
	es, err := parseProcNet(strings.NewReader(s), binary.LittleEndian)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return es
}

func ap(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

func TestParseProcNetIPv4(t *testing.T) {
	es := parseLE(t, procHeader+rowV4Client+rowV4Server+rowListen)
	if len(es) != 3 {
		t.Fatalf("got %d entries", len(es))
	}
	c := es[0]
	if c.Local != ap("127.0.0.1:50000") || c.Remote != ap("127.0.0.1:18080") || c.State != 1 || c.UID != 1001 || c.Inode != 11111 {
		t.Errorf("client row wrong: %+v", c)
	}
	if es[2].State != 0x0a {
		t.Errorf("listener state: %+v", es[2])
	}
}

func TestParseProcNetIPv6AndMapped(t *testing.T) {
	es := parseLE(t, procHeader+rowV6Client+rowMapped)
	if es[0].Local != ap("[::1]:50001") || es[0].Remote != ap("[::1]:18080") || es[0].UID != 1002 {
		t.Errorf("v6 row wrong: %+v", es[0])
	}
	if es[1].Local.Addr() != netip.MustParseAddr("::ffff:127.0.0.1") || es[1].Local.Port() != 50002 || es[1].UID != 1003 {
		t.Errorf("mapped row wrong: %+v", es[1])
	}
	if es[1].Local.Addr().Unmap() != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("mapped address does not unmap to IPv4: %v", es[1].Local.Addr())
	}
}

func TestParseProcNetBigEndianWordOrder(t *testing.T) {
	// The same address printed on a big-endian machine is the plain hex form.
	es, err := parseProcNet(strings.NewReader(procHeader+strings.Replace(rowV4Client, "0100007F", "7F000001", 2)), binary.BigEndian)
	if err != nil || es[0].Local != ap("127.0.0.1:50000") {
		t.Fatalf("%+v %v", es, err)
	}
}

func TestParseProcNetRefusesAMalformedRow(t *testing.T) {
	for name, body := range map[string]string{
		"short":      procHeader + "   0: 0100007F:C350\n",
		"bad addr":   procHeader + strings.Replace(rowV4Client, "0100007F:C350", "0100007:C350", 1),
		"bad port":   procHeader + strings.Replace(rowV4Client, ":C350", ":C3", 1),
		"bad uid":    procHeader + strings.Replace(rowV4Client, "  1001 ", "  xx ", 1),
		"bad v6 len": procHeader + strings.Replace(rowV6Client, "000000000000000000000000010000", "00000000000000000000000001", 1),
	} {
		if _, err := parseProcNet(strings.NewReader(body), binary.LittleEndian); err == nil {
			t.Errorf("%s: a malformed row must fail the read, not be skipped", name)
		}
	}
}

type fakeTable struct {
	entries []SocketEntry
	err     error
	calls   int
}

func (f *fakeTable) Snapshot() ([]SocketEntry, error) { f.calls++; return f.entries, f.err }

func entry(local, remote string, state uint8, uid uint32) SocketEntry {
	return SocketEntry{Local: ap(local), Remote: ap(remote), State: state, UID: uid}
}

func TestPeerUIDFindsTheClientEndNotTheServerEnd(t *testing.T) {
	// The accepted connection: local = the endpoint, remote = the client.
	local, remote := ap("127.0.0.1:18080"), ap("127.0.0.1:50000")
	tb := &fakeTable{entries: parseLE(t, procHeader+rowV4Client+rowV4Server+rowListen)}
	uid, err := PeerUID(tb, local, remote)
	if err != nil || uid != 1001 {
		t.Fatalf("uid %d err %v: must be the client's owner (1001), not the node's own server-side socket (1000)", uid, err)
	}
}

func TestPeerUIDRefusesAMissingEntry(t *testing.T) {
	local, remote := ap("127.0.0.1:18080"), ap("127.0.0.1:50000")
	for name, es := range map[string][]SocketEntry{
		"empty":               nil,
		"other port":          {entry("127.0.0.1:50999", "127.0.0.1:18080", 1, 1001)},
		"server end only":     {entry("127.0.0.1:18080", "127.0.0.1:50000", 1, 1000)},
		"not established":     {entry("127.0.0.1:50000", "127.0.0.1:18080", 0x06, 1001)},
		"different endpoint":  {entry("127.0.0.1:50000", "127.0.0.1:18081", 1, 1001)},
		"different client ip": {entry("127.0.0.2:50000", "127.0.0.1:18080", 1, 1001)},
	} {
		if _, err := PeerUID(&fakeTable{entries: es}, local, remote); !errors.Is(err, ErrNoSocketEntry) {
			t.Errorf("%s: %v, want ErrNoSocketEntry", name, err)
		}
	}
}

func TestPeerUIDRefusesAnAmbiguousEntry(t *testing.T) {
	local, remote := ap("127.0.0.1:18080"), ap("127.0.0.1:50000")
	// Two established rows for one address pair (one dual-stack, one v4): never
	// guess which owner is right.
	tb := &fakeTable{entries: []SocketEntry{
		entry("127.0.0.1:50000", "127.0.0.1:18080", 1, 1001),
		entry("[::ffff:127.0.0.1]:50000", "[::ffff:127.0.0.1]:18080", 1, 2002),
	}}
	if _, err := PeerUID(tb, local, remote); !errors.Is(err, ErrAmbiguousSocketEntry) {
		t.Fatalf("got %v, want ErrAmbiguousSocketEntry", err)
	}
}

func TestPeerUIDMatchesADualStackClient(t *testing.T) {
	local, remote := ap("127.0.0.1:18080"), ap("127.0.0.1:50002")
	tb := &fakeTable{entries: parseLE(t, procHeader+rowMapped)}
	uid, err := PeerUID(tb, local, remote)
	if err != nil || uid != 1003 {
		t.Fatalf("uid %d err %v", uid, err)
	}
}

func TestPeerUIDRefusesWhenTheTableCannotBeRead(t *testing.T) {
	tb := &fakeTable{err: errors.New("boom")}
	if _, err := PeerUID(tb, ap("127.0.0.1:1"), ap("127.0.0.1:2")); err == nil {
		t.Fatal("an unreadable table must refuse")
	}
}

func TestProcSocketTableReadsFilesAndToleratesNoIPv6(t *testing.T) {
	dir := t.TempDir()
	v4 := filepath.Join(dir, "tcp")
	if err := os.WriteFile(v4, []byte(procHeader+rowV4Client), 0o600); err != nil {
		t.Fatal(err)
	}
	es, err := ProcSocketTable{TCP: v4, TCP6: filepath.Join(dir, "missing6")}.Snapshot()
	if err != nil || len(es) != 1 {
		t.Fatalf("%v %v", es, err)
	}
	if _, err := (ProcSocketTable{TCP: filepath.Join(dir, "missing")}).Snapshot(); err == nil {
		t.Fatal("a missing explicit table file must be an error")
	}
}

func TestProcSocketTableMissingIPv4FileIsFatalEvenWhenIPv6Exists(t *testing.T) {
	dir := t.TempDir()
	v6 := filepath.Join(dir, "tcp6")
	if err := os.WriteFile(v6, []byte(procHeader+rowV6Client), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (ProcSocketTable{TCP: filepath.Join(dir, "missing"), TCP6: v6}).Snapshot(); err == nil {
		t.Fatal("without the IPv4 table the read must fail, not return a partial view")
	}
	// A present IPv4 file with a malformed IPv6 file is also an error.
	v4 := filepath.Join(dir, "tcp")
	if err := os.WriteFile(v4, []byte(procHeader+rowV4Client), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad6")
	if err := os.WriteFile(bad, []byte(procHeader+"   0: junk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (ProcSocketTable{TCP: v4, TCP6: bad}).Snapshot(); err == nil {
		t.Fatal("a malformed IPv6 table must fail the read")
	}
}

func TestLoopbackListenersFindsWhoCouldReceiveALaneConnection(t *testing.T) {
	lsn := func(local string, uid uint32) SocketEntry {
		return SocketEntry{Local: ap(local), Remote: ap("0.0.0.0:0"), State: stateListen, UID: uid}
	}
	tb := &fakeTable{entries: []SocketEntry{
		lsn("127.0.0.1:18080", 1000), // the lane itself
		lsn("0.0.0.0:18080", 2000),   // wildcard squatter
		lsn("[::]:18080", 3000),      // v6 wildcard squatter
		lsn("[::1]:18080", 4000),     // v6 loopback squatter
		lsn("[::ffff:127.0.0.1]:18080", 5000),
		lsn("127.0.0.2:18080", 6000),                         // a different loopback address: cannot receive 127.0.0.1
		lsn("192.0.2.9:18080", 7000),                         // a LAN address: cannot receive loopback
		lsn("127.0.0.1:18081", 8000),                         // another port
		entry("127.0.0.1:18080", "127.0.0.1:50000", 1, 9000), // not a listener
	}}
	rows, err := LoopbackListeners(tb, 18080)
	if err != nil {
		t.Fatal(err)
	}
	var got []uint32
	for _, r := range rows {
		got = append(got, r.UID)
	}
	want := []uint32{1000, 2000, 3000, 4000, 5000}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if _, err := LoopbackListeners(&fakeTable{err: errors.New("x")}, 1); err == nil {
		t.Fatal("an unreadable table must be an error")
	}
}
