//go:build !linux && !darwin

package housekeeping

import "os"

func openJournalReceipt(*os.Root, string) (*os.File, error) { return nil, ErrJournalUnsupported }
