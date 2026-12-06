//go:build windows

package localmodels

import (
	"path/filepath"
	"testing"
)

func TestCacheSourceUNCIsAbsoluteOnWindows(t *testing.T) {
	if !filepath.IsAbs(`\\fileserver\models\hub`) {
		t.Fatal("UNC cache path was rejected as relative")
	}
}
