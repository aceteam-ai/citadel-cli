//go:build windows

package catalog

import "io/fs"

// checkEnvFileOwnership has no Windows check: there is no uid, and the link
// count and owner SID are not in fs.FileInfo. The symlink and regular-file
// checks still apply, and access to the new file comes from the ACL inherited
// from the services directory, which this writer does not inspect.
func checkEnvFileOwnership(fs.FileInfo) error { return nil }
