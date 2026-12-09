//go:build linux || darwin

package sessiontranscript

import (
	"os"
	"os/user"
	"strconv"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

// NativeOwner returns the invoking account's home and uid from the OS account
// database, never from the environment.
func NativeOwner() (home string, uid int, err error) {
	uid = os.Getuid()
	if !sessionsearch.OwnerSupported(uid) {
		return "", 0, ErrUnavailable
	}
	account, err := user.LookupId(strconv.Itoa(uid))
	if err != nil || account == nil || account.Uid != strconv.Itoa(uid) {
		return "", 0, ErrUnavailable
	}
	return account.HomeDir, uid, nil
}
