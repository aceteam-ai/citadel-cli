//go:build linux

package laneinventory

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// maxTerminalEntries bounds the device directory walk. A host with more
// terminals than this reports no terminal map rather than an unbounded scan.
const maxTerminalEntries = 1 << 14

// linuxTerminals maps character device numbers to the pseudo terminals under
// devDir/pts and the console VTs (devDir/ttyN). It runs ONCE per collection:
// the pinned gopsutil reader rebuilds its map for every process and never
// includes console VTs, so console panes never matched and large hosts paid
// one /dev/pts walk per process.
//
// Only character devices reached without following a symlink are recorded,
// and a device number seen under two names is dropped, so a name in the map
// is never a guess between two terminals.
func linuxTerminals(devDir string) (map[ttyDevice]string, error) {
	out := map[ttyDevice]string{}
	dup := map[ttyDevice]bool{}
	add := func(dir, name, report string) {
		var st unix.Stat_t
		if unix.Lstat(filepath.Join(dir, name), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
			return
		}
		key := ttyDevice{major: unix.Major(uint64(st.Rdev)), minor: unix.Minor(uint64(st.Rdev))}
		if _, seen := out[key]; seen || dup[key] {
			delete(out, key)
			dup[key] = true
			return
		}
		out[key] = report
	}
	names, err := readNames(devDir)
	if err != nil {
		return nil, ErrUnavailable
	}
	for _, name := range names {
		if consoleTTYName.MatchString(name) {
			add(devDir, name, "/dev/"+name)
		}
	}
	pts := filepath.Join(devDir, "pts")
	names, err = readNames(pts)
	if err != nil {
		return nil, ErrUnavailable
	}
	for _, name := range names {
		if ptsName.MatchString(name) {
			add(pts, name, "/dev/pts/"+name)
		}
	}
	return out, nil
}

func readNames(dir string) ([]string, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(maxTerminalEntries + 1)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(names) > maxTerminalEntries {
		return nil, ErrUnavailable
	}
	return names, nil
}

// nativeTerminalLookup returns a per-collection terminal resolver for one
// process, or nil when the platform keeps the process reader's own lookup.
func nativeTerminalLookup(procDir, devDir string) (func(int32) func(context.Context) (string, error), error) {
	terms, err := linuxTerminals(devDir)
	if err != nil {
		return nil, err
	}
	return func(pid int32) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			file, err := os.Open(filepath.Join(procDir, strconv.Itoa(int(pid)), "stat"))
			if err != nil {
				return "", ErrUnavailable
			}
			defer file.Close()
			raw, err := io.ReadAll(io.LimitReader(file, 4096))
			if err != nil {
				return "", ErrUnavailable
			}
			dev, ok, err := statTTY(raw)
			if err != nil || !ok {
				return "", err
			}
			// A terminal missing from the map (opened after it was built, or
			// ambiguous) is reported as none, so its pane stays unmatched.
			return terms[dev], nil
		}
	}, nil
}
