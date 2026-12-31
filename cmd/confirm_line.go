package cmd

import "io"

// maxConfirmationLine bounds one prompt answer so endless input without a
// newline cannot grow memory without limit.
const maxConfirmationLine = 4096

// readConfirmationLine reads one answer line from r one byte at a time, so it
// never consumes input past the newline. A buffered reader built per prompt
// would swallow the answers piped for the prompts of later services in the
// same `citadel run`. The returned line keeps its newline, like
// bufio.Reader.ReadString, and the error is io.EOF when input ends first.
func readConfirmationLine(r io.Reader) (string, error) {
	var line []byte
	var b [1]byte
	for len(line) < maxConfirmationLine {
		n, err := r.Read(b[:])
		if n == 1 {
			line = append(line, b[0])
			if b[0] == '\n' {
				return string(line), nil
			}
		}
		if err != nil {
			return string(line), err
		}
	}
	return string(line), nil
}
