package cobrowseprofile

// noopSealer satisfies Sealer for tests that fail before unsealing.
type noopSealer struct{}

func (noopSealer) Seal(string, []byte) ([]byte, error)   { return nil, nil }
func (noopSealer) Unseal(string, []byte) ([]byte, error) { return nil, nil }
func (noopSealer) Lock()                                 {}
