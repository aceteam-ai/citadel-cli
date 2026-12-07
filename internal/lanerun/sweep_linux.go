//go:build linux

package lanerun

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// currentProcessOwner reads this process's pid and start time from the process
// table. It never guesses: a run directory whose marker could not be written is
// better removed by the normal exit path than swept by a wrong one.
func currentProcessOwner() (runOwner, error) {
	raw, err := os.ReadFile(procDir + "/self/stat")
	if err != nil {
		return runOwner{}, err
	}
	_, start, err := procState(string(raw))
	if err != nil {
		return runOwner{}, err
	}
	return runOwner{PID: os.Getpid(), Start: start}, nil
}

// ownerGone reports whether the process that created a run directory is gone. A
// pid that now belongs to a process with a different start time is a reused pid,
// so the owner is gone too. "No such process" is gone only when this process's
// own entry can be read and parsed first: a missing or unreadable process table
// says nothing about the owner, and is treated as alive. Any other failure to
// read the pid is treated as alive too, so a sweep can never turn "could not
// look" into a removal.
func ownerGone(o runOwner) bool {
	if o.PID <= 0 {
		return false
	}
	if !procTableReadable() {
		return false
	}
	raw, err := os.ReadFile(procDir + "/" + strconv.Itoa(o.PID) + "/stat")
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	state, start, err := procState(string(raw))
	if err != nil {
		return false
	}
	if start != o.Start {
		return true
	}
	return state == "Z"
}

// procTableReadable confirms this process's own entry parses before a missing
// entry for another pid is believed. Without it a wrong procDir would make every
// stale marker look like a dead owner.
func procTableReadable() bool {
	raw, err := os.ReadFile(procDir + "/self/stat")
	if err != nil {
		return false
	}
	_, _, err = procState(string(raw))
	return err == nil
}

// procState parses the state and start time out of /proc/<pid>/stat. The command
// name may contain spaces and parentheses, so the fields that matter are taken
// from after the last closing parenthesis.
func procState(raw string) (state string, start uint64, err error) {
	i := strings.LastIndexByte(raw, ')')
	if i < 0 {
		return "", 0, errors.New("unparseable process stat")
	}
	f := strings.Fields(raw[i+1:])
	if len(f) < 20 {
		return "", 0, errors.New("unparseable process stat")
	}
	n, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return "", 0, errors.New("unparseable process stat")
	}
	return f[0], n, nil
}
