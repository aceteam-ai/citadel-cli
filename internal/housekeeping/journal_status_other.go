//go:build !linux && !darwin

package housekeeping

import "os"

func journalStatusRoot(*os.Root) error          { return ErrJournalUnsupported }
func journalStatusPrivateFile(os.FileInfo) bool { return false }
