//go:build !linux

package jobs

import "os"

// FILE_WRITE_CHUNK is unavailable without the Linux create-only publication
// primitive, like FILE_FETCH. These keep the package cross-compiling.
type chunkStaging struct{ *os.File }

func (*chunkStaging) remove() {}

func openChunkStaging(*os.Root, string, bool) (*chunkStaging, error) { return nil, os.ErrInvalid }
