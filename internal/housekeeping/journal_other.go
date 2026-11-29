//go:build !linux && !darwin

package housekeeping

import "os"

// Native journal durability/exclusion has not been implemented on this OS.
func lockJournal(*os.Root) (*os.File, error) { return nil, ErrJournalUnsupported }
