//go:build !linux && !darwin

package housekeeping

// Ownership cannot be checked here, and the journal is unsupported anyway.
func checkNativePruneRoot(string, string) error { return ErrJournalUnsupported }
