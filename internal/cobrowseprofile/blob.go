package cobrowseprofile

import (
	"errors"
	"io"
)

// readBoundedBlob reads at most maxSealedBlobBytes from f, also catching a blob
// that grew between the stat and the read.
func readBoundedBlob(f io.Reader) ([]byte, error) {
	blob, err := io.ReadAll(io.LimitReader(f, maxSealedBlobBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(blob)) > maxSealedBlobBytes {
		return nil, errors.New("cobrowseprofile: store blob is too large")
	}
	return blob, nil
}
