package laneinventory

import (
	"bytes"
	"context"
	"regexp"
	"strconv"
)

// ttyDevice is a character device number split into its major and minor
// halves, so the kernel's stat encoding and the filesystem's st_rdev encoding
// compare without either side's packing leaking into the key.
type ttyDevice struct{ major, minor uint32 }

// consoleTTYName and ptsName are the only terminal names the Linux resolver
// reports. Both also match paneTTY, so a pane on a console VT or a pseudo
// terminal can be compared with its processes.
var consoleTTYName = regexp.MustCompile(`^tty[0-9]+$`)
var ptsName = regexp.MustCompile(`^[0-9]+$`)

// statTTY returns the controlling terminal recorded in a /proc/<pid>/stat
// line. The command name sits in parentheses and may itself contain spaces or
// parentheses, so fields are read only after the LAST closing parenthesis.
// A zero tty_nr is a process with no terminal.
func statTTY(raw []byte) (ttyDevice, bool, error) {
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 {
		return ttyDevice{}, false, ErrUnavailable
	}
	// After the name: state ppid pgrp session tty_nr ...
	fields := bytes.Fields(raw[end+1:])
	if len(fields) < 5 {
		return ttyDevice{}, false, ErrUnavailable
	}
	nr, err := strconv.ParseInt(string(fields[4]), 10, 64)
	if err != nil || nr < 0 || nr > 1<<32-1 {
		return ttyDevice{}, false, ErrUnavailable
	}
	if nr == 0 {
		return ttyDevice{}, false, nil
	}
	return decodeTTYNr(uint32(nr)), true, nil
}

// decodeTTYNr reverses the kernel's new_encode_dev packing of tty_nr: minor
// bits 0-7 and 20-31, major bits 8-19.
func decodeTTYNr(nr uint32) ttyDevice {
	return ttyDevice{major: (nr >> 8) & 0xfff, minor: (nr & 0xff) | ((nr >> 12) & 0xfff00)}
}

// ttyReader overrides only the terminal lookup of a process reader with a
// device map built once for the whole collection.
type ttyReader struct {
	processReader
	terminal func(context.Context) (string, error)
}

func (r ttyReader) TerminalWithContext(ctx context.Context) (string, error) {
	return r.terminal(ctx)
}
