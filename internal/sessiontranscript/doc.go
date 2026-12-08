// Package sessiontranscript reads a bound harness session's transcript from
// the tail, one bounded page at a time. It is local and read only: it has no
// network access, no logger and never returns raw file text, only normalized
// turns that were redacted and size capped.
//
// The reader works on an io.ReaderAt plus a size, so it never loads or scans
// a whole file. Pages go backwards by an opaque byte cursor over complete
// lines; a second cursor continues forward over lines appended later.
package sessiontranscript
