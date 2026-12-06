package meshclient

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// stateEstablished is TCP_ESTABLISHED in the kernel's socket table.
const stateEstablished = 0x01

// SocketEntry is one row of the kernel's TCP socket table.
type SocketEntry struct {
	Local, Remote netip.AddrPort
	State         uint8
	UID           uint32
	Inode         uint64
}

// SocketTable reads the kernel's TCP socket table. Production reads /proc/net;
// tests inject entries.
type SocketTable interface {
	Snapshot() ([]SocketEntry, error)
}

var (
	// ErrNoSocketEntry means no established socket matched the connection (it may
	// already have closed). Admission refuses.
	ErrNoSocketEntry = errors.New("no matching socket table entry")
	// ErrAmbiguousSocketEntry means more than one established socket matched.
	// Admission refuses rather than guess an owner.
	ErrAmbiguousSocketEntry = errors.New("more than one matching socket table entry")
)

// PeerUID returns the owning uid of the client end of a connection the node
// accepted. local and remote are the accepted connection's own addresses: the
// client's socket is the table row whose local address is remote and whose remote
// address is local. Exactly one established row must match; none or several is an
// error. IPv4-mapped addresses compare equal to their IPv4 form, so a dual-stack
// client is matched like any other.
func PeerUID(table SocketTable, local, remote netip.AddrPort) (uint32, error) {
	entries, err := table.Snapshot()
	if err != nil {
		return 0, fmt.Errorf("read socket table: %w", err)
	}
	wantLocal, wantRemote := norm(remote), norm(local)
	var found *SocketEntry
	for i := range entries {
		e := &entries[i]
		if e.State != stateEstablished || norm(e.Local) != wantLocal || norm(e.Remote) != wantRemote {
			continue
		}
		if found != nil {
			return 0, ErrAmbiguousSocketEntry
		}
		found = e
	}
	if found == nil {
		return 0, ErrNoSocketEntry
	}
	return found.UID, nil
}

func norm(a netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
}

// ProcSocketTable reads /proc/net/tcp and /proc/net/tcp6 of the calling
// process's network namespace.
type ProcSocketTable struct {
	// Paths overrides the files read; empty means the two /proc/net files. A
	// missing tcp6 file (IPv6 disabled) is not an error; a missing tcp file is.
	Paths []string
}

// Snapshot implements SocketTable.
func (t ProcSocketTable) Snapshot() ([]SocketEntry, error) {
	paths := t.Paths
	optional := false
	if len(paths) == 0 {
		paths = []string{"/proc/net/tcp", "/proc/net/tcp6"}
		optional = true
	}
	var all []SocketEntry
	for i, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			if optional && i > 0 && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		es, err := parseProcNet(f, binary.NativeEndian)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		all = append(all, es...)
	}
	return all, nil
}

// parseProcNet parses the /proc/net/tcp{,6} format. Addresses are printed as hex
// words in the machine's byte order (order), ports as big-endian hex. A malformed
// row fails the whole read: a row that cannot be read could be the one that
// decides admission, so it is never skipped.
func parseProcNet(r io.Reader, order binary.ByteOrder) ([]SocketEntry, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var out []SocketEntry
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			if strings.Contains(line, "local_address") {
				continue
			}
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) < 10 {
			return nil, fmt.Errorf("malformed socket row %q", line)
		}
		local, err := parseProcAddr(f[1], order)
		if err != nil {
			return nil, err
		}
		remote, err := parseProcAddr(f[2], order)
		if err != nil {
			return nil, err
		}
		st, err := strconv.ParseUint(f[3], 16, 8)
		if err != nil {
			return nil, fmt.Errorf("malformed state in %q", line)
		}
		uid, err := strconv.ParseUint(f[7], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("malformed uid in %q", line)
		}
		inode, err := strconv.ParseUint(f[9], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("malformed inode in %q", line)
		}
		out = append(out, SocketEntry{Local: local, Remote: remote, State: uint8(st), UID: uint32(uid), Inode: inode})
	}
	return out, sc.Err()
}

// parseProcAddr parses "ADDR:PORT": 8 hex chars (IPv4) or 32 (IPv6, four words).
func parseProcAddr(s string, order binary.ByteOrder) (netip.AddrPort, error) {
	host, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("malformed address %q", s)
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil || len(portHex) != 4 {
		return netip.AddrPort{}, fmt.Errorf("malformed port in %q", s)
	}
	if len(host) != 8 && len(host) != 32 {
		return netip.AddrPort{}, fmt.Errorf("malformed address %q", s)
	}
	b := make([]byte, len(host)/2)
	for i := 0; i < len(host); i += 8 {
		w, err := strconv.ParseUint(host[i:i+8], 16, 32)
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("malformed address %q", s)
		}
		order.PutUint32(b[i/2:], uint32(w))
	}
	addr, _ := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(addr, uint16(port)), nil
}
