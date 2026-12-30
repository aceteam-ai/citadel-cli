package cirunner

import "errors"

// ErrUnsupportedPlatform is returned when the requested CI runner role is unavailable.
var ErrUnsupportedPlatform = errors.New("the ci-runner role is unsupported on this platform")
