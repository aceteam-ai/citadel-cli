package prl

import "errors"

// Typed refusals. Their text never includes a field value, a row id or a path
// a caller supplied, so a refusal can be reported as is.
var (
	ErrKeyMissing             = errors.New("prl: key is not present on this node")
	ErrKeyExists              = errors.New("prl: key already exists on this node")
	ErrKeyUnsafe              = errors.New("prl: key file is not an owner-only regular file")
	ErrKeyName                = errors.New("prl: invalid key name")
	ErrKeyFingerprintMismatch = errors.New("prl: key fingerprint mismatch")
	ErrParameterMismatch      = errors.New("prl: encoding parameter mismatch")
	ErrRowCap                 = errors.New("prl: row cap exceeded")
	ErrInvalidParams          = errors.New("prl: invalid parameters")
	ErrInvalidInput           = errors.New("prl: invalid input file")
	ErrDuplicateRowID         = errors.New("prl: duplicate row id")
)

// MaxRowsPerRun is the row cap for one run (both files together for a match).
const MaxRowsPerRun = 2_000_000
