//go:build !unix

package acpsession

import "errors"

// NewStarter reports that the ACP supervisor needs POSIX process groups.
func NewStarter() (Starter, error) {
	return nil, errors.New("the ACP supervisor is not supported on this platform")
}
