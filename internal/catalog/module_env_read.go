package catalog

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxModuleEnvFileBytes bounds ReadModuleEnvValue. A module env file is a few
// short key=value lines; anything larger is not one this package wrote.
const maxModuleEnvFileBytes = 64 << 10

// ReadModuleEnvValue returns one value from a module's persisted
// <servicesDir>/<module>.env. It applies the ownership policy writeEnvFile
// uses before replacing that file: a regular file, not a symlink, owned by
// this process's user with a single link, and the opened descriptor must be
// the file that was checked. A missing file or key is found=false with no
// error. Errors never carry file content, so a caller may log them without
// leaking a generated secret.
func ReadModuleEnvValue(servicesDir, module, key string) (value string, found bool, err error) {
	if module == "" || strings.ContainsAny(module, `/\`) || module == "." || module == ".." {
		return "", false, errors.New("invalid module name")
	}
	path := filepath.Join(servicesDir, module+".env")
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, errors.New("module env file cannot be inspected")
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", false, errors.New("module env file is not a regular file")
	}
	if err := checkEnvFileOwnership(fi); err != nil {
		return "", false, fmt.Errorf("module env file refused: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, errors.New("module env file cannot be opened")
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil || !os.SameFile(fi, ofi) {
		return "", false, errors.New("module env file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxModuleEnvFileBytes+1))
	if err != nil {
		return "", false, errors.New("module env file cannot be read")
	}
	if len(data) > maxModuleEnvFileBytes {
		return "", false, errors.New("module env file is too large")
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			return v, true, nil
		}
	}
	return "", false, nil
}
