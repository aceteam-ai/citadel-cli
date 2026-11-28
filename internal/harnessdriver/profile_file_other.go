//go:build !linux && !darwin

package harnessdriver

func loadPrivateProfiles(string) (*ProfileSet, error) {
	return nil, ErrProfileFile
}
