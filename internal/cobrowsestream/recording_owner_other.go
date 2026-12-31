//go:build !linux && !darwin

package cobrowsestream

import "os"

// Recording artifacts remain disabled until an owner check exists here.
func ownedRecordingDirectory(os.FileInfo) bool { return false }
