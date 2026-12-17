//go:build !unix

package jobs

import "os"

// wholeFileOpenFlags is a plain read-only open where O_NONBLOCK does not apply.
const wholeFileOpenFlags = os.O_RDONLY
