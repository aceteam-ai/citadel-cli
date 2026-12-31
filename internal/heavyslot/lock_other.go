//go:build !unix

package heavyslot

func tryLock(string) (func(), bool, error) { return nil, false, ErrUnsupported }

func lockBlocking(string) (func(), error) { return nil, ErrUnsupported }
