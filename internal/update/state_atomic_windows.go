//go:build windows

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openStateLock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
}

func tryStateLock(file *os.File) (bool, error) {
	var overlapped windows.Overlapped
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

func unlockStateFile(file *os.File) {
	var overlapped windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
}

const stateShareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// openStateForRead is the lock-free reader. Unlike os.Open it shares delete
// access, so a writer can replace state.json while this handle stays open.
func openStateForRead(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, stateShareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// replaceStateFile publishes from over to. POSIX rename semantics let the
// replacement succeed while lock-free readers hold the old file open, as long
// as they opened it with FILE_SHARE_DELETE (openStateForRead does). Volumes or
// Windows versions without them fall back to MoveFileEx. A refusal caused by a
// handle that lacks FILE_SHARE_DELETE is retried with a bounded backoff.
func replaceStateFile(from, to string) error {
	return retryStateReplace(func() error { return replaceStateFileOnce(from, to) }, stateReplaceRetryable, stateReplaceDelays, time.Sleep)
}

func replaceStateFileOnce(from, to string) error {
	err := posixRenameStateFile(from, to)
	if err == nil || !posixRenameUnsupported(err) {
		return err
	}
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	destination, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(source, destination, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// fileRenameInfo mirrors FILE_RENAME_INFO. Flags is the FileRenameInfoEx view
// of the ReplaceIfExists union.
type fileRenameInfo struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [1]uint16
}

func posixRenameStateFile(from, to string) error {
	target, err := filepath.Abs(to)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(target, `\\`) {
		target = `\\?\` + target
	}
	name, err := windows.UTF16FromString(target)
	if err != nil {
		return err
	}
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(source, windows.DELETE|windows.SYNCHRONIZE, stateShareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	offset := int(unsafe.Offsetof(fileRenameInfo{}.FileName))
	buffer := make([]byte, offset+len(name)*2)
	info := (*fileRenameInfo)(unsafe.Pointer(&buffer[0]))
	info.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	// The length excludes the terminating NUL that UTF16FromString appends.
	info.FileNameLength = uint32((len(name) - 1) * 2)
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&info.FileName[0])), len(name)), name)
	return windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buffer[0], uint32(len(buffer)))
}

func posixRenameUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

func stateReplaceRetryable(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// Windows replacement relies on the rename itself; directory fsync is not
// offered by os.File.Sync there. Native Windows power-loss acceptance remains
// separate.
func syncStateDir(string) error { return nil }

// keepStateOwner keeps the replacement owned like the current state file. An
// elevated token usually makes BUILTIN\Administrators the owner of new files,
// so the owner is first changed to match. If that is refused, the account's
// own two owners (its user and Administrators) are still accepted; any other
// principal is refused.
func keepStateOwner(file *os.File, path string) error {
	existing, err := stateFileOwner(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read update state owner: %w", err)
	}
	have, err := handleOwner(windows.Handle(file.Fd()))
	if err != nil {
		return fmt.Errorf("read replacement state owner: %w", err)
	}
	if have.Equals(existing) {
		return nil
	}
	if windows.SetNamedSecurityInfo(file.Name(), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, existing, nil, nil, nil) == nil {
		have, err = handleOwner(windows.Handle(file.Fd()))
		if err != nil {
			return fmt.Errorf("read replacement state owner: %w", err)
		}
		if have.Equals(existing) {
			return nil
		}
	}
	if stateOwnerReplacementAllowed(existing.String(), have.String(), tokenUserSID(), tokenHasAdministratorsGroup()) {
		return nil
	}
	return stateOwnerError(existing.String(), have.String())
}

func stateFileOwner(path string) (*windows.SID, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("update state is not a regular file")
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL, stateShareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	return handleOwner(h)
}

func handleOwner(h windows.Handle) (*windows.SID, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return nil, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return nil, errors.New("file has no owner")
	}
	return owner.Copy()
}

func tokenUserSID() string {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return ""
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return ""
	}
	return user.User.Sid.String()
}

// tokenHasAdministratorsGroup permits the owner fallback for elevated admins
// and UAC filtered admin tokens, but never for unrelated service identities.
func tokenHasAdministratorsGroup() bool {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil || user.User.Sid.String() == "S-1-5-18" {
		return false
	}
	groups, err := token.GetTokenGroups()
	if err != nil || groups == nil {
		return false
	}
	for _, group := range groups.AllGroups() {
		if group.Sid != nil && group.Sid.String() == windowsAdministratorsSID &&
			group.Attributes&(windows.SE_GROUP_ENABLED|windows.SE_GROUP_USE_FOR_DENY_ONLY) != 0 {
			return true
		}
	}
	return false
}
